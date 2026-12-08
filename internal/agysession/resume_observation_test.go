package agysession

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/testutil"
)

const testLogHeader = "I1125 11:16:53.531505     395 manager.go:1190] "

func testBoot(pid int) string {
	return fmt.Sprintf("I1125 11:16:53.510000     395 server.go:2723] Starting language server process with pid %d\n", pid)
}

func testRedraw(id string, items int) string {
	return fmt.Sprintf("%sFull redraw completed (RerenderAll) for conversation %s (epoch 0, items %d) in 2ms\n", testLogHeader, id, items)
}

func appendTestLog(t *testing.T, f *os.File, s string) {
	t.Helper()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func TestResumeObservationRequiresNewProcessAndConversation(t *testing.T) {
	const pid = 3317
	const id = "81f2e78a-e5c7-4d80-a67c-20d79b46f1a7"
	cases := []struct {
		name, prior, added string
		count              int
		observed           bool
	}{
		{"fresh matching native startup", "", testBoot(pid) + testRedraw(id, 35), 35, true},
		{"previous default log", testBoot(pid) + testRedraw(id, 35), "", 0, false},
		{"appended to occupied default log", testBoot(pid + 1), testBoot(pid) + testRedraw(id, 35), 0, false},
		{"same conversation in other process", "", testBoot(pid+1) + testRedraw(id, 35), 0, false},
		{"other conversation in matching process", "", testBoot(pid) + testRedraw("other-id", 35), 0, false},
		{"redraw before boot", "", testRedraw(id, 35) + testBoot(pid), 0, false},
		{"two processes share new log", "", testBoot(pid) + testRedraw(id, 35) + testBoot(pid+1), 0, false},
		{"no native log header", "", testBoot(pid) + strings.TrimPrefix(testRedraw(id, 35), testLogHeader), 0, false},
		{"unfinished line", "", testBoot(pid) + strings.TrimSuffix(testRedraw(id, 35), "\n"), 0, false},
		{"one item remains one", "", testBoot(pid) + testRedraw(id, 1), 1, true},
		{"empty redraw", "", testBoot(pid) + testRedraw(id, 0), 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logDir := filepath.Join(dir, "log")
			testutil.NoError(t, os.Mkdir(logDir, 0700))
			path := filepath.Join(logDir, "cli-20261125_111653.log")
			if tc.prior != "" {
				testutil.NoError(t, os.WriteFile(path, []byte(tc.prior), 0600))
			}
			o, err := BeginResumeObservation(dir, id, "")
			testutil.NoError(t, err)
			if tc.added != "" {
				f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
				testutil.NoError(t, err)
				appendTestLog(t, f, tc.added)
				testutil.NoError(t, f.Close())
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if count, observed := o.Wait(ctx, pid); count != tc.count || observed != tc.observed {
				t.Fatalf("got (%d,%v), want (%d,%v)", count, observed, tc.count, tc.observed)
			}
		})
	}
}

func TestResumeObservationWaitsForLaterRedrawOnExplicitLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requested-native.log")
	o, err := BeginResumeObservation("", "target-id", path)
	testutil.NoError(t, err)
	f, err := os.Create(path)
	testutil.NoError(t, err)
	defer f.Close()

	appendTestLog(t, f, testBoot(5301)+testRedraw("target-id", 1))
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
	appendTestLog(t, f, strings.Repeat("x", 9000)+"\n"+testRedraw("target-id", 35))
	select {
	case n := <-counts:
		if n != 35 {
			t.Fatalf("final count: %d", n)
		}
	case <-ctx.Done():
		t.Fatal("missing later redraw")
	}
}

func TestResumeObservationFollowsLateNamedRedraw(t *testing.T) {
	// Native event order where the first attributed redraw follows anonymous frames.
	const id, pid = "target-session", 97140
	file := filepath.Join(t.TempDir(), "cli.log")
	o, err := BeginResumeObservation("", id, file)
	testutil.NoError(t, err)
	f, err := os.Create(file)
	testutil.NoError(t, err)
	defer f.Close()
	expect := func(phase string, p, want int, observed bool) {
		t.Helper()
		if n, ok := o.Read(p); n != want || ok != observed {
			t.Fatalf("%s: Read = (%d,%v), want (%d,%v)", phase, n, ok, want, observed)
		}
	}

	appendTestLog(t, f, testBoot(pid)+
		testLogHeader+"Resuming conversation target-session\n"+
		testRedraw("", 1)+testRedraw("", 1)+
		testLogHeader+"Starting conversation update stream for target-session\n")
	window, expired := context.WithCancel(t.Context())
	expired()
	if n, ok := o.Wait(window, pid); n != 0 || ok {
		t.Fatalf("resume intent and anonymous redraws counted as target: (%d,%v)", n, ok)
	}
	appendTestLog(t, f, testRedraw(id, 45))
	expect("wrong process", pid+1, 0, false)
	expect("late resize", pid, 45, true)
	appendTestLog(t, f, testRedraw("other-session", 28))
	expect("switched conversation", pid, 0, false)
	appendTestLog(t, f, testBoot(97222)+testRedraw(id, 48))
	expect("reused log", pid, 0, false)
}

func testFork(fromID, toID string) string {
	return fmt.Sprintf("%sForked conversation %s -> %s\n", testLogHeader, fromID, toID)
}

func TestResumeObservationDetectsForkForMatchingPIDAndSource(t *testing.T) {
	const (
		fromID  = "1f7a64be-aeaa-4edd-9dee-a61df221c8a4"
		toID    = "cfee7825-925b-4430-825e-5154333f898a"
		otherID = "81f2e78a-e5c7-4d80-a67c-20d79b46f1a7"
		pid     = 84445
	)
	file := filepath.Join(t.TempDir(), "cli.log")
	o, err := BeginResumeObservation("", fromID, file)
	testutil.NoError(t, err)
	f, err := os.Create(file)
	testutil.NoError(t, err)
	defer f.Close()

	// Wrong PID fork is ignored.
	appendTestLog(t, f, testBoot(pid)+testFork(otherID, toID))
	if res := o.ReadObservation(pid); res.ForkedTo != "" {
		t.Fatalf("unrelated source fork should not match: %+v", res)
	}

	// Unrelated PID log cannot hijack.
	otherFile := filepath.Join(t.TempDir(), "other.log")
	o2, err := BeginResumeObservation("", fromID, otherFile)
	testutil.NoError(t, err)
	f2, err := os.Create(otherFile)
	testutil.NoError(t, err)
	defer f2.Close()
	appendTestLog(t, f2, testBoot(pid+1)+testFork(fromID, toID))
	if res := o2.ReadObservation(pid); res.ForkedTo != "" {
		t.Fatalf("wrong PID fork should not match: %+v", res)
	}

	// Matching PID + matching fromID updates target and captures subsequent redraw for toID.
	appendTestLog(t, f, testRedraw(fromID, 1)+testFork(fromID, toID)+testRedraw(toID, 42))
	res := o.ReadObservation(pid)
	if res.ForkedFrom != fromID || res.ForkedTo != toID || res.Items != 42 || !res.Observed {
		t.Fatalf("unexpected fork observation: %+v", res)
	}
}
