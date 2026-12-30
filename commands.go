package main

// Slash commands. Those that offer a choice also return a Menu, which the full
// screen interface shows as a picker. Each entry of a menu is just a command.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

type Result struct {
	Out   string
	Quit  bool
	Reset bool // the conversation changed: redraw it
	Menu  *Menu
}

type Menu struct {
	Title  string
	Items  []Item
	Toggle bool   // entries switch on and off, and the menu stays open
	Custom string // if set, typed text that matches nothing is run after this
}

type Item struct {
	Label, Detail string
	On            bool
	Run           string // the command this entry runs
}

type builtin struct {
	name, args, about string
	run               func(a *App, ctx context.Context, args []string) Result
}

var builtins []builtin

func init() {
	builtins = []builtin{
		{"help", "", "List commands", (*App).cmdHelp},
		{"model", "[provider] [name]", "Pick the model", (*App).cmdModel},
		{"effort", "[level]", "Set reasoning effort", (*App).cmdEffort},
		{"tools", "[on|off name]", "Turn tools on or off", (*App).cmdTools},
		{"plugins", "[on|off name]", "Turn plugins on or off", (*App).cmdPlugins},
		{"reload", "", "Restart all plugins", (*App).cmdReload},
		{"plan", "[on|off]", "Turn plan mode on or off", (*App).cmdPlan},
		{"tasks", "[stop [id]]", "List or stop background tasks", (*App).cmdTasks},
		{"new", "", "Start a new conversation", (*App).cmdNew},
		{"resume", "[file]", "Continue an earlier conversation", (*App).cmdResume},
		{"session", "", "Show the session file and cost", func(a *App, _ context.Context, _ []string) Result {
			return Result{Out: a.Agent.Session.Path + "\ncost: " + cmp.Or(a.Agent.Spent.String(), "unknown")}
		}},
		{"quit", "", "Quit omega", func(*App, context.Context, []string) Result { return Result{Quit: true} }},
	}
}

// CommandList is every slash command with its description, built-ins first.
func (a *App) CommandList() (out []Item) {
	for _, b := range builtins {
		out = append(out, Item{Label: "/" + b.name, Detail: b.about, Run: "/" + b.name})
	}
	// The screen-only toggle is listed here so that it completes too.
	out = append(out, Item{Label: "/thinking", Detail: "Show or hide reasoning (Ctrl-T)", Run: "/thinking"})
	out = append(out, Item{Label: "/paste", Detail: "Attach the clipboard's image (Ctrl-V)", Run: "/paste"})
	for _, c := range a.host().Commands {
		if !slices.ContainsFunc(out, func(i Item) bool { return i.Label == "/"+c.Name }) {
			out = append(out, Item{Label: "/" + c.Name, Detail: c.Description, Run: "/" + c.Name})
		}
	}
	return out
}

// Command runs a line such as "/name args...".
func (a *App) Command(ctx context.Context, line string) Result {
	name, args, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(line, "/")), " ")
	args = strings.TrimSpace(args)
	for _, b := range builtins {
		if b.name == name {
			return b.run(a, ctx, strings.Fields(args))
		}
	}
	if name == "thinking" || name == "paste" { // the full screen interface handles these itself
		return Result{Out: "/" + name + " is only in the full screen interface"}
	}
	for _, c := range a.host().Commands {
		if c.Name != name {
			continue
		}
		r, err := c.plugin.CallCommand(ctx, c.Name, args)
		if err != nil {
			return Result{Out: "command " + name + " failed: " + err.Error()}
		}
		if r.Prompt != nil {
			c.plugin.Prompt = *r.Prompt
		}
		res := Result{Out: r.Output, Quit: r.Quit}
		if len(r.Options) > 0 {
			res.Menu = &Menu{Title: "/" + name}
			for _, o := range r.Options {
				label := o.Label
				if label == "" {
					label = o.Value
				}
				res.Menu.Items = append(res.Menu.Items, Item{Label: label, Detail: o.Detail, On: o.Active, Run: "/" + name + " " + o.Value})
			}
		}
		return res
	}
	return Result{Out: "unknown command: " + name + ". Try /help"}
}

func (a *App) cmdPlan(_ context.Context, args []string) Result {
	on := !a.Agent.Planning()
	if len(args) > 0 {
		if args[0] != "on" && args[0] != "off" {
			return Result{Out: "/plan, /plan on or /plan off"}
		}
		on = args[0] == "on"
	}
	a.Agent.SetPlan(on)
	if on {
		return Result{Out: "plan mode on: only tools that read will run, until you approve a plan or type /plan"}
	}
	return Result{Out: "plan mode off"}
}

func (a *App) cmdTasks(_ context.Context, args []string) Result {
	if len(args) == 0 {
		return Result{Out: a.Agent.listTasks()}
	}
	if args[0] != "stop" {
		return Result{Out: "/tasks, /tasks stop or /tasks stop <id>"}
	}
	id := ""
	if len(args) > 1 {
		id = args[1]
	}
	return Result{Out: fmt.Sprintf("stopped %d task(s)", a.Agent.StopTasks(id))}
}

