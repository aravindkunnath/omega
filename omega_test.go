package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// These run the real plugins as real processes, against a fake model API.

func plugin(t *testing.T, root, name, manifest, script string) {
	t.Helper()
	d := filepath.Join(root, name)
	os.MkdirAll(d, 0o755)
	os.WriteFile(filepath.Join(d, "plugin.json"), []byte(manifest), 0o644)
	os.WriteFile(filepath.Join(d, "main.py"), []byte(script), 0o644)
}

func load(t *testing.T, root string) *Host {
	t.Helper()
	h, err := LoadPlugins(context.Background(), root, t.TempDir(), func(s string) { t.Error(s) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Stop)
	return h
}

func newAgent(t *testing.T, h *Host, p Provider, allow bool) (*Agent, *strings.Builder, *int) {
	t.Helper()
	s, err := OpenSession(filepath.Join(t.TempDir(), "s.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	asks := 0
	return &Agent{Provider: p, Host: h, System: "sys", MaxSteps: 5, Session: s,
		Say: func(x string) { out.WriteString(x + "\n") }, Status: func(string) {},
		Ask: func(string, string, json.RawMessage) bool { asks++; return allow }}, &out, &asks
}

const py = `["python3","${PLUGIN_DIR}/main.py"]`

func TestAnthropicTurnWithTelemetry(t *testing.T) {
	var mu sync.Mutex
	var reqs []map[string]any
	var spans []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		json.Unmarshal(b, &m)
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/v1/traces" {
			rs := m["resourceSpans"].([]any)[0].(map[string]any)
			spans = rs["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
			return
		}
		reqs = append(reqs, m)
		if len(reqs) == 1 {
			io.WriteString(w, `{"stop_reason":"tool_use","usage":{"input_tokens":10,"cache_read_input_tokens":5,"output_tokens":3},"content":[
			 {"type":"thinking","thinking":"hm","signature":"abc"},
			 {"type":"tool_use","id":"t1","name":"write_file","input":{"path":"a/b.txt","content":"hi"}},
			 {"type":"tool_use","id":"t2","name":"read_file","input":{"path":"/x/.env"}}]}`)
			return
		}
		io.WriteString(w, `{"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1},"content":[{"type":"text","text":"done"}]}`)
	}))
	defer srv.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	repo, _ := os.Getwd()
	work := t.TempDir()
	os.Chdir(work)
	defer os.Chdir(repo)

	h := load(t, filepath.Join(repo, "plugins"))
	a, out, asks := newAgent(t, h, &anthropic{srv.URL, "k", "m"}, true)
	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	h.Stop()
	if b, _ := os.ReadFile(filepath.Join(work, "a/b.txt")); string(b) != "hi" {
		t.Errorf("file not written: %q", b)
	}
	if *asks != 1 || strings.TrimSpace(out.String()) != "done" {
		t.Errorf("asks=%d out=%q", *asks, out)
	}
	msgs := reqs[1]["messages"].([]any)
	think := msgs[1].(map[string]any)["content"].([]any)[0].(map[string]any)
	if think["signature"] != "abc" {
		t.Errorf("thinking block changed: %v", think)
	}
	denied := msgs[2].(map[string]any)["content"].([]any)[1].(map[string]any)
	if denied["is_error"] != true || !strings.Contains(denied["content"].(string), "credentials") {
		t.Errorf(".env read was not blocked: %v", denied)
	}
	if !strings.Contains(string(mustJSON(reqs[0]["system"])), "ui-design") {
		t.Error("skills missing from the system prompt")
	}
	if len(spans) != 5 { // 2 model, 2 tool, 1 run
		t.Errorf("got %d spans", len(spans))
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func TestOpenAICompatible(t *testing.T) {
	n := 0
	var second string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		n++
		if n == 1 {
			io.WriteString(w, `{"choices":[{"finish_reason":"tool_calls","message":{"content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"load_skill","arguments":"{\"name\":\"research\"}"}}]}}]}`)
			return
		}
		second = string(b)
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()
	a, out, _ := newAgent(t, load(t, "plugins"), &openai{"openai", srv.URL, "", "m"}, false)
	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(second, `"tool_call_id":"c1"`) || !strings.Contains(second, "sub-questions") || !strings.Contains(out.String(), "ok") {
		t.Errorf("second=%s out=%s", second, out)
	}
}

func TestDeniedCallDoesNotRun(t *testing.T) {
	a, out, asks := newAgent(t, load(t, "plugins"), &manual{}, false)
	f := filepath.Join(t.TempDir(), "no")
	a.Run(context.Background(), `run_command {"command":"touch `+f+`"}`)
	if _, err := os.Stat(f); err == nil || *asks != 1 || !strings.Contains(out.String(), "declined") {
		t.Errorf("asks=%d out=%s", *asks, out)
	}
}

func TestCancelKillsCommand(t *testing.T) {
	h := load(t, "plugins")
	a, _, _ := newAgent(t, h, &manual{}, true)
	f := filepath.Join(t.TempDir(), "late")
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := a.Run(ctx, `run_command {"command":"sleep 2; touch `+f+`"}`)
	if err == nil || time.Since(start) > 1500*time.Millisecond {
		t.Errorf("err=%v after %v", err, time.Since(start))
	}
	time.Sleep(2 * time.Second)
	if _, err := os.Stat(f); err == nil {
		t.Error("the command kept running after cancel")
	}
	if r := h.CallTool(context.Background(), "run_command", json.RawMessage(`{"command":"echo alive"}`)); !strings.Contains(r.Content, "alive") {
		t.Errorf("plugin unusable after cancel: %v", r)
	}
	last := a.Session.Messages[len(a.Session.Messages)-1]
	if last.Content[0].Type != "tool_result" {
		t.Error("cancelled call has no result")
	}
}

func TestGuardFailsClosed(t *testing.T) {
	root := t.TempDir()
	sdk, _ := filepath.Abs("sdk")
	plugin(t, root, "guard", `{"command":`+py+`,"fail_closed":true}`,
		"import sys; sys.path.insert(0, '"+sdk+"')\nfrom omega_plugin import Plugin\nimport os\np=Plugin()\n@p.hook('before_tool')\ndef f(x): os._exit(1)\np.run()")
	h := load(t, root)
	if _, r := h.Hook(context.Background(), "before_tool", json.RawMessage(`{}`)); r.Action != "block" {
		t.Errorf("crashed guard gave %+v", r)
	}
	bad := t.TempDir()
	plugin(t, bad, "guard", `{"command":["does-not-exist"],"fail_closed":true}`, "")
	if _, err := LoadPlugins(context.Background(), bad, t.TempDir(), func(string) {}); err == nil {
		t.Error("started without its guard")
	}
}

func TestMCPServer(t *testing.T) {
	root := t.TempDir()
	plugin(t, root, "demo", `{"command":`+py+`,"protocol":"mcp"}`, `
import json,sys
for line in sys.stdin:
    m=json.loads(line)
    if "id" not in m: continue
    r={"initialize":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"d","version":"1"}},
       "tools/list":{"tools":[{"name":"add","description":"Add","inputSchema":{"type":"object"}}]}}.get(m["method"])
    if m["method"]=="tools/call":
        a=m["params"]["arguments"]; r={"content":[{"type":"text","text":str(a["a"]+a["b"])}]}
    print(json.dumps({"jsonrpc":"2.0","id":m["id"],"result":r}),flush=True)
`)
	h := load(t, root)
	if r := h.CallTool(context.Background(), "demo__add", json.RawMessage(`{"a":2,"b":3}`)); r.Content != "5" || r.IsError {
		t.Errorf("%+v", r)
	}
}

func TestNodePlugin(t *testing.T) {
	h := load(t, "examples")
	if r := h.CallTool(context.Background(), "hello", json.RawMessage(`{"name":"Ada"}`)); r.Content != "Hello Ada, from Node" {
		t.Errorf("%+v", r)
	}
}

func TestSecretsAreNotInherited(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sekret")
	r := load(t, "plugins").CallTool(context.Background(), "run_command", json.RawMessage(`{"command":"env"}`))
	if strings.Contains(r.Content, "sekret") {
		t.Error("API key visible to run_command")
	}
}

func TestWeb(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search" {
			w.Header().Set("content-type", "application/json")
			io.WriteString(w, `{"results":[{"title":"T","url":"http://u","content":"S"}]}`)
			return
		}
		w.Header().Set("content-type", "text/html")
		io.WriteString(w, `<html><head><title>x</title></head><body><script>bad()</script><p>Hi <a href="/z">link</a></p></body></html>`)
	}))
	defer srv.Close()
	t.Setenv("BRAVE_API_KEY", "")
	t.Setenv("SEARXNG_URL", srv.URL)
	t.Setenv("NO_PROXY", "127.0.0.1")
	t.Setenv("no_proxy", "127.0.0.1")
	fetch := json.RawMessage(`{"url":"` + srv.URL + `"}`)
	h := load(t, "plugins")
	if r := h.CallTool(context.Background(), "web_fetch", fetch); !r.IsError || !strings.Contains(r.Content, "private") {
		t.Errorf("local address allowed: %+v", r)
	}
	if r := h.CallTool(context.Background(), "web_search", json.RawMessage(`{"query":"a b"}`)); !strings.Contains(r.Content, "1. T") {
		t.Errorf("%+v", r)
	}
	t.Setenv("WEB_ALLOW_PRIVATE", "1")
	r := load(t, "plugins").CallTool(context.Background(), "web_fetch", fetch)
	if !strings.Contains(r.Content, "Hi link ("+srv.URL+"/z)") || strings.Contains(r.Content, "bad()") {
		t.Errorf("%+v", r)
	}
}

func TestResumeAfterCrash(t *testing.T) {
	f := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(f, []byte(`{"role":"user","content":[{"type":"text","text":"x"}]}
{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"n","input":{}}]}
`), 0o600)
	s, err := OpenSession(f)
	if err != nil || len(s.Messages) != 3 || s.Messages[2].Content[0].ToolUseID != "t" {
		t.Errorf("%v %+v", err, s)
	}
}

func TestHookMessages(t *testing.T) {
	root := t.TempDir()
	hook := func(name, priority, action string) {
		plugin(t, root, name, `{"command":`+py+`,"priority":`+priority+`}`, `
import json, sys
for line in sys.stdin:
    m = json.loads(line)
    r = {"hooks": ["before_tool"]} if m["method"] == "initialize" else {"action": "`+action+`", "message": "from `+name+`"}
    print(json.dumps({"jsonrpc": "2.0", "id": m["id"], "result": r}), flush=True)
`)
	}
	hook("one", "1", "continue")
	hook("two", "2", "block")
	_, r := load(t, root).Hook(context.Background(), "before_tool", json.RawMessage(`{}`))
	if r.Action != "block" || r.Message != "from one\nfrom two" {
		t.Fatalf("got %q %q", r.Action, r.Message)
	}
}
