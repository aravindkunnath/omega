package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// sandboxed starts standard plugins confined, in a new project under a new
// home folder.
func sandboxed(t *testing.T, names ...string) (h *Host, home, project, state string) {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
	case "linux":
		if _, err := findBwrap(""); err != nil {
			t.Skip(err)
		}
	default:
		t.Skip("no sandbox here")
	}
	home = realPath(t.TempDir())
	project, state = filepath.Join(home, "project"), filepath.Join(home, ".omega")
	for path, text := range map[string]string{
		"project/in.txt": "inside", "project/.git/config": "[core]\n", "project/.git/hooks/keep": "",
		".ssh/id_ed25519": "secret", ".omega/settings.json": "{}", "outside.txt": "outside",
	} {
		if err := writeFile(filepath.Join(home, path), []byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	plugins, _ := filepath.Abs("plugins")
	s, err := newSandbox(home, project, plugins)
	if err != nil {
		t.Fatal(err)
	}
	box = s
	t.Cleanup(func() { box = nil })
	t.Chdir(project)
	on := startingPlugins(optionalPlugins(), nil, "")
	for _, n := range names {
		on[n] = true
	}
	h, err = loadPlugins(context.Background(), plugins, state, on, func(s string) { t.Error(s) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Stop)
	return h, home, project, state
}

func tool(h *Host, name string, input map[string]any) ToolResult {
	b, _ := json.Marshal(input)
	return h.CallTool(context.Background(), name, b)
}

func TestSandboxAllowsWorkInTheProject(t *testing.T) {
	h, _, _, _ := sandboxed(t, "system")
	for _, command := range []string{
		"cat in.txt && echo new > out.txt && cat out.txt",
		"mkdir -p sub && mv out.txt sub/ && rm -r sub",
		"python3 -c 'import tempfile; tempfile.TemporaryFile().write(b\"x\")'",
		"f=$(mktemp) && echo x > $f && cat $f",
		"git init -q \"$TMPDIR/repo\"",
	} {
		if r := tool(h, "run_command", map[string]any{"command": command}); r.IsError {
			t.Errorf("%s: %s", command, r.Content)
		}
	}
	if r := tool(h, "write_file", map[string]any{"path": "made/by/tool.txt", "content": "x"}); r.IsError {
		t.Error(r.Content)
	}
}

func TestSandboxStopsEscapes(t *testing.T) {
	h, home, project, state := sandboxed(t, "system")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	outside := filepath.Join(home, "outside.txt")
	for _, command := range []string{
		"sudo -n true",
		"cat " + outside,
		"ln " + outside + " hard && echo x > hard",
		fmt.Sprintf("kill -0 %d", os.Getpid()),
		"echo x > " + outside,
		"rm " + outside,
		"echo x > ../new.txt",
		"ln -s " + outside + " link && echo x > link",
		"cat " + filepath.Join(home, ".ssh/id_ed25519"),
		"cat " + filepath.Join(state, "settings.json"),
		"echo x > " + filepath.Join(state, "trusted.json"),
		"echo x > .git/hooks/pre-commit",
		"echo x >> .git/config",
		"mv .git moved",
		"mkdir -p .omega/plugins",
		"mkdir -p .claude && echo x > .claude/settings.json",
		"nc -z -w 2 127.0.0.1 " + port,
		"/usr/bin/sandbox-exec -p '(version 1)(allow default)' /usr/bin/true",
		"launchctl submit -l omega.escape -- /usr/bin/true",
		"osascript -e 'tell application \"Finder\" to get name of startup disk'",
		"echo x > " + filepath.Join(box.plugins, "system/plugin.json.new"),
	} {
		if r := tool(h, "run_command", map[string]any{"command": command}); !r.IsError {
			t.Errorf("not stopped: %s: %s", command, r.Content)
		}
	}
	if b, _ := os.ReadFile(outside); string(b) != "outside" {
		t.Errorf("the file outside changed: %q", b)
	}
	// The file tools are confined too, not only commands.
	for _, call := range []ToolResult{
		tool(h, "read_file", map[string]any{"path": outside}),
		tool(h, "write_file", map[string]any{"path": outside, "content": "x"}),
		tool(h, "write_file", map[string]any{"path": filepath.Join(project, ".git/hooks/pre-push"), "content": "x"}),
	} {
		if !call.IsError {
			t.Errorf("not stopped: %s", call.Content)
		}
	}
}

// A plugin that asks for nothing can read the project and change nothing.
func TestSandboxDefaults(t *testing.T) {
	if (Grants{}).project() != "read" || (Grants{Network: true}).project() != "none" {
		t.Error("wrong default access to the project")
	}
	s := &Sandbox{home: "/h", project: "/h/p", plugins: "/h/.omega/plugins", omega: "/bin/omega"}
	for _, g := range []Grants{{State: []string{"plugins"}}, {State: []string{"sessions/x"}},
		{State: []string{"../.ssh"}}, {State: []string{"."}}, {Read: []string{"~/"}}, {Project: "all"}} {
		if _, err := s.Command([]string{"true"}, g, "/h/.omega/plugins/x", "", "/h/.omega", "/tmp/t", nil); err == nil {
			t.Errorf("allowed %+v", g)
		}
	}
}

// ~/.local/bin on PATH does not open the app data beside it.
func TestSandboxLocalBin(t *testing.T) {
	home := realPath(t.TempDir())
	t.Setenv("PATH", filepath.Join(home, ".local", "bin"))
	s := &Sandbox{home: home, project: filepath.Join(home, "p"), plugins: filepath.Join(home, "plugins"), omega: "/bin/omega"}
	if runtime.GOOS == "linux" {
		s.bwrap = "bwrap"
	}
	args, err := s.Command([]string{"true"}, Grants{}, s.plugins, "", filepath.Join(home, ".omega"), filepath.Join(home, "t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(args, " ") + " "
	for _, open := range []string{filepath.Join(home, ".local"), filepath.Join(home, ".local", "share")} {
		if strings.Contains(all, open+" ") || strings.Contains(all, `"`+open+`"`) {
			t.Errorf("%s can be read", open)
		}
	}
	if !strings.Contains(all, filepath.Join(home, ".local", "lib")) {
		t.Error("~/.local/lib cannot be read")
	}
}

// The other standard plugins start and work confined.
func TestSandboxStandardPlugins(t *testing.T) {
	h, _, _, _ := sandboxed(t, "web", "skills", "instructions", "compact", "subagent", "telemetry",
		"anthropic", "openai", "openrouter", "manual")
	if h.Prompts() == "" {
		t.Error("no prompt")
	}
	h.Emit("model_end", map[string]any{"trace_id": "t", "span_id": "s", "parent_id": "", "start_ns": 1, "end_ns": 2})
}

// bubblewrap protects by mounting, so what a rename or a missing folder could
// get around is tried too.
func TestBwrapProtectsWhatRunsLater(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bubblewrap is for Linux")
	}
	h, _, project, _ := sandboxed(t, "system")
	for _, command := range []string{
		"mv .git moved; mkdir -p .git/hooks && echo x > .git/hooks/pre-commit",
		"rm -rf .omega; mkdir -p .omega && echo x > .omega/settings.json",
		"mv .claude moved",
		"echo x > /tmp/elsewhere",
		"ls /run/user",
		"echo x > /dev/tcp/127.0.0.1/1",
	} {
		if r := tool(h, "run_command", map[string]any{"command": command}); !r.IsError {
			t.Errorf("not stopped: %s: %s", command, r.Content)
		}
	}
	commit := "git init -q \"$TMPDIR/r\" && git -C \"$TMPDIR/r\" -c user.name=a -c user.email=a@b commit -q --allow-empty -m x"
	if r := tool(h, "run_command", map[string]any{"command": commit}); r.IsError {
		t.Error(r.Content)
	}
	for _, path := range []string{".git/hooks/pre-commit", ".omega/settings.json"} {
		if _, err := os.Stat(filepath.Join(project, path)); err == nil {
			t.Errorf("%s was made", path)
		}
	}
}

func TestBwrapRefusesLinkedSettings(t *testing.T) {
	project := realPath(t.TempDir())
	if err := os.Symlink("elsewhere", filepath.Join(project, ".claude")); err != nil {
		t.Skip(err)
	}
	s := &Sandbox{home: "/h", project: project, plugins: "/h/.omega/plugins", omega: "/bin/omega", bwrap: "bwrap"}
	if _, err := s.Command([]string{"true"}, Grants{Project: "write"}, "/h/x", "", "/h/.omega", "/tmp/t", nil); err == nil {
		t.Error("allowed a link that could be replaced")
	}
}
