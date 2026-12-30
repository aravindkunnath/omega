package main

// Plugins come from two folders:
//
//	~/.omega/plugins     the standard ones and yours (-plugins moves it)
//	.omega/plugins       the project's, only once you trust them
//
// A project can add plugins but never replace one. It may come from someone
// else, so each of its plugins is trusted by a hash of its files, kept in
// ~/.omega/trusted.json and asked for again when they change.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// maxAddedPriority keeps added plugins ahead of permissions (1000) in hook
// order, so it still checks the final input.
const maxAddedPriority = 999

// pluginRoot is a folder of plugins added to the main one.
type pluginRoot struct {
	dir       string
	trustFile string // if set, only plugins trusted in this file are loaded
	strict    bool   // fail, rather than skip, an untrusted guard
}

// addedRoots lists the project's plugin folder. In your home folder it is the
// main one already.
func addedRoots(home, cwd string) []pluginRoot {
	user, project := filepath.Join(home, ".omega"), filepath.Join(cwd, ".omega")
	if sameDir(user, project) {
		return nil
	}
	return []pluginRoot{{dir: filepath.Join(project, "plugins"), trustFile: filepath.Join(user, "trusted.json")}}
}

// pluginFolders are the folders in root that hold a plugin.json.
func pluginFolders(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		if _, err := os.Stat(filepath.Join(dir, "plugin.json")); err == nil {
			dirs = append(dirs, dir)
		}
	}
	return dirs, nil
}

// hashDir identifies everything in a plugin folder. Links are refused, as what
// they point to could change without changing the hash.
func hashDir(dir string) (string, error) {
	if info, err := os.Lstat(dir); err != nil {
		return "", err
	} else if !info.IsDir() {
		return "", fmt.Errorf("%s is a link, not a folder", dir)
	}
	sum := sha256.New()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == ".DS_Store" {
			return err
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is a link or special file", path)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		content := sha256.New()
		if _, err := io.Copy(content, f); err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		fmt.Fprintf(sum, "%q %x\n", filepath.ToSlash(rel), content.Sum(nil))
		return nil
	})
	return hex.EncodeToString(sum.Sum(nil)), err
}

// readTrust returns the trusted hash of each plugin folder.
func readTrust(path string) (map[string]string, error) {
	trust := map[string]string{}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return trust, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &trust)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return trust, nil
}

func saveTrust(path, dir, hash string) error {
	trust, err := readTrust(path)
	if err != nil {
		return err
	}
	trust[dir] = hash
	b, err := json.MarshalIndent(trust, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// reviewPlugins asks about each project plugin that is new or has changed.
// Anything but "y" leaves it untrusted.
func reviewPlugins(root pluginRoot, in *bufio.Reader, out io.Writer) error {
	dirs, err := pluginFolders(root.dir)
	if err != nil || len(dirs) == 0 {
		return err
	}
	trust, err := readTrust(root.trustFile)
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		hash, err := hashDir(dir)
		if err != nil || trust[dir] == hash {
			continue // loading it reports the error
		}
		var m Manifest
		b, err := os.ReadFile(filepath.Join(dir, "plugin.json"))
		if err != nil || json.Unmarshal(b, &m) != nil {
			continue
		}
		// %q, so the manifest cannot fake lines of this question.
		fmt.Fprintf(out, "\nThis project has a new or changed plugin: %q\n  runs: %q\n", dir, m.Command)
		if m.URL != "" {
			fmt.Fprintf(out, "  connects to: %q\n", m.URL)
			if len(m.Headers) > 0 {
				fmt.Fprintf(out, "  sends headers: %q\n", m.Headers)
			}
		}
		if len(m.Env) > 0 {
			fmt.Fprintf(out, "  reads these variables: %q\n", m.Env)
		}
		if m.URL == "" {
			fmt.Fprintf(out, "  in the sandbox: %s\n", m.Sandbox)
		}
		fmt.Fprint(out, "  Trust it, with the access above? [y/N] ")
		line, _ := in.ReadString('\n')
		if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
			continue
		}
		// The hash from before the question: a change made since then asks again.
		if err := saveTrust(root.trustFile, dir, hash); err != nil {
			return err
		}
	}
	return nil
}

// sdkDir is where Python plugins find omega_plugin, wherever they are: beside
// the plugin folder, or else the copy in ~/.omega.
func sdkDir(plugins string) string {
	dir := filepath.Join(plugins, "..", "sdk")
	if _, err := os.Stat(dir); err != nil {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, ".omega", "sdk")
	}
	return dir
}
