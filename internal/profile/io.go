package profile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/a1yamino/open-swarm/internal/protocol"
)

// DefaultGlobalPath returns `~/.config/open-swarm/profiles.yaml` (honoring
// OPEN_SWARM_CONFIG_DIR if set).
func DefaultGlobalPath() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("OPEN_SWARM_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, "profiles.yaml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".config", "open-swarm", "profiles.yaml"), nil
}

// RepoConfigPath returns `<repoRoot>/.open-swarm/profiles.yaml`.
func RepoConfigPath(repoRoot string) string {
	return filepath.Join(filepath.Clean(repoRoot), ".open-swarm", "profiles.yaml")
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

	fc.Profiles = make(map[string]Profile)
	for i := 0; i+1 < len(value.Content); i += 2 {
		k := value.Content[i].Value
		v := value.Content[i+1]
		switch k {
		case "allow_profiles":
			if err := v.Decode(&fc.AllowProfiles); err != nil {
				return fmt.Errorf("decode allow_profiles: %w", err)
			}
		case "profiles":
			switch v.Kind {
			case yaml.MappingNode:
				var m map[string]Profile
				if err := v.Decode(&m); err != nil {
					return fmt.Errorf("decode profiles map: %w", err)
				}
				for id, p := range m {
					id = strings.TrimSpace(id)
					if id == "" {
						continue
					}
					p.ID = id
					fc.Profiles[id] = p
				}
			case yaml.SequenceNode:
				var list []Profile
				if err := v.Decode(&list); err != nil {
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
			case 0:
				// empty
			default:
				if v.Tag != "!!null" {
					return fmt.Errorf("profiles field must be a mapping or sequence")
				}
			}
		}
	}
	return nil
}

// LoadFile loads a profiles.yaml file. A missing file is treated as an empty
// configuration (not an error).
func LoadFile(path string) (FileConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileConfig{Profiles: map[string]Profile{}}, nil
		}
		return FileConfig{}, err
	}
	if strings.TrimSpace(string(data)) == "" {
		return FileConfig{Profiles: map[string]Profile{}}, nil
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

type diskProfile struct {
	Agent    string `yaml:"agent"`
	Model    string `yaml:"model,omitempty"`
	Thinking string `yaml:"thinking,omitempty"`
	BestFor  string `yaml:"best_for,omitempty"`
	Fallback string `yaml:"fallback,omitempty"`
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

	root := &yaml.Node{Kind: yaml.MappingNode}
	if allow := normalizeIDList(cfg.AllowProfiles); len(allow) > 0 {
		allowNode := &yaml.Node{Kind: yaml.SequenceNode}
		for _, id := range allow {
			allowNode.Content = append(allowNode.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: id})
		}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: "allow_profiles"},
			allowNode,
		)
	}

	if len(cfg.Profiles) > 0 {
		ids := make([]string, 0, len(cfg.Profiles))
		for id := range cfg.Profiles {
			ids = append(ids, id)
		}
		sort.Strings(ids)

		profMap := &yaml.Node{Kind: yaml.MappingNode}
		for _, id := range ids {
			p := cfg.Profiles[id]
			var valNode yaml.Node
			if err := valNode.Encode(diskProfile{
				Agent:    normalizeAgent(p.Agent),
				Model:    strings.TrimSpace(p.Model),
				Thinking: strings.TrimSpace(p.Thinking),
				BestFor:  strings.TrimSpace(p.BestFor),
				Fallback: strings.TrimSpace(p.Fallback),
			}); err != nil {
				return err
			}
			profMap.Content = append(profMap.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Value: id},
				&valNode,
			)
		}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: "profiles"},
			profMap,
		)
	}

	out, err := yaml.Marshal(root)
	if err != nil {
		return fmt.Errorf("marshal profiles yaml: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".profiles-*.yaml.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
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

	cfg, err := LoadFile(path)
	if err != nil {
		return err
	}
	if cfg.Profiles == nil {
		cfg.Profiles = make(map[string]Profile)
	}
	cfg.Profiles[p.ID] = p
	return SaveFile(path, cfg)
}

// RemoveProfile deletes a named profile from the YAML file at path.
func RemoveProfile(path string, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "profile id must not be empty")
	}
	cfg, err := LoadFile(path)
	if err != nil {
		return err
	}
	delete(cfg.Profiles, id)
	return SaveFile(path, cfg)
}

// SetAllowProfiles updates the allow_profiles narrowing list in the YAML file
// at path (typically `<repo>/.open-swarm/profiles.yaml`).
func SetAllowProfiles(path string, allow []string) error {
	cfg, err := LoadFile(path)
	if err != nil {
		return err
	}
	cfg.AllowProfiles = normalizeIDList(allow)
	return SaveFile(path, cfg)
}
