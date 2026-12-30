package main

// One plugin = one child process speaking newline-delimited JSON-RPC 2.0 on
// stdin/stdout. See PROTOCOL.md.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Manifest is plugins/<dir>/plugin.json.
type Manifest struct {
	Name       string   `json:"name"`
	Command    []string `json:"command"`     // ${PLUGIN_DIR} is expanded
	Protocol   string   `json:"protocol"`    // "native" (default) or "mcp"
	Priority   int      `json:"priority"`    // hooks run lowest first
	FailClosed bool     `json:"fail_closed"` // if its hook fails, block
	TimeoutMS  int      `json:"timeout_ms"`  // per request, default 120000
	Env        []string `json:"env"`         // variable names it may see
	Disabled   bool     `json:"disabled"`
	Sandbox    Grants   `json:"sandbox"` // what it may do beyond the defaults

	// For an MCP server over HTTP, in place of command. Header values may use
	// ${NAME} for a variable listed in env.
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`

	pin string // hash the folder must still have, for a project plugin
	sdk string // folder of the Python helper

	box     *Sandbox // in place of the run's own, for a worktree
	workdir string   // where it runs, if not here
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Parallel    bool            `json:"parallel,omitempty"` // may run beside other such tools
	Spawns      bool            `json:"agent,omitempty"`    // starts subagents, so they do not get it

	plugin *Plugin
	remote string // name on the plugin's side
}

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type Plugin struct {
	Manifest
	Dir    string
	Tools  []Tool
	Hooks  map[string]bool // may change or block (omega waits)
	Events map[string]bool // observe only (omega does not wait)
	Prompt string          // added to the system prompt

	Providers []ProviderInfo // model providers this plugin offers

	streamMu sync.Mutex
	streams  map[string]func(kind, text string) // request id -> delta receiver

	cmd  *exec.Cmd
	temp string // its own temporary folder, when sandboxed
	out  chan []byte
	quit chan struct{}
	dead chan struct{}
	stop sync.Once

	mu      sync.Mutex
	nextID  int
	pending map[string]chan rpcMsg
	serving map[string]context.Context // of each request the plugin is answering

	Commands []Command // slash commands this plugin offers
}

// ProviderInfo names a model provider offered by a plugin.
type ProviderInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Command is a slash command offered by the core or a plugin.
type Command struct {
	Name        string // without the leading "/"
	Description string
	plugin      *Plugin
}

// CommandReply is what a plugin command answers.
type CommandReply struct {
	Output string  `json:"output"`
	Quit   bool    `json:"quit"`
	Prompt *string `json:"prompt"` // if set, replaces the plugin's system prompt
	// Options, if any, are shown as a menu; picking one runs the command
	// again with that value as its arguments.
	Options []struct {
		Value  string `json:"value"`
		Label  string `json:"label"`
		Detail string `json:"detail"`
		Active bool   `json:"active"`
	} `json:"options"`
}

// Plugins only inherit these variables plus those named in their manifest,
// so API keys never reach a plugin that did not ask for them.
var baseEnv = []string{"PATH", "HOME", "LANG", "LC_ALL", "TMPDIR", "TERM", "USER",
	"SYSTEMROOT", "TEMP", "TMP", "USERPROFILE", "APPDATA", "PATHEXT", "COMSPEC",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy", "SSL_CERT_FILE"}

func StartPlugin(ctx context.Context, dir string, m Manifest, stateDir string) (*Plugin, error) {
	var bridgeEnv []string
	if m.URL != "" {
		var err error
		if m, bridgeEnv, err = httpBridge(m); err != nil {
			return nil, err
		}
	}
	if len(m.Command) == 0 {
		return nil, errors.New("plugin.json has no command")
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	box := box // a worktree has its own
	if m.box != nil {
		box = m.box
	}
	if box != nil { // only where a path leads is there in a Linux sandbox
		dir, stateDir, self = realPath(dir), realPath(stateDir), realPath(self)
		if m.sdk != "" {
			m.sdk = realPath(m.sdk)
		}
	}
	args := make([]string, len(m.Command))
	for i, a := range m.Command {
		args[i] = strings.NewReplacer("${PLUGIN_DIR}", dir, "${OMEGA}", self).Replace(a)
	}
	temp, systemFile := "", ""
	started := false
	if box != nil {
		if temp, err = os.MkdirTemp("", "omega-box-"); err != nil {
			return nil, err
		}
		temp = realPath(temp)
		defer func() {
			if !started {
				os.RemoveAll(temp)
			}
		}()
		var reads []string
		if v := os.Getenv("OMEGA_SYSTEM_FILE"); v != "" && slices.Contains(m.Env, "OMEGA_SYSTEM_FILE") {
			systemFile = realPath(v)
			reads = append(reads, systemFile)
		}
		args[0] = box.program(args[0])
		if args, err = box.Command(args, m.Sandbox, dir, m.sdk, stateDir, temp, reads); err != nil {
			return nil, err
		}
		// State it may write must exist, as it cannot make ~/.omega itself.
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return nil, err
		}
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = m.workdir
	if box != nil {
		cmd.Dir = box.project
		if m.Sandbox.project() == "none" {
			cmd.Dir = temp // it cannot read the folder omega is in
		}
	}
	// No bytecode: it would change a trusted plugin's folder.
	cmd.Env = []string{"PLUGIN_DIR=" + dir, "OMEGA_STATE=" + stateDir,
		"PYTHONPATH=" + m.sdk, "PYTHONDONTWRITEBYTECODE=1"}
	for _, k := range append(append([]string{}, baseEnv...), m.Env...) {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, bridgeEnv...)
	if temp != "" { // the last value of a name wins
		cmd.Env = append(cmd.Env, sandboxEnv(temp)...)
		cmd.Env = append(cmd.Env, "PATH="+box.path(), "HOME="+box.home)
		if systemFile != "" {
			cmd.Env = append(cmd.Env, "OMEGA_SYSTEM_FILE="+systemFile)
		}
	}
	detach(cmd)

	logDir := filepath.Join(stateDir, "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return nil, err
	}
	logf, err := os.OpenFile(filepath.Join(logDir, m.Name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer logf.Close() // the child keeps its own handle
	cmd.Stderr = logf
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// An explicit pipe, so cmd.Wait cannot discard output still being read.
	stdout, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = stdoutW
	err = cmd.Start()
	stdoutW.Close()
	if err != nil {
		stdout.Close()
		return nil, err
	}
	p := &Plugin{Manifest: m, Dir: dir, cmd: cmd, temp: temp, out: make(chan []byte, 1024),
		quit: make(chan struct{}), dead: make(chan struct{}),
		pending: map[string]chan rpcMsg{}, serving: map[string]context.Context{}, streams: map[string]func(string, string){}, Hooks: map[string]bool{}, Events: map[string]bool{}}
	started = true // from here Stop cleans up
	go p.writeLoop(stdin)
	go p.readLoop(stdout)

	ictx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := p.initialize(ictx); err != nil {
		p.Stop()
		return nil, fmt.Errorf("%w (see %s)", err, filepath.Join(logDir, m.Name+".log"))
	}
	return p, nil
}

func (p *Plugin) initialize(ctx context.Context) error {
	params := map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "omega", "version": "0.1.0"}}
	raw, err := p.Call(ctx, "initialize", params)
	if err != nil {
		return err
	}
	if p.Protocol == "mcp" {
		return p.initMCP(ctx)
	}
	var r struct {
		Tools    []Tool   `json:"tools"`
		Hooks    []string `json:"hooks"`
		Events   []string `json:"events"`
		Commands []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"commands"`
		Prompt    string         `json:"prompt"`
		Providers []ProviderInfo `json:"providers"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("bad initialize result: %w", err)
	}
	for _, h := range r.Hooks {
		p.Hooks[h] = true
	}
	for _, e := range r.Events {
		p.Events[e] = true
	}
	p.Prompt, p.Providers = r.Prompt, r.Providers
	for _, t := range r.Tools {
		t.plugin, t.remote = p, t.Name
		p.Tools = append(p.Tools, t)
	}
	for _, c := range r.Commands {
		p.Commands = append(p.Commands, Command{
			Name:        c.Name,
			Description: c.Description,
			plugin:      p,
		})
	}
	return nil
}

func (p *Plugin) initMCP(ctx context.Context) error {
	p.Notify("notifications/initialized", map[string]any{})
	cursor := ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := p.Call(ctx, "tools/list", params)
		if err != nil {
			return err
		}
		var r struct {
			Tools []struct {
				Tool
				Annotations struct {
					ReadOnly bool `json:"readOnlyHint"`
				} `json:"annotations"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		for _, listed := range r.Tools {
			t := listed.Tool
			t.Parallel, t.Spawns = listed.Annotations.ReadOnly, false
			// Prefixed, so two MCP servers can both offer a "search".
			t.plugin, t.remote = p, t.Name
			t.Name = p.Name + "__" + t.Name
			p.Tools = append(p.Tools, t)
		}
		if r.NextCursor == "" || r.NextCursor == cursor {
			return nil
		}
		cursor = r.NextCursor
	}
}

