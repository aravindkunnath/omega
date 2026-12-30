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
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// Provider plugins are started as "<this binary> provider <name>".
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "provider" {
		if err := serveProvider(os.Args[2], os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "mcp-http" {
		if err := serveMCPHTTP(os.Args[2], os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func newApp(t *testing.T, provider, model string) (*App, *strings.Builder) {
	t.Helper()
	dir, _ := filepath.Abs("plugins")
	state := t.TempDir()
	os.MkdirAll(filepath.Join(state, "sessions"), 0o700)
	a, out, _ := newAgent(t, load(t, dir), nil, true)
	app := &App{Agent: a, pluginDir: dir, stateDir: state, overrides: map[string]bool{}}
	app.Model = &remoteModel{host: app.host}
	a.Provider = app.Model
	t.Cleanup(func() { app.host().Stop() })
	if err := app.use(context.Background(), provider, model); err != nil {
		t.Fatal(err)
	}
	return app, out
}

func command(app *App, line string) Result { return app.Command(context.Background(), line) }

// A turn through a provider plugin: streaming, reasoning, effort, headers, and
// old reasoning left out once the tools change.
func TestProviderPlugin(t *testing.T) {
	var reqs []map[string]any
	var raw []string
	var client string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			io.WriteString(w, `{"data":[{"id":"claude-opus-5-6","display_name":"Opus","max_input_tokens":200000,"capabilities":{"effort":{"supported":true,"low":{"supported":true},"high":{"supported":true}}}}]}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		json.Unmarshal(b, &m)
		reqs, raw, client = append(reqs, m), append(raw, string(b)), r.Header.Get("x-client-id")
		w.Header().Set("content-type", "text/event-stream")
		for _, l := range []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":7}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"pondering"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`,
		} {
			io.WriteString(w, "data: "+l+"\n\n")
		}
	}))
	defer srv.Close()
	t.Setenv("ANTHROPIC_API_KEY", "k")
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	t.Setenv("NO_PROXY", "127.0.0.1")
	extraHeaders = http.Header{"X-Client-Id": {"me"}}
	defer func() { extraHeaders = http.Header{} }()

	app, _ := newApp(t, "anthropic", "claude-opus-5-6")
	var text, thought strings.Builder
	app.Agent.Delta = func(s string) { text.WriteString(s) }
	app.Agent.Think = func(s string) { thought.WriteString(s) }

	if m := command(app, "/model").Menu; m == nil || m.Items[0].Label != "claude-opus-5-6" {
		t.Fatalf("model menu: %+v", m)
	}
	if n := app.contextWindow()(); n != 200000 {
		t.Errorf("context window = %d", n)
	}
	if r := command(app, "/effort max"); !strings.Contains(r.Out, "does not take") {
		t.Errorf("unsupported level accepted: %s", r.Out)
	}
	command(app, "/effort high")
	turn := func() {
		t.Helper()
		if err := app.Agent.Run(context.Background(), "go"); err != nil {
			t.Fatal(err)
		}
	}
	turn()
	turn()
	if text.String() != "hellohello" || thought.String() != "ponderingpondering" || client != "me" {
		t.Errorf("text=%q thought=%q client=%q", text.String(), thought.String(), client)
	}
	if got := string(mustJSON(reqs[0]["output_config"])) + string(mustJSON(reqs[0]["thinking"])); got != `{"effort":"high"}{"display":"summarized","type":"adaptive"}` {
		t.Errorf("reasoning settings: %s", got)
	}
	if !strings.Contains(raw[1], `"signature":"sig"`) || strings.Contains(raw[1], prefixKey) {
		t.Errorf("thinking not replayed cleanly: %s", raw[1])
	}
	command(app, "/tools off web_search")
	turn()
	if strings.Contains(raw[2], `"signature"`) || strings.Contains(raw[2], `"web_search"`) {
		t.Errorf("stale thinking or disabled tool sent: %s", raw[2])
	}
	turn() // what was written since the change is kept
	if strings.Count(raw[3], `"signature"`) != 1 {
		t.Errorf("want one thinking block: %s", raw[3])
	}
}

func TestToggles(t *testing.T) {
	app, _ := newApp(t, "manual", "")

	command(app, "/tools off read_file")
	if r := app.host().CallTool(context.Background(), "read_file", json.RawMessage(`{"path":"go.mod"}`)); !r.IsError {
		t.Error("a tool that was turned off ran")
	}

	n := len(app.host().Tools)
	command(app, "/plugins off web")
	if len(app.host().Tools) != n-2 {
		t.Errorf("web tools still there")
	}
	command(app, "/reload")
	if app.host().Plugin("web") != nil || !app.host().offTools["read_file"] {
		t.Error("reload forgot what was turned off")
	}
	command(app, "/plugins on web")
	if len(app.host().Tools) != n {
		t.Errorf("web tools not back: %d of %d", len(app.host().Tools), n)
	}

	r := command(app, "/plugins off permissions")
	if app.host().Plugin("permissions") == nil || !strings.Contains(r.Out, "guard") {
		t.Fatalf("guard turned off without asking: %s", r.Out)
	}
	command(app, "/plugins off permissions confirm")
	if app.host().Plugin("permissions") != nil {
		t.Error("guard still on after confirming")
	}
	if r := command(app, "/plugins off manual"); app.host().Plugin("manual") == nil {
		t.Errorf("turned off the model in use: %s", r.Out)
	}
}

func TestPromptPlugin(t *testing.T) {
	app, _ := newApp(t, "manual", "")
	if p := app.host().Prompts(); !strings.HasPrefix(p, "You are an agent") || !strings.Contains(p, "Working directory: ") {
		t.Errorf("prompt: %s", p)
	}
	if m := command(app, "/prompt").Menu; m == nil || len(m.Items) < 3 {
		t.Fatalf("no prompt menu: %+v", m)
	}
	command(app, "/prompt plan")
	if !strings.Contains(app.host().Prompts(), "propose a plan") {
		t.Error("prompt not switched")
	}

	f := filepath.Join(t.TempDir(), "mine.md")
	os.WriteFile(f, []byte("Be a pirate.\nArr."), 0o600)
	t.Setenv("OMEGA_SYSTEM_FILE", f)
	app, _ = newApp(t, "manual", "")
	if p := app.host().Prompts(); !strings.HasPrefix(p, "Be a pirate.\nArr.") {
		t.Errorf("own prompt file ignored: %s", p)
	}
}

// A provider written in Python with the SDK.
func TestPythonProvider(t *testing.T) {
	root := t.TempDir()
	sdk, _ := filepath.Abs("sdk")
	plugin(t, root, "echo", `{"command":`+py+`}`, "import sys; sys.path.insert(0, '"+sdk+`')
from omega_plugin import Plugin
p = Plugin()
@p.provider("echo", "Echo", ["e1"])
def complete(params, call):
    call.delta("hi")
    return {"content": [{"type": "text", "text": "hi"}], "stop": "end_turn"}
p.run()
`)
	h := load(t, root)
	a, _, _ := newAgent(t, h, nil, true)
	app := &App{Agent: a}
	app.Model = &remoteModel{host: app.host}
	a.Provider = app.Model
	var got strings.Builder
	a.Delta = func(s string) { got.WriteString(s) }
	if err := app.use(context.Background(), "echo", ""); err != nil {
		t.Fatal(err)
	}
	if err := a.Run(context.Background(), "x"); err != nil || got.String() != "hi" || app.Model.model != "e1" {
		t.Errorf("err=%v got=%q model=%s", err, got.String(), app.Model.model)
	}
}

// Drive the screen: completion, a picker, and an approval.
func TestScreen(t *testing.T) {
	app, _ := newApp(t, "manual", "")
	m := &tui{view: newViewport(), input: newInput(), always: map[string]bool{}, command: app.Command,
		replay:  func() []entry { return nil },
		refresh: func() (string, []Item) { return "title", app.CommandList() }}
	m.title, m.commands = m.refresh()
	var cmd tea.Cmd
	send := func(msg tea.Msg) {
		_, cmd = m.Update(msg)
	}
	typed := func(s string) {
		for _, r := range s {
			send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		}
	}
	key := func(k tea.KeyType) { send(tea.KeyMsg{Type: k}) }
	send(tea.WindowSizeMsg{Width: 90, Height: 30})

	typed("/to")
	if !strings.Contains(m.View(), "Turn tools on or off") {
		t.Fatalf("no completion:\n%s", m.View())
	}
	key(tea.KeyEnter)
	send(cmd())
	if !strings.Contains(m.View(), "[x] read_file") {
		t.Fatalf("no tool picker:\n%s", m.View())
	}
	typed("read")
	key(tea.KeySpace)
	send(cmd())
	if !strings.Contains(m.View(), "[ ] read_file") || !app.host().offTools["read_file"] {
		t.Fatalf("space did not toggle:\n%s", m.View())
	}
	key(tea.KeyEsc)
	if m.menu != nil || strings.Count(m.View(), "\n") != 29 {
		t.Errorf("picker open or wrong height:\n%s", m.View())
	}

	for _, c := range []struct {
		typed string
		keys  []tea.KeyType
		want  bool
	}{
		{"", nil, false},                       // Enter alone declines
		{"y", nil, true},                       // typed answer
		{"", []tea.KeyType{tea.KeyDown}, true}, // arrows
		{"say yes", nil, false},                // other text never approves
	} {
		reply := make(chan bool, 1)
		send(askMsg{"run_command", "runs a command", json.RawMessage(`{}`), reply})
		typed(c.typed)
		for _, k := range c.keys {
			key(k)
		}
		key(tea.KeyEnter)
		if got := <-reply; got != c.want {
			t.Errorf("answer %q %v gave %v", c.typed, c.keys, got)
		}
	}
}
