package agysession

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ResumeObservation watches native AGY CLI logs created by a foreground launch.
// A redraw count measures rendered UI items, not messages or transcript completeness.
type ResumeObservation struct {
	conversationID string
	dir            string
	logFile        string
	prior          map[string]os.FileInfo
}

const nativeLogReadLimit = 1 << 20

const nativeLogHeader = `^I[0-9]{4} [0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]+ +[0-9]+ [^\] ]+\.go:[0-9]+\] `

var (
	nativeBoot   = regexp.MustCompile(nativeLogHeader + `Starting language server process with pid ([0-9]+)\s*$`)
	nativeRedraw = regexp.MustCompile(nativeLogHeader + `Full redraw completed \(RerenderAll\) for conversation ([^\s]+) \(epoch [0-9]+, items ([0-9]+)\) in [^\s]+\s*$`)
)

// BeginResumeObservation takes a metadata-only snapshot before starting the PTY.
// An empty dataDir uses AGY's normal CLI data directory. A caller-specified logFile
// must be resolved against the launch cwd first. No log is created or redirected.
func BeginResumeObservation(dataDir, conversationID, logFile string) (*ResumeObservation, error) {
	if conversationID == "" || strings.ContainsAny(conversationID, " \t\r\n/\\") {
		return nil, errors.New("invalid AGY conversation ID for resume observation")
	}
	o := &ResumeObservation{conversationID: conversationID, logFile: logFile}
	if logFile != "" {
		if !filepath.IsAbs(logFile) {
			return nil, errors.New("AGY resume log path must be absolute")
		}
	} else {
		if dataDir != "" && !filepath.IsAbs(dataDir) {
			return nil, errors.New("AGY data directory must be absolute")
		}
		if dataDir == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			dataDir = filepath.Join(home, ".gemini", "antigravity-cli")
		}
		o.dir = filepath.Join(dataDir, "log")
	}
	var err error
	o.prior, err = o.logFiles()
	if err != nil {
		return nil, err
	}
	return o, nil
}

func (o *ResumeObservation) logFiles() (map[string]os.FileInfo, error) {
	files := make(map[string]os.FileInfo)
	if o.logFile != "" {
		fi, err := os.Lstat(o.logFile)
		if errors.Is(err, os.ErrNotExist) {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		if fi.Mode().IsRegular() {
			files[o.logFile] = fi
		}
		return files, nil
	}
	entries, err := os.ReadDir(o.dir)
	if errors.Is(err, os.ErrNotExist) {
		return files, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "cli-") || !strings.HasSuffix(name, ".log") || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(o.dir, name)
		if _, old := o.prior[path]; old {
			continue
		}
		if o.prior == nil {
			// The initial directory listing only needs names. Never open or stat
			// these historical logs, including same-second collisions.
			files[path] = nil
			continue
		}
		fi, err := entry.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		files[path] = fi
	}
	return files, nil
}

type nativeLogCursor struct {
	file        os.FileInfo
	offset      int64
	skipLine    bool
	matchingPID bool
	ambiguous   bool
	items       int
	observed    bool
}

// Wait returns as soon as AGY reports multiple rendered items for this launch.
// A single item (or an empty redraw) stays provisional until ctx ends. The caller
// bounds the startup window and cancels it when the PTY exits or is replaced.
func (o *ResumeObservation) Wait(ctx context.Context, pid int) (items int, observed bool) {
	if o == nil || pid <= 0 {
		return 0, false
	}
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	cursors := make(map[string]*nativeLogCursor)
	for {
		files, err := o.logFiles()
		if err != nil {
			return 0, false
		}
		items, observed = 0, false
		for name, fi := range files {
			// Two AGY processes starting in the same second can share a filename.
			// Bytes appended to a preexisting nonempty inode cannot be attributed.
			if old := o.prior[name]; old != nil && old.Size() > 0 && os.SameFile(old, fi) {
				continue
			}
			cur := cursors[name]
			if cur == nil || !os.SameFile(cur.file, fi) {
				cur = &nativeLogCursor{file: fi}
				cursors[name] = cur
			}
			if fi.Size() < cur.offset {
				cur.ambiguous = true
			}
			// A second PID marker further into this same snapshot makes the file ambiguous.
			inspectedSnapshot := fi.Size()-cur.offset <= nativeLogReadLimit
			if !cur.ambiguous && fi.Size() > cur.offset {
				cur.read(name, fi.Size(), pid, o.conversationID)
			}
			if inspectedSnapshot && !cur.ambiguous && cur.observed {
				items = max(items, cur.items)
				observed = true
			}
		}
		if items > 1 {
			return items, true
		}
		if ctx.Err() != nil {
			return items, observed
		}
		select {
		case <-ctx.Done(): // One final read catches the last flushed redraw.
		case <-ticker.C:
		}
	}
}

func (c *nativeLogCursor) read(name string, size int64, pid int, id string) {
	f, err := os.Open(name)
	if err != nil {
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !os.SameFile(fi, c.file) {
		return
	}
	// Bound each polling pass so a noisy log cannot delay PTY shutdown.
	reader := bufio.NewReader(io.NewSectionReader(f, c.offset, min(size-c.offset, nativeLogReadLimit)))
	for {
		line, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// Never accumulate arbitrary native diagnostic payloads.
			c.offset += int64(len(line))
			c.skipLine = true
			continue
		}
		if err != nil {
			return
		}
		c.offset += int64(len(line))
		if c.skipLine {
			c.skipLine = false
			continue
		}
		if bytes.Contains(line, []byte("Starting language server process with pid ")) {
			if m := nativeBoot.FindSubmatch(line); m != nil {
				owner, err := strconv.Atoi(string(m[1]))
				if err != nil || owner != pid {
					c.ambiguous = true
					return
				}
				c.matchingPID = true
			}
		}
		if !c.matchingPID || !bytes.Contains(line, []byte("Full redraw completed (RerenderAll)")) {
			continue
		}
		m := nativeRedraw.FindSubmatch(line)
		if m == nil || string(m[1]) != id {
			continue
		}
		n, err := strconv.Atoi(string(m[2]))
		if err == nil {
			c.items = max(c.items, n)
			c.observed = true
		}
	}
}