func (p *Plugin) writeLoop(w io.WriteCloser) {
	defer w.Close() // EOF on stdin tells the plugin to exit
	for {
		select {
		case b := <-p.out:
			if _, err := w.Write(b); err != nil {
				return
			}
		case <-p.quit:
			for { // flush what is queued, such as final telemetry events
				select {
				case b := <-p.out:
					if _, err := w.Write(b); err != nil {
						return
					}
				default:
					return
				}
			}
		case <-p.dead:
			return
		}
	}
}

func (p *Plugin) readLoop(r io.ReadCloser) {
	defer func() {
		r.Close()
		close(p.dead)
		p.cmd.Wait()
	}()
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		var m rpcMsg
		if len(line) > 0 && json.Unmarshal(line, &m) == nil {
			p.dispatch(m)
		}
		if err != nil {
			return
		}
	}
}

func (p *Plugin) dispatch(m rpcMsg) {
	if m.Method != "" {
		if len(m.ID) == 0 { // notification from the plugin
			if m.Method == "delta" {
				p.delta(m.Params)
			}
			return
		}
		reply := rpcMsg{JSONRPC: "2.0", ID: m.ID}
		// An MCP server, which may be anyone's, gets no use of your model.
		if p.Protocol != "mcp" && (m.Method == "model/complete" || m.Method == "agent/run" || m.Method == "agent/output" || m.Method == "user/ask") {
			go p.serve(m) // it takes a while, and reading must go on
			return
		}
		if m.Method == "ping" {
			reply.Result = json.RawMessage(`{}`)
		} else {
			reply.Error = &rpcError{-32601, "not supported by omega"}
		}
		b, _ := json.Marshal(reply)
		select {
		case p.out <- append(b, '\n'):
		default:
		}
		return
	}
	p.mu.Lock()
	ch := p.pending[string(m.ID)]
	delete(p.pending, string(m.ID))
	p.mu.Unlock()
	if ch != nil {
		ch <- m
	}
}

