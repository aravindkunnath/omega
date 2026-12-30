package main

// The model APIs. This code runs inside the provider plugins (see serve.go);
// the core only talks to providers over the plugin protocol. Add one here and
// in NewProvider, or write a plugin in any language (PROTOCOL.md).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

type Block struct {
	Type      string          `json:"type"` // text, tool_use, tool_result, ...
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Files     []Block         `json:"files,omitempty"` // of a tool result, see media.go

	// Block types we do not model (such as thinking) must go back to the API
	// byte for byte, so keep them as received.
	raw json.RawMessage
}

type plainBlock Block

func (b *Block) UnmarshalJSON(d []byte) error {
	var t struct{ Type string }
	if err := json.Unmarshal(d, &t); err != nil {
		return err
	}
	switch t.Type {
	case "text", "tool_use", "tool_result":
		return json.Unmarshal(d, (*plainBlock)(b))
	}
	*b = Block{Type: t.Type, raw: append(json.RawMessage(nil), d...)}
	return nil
}

func (b Block) MarshalJSON() ([]byte, error) {
	if b.raw != nil {
		return b.raw, nil
	}
	return json.Marshal(plainBlock(b))
}

type Message struct {
	Role    string  `json:"role"`
	Content []Block `json:"content"`
}

type Request struct {
	System   string
	Messages []Message
	Tools    []Tool
	Delta    func(text string) // if set, the reply is streamed through it
	Think    func(text string) // if set, reasoning summaries are asked for and streamed
	Effort   string            // reasoning effort; "" leaves the model's default
}

type Response struct {
	Content   []Block
	Stop      string
	InTokens  int // all input tokens, cached ones included
	OutTokens int
	// Parts of InTokens that were read from or written to the prompt cache,
	// which providers charge for differently.
	CacheRead, CacheWrite int
	Cost                  *float64 // dollars, if the provider says; nil if not
}

// Claude models that take adaptive thinking and an effort level. Others get
// neither, as the API would reject the request.
var adaptiveClaude = regexp.MustCompile(`claude-((fable|mythos)-|(opus|sonnet)-(4-[6-9]|[5-9])|haiku-[5-9])`)

type Provider interface {
	Name() string
	Model() string
	Complete(ctx context.Context, r Request) (*Response, error)
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func NewProvider(kind, model string) (Provider, error) {
	switch kind {
	case "anthropic":
		if model == "" {
			model = "claude-sonnet-5-6"
		}
		key := os.Getenv("ANTHROPIC_API_KEY")
		if key == "" {
			return nil, errors.New("set ANTHROPIC_API_KEY, or try -provider manual (no key needed)")
		}
		return &anthropic{env("ANTHROPIC_BASE_URL", "https://api.anthropic.com"), key, model}, nil
	case "openai": // also Ollama, LM Studio, vLLM, ...
		if model == "" {
			return nil, errors.New("the openai provider needs -model")
		}
		return &openai{"openai", env("OPENAI_BASE_URL", "https://api.openai.com/v1"), os.Getenv("OPENAI_API_KEY"), model}, nil
	case "openrouter":
		if model == "" {
			return nil, errors.New("the openrouter provider needs -model, such as anthropic/<model> (see openrouter.ai/models)")
		}
		key := os.Getenv("OPENROUTER_API_KEY")
		if key == "" {
			return nil, errors.New("set OPENROUTER_API_KEY")
		}
		return &openai{"openrouter", env("OPENROUTER_BASE_URL", "https://openrouter.ai/api/v1"), key, model}, nil
	case "manual":
		return &manual{}, nil
	}
	return nil, fmt.Errorf("unknown provider %q (anthropic, openai, openrouter or manual)", kind)
}

// post retries rate limits, server errors and network errors. An event stream
// goes to stream and is never retried, as part of it may already be on screen.
// A server that ignores the request to stream is read as plain JSON into out.
func post(ctx context.Context, url string, headers map[string]string, body, out any, stream func(io.Reader) error) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
		if err != nil {
			return err
		}
		req.Header.Set("content-type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		for name, values := range extraHeaders {
			req.Header[name] = values
		}
		var data []byte
		status := 0
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			status = resp.StatusCode
			if status == 200 && stream != nil && strings.HasPrefix(resp.Header.Get("content-type"), "text/event-stream") {
				err = stream(resp.Body)
				resp.Body.Close()
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return err
			}
			data, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		if err == nil && status == 200 {
			return json.Unmarshal(data, out)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			if len(data) > 1000 {
				data = data[:1000]
			}
			err = fmt.Errorf("model API returned %d: %s", status, data)
			if status != 429 && status < 500 {
				return err
			}
		}
		if try == 3 {
			return err
		}
		select {
		case <-time.After(time.Second << try):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// ---- Anthropic Messages API ----

type anthropic struct{ base, key, model string }

func (a *anthropic) Name() string  { return "anthropic" }
func (a *anthropic) Model() string { return a.model }

func (a *anthropic) Complete(ctx context.Context, r Request) (*Response, error) {
	tools := []map[string]any{}
	for _, t := range r.Tools {
		tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "input_schema": t.InputSchema})
	}
	body := map[string]any{
		"model": a.model, "max_tokens": 16000, "messages": cachedHistory(withFiles(r.Messages)), "tools": tools,
	}
	if r.System != "" { // caches the tools and system prompt between calls
		body["system"] = []map[string]any{{"type": "text", "text": r.System, "cache_control": map[string]string{"type": "ephemeral"}}}
	}
	if adaptiveClaude.MatchString(a.model) {
		if r.Delta != nil {
			body["max_tokens"] = 64000 // room to think; safe only when streaming
		}
		if r.Effort != "" {
			body["output_config"] = map[string]string{"effort": r.Effort}
		}
		// With neither set, send nothing and keep the model's own behavior.
		if r.Think != nil || r.Effort != "" {
			display := "omitted"
			if r.Think != nil {
				display = "summarized"
			}
			body["thinking"] = map[string]string{"type": "adaptive", "display": display}
		}
	}
	var out struct {
		Content []Block `json:"content"`
		Stop    string  `json:"stop_reason"`
		Usage   usage   `json:"usage"`
	}
	var streamed *Response
	var stream func(io.Reader) error
	if r.Delta != nil {
		body["stream"] = true
		stream = func(body io.Reader) (err error) {
			streamed, err = anthropicStream(body, r.Delta, r.Think)
			return err
		}
	}
	err := post(ctx, a.base+"/v1/messages", map[string]string{"x-api-key": a.key, "anthropic-version": "2023-06-01"}, body, &out, stream)
	if err != nil || streamed != nil {
		return streamed, err
	}
	u := out.Usage
	return &Response{Content: out.Content, Stop: out.Stop, InTokens: u.In + u.Read + u.Create, OutTokens: u.Out,
		CacheRead: u.Read, CacheWrite: u.Create}, nil
}

