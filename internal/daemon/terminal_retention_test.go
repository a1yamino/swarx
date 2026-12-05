package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestTerminalRetentionLegacyParameterAndRetry(t *testing.T) {
	ctx := t.Context()
	dir := testSocketDir(t)
	srv, err := NewServer(Config{
		StateDir: dir, SocketPath: filepath.Join(dir, "d.sock"), HolderExecutable: "/unused",
		Runtime: noopRuntime{}, MonitorInterval: -1, DisableGlobalConfig: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	call := func(method, path, body string, status int) protocol.AgentTab {
		t.Helper()
		resp := httptest.NewRecorder()
		srv.Handler().ServeHTTP(resp, httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body)))
		if resp.Code != status {
			t.Fatalf("%s %s returned %d: %s", method, path, resp.Code, resp.Body.String())
		}
		var tab protocol.AgentTab
		if status < 300 {
			if err := json.Unmarshal(resp.Body.Bytes(), &tab); err != nil {
				t.Fatal(err)
			}
		}
		return tab
	}
	tab := call(http.MethodPost, protocol.PathAgentTabs, `{"workspace_path":"`+dir+`","keep_after_loss":false}`, http.StatusCreated)
	if !tab.KeepAfterLoss {
		t.Fatalf("legacy creation disabled recovery: %+v", tab)
	}
	path := protocol.PathAgentTabs + "/" + tab.ID
	call(http.MethodPost, path+"/retry", "", http.StatusConflict)
	instance, err := srv.store.CreatePTYSession(ctx, protocol.PTYSession{
		WorkspaceID: tab.WorkspaceID, TabID: tab.ID, Command: "/bin/sh", Cwd: dir, Status: protocol.PTYLost,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.SetStartedTabPTY(ctx, tab.ID, instance); err != nil {
		t.Fatal(err)
	}
	srv.recoveryErrors.Store(tab.ID, "directory is unavailable")
	tab = call(http.MethodPatch, path, `{"keep_after_loss":false,"pinned":true}`, http.StatusOK)
	if !tab.KeepAfterLoss || !tab.Pinned || tab.RecoveryError == "" || len(srv.terminalWake) != 0 {
		t.Fatalf("legacy false changed recovery state or dropped metadata: %+v", tab)
	}
	tab = call(http.MethodPatch, path, `{"keep_after_loss":true}`, http.StatusOK)
	if tab.RecoveryError != "" || len(srv.terminalWake) != 1 {
		t.Fatalf("legacy true did not request a retry: %+v", tab)
	}
	<-srv.terminalWake
	srv.recoveryErrors.Store(tab.ID, "directory is unavailable")
	tab = call(http.MethodPost, path+"/retry", "", http.StatusOK)
	if tab.RecoveryError != "" || tab.PTYSessionID != instance.ID || len(srv.terminalWake) != 1 {
		t.Fatalf("retry did not schedule the lost instance: %+v", tab)
	}
	tab = call(http.MethodPost, path+"/end", "", http.StatusOK)
	if tab.TerminalStatus != protocol.PTYExited {
		t.Fatalf("lost terminal did not stay ended: %+v", tab)
	}
	call(http.MethodPost, path+"/retry", "", http.StatusConflict)
}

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
