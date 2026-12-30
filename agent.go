package main

// The agent loop: ask the model, run the tools it wants, repeat.

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Agent struct {
	Provider Provider
	Host     *Host
	System   string
	MaxSteps int
	Session  *Session
	Say      func(text string) // model text
	// Delta, if set, receives model text as it arrives, then "" when that reply
	// ends. Text sent this way is not repeated through Say.
	Delta func(text string)
	// Think, if set, receives reasoning summaries as they arrive.
	Think func(text string)
	// Usage is told the tokens of each model call; cached is the part of in that
	// was read from the prompt cache. side marks calls outside the
	// conversation (summaries, subagents), which do not fill its context.
	Usage  func(in, out, cached int, side bool)
	Window func() int                                            // the model's context window, 0 if unknown; may be nil
	Budget float64                                               // dollars one prompt may cost, 0 for no limit
	Spent  Spend                                                 // cost of this conversation, this run
	Status func(text string)                                     // tool activity
	Ask    func(tool, reason string, input json.RawMessage) bool // approval

	parent     *Agent // set in a subagent
	lastTokens int    // how much of the context the last call filled

	// Shared with subagents, so kept in the parent.
	mu                 sync.Mutex // guards Spent, turnUSD, uncounted and Usage calls
	turnUSD            float64
	uncounted          bool       // said this turn that the budget cannot count a call
	askMu, exclusiveMu sync.Mutex // one approval, and one changing tool, at a time

	plan        atomic.Bool // plan mode, see plan.go
	offerPlan   bool        // this turn started in it, so exit_plan_mode is offered
	wasPlanning bool        // the model was last told it is on

	// Set in some subagents.
	allowed      map[string]bool // the only tools it gets, if set
	unattended   bool            // in the background, where nobody can be asked
	fixedPrompts bool            // System already holds the plugins' prompts

	// Question puts a question to you; false means it got no answer. May be nil.
	Question func(Question) (string, bool)
	always   sync.Map // tools you allowed for the session

	tasksMu sync.Mutex
	tasks   []*bgTask // in the background, see agents.go
}

type agentKey struct{}     // the agent a plugin call is made for
type exclusiveKey struct{} // set while exclusiveMu is held

