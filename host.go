package main

// Host loads a directory of plugins and routes tools, hooks and events.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
)

type Host struct {
	Plugins  []*Plugin // in hook order
	Tools    []Tool
	Commands []Command // slash commands, built-ins first then plugins
	byName   map[string]Tool

	Found    []Manifest        // every plugin in the folder, on or off
	dirs     map[string]string // plugin name -> folder
	stateDir string
	offTools map[string]bool // tools the user turned off
}

var (
	validTool = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	validCmd  = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
)

// LoadPlugins starts every plugin. A broken plugin is skipped with a warning,
// unless it is fail_closed (a guard): then nothing runs without it.
func LoadPlugins(ctx context.Context, root, stateDir string, warn func(string)) (*Host, error) {
	return loadPlugins(ctx, root, stateDir, nil, warn)
}

// loadPlugins lets "on" override the "disabled" field of a manifest.
func loadPlugins(ctx context.Context, root, stateDir string, on map[string]bool, warn func(string), added ...pluginRoot) (*Host, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(root, "*", "plugin.json"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no plugins found in %s (set the folder with -plugins)", root)
	}
	h := &Host{byName: map[string]Tool{}, dirs: map[string]string{}, stateDir: stateDir, offTools: map[string]bool{}}
	sdk := sdkDir(root)
	// add starts the plugin described by file f, if it is on.
	add := func(f, pin string, extra bool) error {
		var m Manifest
		b, err := os.ReadFile(f)
		if err == nil {
			err = json.Unmarshal(b, &m)
		}
		if err != nil {
			// It may have been a guard: we cannot tell, so do not carry on.
			return fmt.Errorf("%s: %w", f, err)
		}
		if m.Name == "" {
			m.Name = filepath.Base(filepath.Dir(f))
		}
		if other, taken := h.dirs[m.Name]; taken && extra {
			warn(fmt.Sprintf("ignored %s: a plugin named %q comes from %s", filepath.Dir(f), m.Name, other))
			return nil
		}
		m.pin, m.sdk = pin, sdk
		if extra {
			m.Priority = min(m.Priority, maxAddedPriority)
		}
		h.Found = append(h.Found, m)
		h.dirs[m.Name] = filepath.Dir(f)
		if want, set := on[m.Name]; set {
			m.Disabled = !want
		}
		if m.Disabled {
			return nil
		}
		if err := h.start(ctx, m); err != nil {
			if m.FailClosed {
				return fmt.Errorf("required plugin %s: %w", m.Name, err)
			}
			warn(fmt.Sprintf("skipped plugin %s: %v", m.Name, err))
		}
		return nil
	}
	for _, f := range files {
		if err := add(f, "", false); err != nil {
			h.Stop()
			return nil, err
		}
	}
	for _, r := range added {
		if err := addRoot(r, add, warn); err != nil {
			h.Stop()
			return nil, err
		}
	}
	return h, nil
}

// addRoot adds one folder's plugins, leaving out untrusted ones.
func addRoot(r pluginRoot, add func(f, pin string, extra bool) error, warn func(string)) error {
	dirs, err := pluginFolders(r.dir)
	if err != nil {
		return err
	}
	var trust map[string]string
	if r.trustFile != "" && len(dirs) > 0 {
		if trust, err = readTrust(r.trustFile); err != nil {
			return err
		}
	}
	for _, dir := range dirs {
		f, pin := filepath.Join(dir, "plugin.json"), ""
		if r.trustFile != "" {
			hash, err := hashDir(dir)
			if err != nil || trust[dir] != hash {
				var m Manifest
				b, readErr := os.ReadFile(f)
				guard := readErr != nil || json.Unmarshal(b, &m) != nil || m.FailClosed
				why := "not trusted (start omega in a terminal to review it)"
				if err != nil {
					why = err.Error()
				}
				if guard && r.strict {
					return fmt.Errorf("required plugin %s: %s", dir, why)
				}
				warn(fmt.Sprintf("skipped project plugin %s: %s", dir, why))
				continue
			}
			pin = hash
		}
		if err := add(f, pin, true); err != nil {
			return err
		}
	}
	return nil
}

