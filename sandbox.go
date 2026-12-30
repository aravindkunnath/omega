package main

// Every plugin runs inside a sandbox, and so does every process it starts:
// Seatbelt on macOS, bubblewrap on Linux and WSL (bwrap.go). Nothing is
// allowed unless listed. A plugin asks for more in the "sandbox" field of its
// manifest, which you are shown when you add or trust it. --unsafe turns all of
// this off.

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// Grants is what a plugin asks for beyond the defaults.
type Grants struct {
	Network bool `json:"network,omitempty"`
	// "none", "read" or "write". The default is "read", or "none" for a plugin
	// with network, so what can read your files cannot send them anywhere.
	Project string `json:"project,omitempty"`
	// Files and folders under ~/.omega it may write.
	State []string `json:"state,omitempty"`
	// Other files and folders it may read. "~/" is your home folder.
	Read []string `json:"read,omitempty"`
}

func (g Grants) project() string {
	if g.Project != "" {
		return g.Project
	}
	if g.Network {
		return "none"
	}
	return "read"
}

func (g Grants) String() string {
	s := "project files: " + g.project()
	if g.Network {
		s += ", network"
	}
	if len(g.State) > 0 {
		s += fmt.Sprintf(", writes in ~/.omega: %q", g.State)
	}
	if len(g.Read) > 0 {
		s += fmt.Sprintf(", also reads: %q", g.Read)
	}
	return s
}

// Sandbox is what all plugins of a run share. A nil one confines nothing.
type Sandbox struct {
	home, project, plugins, omega string // real paths
	// Where Apple's own tools are. Those in /usr/bin only find them, and
	// complain in a sandbox.
	devTools string
	bwrap    string // the bubblewrap program, on Linux
	wsl      bool
	also     []string // further folders every plugin with the project may read
}

// box confines the plugins started from here on. It is nil with --unsafe, and
// in tests that are not about the sandbox.
var box *Sandbox

const sandboxExec = "/usr/bin/sandbox-exec"

// newSandbox fails where the rules cannot be enforced, so that nothing runs
// unconfined without your saying so.
func newSandbox(home, project, plugins string) (*Sandbox, error) {
	var bwrap string
	switch runtime.GOOS {
	case "darwin":
		if err := exec.Command(sandboxExec, "-p", "(version 1)(allow default)", "/usr/bin/true").Run(); err != nil {
			return nil, fmt.Errorf("cannot start a sandbox (is omega already inside one?): %w; run with --unsafe to go without one", err)
		}
	case "linux":
		var err error
		if bwrap, err = findBwrap(realPath(project)); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("the sandbox needs macOS, Linux or WSL2; run with --unsafe to go without one")
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	s := &Sandbox{home: realPath(home), project: realPath(project), plugins: realPath(plugins), omega: realPath(self), bwrap: bwrap, wsl: isWSL()}
	if runtime.GOOS != "darwin" {
		// Nothing to look for.
	} else if out, err := exec.Command("/usr/bin/xcode-select", "-p").Output(); err == nil {
		s.devTools = filepath.Join(strings.TrimSpace(string(out)), "usr/bin")
	}
	if within(s.home, s.project) {
		return nil, fmt.Errorf("plugins could change everything in %s: start omega in a project folder, or run with --unsafe", s.project)
	}
	return s, nil
}

// realPath follows links, as the sandbox checks where a path leads. The end of
// a path need not exist.
func realPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(realPath(parent), filepath.Base(path))
}

// within says whether path is dir or inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// Folders the system and common toolchains are in.
var systemDirs = []string{"/usr", "/bin", "/sbin", "/System", "/Library", "/opt", "/nix", "/run/current-system",
	"/Applications/Xcode.app", "/private/etc", "/private/var/db", "/private/var/select", "/dev"}

// Files in your home folder that tools expect to read.
var homeReads = []string{".gitconfig", ".config/git", "go/pkg/mod", ".rustup"}

