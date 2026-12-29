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
	Think  func(text string)
	Usage  func(in, out int)                                     // tokens of the latest model call
	Prices map[string]Price                                      // for providers that do not report cost
	Spent  Spend                                                 // cost of this conversation, this run
	Status func(text string)                                     // tool activity
	Ask    func(tool, reason string, input json.RawMessage) bool // approval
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
	if err := a.Session.Append(Message{"user", []Block{{Type: "text", Text: input}}}); err != nil {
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
		var results []Block
		for _, b := range resp.Content {
			switch b.Type {
			case "text":
				if !streamed {
					a.Say(b.Text)
				}
			case "tool_use":
				r := ToolResult{"not run: your reply hit the output limit, so this input may be cut off. Send a smaller call.", true}
				if resp.Stop != "max_tokens" {
					r = a.act(ctx, trace, root, b)
				}
				if r.Content == "" {
					r.Content = "(no output)"
				}
				results = append(results, Block{Type: "tool_result", ToolUseID: b.ID, Content: r.Content, IsError: r.IsError})
			}
		}
		if len(results) == 0 {
			if resp.Stop == "max_tokens" || resp.Stop == "refusal" {
				a.Status("stopped early: " + resp.Stop)
			}
			return nil
		}
		// Every tool call needs a result, even when cancelled, or the next
		// request would be rejected.
		if err := a.Session.Append(Message{"user", results}); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return fmt.Errorf("stopped after %d steps (raise -max-steps, or say \"continue\")", a.MaxSteps)
}

// think makes one model call. The before_model hook may rewrite the system
// prompt or messages for this call; the saved session is never changed.
func (a *Agent) think(ctx context.Context, trace, parent string) (resp *Response, streamed bool, prefix string, err error) {
	type view struct {
		System   string    `json:"system"`
		Messages []Message `json:"messages"`
	}
	v := view{a.System, a.Session.Messages}
	if p := a.Host.Prompts(); p != "" {
		v.System += "\n\n" + p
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
	start := time.Now()
	tools := a.Host.ActiveTools()
	prefix = prefixID(v.System, tools)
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
	resp, err = a.Provider.Complete(ctx, req)
	if streamed || thought && a.Delta != nil {
		a.Delta("")
	}
	data := map[string]any{"provider": a.Provider.Name(), "model": a.Provider.Model()}
	if resp != nil {
		data["input_tokens"], data["output_tokens"], data["stop"] = resp.InTokens, resp.OutTokens, resp.Stop
	}
	if resp != nil {
		usd, known := a.Spent.add(a.Prices, a.Provider.Name(), a.Provider.Model(), resp)
		data["cache_read_tokens"], data["cache_write_tokens"] = resp.CacheRead, resp.CacheWrite
		if known {
			data["cost_usd"] = usd
		}
	}
	if resp != nil && a.Usage != nil {
		a.Usage(resp.InTokens, resp.OutTokens)
	}
	a.span("model_end", trace, randHex(8), parent, start, err, data)
	return resp, streamed, prefix, err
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

// act runs one tool call through before_tool, approval, the tool, after_tool.
func (a *Agent) act(ctx context.Context, trace, parent string, b Block) (res ToolResult) {
	start := time.Now()
	outcome := "ran"
	defer func() {
		var err error
		if res.IsError {
			err = errors.New("tool error") // no content: it may be private
		}
		a.span("tool_end", trace, randHex(8), parent, start, err, map[string]any{"tool": b.Name, "outcome": outcome})
	}()
	if ctx.Err() != nil {
		outcome = "cancelled"
		return ToolResult{"cancelled by the user", true}
	}
	payload, err := json.Marshal(toolPayload{Tool: b.Name, Input: b.Input})
	if err != nil {
		return ToolResult{err.Error(), true}
	}
	payload, hr := a.Host.Hook(ctx, "before_tool", payload)
	a.show(hr.Message)
	call := toolPayload{}
	if err := json.Unmarshal(payload, &call); err != nil || call.Tool != b.Name {
		outcome = "blocked"
		return ToolResult{"a before_tool hook returned a bad payload", true}
	}
	if hr.Action == "block" {
		outcome = "blocked"
		a.Status(fmt.Sprintf("blocked %s: %s", b.Name, hr.Reason))
		return ToolResult{"blocked: " + hr.Reason, true}
	}
	if hr.Action == "ask" && !a.Ask(b.Name, hr.Reason, call.Input) {
		outcome = "denied"
		return ToolResult{"the user declined this call", true}
	}
	a.Status(fmt.Sprintf("%s %s", b.Name, clip(string(call.Input), 160)))
	start = time.Now() // do not count the wait for approval
	r := a.Host.CallTool(ctx, b.Name, call.Input)

	payload, _ = json.Marshal(toolPayload{b.Name, call.Input, &r})
	payload, hr = a.Host.Hook(ctx, "after_tool", payload)
	a.show(hr.Message)
	if hr.Action == "block" {
		outcome = "blocked"
		return ToolResult{"result withheld: " + hr.Reason, true}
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
	sc.Buffer(nil, 64<<20)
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
