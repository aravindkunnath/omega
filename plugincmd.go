package main

// "omega plugin add|update|list": plugins shared as git repositories, each with
// a plugin.json at its top. They go in your plugin folder, so nothing is added
// or changed without showing you what will run.

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

const pluginUsage = `usage:
  omega plugin add [-y] <git url>
  omega plugin update [-y] [name]
  omega plugin list
-y answers yes; only use it for code you have read.`

func pluginCommand(args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(pluginUsage)
	}
	verb, yes, rest := args[0], false, []string{}
	for _, a := range args[1:] {
		if a == "-y" || a == "--yes" {
			yes = true
		} else {
			rest = append(rest, a)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	set, err := loadSettings(home, "", func(string) {}) // your own file only
	if err != nil {
		return err
	}
	dir := env("OMEGA_PLUGINS", cmp.Or(set.Plugins, filepath.Join(home, ".omega", "plugins")))
	br := bufio.NewReader(in)
	confirm := func(question string) bool {
		if yes {
			return true
		}
		fmt.Fprint(out, question+" [y/N] ")
		line, _ := br.ReadString('\n')
		answer := strings.ToLower(strings.TrimSpace(line))
		return answer == "y" || answer == "yes"
	}
	switch {
	case verb == "add" && len(rest) == 1:
		return addPlugin(dir, rest[0], out, confirm)
	case verb == "update" && len(rest) <= 1:
		return updatePlugins(dir, rest, out, confirm)
	case verb == "list" && len(rest) == 0:
		dirs, err := pluginFolders(dir)
		if err != nil {
			return err
		}
		for _, d := range dirs {
			from, err := git(d, "remote", "get-url", "origin")
			if !isClone(d) || err != nil {
				from = ""
			}
			fmt.Fprintf(out, "%-16s %s\n", filepath.Base(d), from)
		}
		return nil
	}
	return errors.New(pluginUsage)
}

// git runs git in dir and returns what it printed.
func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// isClone is true for a folder that is a repository itself, not one inside
// another, such as a home folder kept in git.
func isClone(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// readManifest reads a plugin.json and describes what it runs.
func readManifest(b []byte) (m Manifest, about string, err error) {
	if err := json.Unmarshal(b, &m); err != nil {
		return m, "", fmt.Errorf("plugin.json: %w", err)
	}
	if len(m.Command) == 0 && m.URL == "" {
		return m, "", errors.New("plugin.json has no command or url")
	}
	// %q, so the manifest cannot fake lines of the question that follows.
	if m.URL != "" {
		about = fmt.Sprintf("  connects to: %q\n  sends headers: %q\n", m.URL, m.Headers)
	} else {
		about = fmt.Sprintf("  runs: %q\n", m.Command)
	}
	if len(m.Env) > 0 {
		about += fmt.Sprintf("  reads these variables: %q\n", m.Env)
	}
	if m.URL == "" {
		about += fmt.Sprintf("  in the sandbox: %s\n", m.Sandbox)
	}
	if m.FailClosed {
		about += "  is a guard: if it fails, tool calls are blocked\n"
	}
	return m, about, nil
}

func addPlugin(dir, source string, out io.Writer, confirm func(string) bool) error {
	if strings.HasPrefix(source, "-") {
		return errors.New("not a git url: " + source)
	}
	// A local path must still work from the temporary folder.
	if _, err := os.Stat(source); err == nil {
		if source, err = filepath.Abs(source); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".adding-*") // beside dir, so it is not loaded
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	clone := filepath.Join(tmp, "clone")
	if _, err := git(tmp, "clone", "--quiet", "--", source, clone); err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(clone, "plugin.json"))
	if err != nil {
		return errors.New("that repository has no plugin.json at its top")
	}
	m, about, err := readManifest(b)
	if err != nil {
		return err
	}
	name := cmp.Or(m.Name, strings.TrimSuffix(path.Base(filepath.ToSlash(strings.TrimRight(source, "/"))), ".git"))
	if !validTool.MatchString(name) {
		return fmt.Errorf("invalid plugin name %q", name)
	}
	target := filepath.Join(dir, name)
	others, err := pluginFolders(dir)
	if err != nil {
		return err
	}
	_, standardName := standard.ReadDir("plugins/" + name)
	taken := standardName == nil
	for _, other := range others {
		if b, err := os.ReadFile(filepath.Join(other, "plugin.json")); err == nil {
			var o Manifest
			taken = taken || json.Unmarshal(b, &o) == nil && cmp.Or(o.Name, filepath.Base(other)) == name
		}
	}
	if _, err := os.Lstat(target); err == nil || taken {
		return fmt.Errorf("a plugin or folder named %q is already there (omega plugin update %s?)", name, name)
	}
	fmt.Fprintf(out, "plugin %q\n%sIts code is in %s if you want to read it first.\n", name, about, clone)
	if !confirm("Install it, with the access above?") {
		return errors.New("not installed")
	}
	if err := os.Rename(clone, target); err != nil {
		return err
	}
	fmt.Fprintf(out, "installed %s. In omega, /reload picks it up.\n", target)
	return nil
}

// updatePlugins fast-forwards the plugins that were cloned, or the one named.
func updatePlugins(dir string, names []string, out io.Writer, confirm func(string) bool) error {
	dirs, err := pluginFolders(dir)
	if err != nil {
		return err
	}
	if len(names) == 1 {
		if !validTool.MatchString(names[0]) || !isClone(filepath.Join(dir, names[0])) {
			return fmt.Errorf("%q was not installed from git", names[0])
		}
		dirs = []string{filepath.Join(dir, names[0])}
	}
	var failed []error
	for _, d := range dirs {
		if !isClone(d) {
			continue
		}
		if err := updatePlugin(d, out, confirm); err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", filepath.Base(d), err))
		}
	}
	return errors.Join(failed...)
}

func updatePlugin(d string, out io.Writer, confirm func(string) bool) error {
	name := filepath.Base(d)
	if _, err := git(d, "fetch", "--quiet"); err != nil {
		return err
	}
	// The commit asked about is the one merged, whatever arrives meanwhile.
	next, err := git(d, "rev-parse", "@{upstream}")
	if err != nil {
		return err
	}
	changes, err := git(d, "diff", "--stat", "HEAD..."+next)
	if err != nil {
		return err
	}
	if changes == "" {
		fmt.Fprintf(out, "%s is up to date\n", name)
		return nil
	}
	b, err := git(d, "show", next+":plugin.json")
	if err != nil {
		return errors.New("the new version has no plugin.json")
	}
	_, about, err := readManifest([]byte(b))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%s has changes:\n%s\n%sTo read them: git -C %q diff HEAD...%s\n", name, clean(changes), about, d, next)
	if !confirm("Update it?") {
		fmt.Fprintf(out, "%s left as it was\n", name)
		return nil
	}
	if _, err := git(d, "merge", "--quiet", "--ff-only", next); err != nil {
		return err
	}
	fmt.Fprintf(out, "updated %s\n", name)
	return nil
}
