package main

// The sandbox on Linux and WSL2: bubblewrap gives a plugin its own namespaces
// and a filesystem holding only what it may see. It protects by mounting, so
// unlike Seatbelt it cannot refuse a name that does not exist yet: see
// protected.

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// System folders. /run and /var are left out: they hold the sockets of your
// session and of daemons.
var linuxDirs = []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32",
	"/etc", "/opt", "/nix", "/run/current-system"}

// Namespaces of its own for everything, no terminal to type into, and nothing
// outliving omega.
var bwrapBase = []string{"--unshare-all", "--new-session", "--die-with-parent"}

// findBwrap returns a bubblewrap that can start a sandbox here.
func findBwrap(project string) (string, error) {
	const unsafe = "; or run with --unsafe to go without a sandbox"
	path, err := exec.LookPath("bwrap")
	if err != nil || !filepath.IsAbs(path) || (project != "" && within(realPath(path), project)) {
		return "", errors.New("the sandbox needs bubblewrap: install the bubblewrap package" + unsafe)
	}
	args := append(slices.Clone(bwrapBase), "--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "true")
	if out, err := exec.Command(path, args...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("cannot start a sandbox: %w: %s\nit needs unprivileged user namespaces (WSL1 has none; "+
			"Ubuntu 24.04 limits them with AppArmor)%s", err, strings.TrimSpace(string(out)), unsafe)
	}
	return path, nil
}

func isWSL() bool {
	b, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	return strings.Contains(strings.ToLower(string(b)), "microsoft")
}

// bwrapCommand wraps args. reads and writes are real paths.
func (s *Sandbox) bwrapCommand(args []string, g Grants, reads, writes []string, temp string) ([]string, error) {
	writable := g.project() == "write"
	var guard []string
	if writable {
		// Another spelling of a name would get past what is mounted on it.
		if caseInsensitive(s.project) {
			return nil, fmt.Errorf("the sandbox cannot protect %s, where names ignore case (a Windows drive?): "+
				"move the project to the Linux filesystem, or run with --unsafe", s.project)
		}
		var err error
		if guard, err = s.protected(reads[:2]); err != nil {
			return nil, err
		}
	}
	// State that is not there cannot be mounted, nor made from inside. A name
	// with an extension is a file.
	for _, p := range writes {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if filepath.Ext(p) == "" {
			if err := os.MkdirAll(p, 0o700); err != nil {
				return nil, err
			}
		} else if err := writeFile(p, nil); err != nil {
			return nil, err
		}
	}

	out := append([]string{s.bwrap}, bwrapBase...)
	add := func(a ...string) { out = append(out, a...) }
	if g.Network {
		add("--share-net")
	}
	add("--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp")
	mounts := map[string]string{} // path -> how it is mounted
	for _, dir := range linuxDirs {
		if target, err := os.Readlink(dir); err == nil && dir != "/run/current-system" {
			add("--symlink", target, dir)
		} else {
			mounts[dir] = "--ro-bind-try"
		}
	}
	for _, p := range append(slices.Clone(reads), s.omega) {
		mounts[p] = "--ro-bind-try"
	}
	if g.Network { // often a link to a file in /run or /mnt/wsl
		mounts[realPath("/etc/resolv.conf")] = "--ro-bind-try"
	}
	for _, p := range append(slices.Clone(writes), temp) {
		mounts[p] = "--bind"
	}
	// In order, so that a folder is mounted before what is inside it.
	for _, p := range slices.Sorted(maps.Keys(mounts)) {
		add(mounts[p], p, p)
	}
	// A folder above a protected path could be renamed away, and remade, unless
	// it is a mount itself.
	pinned := map[string]bool{}
	for _, p := range guard {
		for dir := filepath.Dir(p); dir != s.project && within(dir, s.project); dir = filepath.Dir(dir) {
			pinned[dir] = true
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(pinned)) {
		if _, err := os.Stat(dir); err == nil {
			add("--bind", dir, dir)
		}
	}
	for _, p := range guard {
		if _, err := os.Stat(p); err == nil {
			add("--ro-bind", p, p)
		} else { // an empty folder that cannot be written, in its place
			add("--tmpfs", p, "--remount-ro", p)
		}
	}
	// Credentials beside toolchains.
	for _, name := range []string{".cargo/credentials.toml", ".cargo/credentials"} {
		if p := filepath.Join(s.home, name); exists(p) {
			add("--ro-bind", "/dev/null", realPath(p))
		}
	}
	// What was made only to mount on must not look writable.
	add("--remount-ro", "/tmp", "--remount-ro", "/")
	cwd := s.project
	if g.project() == "none" {
		cwd = temp
	}
	add("--chdir", cwd, "--")
	return append(out, args...), nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// protected lists what must not change inside a writable project, as it would
// later run outside the sandbox or widen it. own are folders of plugins. Where
// one of the project's own .git, .omega and .claude is missing, bubblewrap
// leaves an empty folder for it. Deeper ones are protected only if they are
// there when the plugin starts.
func (s *Sandbox) protected(own []string) ([]string, error) {
	var guard []string
	for _, p := range append(slices.Clone(own), s.omega) {
		if within(p, s.project) {
			guard = append(guard, p)
		}
	}
	// A link could be replaced with something else.
	for _, name := range []string{".git", ".git/config", ".git/hooks", ".omega", ".claude"} {
		p := filepath.Join(s.project, name)
		if info, err := os.Lstat(p); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("the sandbox cannot protect %s, which is a link: run with --unsafe", p)
		}
	}
	for _, name := range []string{".omega", ".claude"} {
		guard = append(guard, filepath.Join(s.project, name))
	}
	if !exists(filepath.Join(s.project, ".git")) {
		guard = append(guard, filepath.Join(s.project, ".git"))
	}
	err := filepath.WalkDir(s.project, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		parent := filepath.Dir(path)
		inGit := strings.Contains(strings.TrimPrefix(parent, s.project)+"/", "/.git/")
		switch name := d.Name(); {
		case d.Type()&fs.ModeSymlink != 0:
		case name == ".omega" || name == ".claude":
			guard = append(guard, path)
			if d.IsDir() {
				return fs.SkipDir
			}
		case name == ".git" && !d.IsDir(): // points to the real one
			guard = append(guard, path)
		case name == ".git":
			// Its hooks and config, made if missing.
			guard = append(guard, filepath.Join(path, "hooks"))
			if p := filepath.Join(path, "config"); exists(p) {
				guard = append(guard, p)
			}
		// Elsewhere in .git these are names of branches.
		case (strings.Contains(path, "/.git/modules/") || strings.Contains(path, "/.git/worktrees/")) && (name == "config" && !d.IsDir() || name == "config.worktree" || name == "hooks" && d.IsDir()):
			guard = append(guard, path) // also of submodules and worktrees
			if d.IsDir() {
				return fs.SkipDir
			}
		case d.IsDir() && (name == "node_modules" || inGit && name == "objects"):
			return fs.SkipDir
		}
		return nil
	})
	slices.Sort(guard)
	return slices.Compact(guard), err
}

// caseInsensitive says whether dir is also found under its name in other case.
func caseInsensitive(dir string) bool {
	for ; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		name := filepath.Base(dir)
		other := strings.Map(func(r rune) rune {
			if unicode.IsUpper(r) {
				return unicode.ToLower(r)
			}
			return unicode.ToUpper(r)
		}, name)
		if other == name {
			continue // no letters to tell by
		}
		a, errA := os.Stat(dir)
		b, errB := os.Stat(filepath.Join(filepath.Dir(dir), other))
		return errA == nil && errB == nil && os.SameFile(a, b)
	}
	return false
}
