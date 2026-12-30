package main

// The running app: the agent, its plugins, and what can be changed while it runs.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
)

type App struct {
	Agent *Agent
	Model *remoteModel

	pluginDir, stateDir string
	optional            map[string]bool // standard plugins that start off
	choices, project    string          // where choices are kept, and for which folder
	notice              string          // said when the interface opens
	sessionDir          string
	overrides           map[string]bool // plugins turned on or off this run
	added               []pluginRoot    // the user and project plugin folders
	models              []ModelInfo     // last list fetched, for effort levels
}

// remoteModel is a Provider that lives in a plugin.
type remoteModel struct {
	host            func() *Host
	provider, model string
	effort          string // "" is the model's default
}

func (r *remoteModel) Name() string  { return r.provider }
func (r *remoteModel) Model() string { return r.model }

func (r *remoteModel) call(ctx context.Context, provider, method string, p completeParams, onDelta func(string, string), out any) error {
	plugin := r.host().ProviderPlugin(provider)
	if plugin == nil {
		return fmt.Errorf("no running plugin provides model provider %q (see /plugins)", provider)
	}
	p.Provider, p.Headers = provider, extraHeaders
	raw, err := plugin.CallStream(ctx, method, p, onDelta)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (r *remoteModel) Complete(ctx context.Context, req Request) (*Response, error) {
	p := completeParams{Model: r.model, Effort: r.effort, System: req.System, Messages: req.Messages,
		Tools: req.Tools, Stream: req.Delta != nil, Thinking: req.Think != nil}
	var out completeResult
	err := r.call(ctx, r.provider, "complete", p, func(kind, text string) {
		switch {
		case kind == "thinking" && req.Think != nil:
			req.Think(text)
		case kind == "text" && req.Delta != nil:
			req.Delta(text)
		}
	}, &out)
	if err != nil {
		return nil, err
	}
	return &Response{Content: out.Content, Stop: out.Stop, InTokens: out.InTokens, OutTokens: out.Out,
		CacheRead: out.CacheRead, CacheWrite: out.CacheWrite, Cost: out.Cost}, nil
}

// use switches provider and model, or keeps the old ones if that fails.
func (a *App) use(ctx context.Context, provider, model string) error {
	var out struct{ Model string }
	if err := a.Model.call(ctx, provider, "check", completeParams{Model: model}, nil, &out); err != nil {
		return err
	}
	if provider != a.Model.provider {
		a.models = nil
	}
	a.Model.provider, a.Model.model = provider, out.Model
	return nil
}

func (a *App) listModels(ctx context.Context, provider string) ([]ModelInfo, error) {
	var out struct{ Models []ModelInfo }
	err := a.Model.call(ctx, provider, "models", completeParams{}, nil, &out)
	if err == nil && provider == a.Model.provider {
		a.models = out.Models
	}
	return out.Models, err
}

// contextWindow returns a lookup of the current model's context window, 0 if
// the provider does not say. It reads what can change before returning, so the
// lookup itself can run beside other work.
func (a *App) contextWindow() func() int {
	provider, model := a.Model.provider, a.Model.model
	plugin := a.host().ProviderPlugin(provider)
	params := completeParams{Provider: provider, Headers: extraHeaders}
	return func() int {
		if plugin == nil {
			return 0
		}
		var out struct{ Models []ModelInfo }
		raw, err := plugin.Call(context.Background(), "models", params)
		if err != nil || json.Unmarshal(raw, &out) != nil {
			return 0
		}
		for _, m := range out.Models {
			if m.ID == model {
				return m.Context
			}
		}
		return 0
	}
}

// window is contextWindow for the agent loop, which asks before every call.
func (a *App) window() func() int {
	var mu sync.Mutex
	known := map[string]int{}
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		key := a.Model.provider + "/" + a.Model.model
		size, asked := known[key]
		if !asked {
			size = a.contextWindow()()
			known[key] = size
		}
		return size
	}
}

// efforts are the reasoning levels to offer for the current model.
func (a *App) efforts() []string {
	for _, m := range a.models {
		if m.ID == a.Model.model && len(m.Efforts) > 0 {
			return m.Efforts
		}
	}
	switch a.Model.provider {
	case "openai":
		return []string{"low", "medium", "high"}
	case "openrouter":
		return []string{"low", "medium", "high", "xhigh"}
	case "anthropic":
		if !adaptiveClaude.MatchString(a.Model.model) {
			return nil
		}
	}
	return allEfforts
}

// setPlugin turns one plugin on or off. Turning off a fail_closed plugin (a
// guard) needs confirmed, as nothing else takes its place.
func (a *App) setPlugin(ctx context.Context, name string, on, confirmed bool) error {
	if err := a.idle(); err != nil {
		return err
	}
	h := a.Agent.Host
	if on {
		if err := h.Enable(ctx, name); err != nil {
			return err
		}
	} else {
		p := h.Plugin(name)
		if p == nil {
			return fmt.Errorf("%s is not running", name)
		}
		if h.ProviderPlugin(a.Model.provider) == p {
			return errors.New("that plugin provides the model in use; pick another with /model first")
		}
		if p.FailClosed && !confirmed {
			return errGuard
		}
		h.Disable(name)
	}
	a.overrides[name] = on
	if a.optional[name] {
		if err := saveChoice(a.choices, a.project, name, on); err != nil {
			return fmt.Errorf("%s is changed for now, but not saved: %w", name, err)
		}
	}
	return nil
}

var errGuard = errors.New("this plugin is a guard (fail_closed)")

// reload restarts every plugin, keeping what was turned on or off.
func (a *App) reload(ctx context.Context, warn func(string)) error {
	if err := a.idle(); err != nil {
		return err
	}
	old := a.Agent.Host
	next, err := loadPlugins(ctx, a.pluginDir, a.stateDir, a.overrides, warn, a.added...)
	if err != nil {
		return err
	}
	// A reload must not quietly drop a project guard that was running, such as
	// one whose files have changed since it was trusted.
	for _, p := range old.Plugins {
		found := slices.ContainsFunc(next.Found, func(m Manifest) bool { return m.Name == p.Name })
		if _, err := os.Stat(p.Dir); err == nil && p.pin != "" && p.FailClosed && !found {
			next.Stop()
			return fmt.Errorf("required plugin %s is no longer trusted; restart omega to review it", p.Name)
		}
	}
	next.offTools = old.offTools
	a.Agent.Host = next
	old.Stop()
	return nil
}

// idle refuses to change the plugins and tools that background tasks are using.
func (a *App) idle() error {
	if n := a.Agent.Running(); n > 0 {
		return fmt.Errorf("%d background task(s) are running: wait, or /tasks stop", n)
	}
	return nil
}

func (a *App) host() *Host { return a.Agent.Host }
