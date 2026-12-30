package main

// Subagents: the same guards on a conversation of its own, of which only the
// last reply comes back. One in the background goes on while you and the main
// agent carry on. It never asks you anything: it runs what your permissions
// already allow, and the rest is declined.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const maxTasks = 8 // running at once in the background

// agentSpec is what a plugin's "agent/run" asks for.
type agentSpec struct {
	Prompt     string   `json:"prompt"`
	System     string   `json:"system"`     // added to the system prompt
	Tools      []string `json:"tools"`      // the only ones it gets; all if empty
	Model      string   `json:"model"`      // of the same provider; yours if ""
	Background bool     `json:"background"` // answer at once, with the task's id
	Worktree   bool     `json:"worktree"`   // on a checkout of its own, see worktree.go
}

type bgTask struct {
	id, prompt string
	cancel     context.CancelFunc
	done       chan struct{} // closed when reply and err are set
	reply      string
	err        error
	told       bool // the model has been given or told of the result
}

func (t *bgTask) running() bool {
	select {
	case <-t.done:
		return false
	default:
		return true
	}
}

func (t *bgTask) result() string {
	switch {
	case errors.Is(t.err, context.Canceled):
		return "stopped before it finished\n" + t.reply
	case t.err != nil:
		return "failed: " + t.err.Error() + "\n" + t.reply
	case t.reply == "":
		return "finished without an answer"
	}
	return t.reply
}

const backgroundNote = "You run in the background, where nobody can be asked: a call that needs approval is declined. " +
	"If the task needs one, say so in your answer."

const worktreeNote = "You work in a git worktree of your own, checked out from the last commit, so changes the user " +
	"has not committed are not here. Do not commit: what you change is collected when you finish."

// isolate moves a subagent into a worktree of its own. done ends it and says
// what became of the changes.
func (a *Agent) isolate(ctx context.Context, c *Agent, id string) (done func() string, err error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	w, err := newWorktree(ctx, cwd, a.Host.stateDir, id)
	if err != nil {
		return nil, err
	}
	host, err := a.Host.fork(ctx, w.sandbox(), w.work)
	if err != nil {
		w.remove()
		return nil, err
	}
	c.Host = host
	c.System += "\n\n" + worktreeNote
	return func() string {
		host.Stop()
		return w.finish()
	}, nil
}

// child makes a subagent with a session of its own, under tasks/.
func (a *Agent) child(spec agentSpec) (*Agent, string, error) {
	id := randHex(3)
	name := strings.TrimSuffix(filepath.Base(a.Session.Path), ".jsonl") + "-" + id + ".jsonl"
	dir := filepath.Join(filepath.Dir(a.Session.Path), "tasks") // /resume does not list these
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", err
	}
	c := &Agent{parent: a, Provider: a.Provider, Host: a.Host, System: a.System, MaxSteps: a.MaxSteps,
		Window: a.Window, Say: func(string) {},
		Status: func(text string) { a.Status("task " + id + ": " + text) },
		Ask:    a.Ask}
	if spec.System != "" {
		c.System += "\n\n" + spec.System
	}
	if len(spec.Tools) > 0 {
		c.allowed = map[string]bool{}
		for _, t := range a.Host.ActiveTools() {
			if slices.Contains(spec.Tools, t.Name) {
				c.allowed[t.Name] = true
			}
		}
		if len(c.allowed) == 0 {
			return nil, "", fmt.Errorf("none of these tools is on: %s", strings.Join(spec.Tools, ", "))
		}
	}
	// A model of its own, or a copy that /model cannot change under it.
	if m, ok := a.Provider.(*remoteModel); ok {
		own := *m
		if spec.Model != "" && spec.Model != own.model {
			own.model, own.effort, c.Window = spec.Model, "", nil
		}
		c.Provider = &own
	} else if spec.Model != "" {
		return nil, "", errors.New("this provider cannot run another model")
	}
	s, err := OpenSession(filepath.Join(dir, name))
	if err != nil {
		return nil, "", err
	}
	c.Session = s
	return c, id, nil
}

// lastReply is what a subagent ended with.
func lastReply(s *Session) string {
	if n := len(s.Messages); n > 0 && s.Messages[n-1].Role == "assistant" {
		return textOf(s.Messages[n-1].Content)
	}
	return ""
}

