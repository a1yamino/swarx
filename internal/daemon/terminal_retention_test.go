package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestDirectPTYGetsStableTabAndBusyRemovalPreservesProcess(t *testing.T) {
	_, cli, root := startTestDaemon(t, nil)
	ctx := t.Context()
	started, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		Cwd: root, Command: "/bin/sh", Args: []string{"-c", "read answer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := started.Session.ID
	tabID := started.Session.TabID
	if tabID == "" {
		t.Fatal("direct PTY creation returned no stable terminal address")
	}
	list, err := cli.ListAgentTabs(ctx, "", false)
	if err != nil || len(list.Tabs) != 1 || list.Tabs[0].PTYSessionID != id || list.Tabs[0].ID != tabID {
		t.Fatalf("terminal listing: %+v (%v)", list, err)
	}
	if err := cli.DeleteAgentTab(ctx, tabID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("removing a tab with a running command: %v", err)
	}
	live, err := cli.GetPTYSession(ctx, id)
	if err != nil || live.Status != protocol.PTYRunning {
		t.Fatalf("active command was lost: %+v (%v)", live, err)
	}
	ended, err := cli.EndAgentTab(ctx, tabID)
	if err != nil || ended.TerminalStatus != protocol.PTYExited {
		t.Fatalf("explicit end: %+v (%v)", ended, err)
	}
	if err := cli.DeleteAgentTab(ctx, tabID); err != nil {
		t.Fatal(err)
	}
}

func TestCompetingDaemonCannotOpenOrMigrateDatabase(t *testing.T) {
	s, _, _ := startTestDaemon(t, nil)
	db := filepath.Join(t.TempDir(), "must-not-exist.db")
	err := Run(context.Background(), Config{SocketPath: s.SocketPath(), DBPath: db})
	if !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("second daemon: %v", err)
	}
	if _, err := os.Stat(db); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("competing process opened database: %v", err)
	}
}