// serve answers a plugin that asks to use the model while omega waits for it:
// "model/complete" {system, prompt}, "agent/run" (see agentSpec) or
// "agent/output" {id, wait} or "user/ask" (see Question), with the id of omega's
// request in requestId. All answer {"text": ...}.
func (p *Plugin) serve(m rpcMsg) {
	var in struct {
		RequestID json.RawMessage `json:"requestId"`
		ID        string          `json:"id"`
		Wait      int             `json:"wait"`
		agentSpec
		Question
	}
	text, err := "", json.Unmarshal(m.Params, &in)
	if err == nil {
		p.mu.Lock()
		ctx := p.serving[string(in.RequestID)]
		p.mu.Unlock()
		var a *Agent
		if ctx != nil {
			a, _ = ctx.Value(agentKey{}).(*Agent)
		}
		switch {
		case a == nil:
			err = errors.New("the model can only be used while serving a hook or tool call of a turn")
		case m.Method == "agent/run":
			text, err = a.subagent(ctx, in.agentSpec)
		case m.Method == "user/ask":
			text, err = a.ask(ctx, in.Question)
		case m.Method == "agent/output":
			text, err = a.taskOutput(ctx, in.ID, in.Wait)
		default:
			text, err = a.summarize(ctx, in.System, in.Prompt)
		}
	}
	reply := rpcMsg{JSONRPC: "2.0", ID: m.ID}
	if err != nil {
		reply.Error = &rpcError{-32603, err.Error()}
	} else {
		reply.Result, _ = json.Marshal(map[string]string{"text": text})
	}
	b, _ := json.Marshal(reply)
	select {
	case p.out <- append(b, '\n'):
	case <-p.dead:
	case <-p.quit:
	}
}

