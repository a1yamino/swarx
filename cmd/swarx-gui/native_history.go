package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/a1yamino/swarx/internal/policy"
	"github.com/a1yamino/swarx/internal/protocol"
)

const (
	maxNativeHistoryPerSource = 50
	nativeHistoryMaxAge       = 30 * 24 * time.Hour
)

type nativeSessionEntry struct {
	Source        string // "agy" | "codex" | "claude"
	SessionID     string
	Title         string
	WorkspacePath string
	UpdatedAt     time.Time
	Command       string
	ResumeArgv    []string
}

func (w *Workbench) ensureNativeHistoryLoaded() {
	if w.nativeHistLoading {
		return
	}
	if w.nativeHistLoaded && time.Since(w.nativeHistAt) < 60*time.Second {
		return
	}
	w.nativeHistLoading = true
	homeOverride := w.nativeHistHome
	go func() {
		items := scanNativeSessionHistory(homeOverride)
		w.postUI(func() {
			w.nativeHistory = items
			w.nativeHistLoaded = true
			w.nativeHistLoading = false
			w.nativeHistAt = time.Now()
		})
	}()
}

// scanNativeSessionHistory scans local Antigravity, Codex, and Claude Code
// session metadata in strict read-only mode (30-day window, max 50 per source,
// excluding credential directories and policy history_exclude_paths).
func scanNativeSessionHistory(homeOverride string) []nativeSessionEntry {
	var extra []string
	if strings.TrimSpace(homeOverride) == "" {
		extra = loadConfiguredHistoryExcludes()
	}
	return scanNativeSessionHistoryWithOptions(homeOverride, time.Now(), extra)
}

func scanNativeSessionHistoryWithOptions(homeOverride string, now time.Time, extraExcludes []string) []nativeSessionEntry {
	home := strings.TrimSpace(homeOverride)
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil || home == "" {
			return nil
		}
	}
	cutoff := now.Add(-nativeHistoryMaxAge)
	var out []nativeSessionEntry
	out = append(out, scanCodexNativeHistory(filepath.Join(home, ".codex"), home, cutoff, extraExcludes)...)
	out = append(out, scanAGYNativeHistory(filepath.Join(home, ".gemini", "antigravity-cli"), home, cutoff, extraExcludes)...)
	out = append(out, scanClaudeNativeHistory(filepath.Join(home, ".claude", "projects"), home, cutoff, extraExcludes)...)

	sort.SliceStable(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	seen := make(map[string]bool, len(out))
	deduped := make([]nativeSessionEntry, 0, min(len(out), maxNativeHistoryPerSource*3))
	for _, item := range out {
		key := item.Source + ":" + item.SessionID
		if seen[key] {
			continue
		}
		seen[key] = true
		deduped = append(deduped, item)
	}
	return deduped
}

func loadConfiguredHistoryExcludes() []string {
	eng, err := policy.Load(policy.LoadOptions{})
	if err != nil || eng == nil {
		return nil
	}
	return eng.HistoryExcludePaths()
}

func isExcludedHistoryPath(rawPath, home string, extraExcludes []string) bool {
	cleanPath := func(path string) string {
		if path = expandHomePath(path, home); path == "" {
			return ""
		}
		return filepath.Clean(path)
	}
	path := cleanPath(rawPath)
	if path == "" {
		return false
	}
	within := func(dir string) bool {
		return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
	}
	if home != "" {
		for _, protected := range []string{".ssh", ".aws", ".gnupg"} {
			if within(filepath.Join(home, protected)) {
				return true
			}
		}
	}
	for _, exclude := range extraExcludes {
		if dir := cleanPath(exclude); dir != "" && within(dir) {
			return true
		}
	}
	return false
}

type nativeHistorySource struct {
	agent, label, resumeFlag string
}

