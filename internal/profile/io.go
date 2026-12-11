package profile

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/stillpluto/swarx/internal/protocol"
)

// DefaultGlobalPath returns `~/.config/swarx/profiles.yaml` (honoring
// SWARX_CONFIG_DIR if set).
func DefaultGlobalPath() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("SWARX_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, "profiles.yaml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".config", "swarx", "profiles.yaml"), nil
}

// RepoConfigPath returns `<repoRoot>/.swarx/profiles.yaml`.
func RepoConfigPath(repoRoot string) string {
	return filepath.Join(filepath.Clean(repoRoot), ".swarx", "profiles.yaml")
}

// UnmarshalYAML accepts `profiles` in either canonical map form
// (`profiles: { codex: { agent: codex } }`) or list form
// (`profiles: [ { id: codex, agent: codex } ]`).
func (fc *FileConfig) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == 0 || value.Tag == "!!null" {
		return nil
	}
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("profiles.yaml root must be a YAML mapping")
	}

	var raw struct {
		AllowProfiles []string  `yaml:"allow_profiles"`
		Profiles      yaml.Node `yaml:"profiles"`
	}
	if err := value.Decode(&raw); err != nil {
		return err
	}
	fc.AllowProfiles = raw.AllowProfiles
	fc.Profiles = make(map[string]Profile)

	switch raw.Profiles.Kind {
	case 0:
	case yaml.MappingNode:
		var m map[string]Profile
		if err := raw.Profiles.Decode(&m); err != nil {
			return fmt.Errorf("decode profiles map: %w", err)
		}
		for id, p := range m {
			if id = strings.TrimSpace(id); id != "" {
				p.ID = id
				fc.Profiles[id] = p
			}
		}
	case yaml.SequenceNode:
		var list []Profile
		if err := raw.Profiles.Decode(&list); err != nil {
			return fmt.Errorf("decode profiles list: %w", err)
		}
		for _, p := range list {
			id := strings.TrimSpace(p.ID)
			if id == "" {
				return fmt.Errorf("profile list entry missing required id")
			}
			p.ID = id
			fc.Profiles[id] = p
		}
	default:
		if raw.Profiles.Tag != "!!null" {
			return fmt.Errorf("profiles field must be a mapping or sequence")
		}
	}
	return nil
}

// LoadFile loads a profiles.yaml file. A missing file is treated as an empty
// configuration (not an error).
func LoadFile(path string) (FileConfig, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && strings.TrimSpace(string(data)) == "") {
		return FileConfig{Profiles: map[string]Profile{}}, nil
	}
	if err != nil {
		return FileConfig{}, err
	}
	var cfg FileConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return FileConfig{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.Profiles == nil {
		cfg.Profiles = map[string]Profile{}
	}
	return cfg, nil
}

// SaveFile atomically writes cfg to path in clean, deterministic YAML.
func SaveFile(path string, cfg FileConfig) error {
	if strings.TrimSpace(path) == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "profiles config path must not be empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create profiles dir %q: %w", dir, err)
	}

	clean := FileConfig{AllowProfiles: normalizeIDList(cfg.AllowProfiles)}
	if len(cfg.Profiles) > 0 {
		clean.Profiles = make(map[string]Profile, len(cfg.Profiles))
		for id, p := range cfg.Profiles {
			clean.Profiles[id] = Profile{
				Agent:    normalizeAgent(p.Agent),
				Model:    strings.TrimSpace(p.Model),
				Thinking: strings.TrimSpace(p.Thinking),
				BestFor:  strings.TrimSpace(p.BestFor),
				Fallback: strings.TrimSpace(p.Fallback),
			}
		}
	}

	out, err := yaml.Marshal(clean)
	if err != nil {
		return fmt.Errorf("marshal profiles yaml: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".profiles-*.yaml.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err = tmp.Write(out); err == nil {
		err = tmp.Chmod(0o644)
	}
	if err = cmp.Or(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func updateFile(path string, fn func(*FileConfig)) error {
	cfg, err := LoadFile(path)
	if err != nil {
		return err
	}
	fn(&cfg)
	return SaveFile(path, cfg)
}

// SetProfile adds or updates a single named profile in the YAML file at path.
// Unspecified Model and Thinking remain empty to inherit official CLI defaults.
func SetProfile(path string, p Profile) error {
	p.ID = strings.TrimSpace(p.ID)
	p.Agent = normalizeAgent(p.Agent)
	if p.ID == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "profile id must not be empty")
	}
	if p.Agent == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "profile agent must not be empty")
	}
	return updateFile(path, func(cfg *FileConfig) { cfg.Profiles[p.ID] = p })
}

// SetAllowProfiles updates the allow_profiles narrowing list in the YAML file
// at path (typically `<repo>/.swarx/profiles.yaml`).
func SetAllowProfiles(path string, allow []string) error {
	return updateFile(path, func(cfg *FileConfig) { cfg.AllowProfiles = normalizeIDList(allow) })
}