// delta hands a piece of a streamed reply to whoever is waiting for it.
func (p *Plugin) delta(params json.RawMessage) {
	var d struct {
		RequestID  json.RawMessage `json:"requestId"`
		Kind, Text string
	}
	if json.Unmarshal(params, &d) != nil {
		return
	}
	p.streamMu.Lock()
	defer p.streamMu.Unlock()
	if fn := p.streams[string(d.RequestID)]; fn != nil {
		fn(d.Kind, d.Text)
	}
}

// Call sends a request and waits for the reply, the timeout, or cancellation.
func (p *Plugin) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return p.CallStream(ctx, method, params, nil)
}

// CallStream is Call for requests that send "delta" notifications before replying.
func (p *Plugin) CallStream(ctx context.Context, method string, params any, onDelta func(kind, text string)) (json.RawMessage, error) {
	timeout := time.Duration(p.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	pb, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	ch := make(chan rpcMsg, 1)
	p.mu.Lock()
	p.nextID++
	n := p.nextID
	id := fmt.Sprint(n)
	p.pending[id] = ch
	p.serving[id] = ctx
	p.mu.Unlock()
	if onDelta != nil {
		p.streamMu.Lock()
		p.streams[id] = onDelta
		p.streamMu.Unlock()
	}
	defer func() {
		p.streamMu.Lock()
		delete(p.streams, id)
		p.streamMu.Unlock()
		p.mu.Lock()
		delete(p.pending, id)
		delete(p.serving, id)
		p.mu.Unlock()
	}()
	b, _ := json.Marshal(rpcMsg{JSONRPC: "2.0", ID: json.RawMessage(id), Method: method, Params: pb})
	select {
	case p.out <- append(b, '\n'):
	case <-p.dead:
		return nil, fmt.Errorf("plugin %s has exited; use /reload to restart it", p.Name)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, fmt.Errorf("plugin %s: %s", p.Name, m.Error.Message)
		}
		return m.Result, nil
	case <-p.dead:
		return nil, fmt.Errorf("plugin %s has exited; use /reload to restart it", p.Name)
	case <-ctx.Done():
		p.Notify("notifications/cancelled", map[string]any{"requestId": n})
		return nil, fmt.Errorf("plugin %s: %w", p.Name, ctx.Err())
	}
}

// CallCommand runs a plugin-registered slash command.
func (p *Plugin) CallCommand(ctx context.Context, name, args string) (r CommandReply, err error) {
	raw, err := p.Call(ctx, "command", map[string]any{"name": name, "args": args})
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, fmt.Errorf("bad command result from %s: %w", p.Name, err)
	}
	return r, nil
}

// Notify never blocks: a stuck observer must not stall the agent.
func (p *Plugin) Notify(method string, params any) {
	pb, err := json.Marshal(params)
	if err != nil {
		return
	}
	b, _ := json.Marshal(rpcMsg{JSONRPC: "2.0", Method: method, Params: pb})
	select {
	case p.out <- append(b, '\n'):
	default:
	}
}

// Stop closes stdin, gives the plugin time to finish, then kills it.
func (p *Plugin) Stop() {
	p.stop.Do(func() {
		close(p.quit)
		select {
		case <-p.dead:
		case <-time.After(5 * time.Second):
			p.cmd.Process.Kill()
		}
		if p.temp != "" {
			os.RemoveAll(p.temp)
		}
	})
}