// subagent answers a plugin's "agent/run": with the reply, or for one in the
// background with its id.
func (a *Agent) subagent(ctx context.Context, spec agentSpec) (string, error) {
	if a.parent != nil {
		return "", errors.New("a subagent cannot start another")
	}
	a.tasksMu.Lock()
	running := 0
	for _, t := range a.tasks {
		if t.running() {
			running++
		}
	}
	a.tasksMu.Unlock()
	if spec.Background && running >= maxTasks {
		return "", fmt.Errorf("%d tasks are running already; wait for one", running)
	}
	c, id, err := a.child(spec)
	if err != nil {
		return "", err
	}
	done := func() string { return "" }
	if spec.Worktree {
		if done, err = a.isolate(ctx, c, id); err != nil {
			c.Session.f.Close()
			return "", err
		}
	}
	if !spec.Background {
		defer c.Session.f.Close()
		err = c.Run(ctx, spec.Prompt)
		changes := done()
		if err != nil && changes != "" {
			err = fmt.Errorf("%w%s", err, changes)
		}
		return lastReply(c.Session) + changes, err
	}
	c.unattended, c.fixedPrompts = true, true
	// Taken now: the plugins' prompts can change while it runs.
	c.System += "\n\n" + c.Host.Prompts() + "\n\n" + backgroundNote
	c.Ask = nil
	if c.Window != nil {
		size := c.Window()
		c.Window = func() int { return size }
	}
	bg, cancel := context.WithCancel(context.Background()) // outlives this turn
	t := &bgTask{id: id, prompt: spec.Prompt, cancel: cancel, done: make(chan struct{})}
	a.tasksMu.Lock()
	a.tasks = append(a.tasks, t)
	a.tasksMu.Unlock()
	go func() {
		defer cancel()
		defer c.Session.f.Close()
		t.err = c.Run(bg, spec.Prompt)
		t.reply = lastReply(c.Session) + done()
		close(t.done)
		if !errors.Is(t.err, context.Canceled) {
			a.Status("task " + id + " finished (/tasks)")
		}
	}()
	return "started in the background as task " + id + "; read its answer with task_output", nil
}

func (a *Agent) task(id string) *bgTask {
	a.tasksMu.Lock()
	defer a.tasksMu.Unlock()
	for _, t := range a.tasks {
		if t.id == id {
			return t
		}
	}
	return nil
}

// taskOutput answers a plugin's "agent/output", waiting up to wait seconds.
func (a *Agent) taskOutput(ctx context.Context, id string, wait int) (string, error) {
	t := a.root().task(id)
	if t == nil {
		return "", errors.New("no background task " + id)
	}
	select {
	case <-t.done:
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(time.Duration(min(max(wait, 0), 600)) * time.Second):
		return "task " + id + " is still running", nil
	}
	a.tasksMu.Lock()
	t.told = true
	a.tasksMu.Unlock()
	return t.result(), nil
}

// finished says which background tasks ended since the model last heard.
func (a *Agent) finished() string {
	a.tasksMu.Lock()
	defer a.tasksMu.Unlock()
	var ids []string
	for _, t := range a.tasks {
		if !t.told && !t.running() {
			t.told, ids = true, append(ids, t.id)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	return note + "Background tasks finished: " + strings.Join(ids, ", ") + ". Read them with task_output."
}

// Running counts the background tasks still at work.
func (a *Agent) Running() (n int) {
	a.tasksMu.Lock()
	defer a.tasksMu.Unlock()
	for _, t := range a.tasks {
		if t.running() {
			n++
		}
	}
	return n
}

// StopTasks stops one background task, or all if id is "", and waits for them.
func (a *Agent) StopTasks(id string) (stopped int) {
	a.tasksMu.Lock()
	tasks := slices.Clone(a.tasks)
	a.tasksMu.Unlock()
	for _, t := range tasks {
		if (id == "" || t.id == id) && t.running() {
			t.cancel()
			<-t.done
			stopped++
		}
	}
	return stopped
}

// forgetTasks is for a new conversation, which knows nothing of the old ones.
func (a *Agent) forgetTasks() {
	a.StopTasks("")
	a.tasksMu.Lock()
	a.tasks = nil
	a.tasksMu.Unlock()
}

func (a *Agent) listTasks() string {
	a.tasksMu.Lock()
	defer a.tasksMu.Unlock()
	var out []string
	for _, t := range a.tasks {
		state := "running"
		if !t.running() {
			state = "done   "
			if t.err != nil {
				state = "failed "
			}
		}
		out = append(out, fmt.Sprintf("%s  %s  %s", t.id, state, clip(strings.Join(strings.Fields(t.prompt), " "), 70)))
	}
	if len(out) == 0 {
		return "no background tasks"
	}
	return strings.Join(out, "\n")
}
