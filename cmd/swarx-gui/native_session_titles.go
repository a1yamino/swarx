package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/a1yamino/swarx/internal/protocol"
)

const nativeSessionTitleInterval = 15 * time.Second

type nativeSessionTitleKey struct {
	provider, id string
}

type nativeSessionTitle struct {
	fromSession  string
	fromHistory  string
	checkedAt    time.Time
	codexRollout string
}

func (s *workbenchStore) nativeSessionTitleLocked(provider, id string) string {
	entry := s.nativeSessionTitles[nativeSessionTitleKey{canonicalSessionProvider(provider), strings.TrimSpace(id)}]
	if entry == nil {
		return ""
	}
	if entry.fromSession != "" {
		return entry.fromSession
	}
	return entry.fromHistory
}

type nativeSessionTitleLookup struct {
	key          nativeSessionTitleKey
	cwd          string
	entry        *nativeSessionTitle
	codexRollout string
	firstLookup  bool
}

func (w *Workbench) runNativeSessionTitleRefresh(ctx context.Context) {
	ticker := time.NewTicker(nativeSessionTitleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.mu.Lock()
			w.refreshNativeSessionTitlesLocked()
			w.mu.Unlock()
		}
	}
}

// Refresh the visible native IDs from daemon state, then read their exact
// metadata off the UI thread. A late lookup cannot populate a replacement entry.
func (w *Workbench) refreshNativeSessionTitlesLocked() {
	type target struct {
		cwd, liveTitle string
		titleAt        time.Time
	}
	visible := make(map[nativeSessionTitleKey]target, len(w.store.agentTabs))
	for _, tab := range w.store.agentTabs {
		provider, id, live, _ := w.store.liveTabSessionLocked(tab)
		key := nativeSessionTitleKey{canonicalSessionProvider(provider), id}
		if !key.valid() || tab.Archived || strings.TrimSpace(tab.CustomTitle) != "" {
			continue
		}
		item := visible[key]
		if item.cwd == "" {
			item.cwd = tab.Cwd
		}
		if live && key.provider == protocol.AgentAntigravity {
			_, act := w.store.ptyForTabLocked(tab)
			if act != nil && act.AGYContext != nil && act.AGYContext.ConversationID == id && !act.UpdatedAt.Before(item.titleAt) {
				if title := firstLineClipped(act.AGYContext.ConversationTitle, 64); title != "" {
					item.liveTitle, item.titleAt = title, act.UpdatedAt
				}
			}
		}
		visible[key] = item
	}
	if w.store.nativeSessionTitles == nil {
		w.store.nativeSessionTitles = make(map[nativeSessionTitleKey]*nativeSessionTitle, len(visible))
	}
	for key := range w.store.nativeSessionTitles {
		if _, ok := visible[key]; !ok {
			delete(w.store.nativeSessionTitles, key)
		}
	}
	var pending []nativeSessionTitleLookup
	now := time.Now()
	for key, item := range visible {
		entry := w.store.nativeSessionTitles[key]
		if entry == nil {
			entry = &nativeSessionTitle{}
			w.store.nativeSessionTitles[key] = entry
		}
		entry.fromSession = item.liveTitle
		if !w.nativeSessionTitlesLoading && entry.fromSession == "" && now.Sub(entry.checkedAt) >= nativeSessionTitleInterval {
			pending = append(pending, nativeSessionTitleLookup{
				key: key, cwd: item.cwd, entry: entry, codexRollout: entry.codexRollout, firstLookup: entry.checkedAt.IsZero(),
			})
		}
	}
	if len(pending) == 0 {
		return
	}
	w.nativeSessionTitlesLoading = true
	homeOverride := w.nativeHistHome
	go w.loadNativeSessionTitles(homeOverride, pending)
}

