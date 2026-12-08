package sessionhook

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAGYSetupPreservesCommandAndUnmanagedOutput(t *testing.T) {
	dir := t.TempDir()
	opts := Options{HomeDir: dir, BinaryPath: filepath.Join(dir, "Swarx's CLI")}
	path := filepath.Join(dir, ".gemini", "antigravity-cli", "settings.json")
	original := "printf '%s:' 'my title'; cat"
	if err := writeJSONObjectAtomic(path, map[string]any{
		"title": map[string]any{"command": original}, "statusLine": map[string]any{"command": "my-hud"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"installed", "unchanged"} {
		got, err := InstallAGYContext(opts)
		if err != nil || got.Action != want {
			t.Fatalf("setup = %+v, %v, want %s", got, err, want)
		}
	}
	doc, err := readJSONObject(path)
	if err != nil || doc["statusLine"].(map[string]any)["command"] != "my-hud" {
		t.Fatalf("settings: %v, %v", doc, err)
	}
	wrapper := doc["title"].(map[string]any)["command"].(string)
	if err := os.WriteFile(opts.BinaryPath, []byte("#!/bin/sh\nprintf '%s|%s|%s' \"$1\" \"$2\" \"$3\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, managed := range []bool{false, true} {
		cmd := exec.Command("sh", "-c", wrapper)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		want := "my title:input"
		if managed {
			cmd.Env = append(cmd.Env, "SWARX_PTY_SESSION_ID=test", "SWARX_SOCKET=test")
			want = "session|agy-title|" + original
		}
		cmd.Stdin = strings.NewReader("input")
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != want {
			t.Fatalf("managed=%t: got %q, %v; want %q", managed, out, err, want)
		}
	}
}