func (a *Agent) root() *Agent {
	if a.parent != nil {
		return a.parent
	}
	return a
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (a *Agent) Run(ctx context.Context, input string) (err error) {
	trace, root, start := randHex(16), randHex(8), time.Now()
	defer func() {
		a.span("run_end", trace, root, "", start, err, nil)
	}()
	if a.parent == nil {
		a.mu.Lock()
		a.turnUSD, a.uncounted = 0, false
		a.mu.Unlock()
	}
	ctx = context.WithValue(ctx, agentKey{}, a)
	content := []Block{{Type: "text", Text: input}}
	// Only what you typed attaches files or hears of tasks, not a subagent's
	// prompt, which a model wrote.
	if a.parent == nil {
		files, names, err := attachments(input)
		if err != nil {
			return err
		}
		if len(files) > 0 {
			a.Status("attached " + strings.Join(names, ", "))
			content = append(content, files...)
		}
		planning := a.Planning()
		switch {
		case planning:
			content = append(content, Block{Type: "text", Text: planOn})
		case a.wasPlanning:
			content = append(content, Block{Type: "text", Text: planOff})
		}
		a.offerPlan, a.wasPlanning = planning, planning
		if done := a.finished(); done != "" {
			content = append(content, Block{Type: "text", Text: done})
		}
	}
	if err := a.Session.Append(Message{"user", content}); err != nil {
		return err
	}
	for step := 0; step < a.MaxSteps; step++ {
		resp, streamed, prefix, err := a.think(ctx, trace, root)
		if err != nil {
			return err
		}
		if len(resp.Content) > 0 { // the APIs reject empty messages
			if err := a.Session.Append(Message{"assistant", stampThinking(resp.Content, prefix)}); err != nil {
				return err
			}
		}
		var calls []Block
		for _, b := range resp.Content {
			switch b.Type {
			case "text":
				if !streamed {
					a.Say(b.Text)
				}
			case "tool_use":
				calls = append(calls, b)
			}
		}
		if len(calls) == 0 {
			if resp.Stop == "max_tokens" || resp.Stop == "refusal" {
				a.Status("stopped early: " + resp.Stop)
			}
			return nil
		}
		// Every tool call needs a result, even when cancelled, or the next
		// request would be rejected.
		if err := a.Session.Append(Message{"user", a.runTools(ctx, trace, root, calls)}); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return fmt.Errorf("stopped after %d steps (raise -max-steps, or say \"continue\")", a.MaxSteps)
}

// tools are what the model is offered. A subagent cannot start more agents.
// Plan mode refuses calls rather than changing this list, which would break the
// prompt cache and drop earlier reasoning.
func (a *Agent) tools() []Tool {
	tools := a.Host.ActiveTools()
	if a.parent != nil {
		tools = slices.DeleteFunc(tools, func(t Tool) bool { return t.Spawns })
	}
	if a.allowed != nil {
		tools = slices.DeleteFunc(tools, func(t Tool) bool { return !a.allowed[t.Name] })
	}
	if a.offerPlan {
		tools = append(tools, exitPlanTool)
	}
	return tools
}

// affordable says whether the budget allows another model call.
func (a *Agent) affordable() error {
	r := a.root()
	if r.Budget <= 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.turnUSD >= r.Budget {
		return fmt.Errorf("stopped: this prompt has cost $%.4f, over the budget of $%g (raise -budget, or say \"continue\")", r.turnUSD, r.Budget)
	}
	return nil
}

// complete makes one model call and counts what it cost.
func (a *Agent) complete(ctx context.Context, req Request, side bool, trace, parent string) (*Response, error) {
	if err := a.affordable(); err != nil {
		return nil, err
	}
	start := time.Now()
	resp, err := a.Provider.Complete(ctx, req)
	data := map[string]any{"provider": a.Provider.Name(), "model": a.Provider.Model()}
	if resp != nil {
		data["input_tokens"], data["output_tokens"], data["stop"] = resp.InTokens, resp.OutTokens, resp.Stop
		data["cache_read_tokens"], data["cache_write_tokens"] = resp.CacheRead, resp.CacheWrite
		r := a.root()
		r.mu.Lock()
		usd, known := r.Spent.add(resp)
		if known {
			data["cost_usd"] = usd
			r.turnUSD += usd
		}
		warn := !known && r.Budget > 0 && !r.uncounted
		r.uncounted = r.uncounted || warn
		if r.Usage != nil {
			r.Usage(resp.InTokens, resp.OutTokens, resp.CacheRead, side || a.parent != nil)
		}
		r.mu.Unlock()
		if warn { // once a prompt
			a.Status(fmt.Sprintf("the budget does not count %s/%s, which reports no cost", a.Provider.Name(), a.Provider.Model()))
		}
	}
	a.span("model_end", trace, randHex(8), parent, start, err, data)
	return resp, err
}

// noTools is added to the system prompt when nothing is on.
const noTools = "You have no tools in this conversation, so do not write tool calls: they would not run. " +
	"If the task needs files, commands or the web, say so, and that the user can turn tools on with /plugins."

// think makes one model call. The before_model hook may rewrite the system
// prompt or messages for this call; the saved session is never changed.
func (a *Agent) think(ctx context.Context, trace, parent string) (resp *Response, streamed bool, prefix string, err error) {
	type view struct {
		System   string    `json:"system"`
		Messages []Message `json:"messages"`
		// For hooks to read; changing them does nothing.
		Window int `json:"context_window"`
		Tokens int `json:"context_tokens"`
	}
	v := view{System: a.System, Messages: a.Session.Messages, Tokens: a.lastTokens}
	if p := a.Host.Prompts(); p != "" && !a.fixedPrompts {
		v.System += "\n\n" + p
	}
	if a.Window != nil {
		v.Window = a.Window()
	}
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, false, "", err
	}
	payload, hr := a.Host.Hook(ctx, "before_model", payload)
	a.show(hr.Message)
	if hr.Action == "block" {
		return nil, false, "", errors.New("blocked before the model call: " + hr.Reason)
	}
	v = view{}
	if err := json.Unmarshal(payload, &v); err != nil {
		return nil, false, "", fmt.Errorf("before_model hook returned a bad payload: %w", err)
	}
	if len(v.Messages) == 0 {
		return nil, false, "", errors.New("before_model hook returned no messages")
	}
	tools := a.tools()
	if len(tools) == 0 { // some models otherwise write calls out as text
		v.System = strings.TrimSpace(v.System + "\n\n" + noTools)
	}
	prefix = prefixID(v.System, tools, v.Messages[0])
	req := Request{System: v.System, Messages: replayable(v.Messages, prefix), Tools: tools}
	thought := false
	if a.Think != nil {
		req.Think = func(s string) {
			if s != "" {
				thought = true
				a.Think(s)
			}
		}
	}
	if a.Delta != nil {
		req.Delta = func(s string) {
			if s != "" {
				streamed = true
				a.Delta(s)
			}
		}
	}
	resp, err = a.complete(ctx, req, false, trace, parent)
	if streamed || thought && a.Delta != nil {
		a.Delta("")
	}
	if resp != nil {
		a.lastTokens = resp.InTokens + resp.OutTokens
	}
	return resp, streamed, prefix, err
}

// summarize answers a plugin's "model/complete": one call with no tools.
func (a *Agent) summarize(ctx context.Context, system, prompt string) (string, error) {
	resp, err := a.complete(ctx, Request{System: system,
		Messages: []Message{{"user", []Block{{Type: "text", Text: prompt}}}}}, true, randHex(16), "")
	if err != nil {
		return "", err
	}
	if resp.Stop == "max_tokens" || resp.Stop == "refusal" {
		return "", errors.New("the model's answer stopped early: " + resp.Stop)
	}
	return textOf(resp.Content), nil
}

func textOf(blocks []Block) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// runTools runs the calls of one reply. Neighbors that only read run at the
// same time; anything else runs by itself, in the order asked.
func (a *Agent) runTools(ctx context.Context, trace, parent string, calls []Block) []Block {
	results := make([]Block, len(calls))
	done := func(i int, r ToolResult) {
		results[i] = Block{Type: "tool_result", ToolUseID: calls[i].ID, Content: r.Content, IsError: r.IsError, Files: r.Files}
	}
	for i := 0; i < len(calls); {
		end := i + 1
		if a.Host.parallel(calls[i].Name) {
			for end < len(calls) && a.Host.parallel(calls[end].Name) {
				end++
			}
		}
		// Checks and approvals go one by one; only the tools themselves overlap.
		batch := make([]*toolRun, end-i)
		for j := range batch {
			batch[j] = a.before(ctx, calls[i+j])
		}
		var wg sync.WaitGroup
		for _, t := range batch {
			wg.Add(1)
			go func() { defer wg.Done(); a.invoke(ctx, t) }()
		}
		wg.Wait()
		for j, t := range batch {
			done(i+j, a.after(ctx, trace, parent, t))
		}
		i = end
	}
	return results
}

// show puts a hook's message on screen.
func (a *Agent) show(message string) {
	if message != "" {
		a.Status(clean(message))
	}
}

type toolPayload struct {
	Tool   string          `json:"tool"`
	Input  json.RawMessage `json:"input"`
	Result *ToolResult     `json:"result,omitempty"`
}

// toolRun is one tool call on its way through before_tool, approval, the tool
// and after_tool.
type toolRun struct {
	name    string
	input   json.RawMessage
	start   time.Time
	outcome string
	result  *ToolResult // set once nothing more is to run
}

func (a *Agent) before(ctx context.Context, b Block) (t *toolRun) {
	t = &toolRun{name: b.Name, input: b.Input, start: time.Now(), outcome: "ran"}
	stop := func(outcome, content string) *toolRun {
		t.outcome, t.result = outcome, &ToolResult{Content: content, IsError: true}
		return t
	}
	if ctx.Err() != nil {
		return stop("cancelled", "cancelled by the user")
	}
	if a.parent != nil && a.Host.byName[b.Name].Spawns {
		return stop("blocked", "a subagent does not have "+b.Name)
	}
	if b.Name == exitPlan && a.offerPlan {
		r := a.leavePlan(ctx, b.Input)
		t.outcome, t.result = "ran", &r
		if r.IsError {
			t.outcome = "denied"
		}
		return t
	}
	if a.allowed != nil && !a.allowed[b.Name] {
		return stop("blocked", "this agent does not have "+b.Name)
	}
	if a.Planning() && !a.Host.parallel(b.Name) {
		return stop("blocked", "blocked: plan mode is on. Call "+exitPlan+" with your plan to ask to start.")
	}
	payload, err := json.Marshal(toolPayload{Tool: b.Name, Input: b.Input})
	if err != nil {
		return stop("blocked", err.Error())
	}
	payload, hr := a.Host.Hook(ctx, "before_tool", payload)
	a.show(hr.Message)
	call := toolPayload{}
	if err := json.Unmarshal(payload, &call); err != nil || call.Tool != b.Name {
		return stop("blocked", "a before_tool hook returned a bad payload")
	}
	t.input = call.Input
	if hr.Action == "block" {
		a.Status(fmt.Sprintf("blocked %s: %s", b.Name, hr.Reason))
		return stop("blocked", "blocked: "+hr.Reason)
	}
	if hr.Action == "ask" && !a.granted(b.Name) {
		if a.unattended {
			a.Status("declined " + b.Name + ": it needs approval")
			return stop("denied", "declined: this needs the user's approval, which a background task cannot ask for")
		}
		if !a.approve(ctx, b.Name, hr.Reason, call.Input) {
			return stop("denied", "the user declined this call")
		}
	}
	a.Status(fmt.Sprintf("%s %s", b.Name, clip(string(call.Input), 160)))
	return t
}

func (a *Agent) approve(ctx context.Context, tool, reason string, input json.RawMessage) bool {
	r := a.root()
	r.askMu.Lock()
	defer r.askMu.Unlock()
	// It may have been allowed for the session while this one waited.
	return ctx.Err() == nil && (a.granted(tool) || a.Ask(tool, reason, input))
}

// Allow lets a tool run for the rest of the session without asking.
func (a *Agent) Allow(tool string) {
	if tool != exitPlan { // each plan is its own question
		a.root().always.Store(tool, true)
	}
}

func (a *Agent) granted(tool string) bool {
	_, ok := a.root().always.Load(tool)
	return ok
}

// invoke runs the tool, unless it was stopped before.
func (a *Agent) invoke(ctx context.Context, t *toolRun) {
	if t.result != nil {
		return
	}
	// Tools that change things take turns, across subagents too.
	if held, _ := ctx.Value(exclusiveKey{}).(bool); !held && !a.Host.parallel(t.name) {
		r := a.root()
		r.exclusiveMu.Lock()
		defer r.exclusiveMu.Unlock()
		ctx = context.WithValue(ctx, exclusiveKey{}, true)
	}
	t.start = time.Now() // do not count the wait for approval
	if ctx.Err() != nil {
		t.outcome, t.result = "cancelled", &ToolResult{Content: "cancelled by the user", IsError: true}
		return
	}
	res := a.Host.CallTool(ctx, t.name, t.input)
	t.result = &res
}

func (a *Agent) after(ctx context.Context, trace, parent string, t *toolRun) (r ToolResult) {
	defer func() {
		var err error
		if r.IsError {
			err = errors.New("tool error") // no content: it may be private
		}
		a.span("tool_end", trace, randHex(8), parent, t.start, err, map[string]any{"tool": t.name, "outcome": t.outcome})
	}()
	r = *t.result
	if t.outcome != "ran" || t.name == exitPlan && a.offerPlan {
		return r
	}
	payload, _ := json.Marshal(toolPayload{t.name, t.input, &r})
	payload, hr := a.Host.Hook(ctx, "after_tool", payload)
	a.show(hr.Message)
	if hr.Action == "block" {
		t.outcome = "blocked"
		return ToolResult{Content: "result withheld: " + hr.Reason, IsError: true}
	}
	var after toolPayload
	if json.Unmarshal(payload, &after) == nil && after.Result != nil {
		r = *after.Result
	}
	return r
}

func (a *Agent) span(event, trace, id, parent string, start time.Time, err error, data map[string]any) {
	d := map[string]any{"trace_id": trace, "span_id": id, "parent_id": parent,
		"start_ns": start.UnixNano(), "end_ns": time.Now().UnixNano()}
	for k, v := range data {
		d[k] = v
	}
	if err != nil {
		d["error"] = err.Error()
	}
	a.Host.Emit(event, d)
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// Session is an append-only JSONL file, one message per line.
type Session struct {
	Path     string
	Messages []Message
	f        *os.File
}

func OpenSession(path string) (*Session, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	s := &Session{Path: path, f: f}
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 256<<20) // a line may hold several attached files
	for sc.Scan() {
		var m Message
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			f.Close()
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		s.Messages = append(s.Messages, m)
	}
	if err := sc.Err(); err != nil {
		f.Close()
		return nil, err
	}
	// If omega died mid-tool, answer the open calls so it can resume.
	if n := len(s.Messages); n > 0 && s.Messages[n-1].Role == "assistant" {
		var fix []Block
		for _, b := range s.Messages[n-1].Content {
			if b.Type == "tool_use" {
				fix = append(fix, Block{Type: "tool_result", ToolUseID: b.ID, IsError: true,
					Content: "interrupted: it is unknown whether this ran"})
			}
		}
		if fix != nil {
			return s, s.Append(Message{"user", fix})
		}
	}
	return s, nil
}

func (s *Session) Append(m Message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if _, err := s.f.Write(append(b, '\n')); err != nil {
		return err
	}
	s.Messages = append(s.Messages, m)
	return nil
}