// start runs one plugin and registers what it offers.
func (h *Host) start(ctx context.Context, m Manifest) error {
	if !validTool.MatchString(m.Name) {
		return fmt.Errorf("invalid plugin name %q", m.Name)
	}
	if h.Plugin(m.Name) != nil {
		return fmt.Errorf("two plugins are named %q", m.Name)
	}
	if m.pin != "" { // it may have changed since, such as before /plugins on
		if hash, err := hashDir(h.dirs[m.Name]); err != nil || hash != m.pin {
			return errors.New("its files changed since you trusted it; restart omega to review them")
		}
	}
	p, err := StartPlugin(ctx, h.dirs[m.Name], m, h.stateDir)
	if err != nil {
		return err
	}
	for _, info := range p.Providers {
		if other := h.ProviderPlugin(info.Name); other != nil {
			p.Stop()
			return fmt.Errorf("provider %s is already provided by %s", info.Name, other.Name)
		}
	}
	if err := h.addTools(p); err != nil {
		p.Stop()
		return err
	}
	if err := h.addCommands(p); err != nil {
		h.Status("skipped a command: " + err.Error())
	}
	h.Plugins = append(h.Plugins, p)
	sort.SliceStable(h.Plugins, func(i, j int) bool { return h.Plugins[i].Priority < h.Plugins[j].Priority })
	return nil
}

