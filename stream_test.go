package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func sse(t *testing.T, lines ...string) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"stream":true`) {
			t.Error("did not ask for a stream")
		}
		w.Header().Set("content-type", "text/event-stream")
		for _, l := range lines {
			io.WriteString(w, l+"\n\n")
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func complete(p Provider) (*Response, string, error) {
	var shown strings.Builder
	res, err := p.Complete(context.Background(), Request{
		Messages: []Message{{"user", []Block{{Type: "text", Text: "hi"}}}},
		Delta:    func(s string) { shown.WriteString(s) },
	})
	return res, shown.String(), err
}

func TestAnthropicStream(t *testing.T) {
	url := sse(t,
		`event: message_start`+"\n"+`data: {"type":"message_start","message":{"usage":{"input_tokens":5,"cache_read_input_tokens":2}}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
		`data: {"type":"ping"}`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hel"}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"lo"}}`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"t1","name":"read_file","input":{}}}`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"a\"}"}}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`,
		`data: {"type":"message_stop"}`)
	res, shown, err := complete(&anthropic{url, "k", "m"})
	if err != nil {
		t.Fatal(err)
	}
	if shown != "Hello" || res.Stop != "tool_use" || res.InTokens != 7 || res.OutTokens != 9 || len(res.Content) != 3 {
		t.Fatalf("shown %q, got %+v", shown, res)
	}
	think, _ := res.Content[0].MarshalJSON()
	if s := string(think); !strings.Contains(s, `"thinking":"hmm"`) || !strings.Contains(s, `"signature":"sig"`) {
		t.Fatalf("thinking block was not kept: %s", s)
	}
	if res.Content[1].Text != "Hello" || string(res.Content[2].Input) != `{"path":"a"}` {
		t.Fatalf("got %+v", res.Content)
	}
}

func TestOpenAIStream(t *testing.T) {
	url := sse(t,
		`: OPENROUTER PROCESSING`,
		`data: {"choices":[{"delta":{"content":"Hel"}}]}`,
		`data: {"choices":[{"delta":{"content":"lo"}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":""}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"a\"}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":4,"completion_tokens":6}}`,
		`data: [DONE]`)
	res, shown, err := complete(&openai{"openrouter", url, "k", "m"})
	if err != nil {
		t.Fatal(err)
	}
	if shown != "Hello" || res.InTokens != 4 || res.OutTokens != 6 || len(res.Content) != 2 {
		t.Fatalf("shown %q, got %+v", shown, res)
	}
	if c := res.Content[1]; c.ID != "c1" || c.Name != "read_file" || string(c.Input) != `{"path":"a"}` {
		t.Fatalf("got %+v", c)
	}
}

// A reply that breaks off must fail, so a half-sent tool call never runs.
func TestBrokenStreams(t *testing.T) {
	start := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"run_command","arguments":"{\"command\":\"rm"}}]}}]}`
	for name, p := range map[string]Provider{
		"openai cut off":    &openai{"openai", sse(t, start), "", "m"},
		"openai error":      &openai{"openai", sse(t, start, `data: {"error":{"message":"overloaded"}}`), "", "m"},
		"anthropic cut off": &anthropic{sse(t, `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`), "k", "m"},
		"anthropic error":   &anthropic{sse(t, `data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`), "k", "m"},
	} {
		if res, _, err := complete(p); err == nil {
			t.Errorf("%s: want an error, got %+v", name, res)
		}
	}
}

// Streamed text reaches Delta once, with an end mark, and not Say as well.
func TestAgentStreamsOnce(t *testing.T) {
	url := sse(t, `data: {"choices":[{"delta":{"content":"hello"},"finish_reason":"stop"}]}`, `data: [DONE]`)
	a, out, _ := newAgent(t, load(t, "plugins"), &openai{"openai", url, "", "m"}, false)
	var got []string
	a.Delta = func(s string) { got = append(got, s) }
	if err := a.Run(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "|") != "hello|" || strings.Contains(out.String(), "hello") {
		t.Fatalf("delta %q, say %q", got, out.String())
	}
}
