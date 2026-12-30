package main

// settings.json files. Later ones win:
//
//	~/.omega/settings.json        yours, for every folder
//	.omega/settings.json          the project's, shared
//	.omega/settings.local.json    the project's, yours only
//
// Environment variables beat all three, and flags beat those.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type Settings struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Effort   string `json:"effort"`
	MaxSteps int    `json:"maxSteps"`
	Plain    bool   `json:"plain"`
	// Dollars one prompt may cost. A project can only lower it.
	Budget float64 `json:"budget"`

	// Only read from your own file. A project folder may come from someone
	// else, and these could send your API key elsewhere or run their code.
	Env     map[string]string `json:"env"`
	Headers map[string]string `json:"headers"`
	Plugins string            `json:"plugins"`
	System  string            `json:"system"`
}

func readSettings(path string) (s Settings, found bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, false, nil
	}
	if err != nil {
		return s, false, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields() // so a misspelled key does not pass silently
	if err := d.Decode(&s); err != nil {
		return s, false, fmt.Errorf("%s: %w", path, err)
	}
	if _, err := d.Token(); err != io.EOF {
		return s, false, fmt.Errorf("%s: text after the closing brace", path)
	}
	return s, true, nil
}

// loadSettings merges the three files. An empty home skips your own file.
func loadSettings(home, cwd string, warn func(string)) (Settings, error) {
	var all Settings
	userDir := ""
	if home != "" {
		userDir = filepath.Join(home, ".omega")
		u, _, err := readSettings(filepath.Join(userDir, "settings.json"))
		if err != nil {
			return all, err
		}
		all = u
		// Relative paths start from the folder the file is in.
		for _, p := range []*string{&all.Plugins, &all.System} {
			if rest, ok := strings.CutPrefix(*p, "~/"); ok {
				*p = filepath.Join(home, rest)
			} else if *p != "" && !filepath.IsAbs(*p) {
				*p = filepath.Join(userDir, *p)
			}
		}
	}
	projectDir := filepath.Join(cwd, ".omega")
	if sameDir(userDir, projectDir) { // started from your home folder
		return all, nil
	}
	for _, name := range []string{"settings.json", "settings.local.json"} {
		path := filepath.Join(projectDir, name)
		s, found, err := readSettings(path)
		if err != nil {
			return all, err
		}
		if !found {
			continue
		}
		if s.Env != nil || s.Headers != nil || s.Plugins != "" || s.System != "" {
			warn(path + ": ignored env, headers, plugins and system, which only work in ~/.omega/settings.json")
		}
		// A model belongs to its provider, so changing provider drops it.
		if s.Provider != "" && s.Provider != all.Provider {
			all.Provider, all.Model = s.Provider, ""
		}
		if s.Model != "" {
			all.Model = s.Model
		}
		if s.Effort != "" {
			all.Effort = s.Effort
		}
		if s.MaxSteps > 0 {
			all.MaxSteps = s.MaxSteps
		}
		all.Plain = all.Plain || s.Plain
		if s.Budget > 0 && (all.Budget <= 0 || s.Budget < all.Budget) {
			all.Budget = s.Budget
		}
	}
	return all, nil
}

func sameDir(a, b string) bool {
	x, errX := os.Stat(a)
	y, errY := os.Stat(b)
	return errX == nil && errY == nil && os.SameFile(x, y)
}
