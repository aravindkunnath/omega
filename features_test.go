package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// fakeClaude answers each request with what reply returns for its body.
func fakeClaude(t *testing.T, reply func(body string) string) Provider {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		io.WriteString(w, reply(string(b)))
	}))
	t.Cleanup(srv.Close)
	return &anthropic{srv.URL, "k", "claude-sonnet-5-6"}
}

func says(text string) string {
	return `{"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1},"content":[{"type":"text","text":"` + text + `"}]}`
}

func calls(tools ...string) string { // name, input pairs
	var blocks []string
	for i := 0; i < len(tools); i += 2 {
		blocks = append(blocks, fmt.Sprintf(`{"type":"tool_use","id":"c%d","name":"%s","input":%s}`, i, tools[i], tools[i+1]))
	}
	return `{"stop_reason":"tool_use","usage":{"input_tokens":1000000,"output_tokens":0},"content":[` + strings.Join(blocks, ",") + `]}`
}

var source, _ = os.Getwd()

// standardPlugins loads the built-in plugins named, plus prompt and permissions.
func standardPlugins(t *testing.T, names ...string) *Host {
	t.Helper()
	dir := filepath.Join(source, "plugins") // a test may have changed folder
	on := startingPlugins(optionalPlugins(), nil, "")
	for _, n := range names {
		on[n] = true
	}
	h, err := loadPlugins(context.Background(), dir, t.TempDir(), on, func(s string) { t.Error(s) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Stop)
	return h
}

func TestHistoryIsCached(t *testing.T) {
	var reqs []string
	p := fakeClaude(t, func(body string) string {
		reqs = append(reqs, body)
		return says("ok")
	})
	a, _, _ := newAgent(t, standardPlugins(t), p, true)
	for _, input := range []string{"one", "two", "three"} {
		if err := a.Run(context.Background(), input); err != nil {
			t.Fatal(err)
		}
	}
	var last struct {
		Messages []struct{ Content []map[string]any }
	}
	json.Unmarshal([]byte(reqs[2]), &last)
	var marked []string
	for _, m := range last.Messages {
		if m.Content[0]["cache_control"] != nil {
			marked = append(marked, m.Content[0]["text"].(string))
		}
	}
	if strings.Join(marked, " ") != "two three" {
		t.Errorf("breakpoints on %v", marked)
	}
	if b, _ := os.ReadFile(a.Session.Path); strings.Contains(string(b), "cache_control") {
		t.Error("breakpoints were saved in the session")
	}
}

func TestParallelToolCalls(t *testing.T) {
	root := t.TempDir()
	sdk, _ := filepath.Abs("sdk")
	// Each call of "wait" returns only once both are running.
	plugin(t, root, "meet", `{"command":`+py+`}`, "import sys, threading; sys.path.insert(0, '"+sdk+`')
from omega_plugin import Plugin
p = Plugin()
both = threading.Barrier(2, timeout=5)
@p.tool("wait", "w", {"n": {"type": "integer"}}, parallel=True)
def wait(args, call):
    both.wait()
    return str(args["n"])
p.run()
`)
	var second string
	n := 0
	p := fakeClaude(t, func(body string) string {
		if n++; n == 1 {
			return calls("wait", `{"n":1}`, "wait", `{"n":2}`)
		}
		second = body
		return says("ok")
	})
	a, _, _ := newAgent(t, load(t, root), p, true)
	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	one, two := strings.Index(second, `"content":"1"`), strings.Index(second, `"content":"2"`)
	if one < 0 || two < one {
		t.Errorf("results wrong or out of order: %s", second)
	}
}

func TestSubagent(t *testing.T) {
	var child string
	p := fakeClaude(t, func(body string) string {
		switch {
		case strings.Contains(body, "tool_result") && strings.Contains(body, "the report"):
			return says("done")
		case strings.Contains(body, "look around"):
			child = body
			return says("the report")
		}
		return calls("task", `{"prompt":"look around"}`)
	})
	a, out, asks := newAgent(t, standardPlugins(t, "subagent"), p, false)
	var side []bool
	a.Usage = func(_, _, _ int, s bool) { side = append(side, s) }
	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "done" || *asks != 0 {
		t.Errorf("out=%q asks=%d", out, *asks)
	}
	if child == "" || strings.Contains(child, `"name":"task"`) {
		t.Errorf("the subagent was offered task, or did not run: %s", child)
	}
	if fmt.Sprint(side) != "[false true false]" || a.Spent.counted+a.Spent.uncounted != 3 {
		t.Errorf("side=%v calls=%d", side, a.Spent.counted+a.Spent.uncounted)
	}
	if len(a.Session.Messages) != 4 {
		t.Errorf("the subagent's messages leaked: %d", len(a.Session.Messages))
	}
}

// costly reports a cost with each reply, unless it is nil.
type costly struct {
	cost  *float64
	calls int
}

func (*costly) Name() string  { return "costly" }
func (*costly) Model() string { return "m" }
func (c *costly) Complete(context.Context, Request) (*Response, error) {
	c.calls++
	return &Response{Cost: c.cost, Content: []Block{{Type: "tool_use", ID: fmt.Sprint(c.calls), Name: "nothing", Input: json.RawMessage(`{}`)}}}, nil
}

func TestBudget(t *testing.T) {
	two := 2.0
	p := &costly{cost: &two}
	a, _, _ := newAgent(t, standardPlugins(t), p, true)
	a.Budget = 3
	err := a.Run(context.Background(), "go")
	if err == nil || !strings.Contains(err.Error(), "over the budget") || p.calls != 2 {
		t.Errorf("calls=%d err=%v", p.calls, err)
	}
	// The next prompt has the whole budget again.
	if a.Run(context.Background(), "continue"); p.calls != 4 {
		t.Errorf("calls=%d", p.calls)
	}
	// A reply with no cost cannot be counted: it runs on, and says so once.
	p.cost, p.calls = nil, 0
	warnings := 0
	a.Status = func(s string) {
		if strings.Contains(s, "reports no cost") {
			warnings++
		}
	}
	if err := a.Run(context.Background(), "go"); p.calls != a.MaxSteps || warnings != 1 {
		t.Errorf("no cost: calls=%d warnings=%d err=%v", p.calls, warnings, err)
	}
}

func TestCompaction(t *testing.T) {
	t.Setenv("OMEGA_COMPACT_AT", "2000")
	var last string
	summaries := 0
	p := fakeClaude(t, func(body string) string {
		if strings.Contains(body, "You summarize the earlier part") {
			summaries++
			return says("SUMMARY")
		}
		last = body
		return `{"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1},"content":[{"type":"thinking","thinking":"","signature":"sig"},{"type":"text","text":"ok"}]}`
	})
	h := standardPlugins(t, "compact")
	a, _, _ := newAgent(t, h, p, true)
	turn := func(input string) {
		t.Helper()
		if err := a.Run(context.Background(), input); err != nil {
			t.Fatal(err)
		}
	}
	big := "OLD " + strings.Repeat("x", 12000)
	turn(big)
	turn("second")
	if summaries != 1 || strings.Contains(last, "xxxx") || !strings.Contains(last, "SUMMARY") || !strings.Contains(last, "second") {
		t.Fatalf("summaries=%d request=%.600s", summaries, last)
	}
	if strings.Contains(last, `"signature"`) {
		t.Error("reasoning from before the compaction was sent")
	}
	turn("third") // the summary is reused, and reasoning written since is kept
	if summaries != 1 || !strings.Contains(last, "SUMMARY") || strings.Count(last, `"signature"`) != 1 {
		t.Errorf("summaries=%d request=%.600s", summaries, last)
	}
	if len(a.Session.Messages) != 6 || a.Session.Messages[0].Content[0].Text != big {
		t.Error("the saved session changed")
	}
}

func TestInstructionsAndSkills(t *testing.T) {
	work, home := t.TempDir(), t.TempDir()
	write := func(path, text string) {
		os.MkdirAll(filepath.Dir(filepath.Join(work, path)), 0o755)
		os.WriteFile(filepath.Join(work, path), []byte(text), 0o644)
	}
	write("AGENTS.md", "Always say please.\n")
	write(".omega/skills/release/SKILL.md", "---\nname: ship-it\ndescription: >\n  When releasing\n  a version.\n---\nRun release.sh.\n")
	write(".omega/skills/release/release.sh", "echo hi\n")
	t.Setenv("HOME", home)
	repo, _ := os.Getwd()
	dir := filepath.Join(repo, "plugins")
	t.Chdir(work)
	on := startingPlugins(optionalPlugins(), map[string]bool{"instructions": true, "skills": true}, "")
	h, err := loadPlugins(context.Background(), dir, t.TempDir(), on, func(s string) { t.Error(s) })
	if err != nil {
		t.Fatal(err)
	}
	defer h.Stop()
	prompt := h.Prompts()
	if !strings.Contains(prompt, "Always say please.") || !strings.Contains(prompt, "- ship-it: When releasing a version.") {
		t.Errorf("prompt: %s", prompt)
	}
	r := h.CallTool(context.Background(), "load_skill", json.RawMessage(`{"name":"ship-it"}`))
	for _, want := range []string{"Run release.sh.", "Its files: release.sh", filepath.Join("skills", "release")} {
		if !strings.Contains(r.Content, want) {
			t.Errorf("skill lacks %q: %s", want, r.Content)
		}
	}
}

func TestMCPOverHTTP(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m rpcMsg
		json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		seen = append(seen, fmt.Sprintf("%s %s %s %s", r.Method, m.Method, r.Header.Get("Mcp-Session-Id"), r.Header.Get("Authorization")))
		mu.Unlock()
		reply := func(result string) string {
			return `{"jsonrpc":"2.0","id":` + string(m.ID) + `,"result":` + result + `}`
		}
		switch m.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
			w.Header().Set("content-type", "application/json")
			io.WriteString(w, reply(`{"protocolVersion":"2025-06-18"}`))
		case "tools/list":
			w.Header().Set("content-type", "text/event-stream")
			io.WriteString(w, ": hi\n\nevent: message\ndata: "+reply(`{"tools":[{"name":"echo","annotations":{"readOnlyHint":true}}]}`)+"\n\n")
		case "tools/call":
			w.Header().Set("content-type", "application/json")
			io.WriteString(w, reply(`{"content":[{"type":"text","text":"pong"}]}`))
		default:
			w.WriteHeader(202)
		}
	}))
	defer srv.Close()
	t.Setenv("TOKEN", "sekret")
	root := t.TempDir()
	plugin(t, root, "remote", `{"url":"`+srv.URL+`","headers":{"Authorization":"Bearer ${TOKEN}"},"env":["TOKEN"]}`, "")
	h := load(t, root)
	if r := h.CallTool(context.Background(), "remote__echo", json.RawMessage(`{}`)); r.Content != "pong" || r.IsError {
		t.Errorf("%+v", r)
	}
	if !h.parallel("remote__echo") {
		t.Error("a read-only tool is not parallel")
	}
	h.Stop()
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	want := []string{"POST initialize  Bearer sekret", "POST notifications/initialized s1 Bearer sekret",
		"POST tools/list s1 Bearer sekret", "POST tools/call s1 Bearer sekret", "DELETE  s1 Bearer sekret"}
	if strings.Join(seen, "|") != strings.Join(want, "|") {
		t.Errorf("requests: %q", seen)
	}
	if _, _, err := httpBridge(Manifest{URL: srv.URL, Headers: map[string]string{"A": "${TOKEN}"}}); err == nil {
		t.Error("used a variable the manifest does not list")
	}
}

