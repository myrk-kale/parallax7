// Package preset manages built-in and user-defined extension presets.
package preset

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/myrk-kale/parallax7/internal/builtin"
)

// Version is the preset file schema version.
const Version = 1

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Preset is a named bundle of built-in extension activations.
type Preset struct {
	Version     int                  `json:"version"`
	Name        string               `json:"name"`
	Description string               `json:"description,omitempty"`
	Port        *int                 `json:"port,omitempty"`
	Extensions  []builtin.Activation `json:"extensions"`
	BuiltIn     bool                 `json:"-"`
}

func builtIns() map[string]Preset {
	return map[string]Preset{
		"safe": {
			Version:     Version,
			Name:        "safe",
			Description: "Block secrets/credentials and trigger conversation compaction at 250k tokens.",
			Extensions: []builtin.Activation{
				{Name: "secrets", Params: map[string]any{"action": "block"}},
				{Name: "compact", Params: map[string]any{"max_tokens": 250000}},
			},
			BuiltIn: true,
		},
		"lean": {
			Version:     Version,
			Name:        "lean",
			Description: "Prune duplicate history/large logs and trigger compaction at 250k tokens.",
			Extensions: []builtin.Activation{
				{Name: "prune"},
				{Name: "compact", Params: map[string]any{"max_tokens": 250000}},
			},
			BuiltIn: true,
		},
		"dev": {
			Version:     Version,
			Name:        "dev",
			Description: "Secrets guard + prompt pruning + 250k compaction.",
			Extensions: []builtin.Activation{
				{Name: "secrets", Params: map[string]any{"action": "block"}},
				{Name: "prune"},
				{Name: "compact", Params: map[string]any{"max_tokens": 250000}},
			},
			BuiltIn: true,
		},
		"test-mock": {
			Version:     Version,
			Name:        "test-mock",
			Description: "Deterministic local mock responses and SSE streams without spending tokens.",
			Extensions: []builtin.Activation{
				{Name: "mock"},
			},
			BuiltIn: true,
		},
	}
}

// Dir returns the directory where user presets are stored.
func Dir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("PARALLAX7_PRESETS_DIR")); env != "" {
		return env, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "parallax7", "presets"), nil
}

// ValidName reports whether name is a safe preset identifier.
func ValidName(name string) bool {
	return namePattern.MatchString(name)
}

// Load resolves a preset by name (user directory first, then built-in presets)
// or from an explicit JSON file path.
func Load(name string) (*Preset, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("preset name must not be empty")
	}
	if strings.HasSuffix(name, ".json") || strings.ContainsRune(name, filepath.Separator) || strings.ContainsRune(name, '/') {
		return loadFile(name)
	}
	if !ValidName(name) {
		return nil, fmt.Errorf("invalid preset name %q", name)
	}
	if dir, err := Dir(); err == nil {
		path := filepath.Join(dir, name+".json")
		if _, statErr := os.Stat(path); statErr == nil {
			p, err := loadFile(path)
			if err != nil {
				return nil, err
			}
			if p.Name == "" {
				p.Name = name
			}
			return p, nil
		}
	}
	if b, ok := builtIns()[name]; ok {
		return &b, nil
	}
	return nil, fmt.Errorf("unknown preset %q", name)
}

func loadFile(path string) (*Preset, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read preset %q: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p Preset
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("decode preset %q: %w", path, err)
	}
	if p.Version != Version {
		return nil, fmt.Errorf("preset %q: version must be %d", path, Version)
	}
	if p.Port != nil && (*p.Port < 0 || *p.Port > 65535) {
		return nil, fmt.Errorf("preset %q: port must be between 0 and 65535", path)
	}
	if len(p.Extensions) == 0 {
		return nil, fmt.Errorf("preset %q: extensions must not be empty", path)
	}
	return &p, nil
}

