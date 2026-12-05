package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestTerminalMutationsRequireRetentionCapability(t *testing.T) {
	old := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method == http.MethodGet && r.URL.Path == protocol.PathHealth {
			testutil.WriteJSON(w, http.StatusOK, protocol.HealthResponse{})
			return
		}
		t.Errorf("old daemon received a request other than health: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	})
	for _, args := range [][]string{
		{"--json", "term", "run", "--detach", "--", "git"},
		{"--json", "term", "retry", "tab_old"},
		{"--json", "term", "end", "tab_old"},
	} {
		app, out, _ := newTestApp(old.sock, nil)
		if code := app.Run(context.Background(), args); code == 0 {
			t.Fatalf("%v succeeded with an old daemon", args)
		}
		var result protocol.CLIResponse
		if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Error == nil || result.Error.Code != protocol.ErrDriverUnavailable {
			t.Fatalf("%v did not report missing terminal retention: %s (%v)", args, out, err)
		}
	}
}

func TestTerminalRetryLegacyDaemonFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     protocol.PTYStatus
		missingTab bool
		wantError  protocol.ErrorCode
	}{
		{name: "legacy reloads lost terminal", status: protocol.PTYLost},
		{name: "legacy rejects running terminal", status: protocol.PTYRunning, wantError: protocol.ErrConflict},
		{name: "current daemon reports missing terminal", missingTab: true, wantError: protocol.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "tab_retry"
			tabPath := protocol.PathAgentTabs + "/" + id
			daemon := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == protocol.PathHealth:
					testutil.WriteJSON(w, http.StatusOK, protocol.HealthResponse{TerminalRetentionSupported: true})
				case r.Method == http.MethodPost && r.URL.Path == tabPath+"/retry":
					if tc.missingTab {
						testutil.WriteJSON(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, "agent_tab not found")})
						return
					}
					http.NotFound(w, r)
				case !tc.missingTab && r.Method == http.MethodGet && r.URL.Path == tabPath:
					testutil.WriteJSON(w, http.StatusOK, protocol.AgentTab{ID: id, TerminalStatus: tc.status})
				case tc.wantError == "" && r.Method == http.MethodPatch && r.URL.Path == tabPath:
					var req protocol.UpdateAgentTabRequest
					if err := json.Unmarshal(body, &req); err != nil || req.KeepAfterLoss == nil || !*req.KeepAfterLoss {
						t.Errorf("legacy retry did not explicitly request recovery: %s (%v)", body, err)
					}
					testutil.WriteJSON(w, http.StatusOK, protocol.AgentTab{ID: id, TerminalStatus: tc.status, KeepAfterLoss: true})
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			})
			app, out, _ := newTestApp(daemon.sock, nil)
			code := app.Run(context.Background(), []string{"--json", "term", "retry", id})
			var result protocol.CLIResponse
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatalf("invalid retry result: %s (%v)", out, err)
			}
			if tc.wantError == "" {
				if code != 0 || !result.OK {
					t.Fatalf("retry failed: %s", out)
				}
				return
			}
			if code == 0 || result.Error == nil || result.Error.Code != tc.wantError {
				t.Fatalf("expected %s: %s", tc.wantError, out)
			}
		})
	}
}
