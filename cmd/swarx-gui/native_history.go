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
	out = append(out, scanAGYNativeHistory(filepath.Join(home, ".gemini", "antigravity", "brain"), cutoff)...)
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
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return false
	}
	if home != "" {
		if p == "~" {
			p = home
		} else if rest, ok := strings.CutPrefix(p, "~/"); ok {
			p = filepath.Join(home, rest)
		}
	}
	p = filepath.Clean(p)
	blocked := make([]string, 0, 3+len(extraExcludes))
	if home != "" {
		blocked = append(blocked,
			filepath.Join(home, ".ssh"),
			filepath.Join(home, ".aws"),
			filepath.Join(home, ".gnupg"),
		)
	}
	for _, ex := range extraExcludes {
		ex = strings.TrimSpace(ex)
		if ex == "" {
			continue
		}
		if home != "" {
			if ex == "~" {
				ex = home
			} else if rest, ok := strings.CutPrefix(ex, "~/"); ok {
				ex = filepath.Join(home, rest)
			}
		}
		blocked = append(blocked, filepath.Clean(ex))
	}
	for _, dir := range blocked {
		if p == dir || strings.HasPrefix(p, dir+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func scanCodexNativeHistory(codexHome, home string, cutoff time.Time, extraExcludes []string) []nativeSessionEntry {
	var items []nativeSessionEntry
	dbPath := filepath.Join(codexHome, "state_5.sqlite")
	if info, err := os.Stat(dbPath); err == nil && !info.IsDir() {
		if abs, absErr := filepath.Abs(dbPath); absErr == nil {
			uri := url.URL{
				Scheme:   "file",
				Path:     filepath.ToSlash(abs),
				RawQuery: "mode=ro",
			}
			if db, openErr := sql.Open("sqlite", uri.String()); openErr == nil {
				func() {
					defer db.Close()
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					rows, qErr := db.QueryContext(ctx, `SELECT id, COALESCE(cwd, ''), COALESCE(title, ''), COALESCE(updated_at, 0) FROM threads ORDER BY updated_at DESC LIMIT ?`, maxNativeHistoryPerSource*2)
					if qErr != nil {
						return
					}
					defer rows.Close()
					for rows.Next() {
						var id, cwd, title string
						var updatedRaw int64
						if err := rows.Scan(&id, &cwd, &title, &updatedRaw); err != nil {
							continue
						}
						if id == "" || isExcludedHistoryPath(cwd, home, extraExcludes) {
							continue
						}
						updatedAt := unixTimestampToTime(updatedRaw)
						if !updatedAt.IsZero() && updatedAt.Before(cutoff) {
							continue
						}
						if title = strings.TrimSpace(title); title == "" {
							title = shortSessionTitle("Codex", id, cwd)
						}
						items = append(items, nativeSessionEntry{
							Source:        "codex",
							SessionID:     id,
							Title:         firstLineClipped(title, 64),
							WorkspacePath: cwd,
							UpdatedAt:     updatedAt,
							Command:       "codex resume " + id,
							ResumeArgv:    []string{"codex", "resume", id},
						})
						if len(items) >= maxNativeHistoryPerSource {
							break
						}
					}
				}()
			}
		}
	}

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
		if title == "" {
			title = shortSessionTitle("Codex", id, cwd)
		}
		items = append(items, nativeSessionEntry{
			Source:        "codex",
			SessionID:     id,
			Title:         firstLineClipped(title, 64),
			WorkspacePath: cwd,
			UpdatedAt:     info.ModTime(),
			Command:       "codex resume " + id,
			ResumeArgv:    []string{"codex", "resume", id},
		})
		if len(items) >= maxNativeHistoryPerSource {
			break
		}
	}
	return items
}

func readCodexJSONLHeader(path string) (id, cwd, title string) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(io.LimitReader(f, 16*1024))
	for lines := 0; lines < 6 && scanner.Scan(); lines++ {
		var rec struct {
			Type    string `json:"type"`
			Payload struct {
				ID      string `json:"id"`
				Cwd     string `json:"cwd"`
				Message string `json:"message"`
			} `json:"payload"`
		}
		if json.Unmarshal(scanner.Bytes(), &rec) != nil {
			continue
		}
		if rec.Type == "session_meta" {
			id = rec.Payload.ID
			cwd = rec.Payload.Cwd
		} else if title == "" && rec.Payload.Message != "" {
			title = rec.Payload.Message
		}
		if id != "" && title != "" {
			break
		}
	}
	return id, cwd, strings.TrimSpace(title)
}

func scanAGYNativeHistory(brainRoot string, cutoff time.Time) []nativeSessionEntry {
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
		if title == "" {
			title = shortSessionTitle("Antigravity", d.name, "")
		}
		out = append(out, nativeSessionEntry{
			Source:     "agy",
			SessionID:  d.name,
			Title:      firstLineClipped(title, 64),
			UpdatedAt:  d.mod,
			Command:    "agy --conversation " + d.name,
			ResumeArgv: []string{"agy", "--conversation", d.name},
		})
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
		if title == "" {
			title = shortSessionTitle("Claude", id, cwd)
		}
		out = append(out, nativeSessionEntry{
			Source:        "claude",
			SessionID:     id,
			Title:         firstLineClipped(title, 64),
			WorkspacePath: cwd,
			UpdatedAt:     cand.mod,
			Command:       "claude --resume " + id,
			ResumeArgv:    []string{"claude", "--resume", id},
		})
		if len(out) >= maxNativeHistoryPerSource {
			break
		}
	}
	return out
}

func readClaudeJSONLHeader(path string) (id, cwd, title string) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(io.LimitReader(f, 16*1024))
	for lines := 0; lines < 8 && scanner.Scan(); lines++ {
		var rec struct {
			SessionID string `json:"sessionId"`
			Cwd       string `json:"cwd"`
			Summary   string `json:"summary"`
			Message   struct {
				Content string `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(scanner.Bytes(), &rec) != nil {
			continue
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
		if id != "" && cwd != "" && title != "" {
			break
		}
	}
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
	ws := strings.TrimSpace(entry.WorkspacePath)
	if ws == "" {
		ws = w.activeWorkspacePath()
	}
	if ws == "" {
		w.openConversationComposer("")
		w.taskComposer.startupCommand = entry.Command
		return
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
	}
	w.runAction(func(ctx context.Context) {
		tab, err := w.client.CreateAgentTab(ctx, req)
		if err != nil || tab == nil {
			w.postUI(func() {
				w.setNotice(fmt.Sprintf("恢复原生历史会话失败：%v", err))
			})
			return
		}
		launchErr := w.startTabPTY(ctx, *tab, argv)
		w.postUI(func() {
			w.selectedWorkspace = ws
			w.focusedWorkerID = ""
			w.closePage()
			if launchErr != nil {
				w.setNotice(fmt.Sprintf("已创建标签，终端打开失败：%v", launchErr))
			} else {
				w.setNotice("已从原生历史载入：" + title)
			}
		})
	})
}

var _ = slices.Contains[[]string, string]