// List returns all available presets (user presets shadow built-in ones of the same name).
func List() ([]Preset, error) {
	all := builtIns()
	if dir, err := Dir(); err == nil {
		entries, readErr := os.ReadDir(dir)
		if readErr != nil && !os.IsNotExist(readErr) {
			return nil, readErr
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			p, err := loadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			if p.Name == "" {
				p.Name = strings.TrimSuffix(e.Name(), ".json")
			}
			p.BuiltIn = false
			all[p.Name] = *p
		}
	}
	names := slices.Sorted(maps.Keys(all))
	out := make([]Preset, 0, len(names))
	for _, n := range names {
		out = append(out, all[n])
	}
	return out, nil
}

// Save validates p and writes it atomically to the user preset directory.
func Save(p Preset, force bool, validRoutes map[string]bool) (string, error) {
	if !ValidName(p.Name) {
		return "", fmt.Errorf("invalid preset name %q (use letters, digits, '.', '_' or '-')", p.Name)
	}
	if p.Version == 0 {
		p.Version = Version
	}
	if p.Version != Version {
		return "", fmt.Errorf("preset version must be %d", Version)
	}
	if p.Port != nil && (*p.Port < 0 || *p.Port > 65535) {
		return "", errors.New("port must be between 0 and 65535")
	}
	if len(p.Extensions) == 0 {
		return "", errors.New("preset must include at least one extension")
	}
	for _, act := range p.Extensions {
		_, closer, err := builtin.Build(act, validRoutes, builtin.Options{})
		if closer != nil {
			_ = closer()
		}
		if err != nil {
			return "", err
		}
	}
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create presets dir: %w", err)
	}
	target := filepath.Join(dir, p.Name+".json")
	if !force {
		if _, err := os.Stat(target); err == nil {
			return "", fmt.Errorf("preset %q already exists (use --force to overwrite)", p.Name)
		}
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".preset-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return "", err
	}
	return target, nil
}

// Delete removes a user-defined preset by name.
func Delete(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("invalid preset name %q", name)
	}
	dir, err := Dir()
	if err != nil {
		return err
	}
	target := filepath.Join(dir, name+".json")
	if err := os.Remove(target); err != nil {
		if os.IsNotExist(err) {
			if _, ok := builtIns()[name]; ok {
				return fmt.Errorf("preset %q is built-in and cannot be deleted", name)
			}
			return fmt.Errorf("preset %q not found", name)
		}
		return err
	}
	return nil
}

// MergeActivations merges CLI activations on top of preset activations.
// When an extension with the same ID/name already exists in base, its params
// and meta-fields are merged rather than duplicating the extension.
func MergeActivations(base, extra []builtin.Activation) []builtin.Activation {
	out := make([]builtin.Activation, 0, len(base)+len(extra))
	index := map[string]int{}
	cloneAct := func(a builtin.Activation) builtin.Activation {
		c := a
		if a.Routes != nil {
			c.Routes = slices.Clone(a.Routes)
		}
		if a.Params != nil {
			c.Params = maps.Clone(a.Params)
		}
		return c
	}
	keyOf := func(a builtin.Activation) string {
		if a.ID != "" {
			return a.ID
		}
		return a.Name
	}
	for _, a := range base {
		c := cloneAct(a)
		index[keyOf(c)] = len(out)
		out = append(out, c)
	}
	for _, a := range extra {
		k := keyOf(a)
		if idx, exists := index[k]; exists {
			cur := &out[idx]
			if a.Priority != nil {
				cur.Priority = a.Priority
			}
			if a.FailOpen != nil {
				cur.FailOpen = a.FailOpen
			}
			if len(a.Routes) > 0 {
				cur.Routes = slices.Clone(a.Routes)
			}
			if len(a.Params) > 0 {
				if cur.Params == nil {
					cur.Params = map[string]any{}
				}
				maps.Copy(cur.Params, a.Params)
			}
			continue
		}
		c := cloneAct(a)
		index[k] = len(out)
		out = append(out, c)
	}
	return out
}
