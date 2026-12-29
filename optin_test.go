package main

import (
	"context"
	"path/filepath"
	"testing"
)

func TestStandardPluginsAreOptIn(t *testing.T) {
	dir, _ := filepath.Abs("plugins")
	optional := optionalPlugins()
	choices := filepath.Join(t.TempDir(), "projects.json")
	start := func() *App {
		all, err := pluginChoices(choices)
		if err != nil {
			t.Fatal(err)
		}
		on := startingPlugins(optional, all["/work"], "manual")
		state := t.TempDir()
		h, err := loadPlugins(context.Background(), dir, state, on, func(s string) { t.Error(s) })
		if err != nil {
			t.Fatal(err)
		}
		app := &App{Agent: &Agent{Host: h}, pluginDir: dir, stateDir: state, overrides: on,
			optional: optional, choices: choices, project: "/work"}
		app.Model = &remoteModel{host: app.host, provider: "manual"}
		t.Cleanup(func() { app.host().Stop() })
		return app
	}
	running := func(a *App, want map[string]bool) {
		t.Helper()
		for name := range optionalPlugins() {
			if got := a.host().Plugin(name) != nil; got != want[name] {
				t.Errorf("%s running: %v", name, got)
			}
		}
		for name := range alwaysOn {
			if a.host().Plugin(name) == nil {
				t.Errorf("%s is not running", name)
			}
		}
	}

	app := start()
	running(app, map[string]bool{"manual": true})
	command(app, "/plugins on system")
	command(app, "/model openai") // runs for now, but is not saved
	running(app, map[string]bool{"manual": true, "system": true, "openai": true})

	app = start()
	running(app, map[string]bool{"manual": true, "system": true})
	command(app, "/plugins off system")
	running(start(), map[string]bool{"manual": true})
}
