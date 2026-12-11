package daemon

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/stillpluto/swarx/internal/codexsession"
	"github.com/stillpluto/swarx/internal/protocol"
)

func (a *acpRuntimeAdapter) workerEnv(agent, resumeID string, base map[string]string) (map[string]string, error) {
	if agent != protocol.AgentCodex || a.workerCodexHomeConfig == "" {
		return base, nil
	}
	data, err := os.ReadFile(a.workerCodexHomeConfig)
	if errors.Is(err, os.ErrNotExist) {
		return base, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read Codex worker home setting: %w", err)
	}
	home := strings.TrimSpace(string(data))
	if home == "" {
		return base, nil
	}
	if !filepath.IsAbs(home) {
		return nil, fmt.Errorf("%s must contain an absolute Codex home directory", a.workerCodexHomeConfig)
	}
	info, err := os.Stat(home)
	if err != nil {
		return nil, fmt.Errorf("locate Codex worker home: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("Codex worker home %q is not a directory", home)
	}
	if resumeID != "" {
		indexed, err := codexsession.HasThread(home, resumeID)
		if err != nil {
			return nil, fmt.Errorf("find Codex worker session in configured home: %w", err)
		}
		if !indexed {
			// Sessions created before isolation still resume with their original home.
			return base, nil
		}
	}
	env := make(map[string]string, len(base)+3)
	maps.Copy(env, base)
	env["CODEX_HOME"] = home
	env["CODEX_SQLITE_HOME"] = home
	env["CODEX_INTERNAL_ORIGINATOR_OVERRIDE"] = "swarx"
	return env, nil
}