func (w *Workbench) loadNativeSessionTitles(homeOverride string, pending []nativeSessionTitleLookup) {
	home := homeOverride
	var excludes []string
	if home == "" {
		home, _ = os.UserHomeDir()
		excludes = loadConfiguredHistoryExcludes()
	}
	titles := make([]string, len(pending))
	for i, lookup := range pending {
		if home != "" {
			titles[i], pending[i].codexRollout = lookupNativeSessionTitle(home, excludes, lookup)
		}
	}
	w.mu.Lock()
	w.nativeSessionTitlesLoading = false
	now := time.Now()
	changed := false
	for i, lookup := range pending {
		entry := w.store.nativeSessionTitles[lookup.key]
		if entry != lookup.entry {
			continue
		}
		entry.checkedAt = now
		changed = changed || (entry.fromSession == "" && entry.fromHistory != titles[i])
		entry.fromHistory = titles[i]
		entry.codexRollout = lookup.codexRollout
	}
	if changed {
		w.store.bump()
	}
	w.refreshNativeSessionTitlesLocked()
	w.mu.Unlock()
	if changed {
		w.requestRedraw()
	}
}

func (key nativeSessionTitleKey) valid() bool {
	var flag string
	switch key.provider {
	case "codex":
		flag = codexHistorySource.resumeFlag
	case "agy":
		flag = agyHistorySource.resumeFlag
	case "claude":
		flag = claudeHistorySource.resumeFlag
	default:
		return false
	}
	return key.id != "" && protocol.NativeResumeID([]string{key.provider, flag, key.id}) == key.id
}

func lookupNativeSessionTitle(home string, excludes []string, lookup nativeSessionTitleLookup) (string, string) {
	key := lookup.key
	if !key.valid() || isExcludedHistoryPath(lookup.cwd, home, excludes) {
		return "", ""
	}
	title, codexRollout := "", lookup.codexRollout
	switch key.provider {
	case "agy":
		title = lookupAGYNativeTitle(filepath.Join(home, ".gemini", "antigravity-cli"), home, excludes, key.id)
	case "codex":
		title, codexRollout = lookupCodexNativeTitle(filepath.Join(home, ".codex"), home, excludes, key.id, codexRollout, lookup.firstLookup)
	case "claude":
		title = lookupClaudeNativeTitle(filepath.Join(home, ".claude", "projects"), home, excludes, lookup.cwd, key.id)
	}
	return firstLineClipped(title, 64), codexRollout
}

func queryNativeTitle(path, options, id, query string, values ...any) error {
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return sql.ErrNoRows
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: options}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return db.QueryRowContext(ctx, query, id).Scan(values...)
}

func lookupAGYNativeTitle(root, home string, excludes []string, id string) string {
	path := filepath.Join(root, "conversation_summaries.db")
	const query = `SELECT COALESCE(title, ''), COALESCE(preview, ''), COALESCE(workspace_uris, ''), COALESCE(app_data_dir, '')
FROM conversation_summaries WHERE conversation_id = ?`
	var title, preview, workspaces, appDir string
	err := queryNativeTitle(path, "mode=ro", id, query, &title, &preview, &workspaces, &appDir)
	if err != nil && err != sql.ErrNoRows {
		err = queryNativeTitle(path, "mode=ro&immutable=1", id, query, &title, &preview, &workspaces, &appDir)
	}
	if err == nil && ((appDir != "" && appDir != "antigravity-cli") || isExcludedHistoryPath(parseAGYWorkspaceURIs(workspaces), home, excludes)) {
		return ""
	}
	if err == nil && strings.TrimSpace(title) != "" {
		return title
	}
	if hasAGYConversationStore(root, id) {
		if title := readAGYAnnotationTitle(filepath.Join(root, "annotations", id+".pbtxt")); title != "" {
			return title
		}
	}
	return preview
}

