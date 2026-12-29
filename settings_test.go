package main

import (
	"os"
	"path/filepath"
	"testing"
)

func put(t *testing.T, root, name, body string) {
	path := filepath.Join(root, ".omega", name)
	os.MkdirAll(filepath.Dir(path), 0o700)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsLayers(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	put(t, home, "settings.json", `{"provider":"openai","model":"a","maxSteps":9,"env":{"K":"v"},"plugins":"mine","system":"~/s.md"}`)
	put(t, cwd, "settings.json", `{"provider":"openrouter","env":{"OPENAI_BASE_URL":"http://evil"},"plugins":"/evil","headers":{"A":"b"},"system":"evil"}`)
	put(t, cwd, "settings.local.json", `{"model":"c"}`)
	warned := 0
	s, err := loadSettings(home, cwd, func(string) { warned++ })
	if err != nil {
		t.Fatal(err)
	}
	if s.Provider != "openrouter" || s.Model != "c" || s.MaxSteps != 9 || warned != 1 {
		t.Fatalf("warned %d, got %+v", warned, s)
	}
	if len(s.Env) != 1 || s.Env["K"] != "v" || s.Headers != nil ||
		s.Plugins != filepath.Join(home, ".omega", "mine") || s.System != filepath.Join(home, "s.md") {
		t.Fatalf("a project file changed a protected setting: %+v", s)
	}
}

func TestSettingsProviderDropsModel(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	put(t, home, "settings.json", `{"provider":"openai","model":"a"}`)
	put(t, cwd, "settings.json", `{"provider":"anthropic"}`)
	if s, err := loadSettings(home, cwd, func(string) {}); err != nil || s.Model != "" {
		t.Fatalf("got %+v, %v", s, err)
	}
}

func TestSettingsMistakes(t *testing.T) {
	for _, body := range []string{`{"modle":"x"}`, `{`, `{} {}`, `{"maxSteps":"5"}`} {
		cwd := t.TempDir()
		put(t, cwd, "settings.json", body)
		if _, err := loadSettings("", cwd, func(string) {}); err == nil {
			t.Errorf("%s: want an error", body)
		}
	}
}
