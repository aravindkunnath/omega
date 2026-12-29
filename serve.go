package main

// The built-in provider plugins are omega itself, started as
// "omega provider <name>". They speak the same protocol as any other plugin and
// get only the environment variables their manifest lists.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"time"
)

// completeParams is the request of "complete", "models" and "check".
type completeParams struct {
	Provider string      `json:"provider"`
	Model    string      `json:"model"`
	Effort   string      `json:"effort,omitempty"`
	Thinking bool        `json:"thinking,omitempty"` // stream reasoning summaries
	Stream   bool        `json:"stream,omitempty"`
	System   string      `json:"system,omitempty"`
	Messages []Message   `json:"messages,omitempty"`
	Tools    []Tool      `json:"tools,omitempty"`
	Headers  http.Header `json:"headers,omitempty"`
}

type completeResult struct {
	Content  []Block `json:"content"`
	Stop     string  `json:"stop"`
	InTokens int     `json:"input_tokens"`
	Out      int     `json:"output_tokens"`

	CacheRead  int      `json:"cache_read_tokens,omitempty"`
	CacheWrite int      `json:"cache_write_tokens,omitempty"`
	Cost       *float64 `json:"cost,omitempty"` // dollars
}

// ModelInfo is one entry of a provider's model list.
type ModelInfo struct {
	ID      string   `json:"id"`
	Name    string   `json:"name,omitempty"`
	Efforts []string `json:"efforts,omitempty"`
	Context int      `json:"context,omitempty"` // context window in tokens, if known
}

var allEfforts = []string{"low", "medium", "high", "xhigh", "max"}

func serveProvider(kind string, in io.Reader, out io.Writer) error {
	signal.Ignore(os.Interrupt) // cancelling arrives as a notification
	var mu sync.Mutex           // guards out and cancels
	cancels := map[string]context.CancelFunc{}
	var headers sync.Once
	send := func(m any) {
		b, err := json.Marshal(m)
		if err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		out.Write(append(b, '\n'))
	}
	br := bufio.NewReader(in)
	for {
		line, err := br.ReadBytes('\n')
		var m rpcMsg
		if len(line) > 0 && json.Unmarshal(line, &m) == nil {
			switch {
			case m.Method == "notifications/cancelled":
				var p struct {
					RequestID json.RawMessage `json:"requestId"`
				}
				json.Unmarshal(m.Params, &p)
				mu.Lock()
				if c := cancels[string(p.RequestID)]; c != nil {
					c()
				}
				mu.Unlock()
			case len(m.ID) > 0:
				ctx, cancel := context.WithCancel(context.Background())
				mu.Lock()
				cancels[string(m.ID)] = cancel
				mu.Unlock()
				go func(m rpcMsg) {
					defer cancel()
					var p completeParams
					json.Unmarshal(m.Params, &p)
					if len(p.Headers) > 0 {
						headers.Do(func() { extraHeaders = p.Headers })
					}
					result, err := answerProvider(ctx, kind, m.Method, p, func(kind, text string) {
						send(map[string]any{"jsonrpc": "2.0", "method": "delta",
							"params": map[string]any{"requestId": m.ID, "kind": kind, "text": text}})
					})
					reply := rpcMsg{JSONRPC: "2.0", ID: m.ID}
					if err != nil {
						reply.Error = &rpcError{-32603, err.Error()}
					} else if reply.Result, err = json.Marshal(result); err != nil {
						reply.Error = &rpcError{-32603, err.Error()}
					}
					send(reply)
					mu.Lock()
					delete(cancels, string(m.ID))
					mu.Unlock()
				}(m)
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func answerProvider(ctx context.Context, kind, method string, p completeParams, delta func(kind, text string)) (any, error) {
	switch method {
	case "initialize":
		desc := map[string]string{"anthropic": "Claude API", "openai": "OpenAI-compatible APIs, Ollama included",
			"openrouter": "OpenRouter", "manual": "you play the model, no key needed"}[kind]
		if desc == "" {
			return nil, fmt.Errorf("unknown provider %q", kind)
		}
		return map[string]any{"providers": []ProviderInfo{{Name: kind, Description: desc}}}, nil
	case "check": // is it usable, and which model is the default?
		prov, err := NewProvider(kind, p.Model)
		if err != nil {
			return nil, err
		}
		return map[string]string{"model": prov.Model()}, nil
	case "models":
		list, err := listModels(ctx, kind)
		return map[string]any{"models": list}, err
	case "complete":
		prov, err := NewProvider(kind, p.Model)
		if err != nil {
			return nil, err
		}
		r := Request{System: p.System, Messages: p.Messages, Tools: p.Tools, Effort: p.Effort}
		if p.Stream {
			r.Delta = func(s string) { delta("text", s) }
		}
		if p.Thinking {
			r.Think = func(s string) { delta("thinking", s) }
		}
		res, err := prov.Complete(ctx, r)
		if err != nil {
			return nil, err
		}
		return completeResult{res.Content, res.Stop, res.InTokens, res.OutTokens, res.CacheRead, res.CacheWrite, res.Cost}, nil
	}
	return nil, errors.New("unknown method " + method)
}

func listModels(ctx context.Context, kind string) ([]ModelInfo, error) {
	var url string
	headers := map[string]string{}
	switch kind {
	case "manual":
		return []ModelInfo{{ID: "you"}}, nil
	case "anthropic":
		url = env("ANTHROPIC_BASE_URL", "https://api.anthropic.com") + "/v1/models?limit=1000"
		headers["x-api-key"], headers["anthropic-version"] = os.Getenv("ANTHROPIC_API_KEY"), "2023-06-01"
	case "openai":
		url = strings.TrimRight(env("OPENAI_BASE_URL", "https://api.openai.com/v1"), "/") + "/models"
		if k := os.Getenv("OPENAI_API_KEY"); k != "" {
			headers["authorization"] = "Bearer " + k
		}
	case "openrouter":
		url = strings.TrimRight(env("OPENROUTER_BASE_URL", "https://openrouter.ai/api/v1"), "/") + "/models"
		headers["authorization"] = "Bearer " + os.Getenv("OPENROUTER_API_KEY")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for name, values := range extraHeaders {
		req.Header[name] = values
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return nil, fmt.Errorf("model list returned %d: %s", resp.StatusCode, b)
	}
	var out struct {
		Data []struct {
			ID           string `json:"id"`
			DisplayName  string `json:"display_name"`
			Name         string `json:"name"`
			MaxInput     int    `json:"max_input_tokens"` // Anthropic
			Length       int    `json:"context_length"`   // OpenRouter
			Capabilities struct {
				Effort map[string]json.RawMessage `json:"effort"`
			} `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	list := []ModelInfo{}
	for _, d := range out.Data {
		m := ModelInfo{ID: d.ID, Name: d.DisplayName, Context: max(d.MaxInput, d.Length)}
		if m.Name == "" {
			m.Name = d.Name
		}
		for _, level := range allEfforts {
			var s struct{ Supported bool }
			if json.Unmarshal(d.Capabilities.Effort[level], &s) == nil && s.Supported {
				m.Efforts = append(m.Efforts, level)
			}
		}
		list = append(list, m)
	}
	slices.SortFunc(list, func(a, b ModelInfo) int { return strings.Compare(a.ID, b.ID) })
	return list, nil
}