// cachedHistory marks the ends of the last two user messages as cache
// breakpoints. The last one stores the conversation so far; the one before is
// where the previous call stored it, so it is found however much was added. With
// the one on the system prompt, that is 3 of the 4 the API allows.
func cachedHistory(msgs []Message) []Message {
	out := slices.Clone(msgs)
	for i, marked := len(out)-1, 0; i >= 0 && marked < 2; i-- {
		n := len(out[i].Content) - 1
		if out[i].Role != "user" || n < 0 {
			continue
		}
		// Other blocks kept as received are not to be touched.
		if last := out[i].Content[n]; last.raw != nil && last.Type != "tool_result" && !isMedia(last) {
			continue
		}
		b, err := json.Marshal(out[i].Content[n])
		if err != nil {
			continue
		}
		out[i].Content = slices.Clone(out[i].Content)
		out[i].Content[n].raw = append(b[:len(b)-1], `,"cache_control":{"type":"ephemeral"}}`...)
		marked++
	}
	return out
}

// ---- OpenAI-compatible chat completions ----

type openai struct{ name, base, key, model string }

func (o *openai) Name() string  { return o.name }
func (o *openai) Model() string { return o.model }

type oaCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func (o *openai) Complete(ctx context.Context, r Request) (*Response, error) {
	msgs := []map[string]any{{"role": "system", "content": r.System}}
	for _, m := range r.Messages {
		var text []string
		var calls []oaCall
		var files, results []map[string]any // attached, and from tool results
		for _, b := range m.Content {
			switch b.Type {
			case "text":
				text = append(text, b.Text)
			case "tool_use":
				c := oaCall{ID: b.ID, Type: "function"}
				c.Function.Name, c.Function.Arguments = b.Name, string(b.Input)
				calls = append(calls, c)
			case "tool_result":
				msgs = append(msgs, map[string]any{"role": "tool", "tool_call_id": b.ToolUseID, "content": b.Content})
				for _, f := range b.Files {
					results = append(results, openaiPart(f))
				}
			case "image", "document":
				files = append(files, openaiPart(b))
			}
		}
		// A tool message holds only text, so its files follow as yours.
		if len(results) > 0 {
			files = append(append(results, map[string]any{"type": "text", "text": "(Files returned by the tool calls above.)"}), files...)
		}
		if len(text) == 0 && len(calls) == 0 && len(files) == 0 {
			continue
		}
		msg := map[string]any{"role": m.Role, "content": strings.Join(text, "\n")}
		if len(calls) > 0 {
			msg["tool_calls"] = calls
		}
		if len(files) > 0 {
			parts := files
			if len(text) > 0 {
				parts = append([]map[string]any{{"type": "text", "text": strings.Join(text, "\n")}}, files...)
			}
			msg["content"] = parts
		}
		msgs = append(msgs, msg)
	}
	body := map[string]any{"model": o.model, "messages": msgs}
	// Claude caches only when asked, through OpenRouter too.
	if o.name == "openrouter" && strings.HasPrefix(o.model, "anthropic/") {
		body["cache_control"] = map[string]string{"type": "ephemeral"}
	}
	if r.Effort != "" {
		if o.name == "openrouter" {
			body["reasoning"] = map[string]string{"effort": r.Effort}
		} else {
			body["reasoning_effort"] = r.Effort
		}
	}
	if len(r.Tools) > 0 {
		tools := []map[string]any{}
		for _, t := range r.Tools {
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
				"name": t.Name, "description": t.Description, "parameters": t.InputSchema}})
		}
		body["tools"] = tools
	}
	headers := map[string]string{}
	if o.key != "" {
		headers["authorization"] = "Bearer " + o.key
	}
	var out struct {
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct {
				Content string   `json:"content"`
				Calls   []oaCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage oaUsage `json:"usage"`
		// Some gateways, OpenRouter among them, can report a failure with status 200.
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	var streamed *Response
	var stream func(io.Reader) error
	if r.Delta != nil {
		body["stream"] = true
		body["stream_options"] = map[string]bool{"include_usage": true}
		stream = func(body io.Reader) (err error) {
			streamed, err = openaiStream(body, o.name, r.Delta, r.Think)
			return err
		}
	}
	err := post(ctx, strings.TrimRight(o.base, "/")+"/chat/completions", headers, body, &out, stream)
	if err != nil || streamed != nil {
		return streamed, err
	}
	if out.Error != nil {
		return nil, fmt.Errorf("model API error: %s", out.Error.Message)
	}
	if len(out.Choices) == 0 {
		return nil, errors.New("model returned no choices")
	}
	c := out.Choices[0]
	res := &Response{Stop: c.Finish}
	out.Usage.fill(res, o.name)
	if c.Finish == "length" {
		res.Stop = "max_tokens"
	}
	if c.Message.Content != "" {
		res.Content = append(res.Content, Block{Type: "text", Text: c.Message.Content})
	}
	for _, call := range c.Message.Calls {
		res.Content = append(res.Content, Block{Type: "tool_use", ID: call.ID, Name: call.Function.Name, Input: toolInput(call.Function.Arguments)})
	}
	return res, nil
}

// oaUsage is the usage block of an OpenAI-compatible reply.
type oaUsage struct {
	In      int `json:"prompt_tokens"` // cached ones included
	Out     int `json:"completion_tokens"`
	Details struct {
		Read  int `json:"cached_tokens"`
		Write int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	Cost *float64 `json:"cost"` // OpenRouter, in credits, which are dollars
}

func (u *oaUsage) fill(res *Response, provider string) {
	res.InTokens, res.OutTokens = u.In, u.Out
	res.CacheRead, res.CacheWrite = u.Details.Read, u.Details.Write
	if provider == "openrouter" { // other gateways may use the field differently
		res.Cost = u.Cost
	}
}

// ---- manual: you play the model. Type: tool_name {"json":"input"} ----

type manual struct{ n int }

func (*manual) Name() string  { return "manual" }
func (*manual) Model() string { return "you" }

func (m *manual) Complete(_ context.Context, r Request) (*Response, error) {
	last := r.Messages[len(r.Messages)-1].Content
	b := last[len(last)-1]
	if b.Type != "tool_result" { // what you typed is first
		b = last[0]
	}
	say := func(s string) (*Response, error) {
		return &Response{Content: []Block{{Type: "text", Text: s}}, Stop: "end_turn"}, nil
	}
	if b.Type == "tool_result" {
		if b.IsError {
			return say("[error] " + b.Content)
		}
		if len(b.Files) > 0 {
			return say(fmt.Sprintf("%s\n[with %d file(s)]", b.Content, len(b.Files)))
		}
		return say(b.Content)
	}
	name, input, _ := strings.Cut(strings.TrimSpace(b.Text), " ")
	for _, t := range r.Tools {
		if t.Name == name {
			if input == "" {
				input = "{}"
			}
			if !json.Valid([]byte(input)) {
				return say("That input is not valid JSON.")
			}
			m.n++
			return &Response{Content: []Block{{Type: "tool_use", ID: fmt.Sprintf("manual_%d", m.n), Name: name, Input: json.RawMessage(input)}}, Stop: "tool_use"}, nil
		}
	}
	return say(`Type a tool call, such as: read_file {"path":"README.md"}   (/tools lists them)`)
}