// Command wraps args so they run confined. dir is the plugin's folder, temp a
// folder of its own, and more are extra files it may read.
func (s *Sandbox) Command(args []string, g Grants, dir, sdk, state, temp string, more []string) ([]string, error) {
	switch g.project() {
	case "none", "read", "write":
	default:
		return nil, fmt.Errorf(`sandbox project must be "none", "read" or "write", not %q`, g.Project)
	}
	state = realPath(state)
	expand := func(path string) string {
		if rest, ok := strings.CutPrefix(path, "~/"); ok {
			path = filepath.Join(s.home, rest)
		}
		return realPath(path)
	}
	var extra []string
	for _, p := range append(slices.Clone(g.Read), more...) {
		p = expand(p)
		if within(s.home, p) {
			return nil, fmt.Errorf("sandbox read %q covers your whole home folder", p)
		}
		extra = append(extra, p)
	}
	var kept []string // what it may write under ~/.omega
	for _, name := range g.State {
		p := realPath(filepath.Join(state, name))
		// What decides which code runs, and what omega keeps about you.
		if !filepath.IsLocal(name) || p == state || slices.Contains([]string{"plugins", "sdk", "sessions",
			"settings.json", "trusted.json", "projects.json", "installed.json"}, strings.Split(filepath.ToSlash(filepath.Clean(name)), "/")[0]) {
			return nil, fmt.Errorf("sandbox state %q is not allowed", name)
		}
		kept = append(kept, p)
	}

	// What it may read.
	reads := []string{realPath(dir), s.plugins, realPath(temp)}
	if sdk != "" {
		reads = append(reads, realPath(sdk))
	}
	// Tools on your PATH that live in your home folder, such as ~/.cargo/bin.
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
		// Windows programs cannot run in the sandbox.
		if !filepath.IsAbs(p) || (s.wsl && within(p, "/mnt")) {
			continue
		}
		p = realPath(p)
		if parent := filepath.Dir(p); filepath.Base(p) == "bin" && !within(s.home, parent) {
			// ~/.local/share holds keyrings and other apps' data.
			if parent == filepath.Join(s.home, ".local") {
				reads = append(reads, filepath.Join(parent, "lib"))
			} else {
				p = parent // a toolchain also needs what is beside bin
			}
		}
		if !within(s.home, p) && !within(s.project, p) {
			reads = append(reads, p)
		}
	}
	for _, p := range homeReads {
		reads = append(reads, filepath.Join(s.home, p))
	}
	reads = append(reads, extra...)
	if g.project() != "none" {
		reads = append(append(reads, s.project), s.also...)
	}
	if s.bwrap != "" {
		writes := kept
		if g.project() == "write" {
			writes = append(writes, s.project)
		}
		return s.bwrapCommand(args, g, reads, writes, realPath(temp))
	}

	var bad error
	quote := func(path string) string {
		if strings.ContainsAny(path, "\"\n\\") {
			bad = fmt.Errorf("the sandbox cannot name the path %q", path)
		}
		return `"` + path + `"`
	}
	var b strings.Builder
	rule := func(verb, kind string, paths ...string) {
		if len(paths) == 0 {
			return
		}
		b.WriteString("(" + verb + " " + kind)
		for _, p := range paths {
			b.WriteString(" (subpath " + quote(p) + ")")
		}
		b.WriteString(")\n")
	}

	b.WriteString(`(version 1)
(deny default)
(allow process-fork process-exec)
(allow signal (target same-sandbox))
(allow process-info* (target same-sandbox))
(allow sysctl-read)
(allow file-read-metadata)
(allow pseudo-tty)
(allow ipc-posix-sem)
(allow file-ioctl (subpath "/dev"))
(allow file-read* (literal "/"))
(allow file-write* (literal "/dev/null") (literal "/dev/tty") (regex #"^/dev/ttys[0-9]+$") (literal "/dev/ptmx"))
`)
	rule("allow", "file-read*", append(slices.Clone(systemDirs), reads...)...)
	b.WriteString("(allow file-read* (literal " + quote(s.omega) + "))\n")

	writes := []string{realPath(temp)}
	if g.project() == "write" {
		writes = append(writes, s.project)
	}
	rule("allow", "file-read*", kept...)
	rule("allow", "file-write*", append(writes, kept...)...)

	// Credentials beside toolchains.
	b.WriteString("(deny file-read* file-write* (subpath " + quote(filepath.Join(s.home, ".cargo/credentials.toml")) + "))\n")
	// Later rules win. Nothing here may be changed, even inside the project,
	// as it would later run outside the sandbox or widen it.
	rule("deny", "file-write*", s.plugins, realPath(dir), s.omega)
	if sdk != "" {
		rule("deny", "file-write*", realPath(sdk))
	}
	inProject := "^" + regexp.QuoteMeta(s.project) + "(/.*)?/"
	quote(s.project)
	for _, pattern := range []string{
		`\.git/(.*/)?(hooks(/|$)|config(\.worktree)?$)`,
		`\.(omega|claude)(/|$)`,
	} {
		b.WriteString(`(deny file-write* (regex #"` + inProject + pattern + `"))` + "\n")
	}
	// Renaming .git away, changing it and renaming it back would pass the above.
	b.WriteString(`(deny file-write-unlink (regex #"` + inProject + `\.git$"))` + "\n")

	if g.Network {
		b.WriteString(`(allow network*)
(allow system-socket)
(allow mach-lookup
  (global-name "com.apple.mDNSResponder")
  (global-name "com.apple.system.opendirectoryd.libinfo")
  (global-name "com.apple.SystemConfiguration.DNSConfiguration")
  (global-name "com.apple.SystemConfiguration.configd")
  (global-name "com.apple.trustd")
  (global-name "com.apple.trustd.agent")
  (global-name "com.apple.TrustEvaluationAgent")
  (global-name "com.apple.networkd"))
(allow file-read* (literal "/private/var/run/resolv.conf"))
`)
	}
	return append([]string{sandboxExec, "-p", b.String()}, args...), bad
}

// path puts Apple's tools just ahead of /usr/bin in PATH, behind your own.
func (s *Sandbox) path() string {
	dirs := filepath.SplitList(os.Getenv("PATH"))
	if s.bwrap != "" {
		for i, d := range dirs {
			if filepath.IsAbs(d) {
				dirs[i] = realPath(d)
			}
		}
	}
	if i := slices.Index(dirs, "/usr/bin"); i >= 0 && s.devTools != "" {
		dirs = slices.Insert(dirs, i, s.devTools)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// program is the one to run for name, going by that PATH.
func (s *Sandbox) program(name string) string {
	if strings.Contains(name, "/") {
		return name
	}
	for _, dir := range filepath.SplitList(s.path()) {
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return p
		}
	}
	return name
}

// sandboxEnv points tools' temporary files and caches into temp.
func sandboxEnv(temp string) []string {
	cache := filepath.Join(temp, "cache")
	return []string{"TMPDIR=" + temp, "XDG_CACHE_HOME=" + cache, "GOCACHE=" + filepath.Join(cache, "go-build"),
		"npm_config_cache=" + filepath.Join(cache, "npm")}
}