func (a *App) cmdHelp(context.Context, []string) Result {
	var out strings.Builder
	menu := &Menu{Title: "Commands", Items: a.CommandList()}
	for _, c := range menu.Items {
		fmt.Fprintf(&out, "%-12s %s\n", c.Label, c.Detail)
	}
	return Result{Out: strings.TrimRight(out.String(), "\n"), Menu: menu}
}

func (a *App) providers() (out []ProviderInfo) {
	for _, p := range a.host().Plugins {
		out = append(out, p.Providers...)
	}
	out = append(out, a.offProviders()...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// cmdModel: no arguments lists the current provider's models; a provider name
// lists that one's; anything else is a model to switch to.
func (a *App) cmdModel(ctx context.Context, args []string) Result {
	provider := a.Model.provider
	isProvider := len(args) > 0 && slices.ContainsFunc(a.providers(), func(p ProviderInfo) bool { return p.Name == args[0] })
	if isProvider {
		provider, args = args[0], args[1:]
		if err := a.startProvider(ctx, provider); err != nil {
			return Result{Out: "model not changed: " + err.Error()}
		}
	}
	if len(args) > 0 {
		if err := a.use(ctx, provider, args[0]); err != nil {
			return Result{Out: "model not changed: " + err.Error()}
		}
		out := "model: " + a.Model.provider + "/" + a.Model.model
		if a.Model.effort != "" && !slices.Contains(a.efforts(), a.Model.effort) {
			a.Model.effort = ""
			out += " (effort reset to the model's default)"
		}
		return Result{Out: out}
	}
	list, err := a.listModels(ctx, provider)
	menu := &Menu{Title: "Model from " + provider + " (type to filter)", Custom: "/model " + provider + " "}
	var out strings.Builder
	for _, m := range list {
		menu.Items = append(menu.Items, Item{Label: m.ID, Detail: m.Name, Run: "/model " + provider + " " + m.ID,
			On: provider == a.Model.provider && m.ID == a.Model.model})
		fmt.Fprintln(&out, m.ID)
	}
	for _, p := range a.providers() {
		if p.Name != provider {
			menu.Items = append(menu.Items, Item{Label: "provider: " + p.Name, Detail: p.Description, Run: "/model " + p.Name})
			fmt.Fprintf(&out, "provider: %s (%s)\n", p.Name, p.Description)
		}
	}
	if err != nil {
		fmt.Fprintf(&out, "could not list models: %v\nSet one with /model %s <name>", err, provider)
		menu.Title = "No model list from " + provider + ": type a model name"
	}
	return Result{Out: strings.TrimRight(out.String(), "\n"), Menu: menu}
}

func (a *App) cmdEffort(_ context.Context, args []string) Result {
	levels := a.efforts()
	if len(args) == 0 {
		if len(levels) == 0 {
			return Result{Out: a.Model.model + " has no effort setting"}
		}
		menu := &Menu{Title: "Reasoning effort"}
		for _, l := range append([]string{"default"}, levels...) {
			menu.Items = append(menu.Items, Item{Label: l, Run: "/effort " + l, On: l == a.Model.effort || l == "default" && a.Model.effort == ""})
		}
		return Result{Out: "effort: " + a.effortName() + " (default, " + strings.Join(levels, ", ") + ")", Menu: menu}
	}
	switch {
	case args[0] == "default":
		a.Model.effort = ""
	case slices.Contains(levels, args[0]):
		a.Model.effort = args[0]
	default:
		return Result{Out: fmt.Sprintf("%s does not take effort %q (default, %s)", a.Model.model, args[0], strings.Join(levels, ", "))}
	}
	return Result{Out: "effort: " + a.effortName()}
}

func (a *App) effortName() string {
	if a.Model.effort == "" {
		return "default"
	}
	return a.Model.effort
}

func (a *App) cmdTools(_ context.Context, args []string) Result {
	h := a.host()
	note := ""
	if len(args) == 2 && (args[0] == "on" || args[0] == "off") {
		if err := a.idle(); err != nil {
			return Result{Out: err.Error()}
		}
		if _, ok := h.byName[args[1]]; !ok {
			return Result{Out: "no tool named " + args[1]}
		}
		h.offTools[args[1]] = args[0] == "off"
		note = args[1] + " is " + args[0] + "\n"
	}
	menu := &Menu{Title: "Tools", Toggle: true}
	var out strings.Builder
	for _, t := range h.Tools {
		on, next, state := !h.offTools[t.Name], "off", "on "
		if !on {
			next, state = "on", "off"
		}
		first, _, _ := strings.Cut(t.Description, "\n")
		menu.Items = append(menu.Items, Item{Label: t.Name, Detail: t.plugin.Name + ": " + clip(first, 90), On: on, Run: "/tools " + next + " " + t.Name})
		fmt.Fprintf(&out, "%s %-22s %-12s %s\n", state, t.Name, t.plugin.Name, clip(first, 90))
	}
	if note != "" {
		return Result{Out: strings.TrimSpace(note), Menu: menu}
	}
	return Result{Out: strings.TrimRight(out.String(), "\n"), Menu: menu}
}

// offers says in a few words what a running plugin adds.
func offers(p *Plugin) string {
	var parts []string
	for _, x := range p.Providers {
		parts = append(parts, "provider "+x.Name)
	}
	if p.Prompt != "" {
		parts = append(parts, "system prompt")
	}
	if n := len(p.Tools); n > 0 {
		parts = append(parts, fmt.Sprintf("tools %d", n))
	}
	if n := len(p.Commands); n > 0 {
		parts = append(parts, fmt.Sprintf("commands %d", n))
	}
	if len(p.Hooks) > 0 {
		parts = append(parts, "hooks")
	}
	if len(p.Events) > 0 {
		parts = append(parts, "events")
	}
	if p.FailClosed {
		parts = append(parts, "guard")
	}
	return strings.Join(parts, ", ")
}

func (a *App) cmdPlugins(ctx context.Context, args []string) Result {
	note := ""
	confirm := "" // the guard waiting for a second go
	if len(args) >= 2 && (args[0] == "on" || args[0] == "off") {
		err := a.setPlugin(ctx, args[1], args[0] == "on", len(args) > 2 && args[2] == "confirm")
		switch {
		case errors.Is(err, errGuard):
			confirm = args[1]
			note = args[1] + " is a guard: without it, calls it would block or ask about just run. To turn it off anyway: /plugins off " + args[1] + " confirm"
		case err != nil:
			note = err.Error()
		default:
			note = args[1] + " is " + args[0]
		}
	}
	h := a.host()
	menu := &Menu{Title: "Plugins", Toggle: true}
	var out strings.Builder
	for _, m := range h.Found {
		p := h.Plugin(m.Name)
		item := Item{Label: m.Name, Detail: "off", Run: "/plugins on " + m.Name}
		if p != nil {
			item = Item{Label: m.Name, Detail: offers(p), On: true, Run: "/plugins off " + m.Name}
		}
		if m.Name == confirm {
			item.Detail, item.Run = "press space again to turn off this guard", item.Run+" confirm"
		}
		menu.Items = append(menu.Items, item)
		state := "off"
		if p != nil {
			state = "on "
		}
		fmt.Fprintf(&out, "%s %-14s %s\n", state, m.Name, item.Detail)
	}
	if note != "" {
		return Result{Out: note, Menu: menu}
	}
	return Result{Out: strings.TrimRight(out.String(), "\n"), Menu: menu}
}

func (a *App) cmdReload(ctx context.Context, _ []string) Result {
	var warnings []string
	if err := a.reload(ctx, func(s string) { warnings = append(warnings, "warning: "+s) }); err != nil {
		return Result{Out: "reload failed, keeping the old plugins: " + err.Error()}
	}
	h := a.host()
	return Result{Out: strings.Join(append(warnings, fmt.Sprintf("%d plugins, %d tools", len(h.Plugins), len(h.Tools))), "\n")}
}

func (a *App) open(path string) error {
	s, err := OpenSession(path)
	if err != nil {
		return err
	}
	a.Agent.forgetTasks()
	a.Agent.wasPlanning = false
	a.Agent.Session.f.Close()
	a.Agent.Session = s
	a.Agent.Spent, a.Agent.lastTokens = Spend{}, 0
	return nil
}

func (a *App) cmdNew(context.Context, []string) Result {
	if err := a.open(newSessionPath(a.sessionDir)); err != nil {
		return Result{Out: err.Error()}
	}
	return Result{Out: "new conversation", Reset: true}
}

func (a *App) cmdResume(_ context.Context, args []string) Result {
	dir := a.sessionDir
	if len(args) > 0 {
		path := args[0]
		if !strings.ContainsRune(path, filepath.Separator) {
			path = filepath.Join(dir, path)
		}
		if _, err := os.Stat(path); err != nil {
			return Result{Out: err.Error()}
		}
		if err := a.open(path); err != nil {
			return Result{Out: err.Error()}
		}
		return Result{Out: "resumed " + filepath.Base(path), Reset: true}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	slices.Reverse(files) // names start with the time, so newest first
	menu := &Menu{Title: "Resume a conversation"}
	var out strings.Builder
	for _, f := range files {
		title := firstPrompt(f)
		if title == "" {
			continue
		}
		name := filepath.Base(f)
		menu.Items = append(menu.Items, Item{Label: name, Detail: title, Run: "/resume " + name, On: f == a.Agent.Session.Path})
		fmt.Fprintf(&out, "%s  %s\n", name, title)
	}
	if len(menu.Items) == 0 {
		return Result{Out: "no earlier conversations"}
	}
	return Result{Out: strings.TrimRight(out.String(), "\n"), Menu: menu}
}
