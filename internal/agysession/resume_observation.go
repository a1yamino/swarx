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
	"sync"
	"time"
)

// ResumeObservation watches native AGY CLI logs created by a foreground launch.
// A redraw count measures rendered UI items, not messages or transcript completeness.
type ResumeObservation struct {
	conversationID string
	dir            string
	logFile        string
	prior          map[string]os.FileInfo

	mu      sync.Mutex
	pid     int
	cursors map[string]*nativeLogCursor
	bound   string
}

const nativeLogReadLimit = 1 << 20

const nativeLogHeader = `^I[0-9]{4} [0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]+ +[0-9]+ [^\] ]+\.go:[0-9]+\] `

var (
	bootMarker   = []byte("Starting language server process with pid ")
	redrawMarker = []byte("Full redraw completed (RerenderAll)")
	forkMarker   = []byte("Forked conversation ")
	nativeBoot   = regexp.MustCompile(nativeLogHeader + `Starting language server process with pid ([0-9]+)\s*$`)
	nativeRedraw = regexp.MustCompile(nativeLogHeader + `Full redraw completed \(RerenderAll\) for conversation ([^\s]*) \(epoch [0-9]+, items ([0-9]+)\) in [^\s]+\s*$`)
	nativeFork   = regexp.MustCompile(nativeLogHeader + `Forked conversation ([^\s]+) -> ([^\s]+)\s*$`)
)

// ResumeObservationResult describes rendered items and any conversation fork
// observed in the AGY CLI log for the launched process.
type ResumeObservationResult struct {
	Items      int
	Observed   bool
	ForkedFrom string
	ForkedTo   string
}

// BeginResumeObservation takes a metadata-only snapshot before starting the PTY.
// An empty dataDir uses AGY's normal CLI data directory. A caller-specified logFile
// must be resolved against the launch cwd first. No log is created or redirected.
func BeginResumeObservation(dataDir, conversationID, logFile string) (*ResumeObservation, error) {
	if !validConversationID(conversationID) || strings.ContainsAny(conversationID, " \t") {
		return nil, errors.New("invalid AGY conversation ID for resume observation")
	}
	o := &ResumeObservation{conversationID: conversationID, logFile: logFile, cursors: make(map[string]*nativeLogCursor)}
	if logFile != "" {
		if !filepath.IsAbs(logFile) {
			return nil, errors.New("AGY resume log path must be absolute")
		}
	} else {
		if dataDir == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			dataDir = filepath.Join(home, ".gemini", "antigravity-cli")
		} else if !filepath.IsAbs(dataDir) {
			return nil, errors.New("AGY data directory must be absolute")
		}
		o.dir = filepath.Join(dataDir, "log")
	}
	var err error
	if o.prior, err = o.logFiles(); err != nil {
		return nil, err
	}
	return o, nil
}

func (o *ResumeObservation) logFiles() (map[string]os.FileInfo, error) {
	files := make(map[string]os.FileInfo)
	if o.logFile != "" {
		fi, err := os.Lstat(o.logFile)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return files, nil
			}
			return nil, err
		}
		if fi.Mode().IsRegular() {
			files[o.logFile] = fi
		}
		return files, nil
	}
	entries, err := os.ReadDir(o.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return files, nil
		}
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
		if fi, err := entry.Info(); err == nil {
			files[path] = fi
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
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
	forkedFrom  string
	forkedTo    string
}

// Wait returns as soon as AGY reports multiple rendered items for this launch.
// A single item (or an empty redraw) stays provisional until ctx ends. The caller
// bounds the startup window and cancels it when the PTY exits or is replaced.
func (o *ResumeObservation) Wait(ctx context.Context, pid int) (items int, observed bool) {
	res := o.WaitObservation(ctx, pid)
	return res.Items, res.Observed
}