// Status writes a note to the log of the host's state folder.
func (h *Host) Status(s string) {
	if f, err := os.OpenFile(filepath.Join(h.stateDir, "logs", "omega.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintln(f, s)
		f.Close()
	}
}

// Plugin returns a running plugin by name, or nil.
func (h *Host) Plugin(name string) *Plugin {
	for _, p := range h.Plugins {
		if p.Name == name {
			return p
		}
	}
	return nil
}

// Enable starts a plugin that is off.
func (h *Host) Enable(ctx context.Context, name string) error {
	for _, m := range h.Found {
		if m.Name == name {
			if h.Plugin(name) != nil {
				return nil
			}
			return h.start(ctx, m)
		}
	}
	return fmt.Errorf("no plugin named %q", name)
}

// Disable stops a running plugin and removes what it offered.
func (h *Host) Disable(name string) {
	p := h.Plugin(name)
	if p == nil {
		return
	}
	h.Plugins = slices.DeleteFunc(h.Plugins, func(x *Plugin) bool { return x == p })
	h.Tools = slices.DeleteFunc(h.Tools, func(t Tool) bool {
		if t.plugin == p {
			delete(h.byName, t.Name)
		}
		return t.plugin == p
	})
	h.Commands = slices.DeleteFunc(h.Commands, func(c Command) bool { return c.plugin == p })
	p.Stop()
}

// ProviderPlugin returns the plugin offering a model provider, or nil.
func (h *Host) ProviderPlugin(provider string) *Plugin {
	for _, p := range h.Plugins {
		for _, info := range p.Providers {
			if info.Name == provider {
				return p
			}
		}
	}
	return nil
}

// parallel says whether a tool may run at the same time as others.
func (h *Host) parallel(name string) bool { return h.byName[name].Parallel }

// ActiveTools are the tools the model is offered.
func (h *Host) ActiveTools() []Tool {
	out := []Tool{}
	for _, t := range h.Tools {
		if !h.offTools[t.Name] {
			out = append(out, t)
		}
	}
	return out
}

func (h *Host) addTools(p *Plugin) error {
	for _, t := range p.Tools {
		if !validTool.MatchString(t.Name) {
			return fmt.Errorf("invalid tool name %q", t.Name)
		}
		if other, dup := h.byName[t.Name]; dup && other.plugin != nil {
			return fmt.Errorf("tool %s is already provided by %s", t.Name, other.plugin.Name)
		}
	}
	for _, t := range p.Tools {
		if len(t.InputSchema) == 0 {
			t.InputSchema = json.RawMessage(`{"type":"object"}`)
		}
		h.byName[t.Name] = t
		h.Tools = append(h.Tools, t)
	}
	return nil
}

func (h *Host) addCommands(p *Plugin) error {
	for _, c := range p.Commands {
		if c.Name == "" {
			continue
		}
		if !validCmd.MatchString(c.Name) {
			return fmt.Errorf("invalid command name %q", c.Name)
		}
		for _, existing := range h.Commands {
			if existing.Name == c.Name {
				return fmt.Errorf("command %s is already provided by %s", c.Name, existing.plugin.Name)
			}
		}
		h.Commands = append(h.Commands, c)
	}
	return nil
}

func (h *Host) Stop() {
	var wg sync.WaitGroup
	for _, p := range h.Plugins {
		wg.Add(1)
		go func(p *Plugin) { defer wg.Done(); p.Stop() }(p)
	}
	wg.Wait()
}

func (h *Host) Prompts() string {
	var parts []string
	for _, p := range h.Plugins {
		if p.Prompt != "" {
			parts = append(parts, p.Prompt)
		}
	}
	return strings.Join(parts, "\n\n")
}

type ToolResult struct {
	Content string  `json:"content"`
	IsError bool    `json:"isError"`
	Files   []Block `json:"files,omitempty"` // images and PDFs
}

func (h *Host) CallTool(ctx context.Context, name string, input json.RawMessage) ToolResult {
	t, ok := h.byName[name]
	if h.offTools[name] {
		return ToolResult{Content: "the user turned this tool off: " + name, IsError: true}
	}
	if !ok {
		return ToolResult{Content: "unknown tool: " + name, IsError: true}
	}
	raw, err := t.plugin.Call(ctx, "tools/call", map[string]any{"name": t.remote, "arguments": input})
	if err != nil {
		return ToolResult{Content: err.Error(), IsError: true}
	}
	var r struct {
		Content json.RawMessage `json:"content"`
		IsError bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return ToolResult{Content: "bad tool result: " + err.Error(), IsError: true}
	}
	var s string
	if json.Unmarshal(r.Content, &s) == nil {
		return ToolResult{Content: s, IsError: r.IsError}
	}
	var blocks []struct{ Type, Text, Data string } // MCP content blocks
	if err := json.Unmarshal(r.Content, &blocks); err != nil {
		return ToolResult{Content: "bad tool result: " + err.Error(), IsError: true}
	}
	var sb strings.Builder
	var files []Block
	total := 0
	for _, b := range blocks {
		switch b.Type {
		case "text":
			sb.WriteString(b.Text + "\n")
		case "image", "document":
			data, err := base64.StdEncoding.DecodeString(b.Data)
			var file Block
			if total += len(data); err == nil && total > maxAttached {
				err = errors.New("the files together are too large")
			}
			if err == nil {
				file, err = mediaBlock(data, "the "+b.Type)
			}
			if err != nil {
				fmt.Fprintf(&sb, "[%s not shown: %v]\n", b.Type, err)
				continue
			}
			files = append(files, file)
		default:
			sb.WriteString("[" + b.Type + " content not shown]\n")
		}
	}
	return ToolResult{Content: strings.TrimRight(sb.String(), "\n"), IsError: r.IsError, Files: files}
}

type hookReply struct {
	Action  string          `json:"action"` // "", "continue", "block" or "ask"
	Reason  string          `json:"reason"`
	Payload json.RawMessage `json:"payload"` // replaces the payload if set
	Message string          `json:"message"` // shown to the user, not the model
}

// Hook runs each plugin's handler in priority order. Each may rewrite the
// payload for the next. A block stops the chain. An ask is remembered, so a
// later plugin can still block. The reply carries every plugin's message.
func (h *Host) Hook(ctx context.Context, name string, payload json.RawMessage) (json.RawMessage, hookReply) {
	final := hookReply{Action: "continue"}
	var messages []string
	for _, p := range h.Plugins {
		if !p.Hooks[name] {
			continue
		}
		var r hookReply
		raw, err := p.Call(ctx, "hook", map[string]any{"name": name, "payload": payload})
		if err == nil {
			err = json.Unmarshal(raw, &r)
		}
		if err == nil {
			switch r.Action {
			case "", "continue", "ask", "block":
			default:
				err = fmt.Errorf("unknown hook action %q", r.Action)
			}
		}
		if err != nil {
			if p.FailClosed {
				return payload, hookReply{Action: "block", Reason: p.Name + " failed: " + err.Error()}
			}
			continue
		}
		if len(r.Payload) > 0 && string(r.Payload) != "null" {
			payload = r.Payload
		}
		if r.Message != "" {
			messages = append(messages, r.Message)
		}
		switch r.Action {
		case "block":
			r.Message = strings.Join(messages, "\n")
			return payload, r
		case "ask":
			final = hookReply{Action: "ask", Reason: r.Reason}
		}
	}
	final.Message = strings.Join(messages, "\n")
	return payload, final
}

func (h *Host) Emit(name string, data map[string]any) {
	for _, p := range h.Plugins {
		if p.Events[name] {
			p.Notify("event", map[string]any{"name": name, "data": data})
		}
	}
}