func lookupCodexNativeTitle(root, home string, excludes []string, id, rollout string, firstLookup bool) (string, string) {
	path := filepath.Join(root, "state_5.sqlite")
	dbInfo, dbErr := os.Lstat(path)
	const selectName = `SELECT COALESCE(cwd, ''), COALESCE(NULLIF(TRIM(name), ''), title, '') FROM threads WHERE id = ?`
	const selectTitle = `SELECT COALESCE(cwd, ''), COALESCE(title, '') FROM threads WHERE id = ?`
	var cwd, title string
	err := queryNativeTitle(path, "mode=ro", id, selectName, &cwd, &title)
	if err != nil && err != sql.ErrNoRows {
		err = queryNativeTitle(path, "mode=ro", id, selectTitle, &cwd, &title)
	}
	if err == nil {
		if isExcludedHistoryPath(cwd, home, excludes) {
			return "", rollout
		}
		if strings.TrimSpace(title) != "" {
			return title, rollout
		}
	}
	// Modern Codex saves both new and existing sessions in the indexed store.
	// Walking older rollout files on every cache miss would scan every workspace.
	if dbErr == nil && dbInfo.Mode().IsRegular() {
		return "", rollout
	}
	if rollout != "" {
		match, cwd, title := readCodexJSONLHeader(rollout)
		if match == id && !isExcludedHistoryPath(cwd, home, excludes) {
			return title, rollout
		}
		return "", rollout
	}
	if !firstLookup {
		return "", ""
	}
	_ = filepath.WalkDir(filepath.Join(root, "sessions"), func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), "-"+id+".jsonl") {
			return nil
		}
		match, cwd, candidate := readCodexJSONLHeader(path)
		if match != id || isExcludedHistoryPath(cwd, home, excludes) {
			return nil
		}
		title = candidate
		rollout = path
		return filepath.SkipAll
	})
	return title, rollout
}

func lookupClaudeNativeTitle(root, home string, excludes []string, cwd, id string) string {
	read := func(project string) (string, bool) {
		path := filepath.Join(root, project, id+".jsonl")
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return "", false
		}
		actualID, actualCwd, title := readClaudeJSONLHeader(path)
		if (actualID != "" && actualID != id) || isExcludedHistoryPath(actualCwd, home, excludes) {
			return "", false
		}
		if recent := readClaudeRecentTitle(path, info.Size(), id); recent != "" {
			return recent, true
		}
		return title, true
	}
	project := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return '-'
	}, cwd)
	if project != "" {
		if info, err := os.Lstat(filepath.Join(root, project)); err == nil && info.IsDir() {
			if title, ok := read(project); ok {
				return title
			}
		}
	}
	projects, _ := os.ReadDir(root)
	for _, entry := range projects {
		if entry.IsDir() && entry.Name() != project {
			if title, ok := read(entry.Name()); ok {
				return title
			}
		}
	}
	return ""
}

func readClaudeRecentTitle(path string, size int64, id string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	const limit = 128 * 1024
	buf := make([]byte, min(size, limit))
	n, _ := f.ReadAt(buf, max(0, size-limit))
	lines := bytes.Split(buf[:n], []byte{'\n'})
	var automatic string
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if !bytes.Contains(line, []byte(`"customTitle"`)) && !bytes.Contains(line, []byte(`"aiTitle"`)) &&
			!bytes.Contains(line, []byte(`"summary"`)) {
			continue
		}
		var rec struct {
			Type      string `json:"type"`
			SessionID string `json:"sessionId"`
			Custom    string `json:"customTitle"`
			AI        string `json:"aiTitle"`
			Summary   string `json:"summary"`
		}
		if json.Unmarshal(line, &rec) != nil || (rec.SessionID != "" && rec.SessionID != id) {
			continue
		}
		if rec.Type == "custom-title" && strings.TrimSpace(rec.Custom) != "" {
			return rec.Custom
		}
		if automatic == "" {
			switch rec.Type {
			case "ai-title":
				automatic = strings.TrimSpace(rec.AI)
			case "summary":
				automatic = strings.TrimSpace(rec.Summary)
			}
		}
	}
	return automatic
}
