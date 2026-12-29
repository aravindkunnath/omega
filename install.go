package main

// The standard plugins and the Python helper are built into the binary and
// written to ~/.omega, where you can read and change them. An update replaces
// only the files you have not changed.

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

//go:embed plugins sdk prices.json
var standard embed.FS

// install brings the files under top ("plugins" or "sdk") in dir up to date.
// dir/installed.json records what omega last wrote or offered for each file, so
// that your changes can be told apart from an older version of omega's.
func install(dir, top string, warn func(string)) error {
	record := filepath.Join(dir, "installed.json")
	seen := map[string]string{}
	if b, err := os.ReadFile(record); err == nil {
		if err := json.Unmarshal(b, &seen); err != nil {
			return fmt.Errorf("%s: %w", record, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	changed := false
	err := fs.WalkDir(standard, top, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		if d.IsDir() {
			// A plugin you linked from elsewhere is left alone.
			if info, err := os.Lstat(target); err == nil && path.Dir(name) == "plugins" && info.Mode()&fs.ModeSymlink != 0 {
				return fs.SkipDir
			}
			return nil
		}
		content, err := standard.ReadFile(name)
		if err != nil {
			return err
		}
		sum := hash(content)
		current, err := os.ReadFile(target)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			err = writeFile(target, content)
		case err != nil:
		case bytes.Equal(current, content):
		case hash(current) == seen[name]:
			err = writeFile(target, content)
		case seen[name] != sum: // changed by you, and omega's has moved on
			warn("kept your version of " + target + ", which differs from this omega's")
		}
		if seen[name] != sum {
			seen[name], changed = sum, true
		}
		return err
	})
	if err != nil {
		return err
	}
	// Drop files this version no longer has, unless you changed them.
	for name, sum := range seen {
		if _, err := fs.Stat(standard, name); err == nil || !strings.HasPrefix(name, top+"/") {
			continue
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		if current, err := os.ReadFile(target); err == nil && hash(current) == sum {
			if err := os.Remove(target); err != nil {
				return err
			}
		}
		delete(seen, name)
		changed = true
	}
	if !changed {
		return nil
	}
	b, err := json.MarshalIndent(seen, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(record, b)
}

func hash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// writeFile replaces a file in one step, so a second omega starting at the
// same time never reads half of it.
func writeFile(target string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(target), ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // does nothing once renamed
	_, err = f.Write(content)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), target)
}

// sessionDir keeps each project's sessions apart, so /resume lists only those
// of the folder you are in.
func sessionDir(state, cwd string) string {
	return filepath.Join(state, "sessions", filepath.Base(cwd)+"-"+hash([]byte(cwd))[:8])
}
