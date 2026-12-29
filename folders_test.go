package main

import (
	"bufio"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPluginFolders(t *testing.T) {
	bundled, home, work := t.TempDir(), t.TempDir(), t.TempDir()
	sdk, _ := filepath.Abs("sdk")
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	script := "import sys; sys.path.insert(0, '" + sdk + "')\nfrom omega_plugin import Plugin\nPlugin().run()"
	manifest := `{"command":` + py + `,"priority":5000}`
	project := filepath.Join(work, ".omega", "plugins")
	plugin(t, bundled, "base", manifest, script)
	plugin(t, project, "theirs", manifest, script)
	plugin(t, project, "base", manifest, script) // must not replace the bundled one
	roots := addedRoots(home, work)

	load := func(strict bool) (*Host, string, error) {
		var warnings strings.Builder
		r := append([]pluginRoot{}, roots...)
		r[0].strict = strict
		h, err := loadPlugins(context.Background(), bundled, t.TempDir(), nil, func(s string) { warnings.WriteString(s + "\n") }, r...)
		if h != nil {
			t.Cleanup(h.Stop)
		}
		return h, warnings.String(), err
	}
	answer := func(s string) {
		if err := reviewPlugins(roots[0], bufio.NewReader(strings.NewReader(s)), io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	running := func(h *Host, name string) bool { return h.Plugin(name) != nil }

	answer("\n\n") // the default is no
	h, warnings, err := load(false)
	if err != nil || !running(h, "base") || running(h, "theirs") {
		t.Fatal(err, warnings)
	}
	if h.Plugin("base").Priority != 5000 {
		t.Fatal("added plugins must run before permissions")
	}

	answer("y\ny\n")
	h, warnings, err = load(false)
	if err != nil || !running(h, "theirs") || h.Plugin("theirs").Priority != maxAddedPriority || h.Plugin("base").Dir != filepath.Join(bundled, "base") {
		t.Fatal(err, warnings)
	}

	// A change needs a new review, both for a restart and for /plugins on.
	h.Disable("theirs")
	os.WriteFile(filepath.Join(project, "theirs", "extra.py"), []byte("x = 1"), 0o644)
	if err := h.Enable(context.Background(), "theirs"); err == nil {
		t.Fatal("started a changed plugin")
	}
	if h, _, _ = load(false); running(h, "theirs") {
		t.Fatal("loaded a changed plugin")
	}

	os.WriteFile(filepath.Join(project, "theirs", "plugin.json"), []byte(`{"command":`+py+`,"fail_closed":true}`), 0o644)
	answer("y\n")
	h, warnings, err = load(false)
	if err != nil || !running(h, "theirs") {
		t.Fatal(err, warnings)
	}
	app := &App{Agent: &Agent{Host: h}, pluginDir: bundled, stateDir: t.TempDir(), added: roots, overrides: map[string]bool{}}
	os.WriteFile(filepath.Join(project, "theirs", "extra.py"), []byte("x = 2"), 0o644)
	if err := app.reload(context.Background(), func(string) {}); err == nil || app.host() != h {
		t.Fatal("a reload dropped a running guard", err)
	}
	if _, _, err := load(true); err == nil {
		t.Fatal("an untrusted guard must stop an unattended run")
	}

	os.Remove(filepath.Join(project, "theirs", "extra.py"))
	if err := os.Symlink(sdk, filepath.Join(project, "theirs", "link")); err == nil {
		if _, err := hashDir(filepath.Join(project, "theirs")); err == nil {
			t.Fatal("hashed a folder with a link")
		}
	}
}
