package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestTerminalMutationsRequireRetentionCapability(t *testing.T) {
	old := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method == http.MethodGet && r.URL.Path == protocol.PathHealth {
			writeJSONResp(w, http.StatusOK, protocol.HealthResponse{})
			return
		}
		t.Errorf("old daemon received a request other than health: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	})
	for _, args := range [][]string{
		{"--json", "term", "run", "--detach", "--keep", "--", "git"},
		{"--json", "term", "keep", "tab_old", "--off"},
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
