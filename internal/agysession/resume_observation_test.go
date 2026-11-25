package agysession

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResumeObservationRequiresNewProcessAndConversation(t *testing.T) {
	const pid = 3317
	const id = "81f2e78a-e5c7-4d80-a67c-20d79b46f1a7"
	boot := func(pid int) string {
		return fmt.Sprintf("I1125 11:16:53.510000     395 server.go:2723] Starting language server process with pid %d\n", pid)
	}
	redraw := func(id string, items int) string {
		return fmt.Sprintf("I1125 11:16:53.531505     395 manager.go:1190] Full redraw completed (RerenderAll) for conversation %s (epoch 0, items %d) in 2ms\n", id, items)
	}
	cases := []struct {
		name, prior, added string
		count              int
		observed           bool
	}{
		{"fresh matching native startup", "", boot(pid) + redraw(id, 35), 35, true},
		{"previous default log", boot(pid) + redraw(id, 35), "", 0, false},
		{"appended to occupied default log", boot(pid + 1), boot(pid) + redraw(id, 35), 0, false},
		{"same conversation in other process", "", boot(pid+1) + redraw(id, 35), 0, false},
		{"other conversation in matching process", "", boot(pid) + redraw("other-id", 35), 0, false},
		{"redraw before boot", "", redraw(id, 35) + boot(pid), 0, false},
		{"two processes share new log", "", boot(pid) + redraw(id, 35) + boot(pid+1), 0, false},
		{"no native log header", "", boot(pid) + strings.TrimPrefix(redraw(id, 35), "I1125 11:16:53.531505     395 manager.go:1190] "), 0, false},
		{"unfinished line", "", boot(pid) + strings.TrimSuffix(redraw(id, 35), "\n"), 0, false},
		{"one item remains one", "", boot(pid) + redraw(id, 1), 1, true},
		{"empty redraw", "", boot(pid) + redraw(id, 0), 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logDir := filepath.Join(dir, "log")
			if err := os.Mkdir(logDir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(logDir, "cli-20261125_111653.log")
			if tc.prior != "" {
				if err := os.WriteFile(path, []byte(tc.prior), 0600); err != nil {
					t.Fatal(err)
				}
			}
			o, err := BeginResumeObservation(dir, id, "")
			if err != nil {
				t.Fatal(err)
			}
			if tc.added != "" {
				f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.WriteString(tc.added); err != nil {
					t.Fatal(err)
				}
				if err = f.Close(); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			count, observed := o.Wait(ctx, pid)
			if count != tc.count || observed != tc.observed {
				t.Fatalf("got (%d,%v), want (%d,%v)", count, observed, tc.count, tc.observed)
			}
		})
	}
}

func TestResumeObservationWaitsForLaterRedrawOnExplicitLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requested-native.log")
	o, err := BeginResumeObservation("", "target-id", path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const header = "I1125 11:16:53.531505     395 manager.go:1190] "
	const msg = header + "Full redraw completed (RerenderAll) for conversation target-id (epoch 0, items "
	write := func(s string) {
		t.Helper()
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	write("I1125 11:16:53.410000     123 server.go:26] Starting language server process with pid 5301\n" + msg + "1) in 2ms\n")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	counts := make(chan int, 1)
	go func() {
		n, seen := o.Wait(ctx, 5301)
		if !seen {
			n = -1
		}
		counts <- n
	}()
	select {
	case n := <-counts:
		t.Fatalf("provisional redraw ended observation: %d", n)
	case <-time.After(50 * time.Millisecond):
	}
	write(strings.Repeat("x", 9000) + "\n" + msg + "35) in 3ms\n")
	select {
	case n := <-counts:
		if n != 35 {
			t.Fatalf("final count: %d", n)
		}
	case <-ctx.Done():
		t.Fatal("missing later redraw")
	}
}