var (
	codexHistorySource  = nativeHistorySource{"codex", "Codex", "resume"}
	agyHistorySource    = nativeHistorySource{"agy", "Antigravity", "--conversation"}
	claudeHistorySource = nativeHistorySource{"claude", "Claude", "--resume"}
)

func (source nativeHistorySource) entry(id, cwd, title string, updatedAt time.Time) nativeSessionEntry {
	if title == "" {
		title = shortSessionTitle(source.label, id, cwd)
	}
	argv := []string{source.agent, source.resumeFlag, id}
	return nativeSessionEntry{
		Source: source.agent, SessionID: id, Title: firstLineClipped(title, 64),
		WorkspacePath: cwd, UpdatedAt: updatedAt, Command: strings.Join(argv, " "), ResumeArgv: argv,
	}
}

func readCodexNativeDB(dbPath, home string, cutoff time.Time, extraExcludes []string) []nativeSessionEntry {
	if info, err := os.Stat(dbPath); err != nil || info.IsDir() {
		return nil
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return nil
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, `SELECT id, COALESCE(cwd, ''), COALESCE(title, ''), COALESCE(updated_at, 0) FROM threads ORDER BY updated_at DESC LIMIT ?`, maxNativeHistoryPerSource*2)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var items []nativeSessionEntry
	for len(items) < maxNativeHistoryPerSource && rows.Next() {
		var id, cwd, title string
		var updatedRaw int64
		if err := rows.Scan(&id, &cwd, &title, &updatedRaw); err != nil || id == "" || isExcludedHistoryPath(cwd, home, extraExcludes) {
			continue
		}
		updatedAt := unixTimestampToTime(updatedRaw)
		if updatedAt.IsZero() || !updatedAt.Before(cutoff) {
			items = append(items, codexHistorySource.entry(id, cwd, strings.TrimSpace(title), updatedAt))
		}
	}
	return items
}

func scanCodexNativeHistory(codexHome, home string, cutoff time.Time, extraExcludes []string) []nativeSessionEntry {
	items := readCodexNativeDB(filepath.Join(codexHome, "state_5.sqlite"), home, cutoff, extraExcludes)
	if len(items) > 0 {
		return items
	}

	// Fallback to reading Codex rollout JSONL headers read-only when state_5.sqlite
	// is absent.
	sessionsRoot := filepath.Join(codexHome, "sessions")
	var files []string
	_ = filepath.WalkDir(sessionsRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".jsonl") {
			files = append(files, path)
			if len(files) >= maxNativeHistoryPerSource*2 {
				return io.EOF
			}
		}
		return nil
	})
	for _, path := range files {
		info, err := os.Stat(path)
		if err != nil || info.ModTime().Before(cutoff) {
			continue
		}
		id, cwd, title := readCodexJSONLHeader(path)
		if id == "" || isExcludedHistoryPath(cwd, home, extraExcludes) {
			continue
		}
		items = append(items, codexHistorySource.entry(id, cwd, title, info.ModTime()))
		if len(items) >= maxNativeHistoryPerSource {
			break
		}
	}
	return items
}

// Session headers are enough for a history entry and bound the cost of
// scanning large transcripts on each refresh.
func readNativeJSONLHeader(path string, maxLines int, process func([]byte) bool) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	scanner := bufio.NewScanner(io.LimitReader(f, 16*1024))
	for range maxLines {
		if !scanner.Scan() || process(scanner.Bytes()) {
			return
		}
	}
}