// WaitObservation polls the AGY CLI log until multiple items are rendered or
// the target conversation is forked to a new local CLI conversation ID.
func (o *ResumeObservation) WaitObservation(ctx context.Context, pid int) ResumeObservationResult {
	if o == nil || pid <= 0 {
		return ResumeObservationResult{}
	}
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		res := o.ReadObservation(pid)
		if res.Items > 1 || res.ForkedTo != "" {
			return res
		}
		if ctx.Err() != nil {
			return res
		}
		select {
		case <-ctx.Done(): // One final read catches the last flushed redraw or fork.
		case <-ticker.C:
		}
	}
}

// Read consumes newly written records once without waiting for a redraw. It can
// be called again after the initial Wait expires. All scans share one PID and
// cursor so a resize minutes later can supply the first attributable redraw.
func (o *ResumeObservation) Read(pid int) (int, bool) {
	res := o.ReadObservation(pid)
	return res.Items, res.Observed
}

// ReadObservation consumes newly written records once and returns both redraw
// state and any observed conversation fork for this process.
func (o *ResumeObservation) ReadObservation(pid int) ResumeObservationResult {
	if o == nil || pid <= 0 {
		return ResumeObservationResult{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pid != 0 && o.pid != pid {
		return ResumeObservationResult{}
	}
	o.pid = pid
	if o.bound != "" {
		fi, err := os.Lstat(o.bound)
		cur := o.cursors[o.bound]
		if err != nil || !os.SameFile(cur.file, fi) {
			return ResumeObservationResult{}
		}
		return cur.inspect(o.bound, fi.Size(), pid, o.conversationID)
	}
	files, err := o.logFiles()
	if err != nil {
		return ResumeObservationResult{}
	}
	for name, fi := range files {
		// A preexisting explicit log may still be written by its original owner.
		if old := o.prior[name]; old != nil && old.Size() > 0 && os.SameFile(old, fi) {
			continue
		}
		cur := o.cursors[name]
		if cur == nil || !os.SameFile(cur.file, fi) {
			cur = &nativeLogCursor{file: fi}
			o.cursors[name] = cur
		}
		res := cur.inspect(name, fi.Size(), pid, o.conversationID)
		if cur.matchingPID && !cur.ambiguous {
			o.bound = name
			return res
		}
	}
	return ResumeObservationResult{}
}

func (c *nativeLogCursor) inspect(name string, size int64, pid int, id string) ResumeObservationResult {
	if size < c.offset {
		c.ambiguous = true
	}
	if c.ambiguous {
		return ResumeObservationResult{}
	}
	// A second PID marker further into this same snapshot makes the file ambiguous.
	inspectedSnapshot := size-c.offset <= nativeLogReadLimit
	if size > c.offset {
		c.read(name, size, pid, id)
	}
	if !inspectedSnapshot || c.ambiguous {
		return ResumeObservationResult{}
	}
	return ResumeObservationResult{
		Items:      c.items,
		Observed:   c.observed,
		ForkedFrom: c.forkedFrom,
		ForkedTo:   c.forkedTo,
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
	targetID := id
	if c.forkedTo != "" {
		targetID = c.forkedTo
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
		if bytes.Contains(line, bootMarker) {
			if m := nativeBoot.FindSubmatch(line); m != nil {
				if owner, err := strconv.Atoi(string(m[1])); err != nil || owner != pid {
					c.ambiguous = true
					return
				}
				c.matchingPID = true
			}
		}
		if !c.matchingPID {
			continue
		}
		if bytes.Contains(line, forkMarker) {
			if m := nativeFork.FindSubmatch(line); m != nil {
				fromID, toID := string(m[1]), string(m[2])
				if validConversationID(fromID) && validConversationID(toID) && fromID == targetID && toID != fromID {
					if c.forkedFrom == "" {
						c.forkedFrom = fromID
					}
					c.forkedTo = toID
					targetID = toID
					c.items, c.observed = 0, false
				}
			}
			continue
		}
		if !bytes.Contains(line, redrawMarker) {
			continue
		}
		if m := nativeRedraw.FindSubmatch(line); m != nil {
			if string(m[1]) != targetID {
				// An anonymous frame or a different live conversation does not confirm the target.
				c.items, c.observed = 0, false
			} else if n, err := strconv.Atoi(string(m[2])); err == nil {
				c.items, c.observed = n, true
			}
		}
	}
}
