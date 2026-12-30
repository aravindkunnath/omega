package main

// The standard plugins start off in every project. /plugins turns one on, and
// the choice is kept for that folder in ~/.omega/projects.json, which is yours:
// a project cannot switch plugins on for itself. Always on are the system
// prompt, the permissions guard and the provider of the model in use.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

var alwaysOn = map[string]bool{"prompt": true, "permissions": true}

const optInNotice = "Standard plugins are off in this folder, apart from the system prompt, permissions and your model. Turn on what you need with /plugins."

// optionalPlugins are the standard plugins that have to be turned on.
func optionalPlugins() map[string]bool {
	entries, _ := standard.ReadDir("plugins") // built in, so it cannot fail
	optional := map[string]bool{}
	for _, e := range entries {
		if !alwaysOn[e.Name()] {
			optional[e.Name()] = true
		}
	}
	return optional
}

// pluginChoices reads what was turned on or off, by project folder.
func pluginChoices(path string) (map[string]map[string]bool, error) {
	all := map[string]map[string]bool{}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &all)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return all, nil
}

func saveChoice(path, project, name string, on bool) error {
	all, err := pluginChoices(path)
	if err != nil {
		return err
	}
	if all[project] == nil {
		all[project] = map[string]bool{}
	}
	all[project][name] = on
	b, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, b)
}

// startingPlugins says which optional plugins run: those chosen for the
// project, and the one providing the model.
func startingPlugins(optional, chosen map[string]bool, provider string) map[string]bool {
	on := map[string]bool{}
	for name := range optional {
		on[name] = chosen[name]
	}
	if optional[provider] {
		on[provider] = true
	}
	return on
}

// offProviders are the standard providers that /model can turn on.
func (a *App) offProviders() (out []ProviderInfo) {
	for _, m := range a.host().Found {
		if a.optional[m.Name] && a.host().Plugin(m.Name) == nil && len(m.Command) == 3 && m.Command[1] == "provider" {
			out = append(out, ProviderInfo{Name: m.Command[2], Description: "off, starts when picked"})
		}
	}
	return out
}

// startProvider turns a standard provider on for this run. It is not saved:
// a provider runs while its model is in use.
func (a *App) startProvider(ctx context.Context, provider string) error {
	if a.host().ProviderPlugin(provider) != nil || !a.optional[provider] {
		return nil
	}
	if err := a.idle(); err != nil {
		return err
	}
	if err := a.host().Enable(ctx, provider); err != nil {
		return err
	}
	a.overrides[provider] = true
	return nil
}