func readCodexJSONLHeader(path string) (id, cwd, title string) {
	readNativeJSONLHeader(path, 6, func(line []byte) bool {
		var rec struct {
			Type    string `json:"type"`
			Payload struct {
				ID      string `json:"id"`
				Cwd     string `json:"cwd"`
				Message string `json:"message"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &rec) != nil {
			return false
		}
		if rec.Type == "session_meta" {
			id = rec.Payload.ID
			cwd = rec.Payload.Cwd
		} else if title == "" && rec.Payload.Message != "" {
			title = rec.Payload.Message
		}
		return id != "" && title != ""
	})
	return id, cwd, strings.TrimSpace(title)
}

func scanAGYNativeHistory(agyRoot, home string, cutoff time.Time, extraExcludes []string) []nativeSessionEntry {
	if items, dbExists := readAGYNativeDB(agyRoot, home, cutoff, extraExcludes); dbExists {
		return items
	}
	return scanAGYBrainFallback(filepath.Join(agyRoot, "brain"), cutoff)
}

func readAGYNativeDB(agyRoot, home string, cutoff time.Time, extraExcludes []string) ([]nativeSessionEntry, bool) {
	dbPath := filepath.Join(agyRoot, "conversation_summaries.db")
	info, err := os.Stat(dbPath)
	if err != nil || info.IsDir() {
		return nil, false
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, true
	}

	querySummaries := func(rawQuery string) ([]nativeSessionEntry, error) {
		uri := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: rawQuery}
		db, err := sql.Open("sqlite", uri.String())
		if err != nil {
			return nil, err
		}
		defer db.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		rows, err := db.QueryContext(ctx, `
SELECT conversation_id, COALESCE(title, ''), COALESCE(preview, ''),
	COALESCE(workspace_uris, ''), COALESCE(last_modified_time, ''),
	COALESCE(step_count, 0), COALESCE(app_data_dir, '')
FROM conversation_summaries
ORDER BY last_modified_time DESC
LIMIT ?`, maxNativeHistoryPerSource*4)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		var items []nativeSessionEntry
		for len(items) < maxNativeHistoryPerSource && rows.Next() {
			var id, title, preview, urisRaw, modRaw, appDataDir string
			var stepCount int64
			if err := rows.Scan(&id, &title, &preview, &urisRaw, &modRaw, &stepCount, &appDataDir); err != nil {
				continue
			}
			id = strings.TrimSpace(id)
			appDataDir = strings.TrimSpace(appDataDir)
			if id == "" || stepCount <= 0 || (appDataDir != "" && appDataDir != "antigravity-cli") {
				continue
			}
			if !hasAGYConversationStore(agyRoot, id) {
				continue
			}
			cwd := parseAGYWorkspaceURIs(urisRaw)
			if isExcludedHistoryPath(cwd, home, extraExcludes) {
				continue
			}
			updatedAt := parseAGYTimestamp(modRaw)
			if !updatedAt.IsZero() && updatedAt.Before(cutoff) {
				continue
			}
			resolvedTitle := strings.TrimSpace(title)
			if resolvedTitle == "" {
				resolvedTitle = readAGYAnnotationTitle(filepath.Join(agyRoot, "annotations", id+".pbtxt"))
			}
			if resolvedTitle == "" {
				resolvedTitle = readAGYTitle(filepath.Join(agyRoot, "brain", id))
			}
			if resolvedTitle == "" {
				resolvedTitle = strings.TrimSpace(preview)
			}
			items = append(items, agyHistorySource.entry(id, cwd, resolvedTitle, updatedAt))
		}
		return items, rows.Err()
	}

	if items, err := querySummaries("mode=ro"); err == nil {
		return items, true
	}
	items, err := querySummaries("mode=ro&immutable=1")
	if err != nil {
		return nil, true
	}
	return items, true
}

func hasAGYConversationStore(agyRoot, id string) bool {
	if id == "" || strings.ContainsAny(id, `/\`) {
		return false
	}
	for _, ext := range []string{".db", ".pb"} {
		info, err := os.Lstat(filepath.Join(agyRoot, "conversations", id+ext))
		if err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

func parseAGYWorkspaceURIs(raw string) string {
	var uris []string
	if json.Unmarshal([]byte(raw), &uris) != nil {
		return ""
	}
	for _, item := range uris {
		u, err := url.Parse(strings.TrimSpace(item))
		if err != nil || !strings.EqualFold(u.Scheme, "file") || u.Path == "" {
			continue
		}
		return filepath.Clean(filepath.FromSlash(u.Path))
	}
	return ""
}

func parseAGYTimestamp(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05",
	} {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts
		}
	}
	return time.Time{}
}

func readAGYAnnotationTitle(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 1024)
	n, _ := f.Read(buf)
	text := string(buf[:n])
	idx := strings.Index(text, `title:"`)
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(`title:`):]
	end := 1
	escaped := false
	for end < len(rest) {
		ch := rest[end]
		if escaped {
			escaped = false
			end++
			continue
		}
		if ch == '\\' {
			escaped = true
			end++
			continue
		}
		if ch == '"' {
			if unquoted, err := strconv.Unquote(rest[:end+1]); err == nil {
				return strings.TrimSpace(unquoted)
			}
			return strings.TrimSpace(rest[1:end])
		}
		end++
	}
	return ""
}

func scanAGYBrainFallback(brainRoot string, cutoff time.Time) []nativeSessionEntry {
	entries, err := os.ReadDir(brainRoot)
	if err != nil {
		return nil
	}
	type dirItem struct {
		name string
		mod  time.Time
	}
	var dirs []dirItem
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		info, err := ent.Info()
		if err != nil || info.ModTime().Before(cutoff) {
			continue
		}
		dirs = append(dirs, dirItem{name: ent.Name(), mod: info.ModTime()})
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mod.After(dirs[j].mod) })
	if len(dirs) > maxNativeHistoryPerSource {
		dirs = dirs[:maxNativeHistoryPerSource]
	}

	out := make([]nativeSessionEntry, 0, len(dirs))
	for _, d := range dirs {
		convDir := filepath.Join(brainRoot, d.name)
		title := readAGYTitle(convDir)
		out = append(out, agyHistorySource.entry(d.name, "", title, d.mod))
	}
	return out
}

func readAGYTitle(convDir string) string {
	for _, rel := range []string{"task.md", "implementation_plan.md"} {
		p := filepath.Join(convDir, rel)
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		buf := make([]byte, 1024)
		n, _ := f.Read(buf)
		_ = f.Close()
		for _, line := range strings.Split(string(buf[:n]), "\n") {
			trimmed := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#"))
			if trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func scanClaudeNativeHistory(projectsRoot, home string, cutoff time.Time, extraExcludes []string) []nativeSessionEntry {
	projDirs, err := os.ReadDir(projectsRoot)
	if err != nil {
		return nil
	}
	type fileCandidate struct {
		path string
		mod  time.Time
	}
	var candidates []fileCandidate
	for _, pd := range projDirs {
		if !pd.IsDir() || strings.HasPrefix(pd.Name(), ".") {
			continue
		}
		files, err := os.ReadDir(filepath.Join(projectsRoot, pd.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}
			info, err := f.Info()
			if err != nil || info.ModTime().Before(cutoff) {
				continue
			}
			candidates = append(candidates, fileCandidate{
				path: filepath.Join(projectsRoot, pd.Name(), f.Name()),
				mod:  info.ModTime(),
			})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].mod.After(candidates[j].mod) })

	out := make([]nativeSessionEntry, 0, min(len(candidates), maxNativeHistoryPerSource))
	for _, cand := range candidates {
		id, cwd, title := readClaudeJSONLHeader(cand.path)
		if isExcludedHistoryPath(cwd, home, extraExcludes) {
			continue
		}
		if id == "" {
			id = strings.TrimSuffix(filepath.Base(cand.path), ".jsonl")
		}
		out = append(out, claudeHistorySource.entry(id, cwd, title, cand.mod))
		if len(out) >= maxNativeHistoryPerSource {
			break
		}
	}
	return out
}

func readClaudeJSONLHeader(path string) (id, cwd, title string) {
	readNativeJSONLHeader(path, 8, func(line []byte) bool {
		var rec struct {
			SessionID string `json:"sessionId"`
			Cwd       string `json:"cwd"`
			Summary   string `json:"summary"`
			Message   struct {
				Content string `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) != nil {
			return false
		}
		if id == "" && rec.SessionID != "" {
			id = rec.SessionID
		}
		if cwd == "" && rec.Cwd != "" {
			cwd = rec.Cwd
		}
		if title == "" {
			if s := strings.TrimSpace(rec.Summary); s != "" {
				title = s
			} else if c := strings.TrimSpace(rec.Message.Content); c != "" {
				title = c
			}
		}
		return id != "" && cwd != "" && title != ""
	})
	return id, cwd, strings.TrimSpace(title)
}

func unixTimestampToTime(raw int64) time.Time {
	switch {
	case raw <= 0:
		return time.Time{}
	case raw > 1_000_000_000_000:
		return time.UnixMilli(raw)
	default:
		return time.Unix(raw, 0)
	}
}

func shortSessionTitle(agent, id, cwd string) string {
	short := id
	if len(short) > 8 {
		short = short[:8]
	}
	if cwd != "" {
		return fmt.Sprintf("%s · %s (%s)", agent, filepath.Base(cwd), short)
	}
	if short == "" {
		return agent
	}
	return fmt.Sprintf("%s · %s", agent, short)
}

func firstLineClipped(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	runes := []rune(s)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes-1]) + "…"
	}
	return s
}

func formatRelativeAge(ts, now time.Time) string {
	if ts.IsZero() {
		return ""
	}
	d := now.Sub(ts)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func (w *Workbench) launchNativeHistoryEntry(entry nativeSessionEntry) {
	// If this native session is already open in a workbench terminal, switch
	// directly to it rather than launching a duplicate resume process.
	w.mu.Lock()
	existing := w.store.openTabForTaskOrSessionLocked("", &protocol.SessionBinding{
		Provider:          entry.Source,
		ExternalSessionID: entry.SessionID,
	})
	linkedTaskID := w.store.taskIDForSessionLocked(entry.Source, entry.SessionID)
	w.mu.Unlock()
	if existing != nil {
		w.selectTab(existing.ID)
		w.focusTerminal = true
		w.closePage()
		return
	}

	ws := strings.TrimSpace(entry.WorkspacePath)
	if ws == "" {
		ws = w.activeWorkspacePath()
	}
	if _, err := os.Stat(ws); err != nil {
		w.openConversationComposer(ws)
		w.taskComposer.startupCommand = entry.Command
		return
	}
	title := entry.Title
	if title == "" {
		title = formatAgentName(entry.Source)
	}
	argv := slices.Clone(entry.ResumeArgv)
	if len(argv) == 0 && strings.TrimSpace(entry.Command) != "" {
		argv = strings.Fields(entry.Command)
	}
	req := protocol.CreateAgentTabRequest{
		WorkspacePath:     ws,
		Title:             title,
		Provider:          entry.Source,
		Cwd:               ws,
		ExternalSessionID: entry.SessionID,
		ResumeArgv:        argv,
		ActiveTaskID:      linkedTaskID,
	}
	w.runAction(func(ctx context.Context) {
		tab, err := w.createAndOpenAgentTab(ctx, req, argv)
		if tab == nil {
			w.postUI(func() {
				w.setNotice(fmt.Sprintf("恢复原生历史会话失败：%v", err))
			})
			return
		}
		if tab.ActiveTaskID != "" {
			_ = w.RefreshTask(ctx, tab.ActiveTaskID)
		}
		w.postUI(func() {
			w.selectedWorkspace = ws
			w.focusedWorkerID = ""
			w.closePage()
			if err != nil {
				w.setNotice(fmt.Sprintf("已创建终端，%v", err))
			} else {
				w.setNotice("已从原生历史载入：" + title)
			}
		})
	})
}