func TestPluginAddAndUpdate(t *testing.T) {
	home, source := t.TempDir(), filepath.Join(t.TempDir(), "greeter")
	t.Setenv("HOME", home)
	t.Setenv("OMEGA_PLUGINS", "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	for k, v := range map[string]string{"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t"} {
		t.Setenv(k, v)
	}
	commit := func(file, text string) {
		os.MkdirAll(source, 0o755)
		os.WriteFile(filepath.Join(source, file), []byte(text), 0o644)
		for _, args := range [][]string{{"init", "--quiet"}, {"add", "-A"}, {"commit", "--quiet", "-m", "x"}} {
			if _, err := git(source, args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	commit("plugin.json", `{"command":["true"]}`)
	run := func(input string, args ...string) (string, error) {
		var out bytes.Buffer
		err := pluginCommand(args, strings.NewReader(input), &out)
		return out.String(), err
	}
	installed := filepath.Join(home, ".omega", "plugins", "greeter")
	if _, err := run("n\n", "add", source); err == nil {
		t.Error("installed after a no")
	}
	if _, err := os.Stat(installed); err == nil {
		t.Fatal("installed after a no")
	}
	if out, err := run("y\n", "add", source); err != nil || !strings.Contains(out, `runs: ["true"]`) {
		t.Fatal(err, out)
	}
	if _, err := run("y\n", "add", source); err == nil {
		t.Error("added twice")
	}
	if out, err := run("", "update"); err != nil || !strings.Contains(out, "up to date") {
		t.Error(err, out)
	}
	commit("new.txt", "new")
	if _, err := run("n\n", "update", "greeter"); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(installed, "new.txt")); err == nil {
		t.Error("updated after a no")
	}
	if out, err := run("y\n", "update"); err != nil || !strings.Contains(out, "new.txt") {
		t.Error(err, out)
	}
	if _, err := os.Stat(filepath.Join(installed, "new.txt")); err != nil {
		t.Error("not updated")
	}
}

func TestModelIsToldItHasNoTools(t *testing.T) {
	var last string
	p := fakeClaude(t, func(body string) string {
		last = body
		return says("ok")
	})
	for _, c := range []struct {
		plugins []string
		told    bool
	}{{nil, true}, {[]string{"system"}, false}} {
		a, _, _ := newAgent(t, standardPlugins(t, c.plugins...), p, true)
		if err := a.Run(context.Background(), "go"); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(last, "You have no tools"); got != c.told {
			t.Errorf("plugins %v: told=%v", c.plugins, got)
		}
	}
}
