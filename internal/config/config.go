package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// FileName is the optional project-level configuration file placed in the module root.
const FileName = ".goscope.json"

// Config defines project-specific rules and architectural dependency boundaries.
//goscope:partial
type Config struct {
	Disable       []string            `json:"disable"`
	Layers        map[string][]string `json:"layers"`
	ForbidImports map[string][]string `json:"forbid_imports"`
}

// Load reads .goscope.json from dir if present. Missing files return an empty Config without error.
// Unknown fields or syntax errors are rejected strictly so typos never silently disable enforcement.
func Load(dir string) (Config, error) {
	path := filepath.Join(dir, FileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Config{}, nil
		}
		return Config{}, fmt.Errorf("read %s: %w", FileName, err)
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("invalid %s: %w", FileName, err)
	}
	return cfg, nil
}
