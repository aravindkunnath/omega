package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallKeepsYourChanges(t *testing.T) {
	dir := t.TempDir()
	var warnings []string
	run := func() {
		if err := install(dir, "plugins", func(s string) { warnings = append(warnings, s) }); err != nil {
			t.Fatal(err)
		}
	}
	run()
	rules := filepath.Join(dir, "plugins", "permissions", "rules.json")
	main := filepath.Join(dir, "plugins", "permissions", "main.py")
	want, err := os.ReadFile(main)
	if err != nil {
		t.Fatal(err)
	}

	// An older file of omega's is updated; one you changed is kept.
	os.WriteFile(main, []byte("old"), 0o600)
	record := filepath.Join(dir, "installed.json")
	b, _ := os.ReadFile(record)
	os.WriteFile(record, []byte(strings.Replace(string(b), hash(want), hash([]byte("old")), 1)), 0o600)
	os.WriteFile(rules, []byte("mine"), 0o600)
	run()
	if got, _ := os.ReadFile(main); string(got) != string(want) {
		t.Fatal("did not update an unchanged file")
	}
	if got, _ := os.ReadFile(rules); string(got) != "mine" || len(warnings) != 0 {
		t.Fatal("touched your file", warnings)
	}
}
