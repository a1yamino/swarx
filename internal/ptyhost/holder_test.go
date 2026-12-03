package ptyhost

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestHolderDoesNotReplaceUnreachableOrIncompatibleOwner(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "swarx-holder-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "host.sock")
	if _, err := ConnectRemote(t.Context(), path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty directory: got %v, want confirmed absence", err)
	}
	lock, err := holderLock(path+".lock", true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = OpenRemote(t.Context(), "/no-such-executable", path)
	lock.Close()
	if !errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("held lifetime lock: got %v, want busy", err)
	}

	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, holderIdentity{Version: holderVersion + 1, ID: "other", PID: os.Getpid()})
	})}
	go server.Serve(ln)
	t.Cleanup(func() { server.Close() })
	if _, err := OpenRemote(t.Context(), "/no-such-executable", path); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrong-version live socket: got %v", err)
	}
	// A second contact must reach the same incompatible service, even after
	// a client attempted to launch another executable at its address.
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

func TestHolderRetiresOnlyAfterExitIsAcknowledged(t *testing.T) {
	h := &holder{manager: NewManager(), acked: map[string]time.Time{}, idleSince: time.Now()}
	defer h.manager.Shutdown()
	s, err := h.manager.Start(StartOptions{Command: "/bin/sh", Args: []string{"-c", "read reply; exit 7"}, DisableMirror: true})
	if err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * holderGrace)
	ack := func() {
		t.Helper()
		if _, err := h.command(context.Background(), "ack", holderCommand{IDs: []string{s.ID()}}); err != nil {
			t.Fatal(err)
		}
	}
	ack()
	if h.retire(future) {
		t.Fatal("an early acknowledgement retired a running program")
	}
	if _, err := s.WriteInput([]byte("finish\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.readDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shell did not finish")
	}
	if h.retire(future) {
		t.Fatal("lost the offline result before acknowledgement")
	}
	meta := s.Metadata()
	if meta.Status != protocol.PTYExited || meta.Activity == nil || meta.Activity.ExitCode == nil || *meta.Activity.ExitCode != 7 {
		t.Fatalf("offline exit: %+v", meta.Activity)
	}
	ack()
	if !h.retire(future) {
		t.Fatal("acknowledged and drained holder did not retire")
	}
}
