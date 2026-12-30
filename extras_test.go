package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

var tinyPNG = []byte("\x89PNG\r\n\x1a\n-not-really-")

func TestPlanModeRefusesChanges(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	var bodies []string
	p := fakeClaude(t, func(body string) string {
		bodies = append(bodies, body)
		switch len(bodies) {
		case 1:
			return calls("write_file", `{"path":"early.txt","content":"x"}`)
		case 2:
			return calls(exitPlan, `{"plan":"write the file"}`)
		case 3:
			return calls("write_file", `{"path":"late.txt","content":"x"}`)
		}
		return says("done")
	})
	a, _, asked := newAgent(t, standardPlugins(t, "system"), p, true)
	a.SetPlan(true)
	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("early.txt"); err == nil {
		t.Error("wrote in plan mode")
	}
	if _, err := os.Stat("late.txt"); err != nil {
		t.Error("could not write after the plan was approved: ", bodies[len(bodies)-1])
	}
	if a.Planning() || *asked != 2 { // the plan, then the write
		t.Errorf("planning %v, asked %d times", a.Planning(), *asked)
	}
	if !strings.Contains(bodies[0], "Plan mode is on") || !strings.Contains(bodies[0], exitPlan) {
		t.Error("the model was not told about plan mode")
	}
}

func TestPlanStaysOnUnlessApproved(t *testing.T) {
	n := 0
	p := fakeClaude(t, func(string) string {
		if n++; n == 1 {
			return calls(exitPlan, `{"plan":"p"}`)
		}
		return says("ok")
	})
	a, _, _ := newAgent(t, standardPlugins(t), p, false)
	a.SetPlan(true)
	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if !a.Planning() {
		t.Error("left plan mode without approval")
	}
}

func TestBackgroundCommand(t *testing.T) {
	t.Chdir(t.TempDir())
	h := standardPlugins(t, "system")
	r := tool(h, "run_command", map[string]any{"command": "echo one; sleep 0.3; echo two", "background": true})
	if r.IsError || !strings.Contains(r.Content, "cmd1") {
		t.Fatal(r.Content)
	}
	r = tool(h, "command_output", map[string]any{"id": "cmd1", "wait": 10})
	if !strings.Contains(r.Content, "one\ntwo") || !strings.Contains(r.Content, "exit code 0") {
		t.Error(r.Content)
	}
	if r = tool(h, "command_output", map[string]any{"id": "cmd1"}); strings.Contains(r.Content, "one") {
		t.Error("output repeated: " + r.Content)
	}
	tool(h, "run_command", map[string]any{"command": "sleep 30", "background": true})
	if r = tool(h, "kill_command", map[string]any{"id": "cmd2"}); r.IsError {
		t.Error(r.Content)
	}
}

func TestSearchSkipsCredentials(t *testing.T) {
	t.Chdir(t.TempDir())
	for path, text := range map[string]string{"a/b.go": "needle", ".env": "needle", "c.txt": "needle"} {
		writeFile(path, []byte(text))
	}
	h := standardPlugins(t, "system")
	r := tool(h, "search_files", map[string]any{"pattern": "need", "glob": "*.go"})
	if r.Content != "a/b.go:1: needle" {
		t.Error(r.Content)
	}
	if r = tool(h, "search_files", map[string]any{"pattern": "needle"}); strings.Contains(r.Content, ".env") {
		t.Error(r.Content)
	}
}

func TestBackgroundAgent(t *testing.T) {
	t.Chdir(t.TempDir())
	var child, after string
	p := fakeClaude(t, func(body string) string {
		switch {
		case strings.Contains(body, "Find what was asked for") && !strings.Contains(body, "tool_result"):
			child = body
			return calls("write_file", `{"path":"made.txt","content":"x"}`)
		case strings.Contains(body, "Find what was asked for"):
			return says("the report")
		case strings.Contains(body, "Background tasks finished"):
			after = body
			return says("ok")
		case strings.Contains(body, "started in the background"):
			return says("waiting")
		}
		return calls("task", `{"prompt":"look around","agent":"explore","background":true}`)
	})
	a, _, asked := newAgent(t, standardPlugins(t, "system", "subagent"), p, true)
	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	id := a.tasks[0].id
	out, err := a.taskOutput(context.Background(), id, 10)
	if err != nil || out != "the report" {
		t.Fatal(out, err)
	}
	if _, err := os.Stat("made.txt"); err == nil || *asked != 0 {
		t.Error("a background agent changed something, or asked")
	}
	if strings.Contains(child, `"name":"write_file"`) || !strings.Contains(child, `"name":"read_file"`) {
		t.Error("wrong tools for this agent type")
	}
	a.tasks[0].told = false
	if err := a.Run(context.Background(), "next"); err != nil || after == "" {
		t.Error("not told that the task finished", err)
	}
}

func TestAttachments(t *testing.T) {
	dir := t.TempDir()
	png := filepath.Join(dir, "a shot.png")
	writeFile(png, tinyPNG)
	writeFile(filepath.Join(dir, "fake.pdf"), []byte("text"))
	files, names, err := attachments(`look at @"` + png + `" and @someone, or @missing.png`)
	if err != nil || len(files) != 1 || names[0] != "a shot.png" || asMedia(files[0]).Source.MediaType != "image/png" {
		t.Fatal(names, err)
	}
	if _, _, err := attachments("see @" + filepath.Join(dir, "fake.pdf")); err == nil {
		t.Error("sent a file that is not a PDF")
	}
}

// A file a tool returns reaches the model, in each API's own shape.
func TestToolReturnsImage(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile("x.png", tinyPNG)
	var second string
	n := 0
	p := fakeClaude(t, func(body string) string {
		if n++; n == 1 {
			return calls("read_file", `{"path":"x.png"}`)
		}
		second = body
		return says("ok")
	})
	a, _, _ := newAgent(t, standardPlugins(t, "system"), p, true)
	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	var req struct {
		Messages []struct{ Content []map[string]any }
	}
	json.Unmarshal([]byte(second), &req)
	result := req.Messages[len(req.Messages)-1].Content[0]
	parts, _ := result["content"].([]any)
	if len(parts) != 2 || parts[1].(map[string]any)["type"] != "image" || result["cache_control"] == nil || result["files"] != nil {
		t.Errorf("wrong tool result: %v", result)
	}
	// The saved session loads again with the file in it.
	s, err := OpenSession(a.Session.Path)
	if err != nil || len(s.Messages[2].Content[0].Files) != 1 {
		t.Fatal("file lost from the session", err)
	}
	var sent string
	srv := fakeOpenAI(t, func(body string) { sent = body })
	if _, err := srv.Complete(context.Background(), Request{Messages: s.Messages[:3]}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent, `"url":"data:image/png;base64,`) || strings.Index(sent, `"role":"tool"`) > strings.Index(sent, "image_url") {
		t.Error(sent)
	}
}

func fakeOpenAI(t *testing.T, got func(body string)) Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got(string(b))
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`)
	}))
	t.Cleanup(srv.Close)
	return &openai{"openai", srv.URL, "", "m"}
}

// A background agent runs what is already permitted, and nothing that asks.
func TestBackgroundAgentUsesPermissions(t *testing.T) {
	t.Chdir(t.TempDir())
	p := fakeClaude(t, func(body string) string {
		switch {
		case strings.Contains(body, "nobody can be asked") && !strings.Contains(body, "tool_result"):
			return calls("write_file", `{"path":"made.txt","content":"x"}`, "run_command", `{"command":"touch ran.txt"}`)
		case strings.Contains(body, "nobody can be asked"):
			return says("done")
		case strings.Contains(body, "started in the background"):
			return says("waiting")
		}
		return calls("task", `{"prompt":"make it","background":true}`)
	})
	a, _, asked := newAgent(t, standardPlugins(t, "system", "subagent"), p, true)
	a.Allow("write_file")
	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.taskOutput(context.Background(), a.tasks[0].id, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("made.txt"); err != nil {
		t.Error("an allowed tool did not run")
	}
	if _, err := os.Stat("ran.txt"); err == nil || *asked != 0 {
		t.Error("a tool that needs approval ran, or the user was asked")
	}
}

func TestWorktreeAgent(t *testing.T) {
	// Once without the sandbox, and once with it where there is one.
	for _, confined := range []bool{false, true} {
		t.Run(fmt.Sprint("sandbox=", confined), func(t *testing.T) {
			var project string
			if confined {
				_, _, project, _ = sandboxed(t)
				os.RemoveAll(filepath.Join(project, ".git"))
			} else {
				project = realPath(t.TempDir())
				t.Chdir(project)
			}
			git := func(args ...string) string {
				out, err := exec.Command("git", append([]string{"-c", "user.name=a", "-c", "user.email=a@b"}, args...)...).CombinedOutput()
				if err != nil {
					t.Fatal(string(out))
				}
				return string(out)
			}
			writeFile("kept.txt", []byte("old\n"))
			git("init", "-q")
			git("add", "kept.txt")
			git("commit", "-q", "-m", "one")
			var result string
			p := fakeClaude(t, func(body string) string {
				switch {
				case strings.Contains(body, "a git worktree of your own") && !strings.Contains(body, "tool_result"):
					return calls("run_command", `{"command":"echo new > kept.txt && git status --short"}`,
						"write_file", `{"path":"added.txt","content":"hello\n"}`,
						"write_file", fmt.Sprintf(`{"path":%q,"content":"x"}`, filepath.Join(project, "escape.txt")))
				case strings.Contains(body, "a git worktree of your own"):
					return says("changed two files")
				case strings.Contains(body, "tool_result"):
					result = body
					return says("ok")
				}
				return calls("task", `{"prompt":"change them","worktree":true}`)
			})
			state := realPath(t.TempDir())
			if confined {
				state = filepath.Join(box.home, ".omega")
			}
			h := standardPlugins(t, "system", "subagent")
			h.stateDir = state
			a, _, _ := newAgent(t, h, p, true)
			if err := a.Run(context.Background(), "go"); err != nil {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile("kept.txt"); string(b) != "old\n" {
				t.Error("the project's own file changed")
			}
			patches, _ := filepath.Glob(filepath.Join(state, "worktrees", "*.patch"))
			if len(patches) != 1 || !strings.Contains(result, "git apply") {
				t.Fatal("no patch: ", result)
			}
			// Only the sandbox stops a path that leads back into your files.
			if _, err := os.Stat("escape.txt"); (err == nil) == confined {
				t.Error("wrong access to the project from the worktree: ", err)
			}
			os.Remove("escape.txt")
			git("apply", patches[0])
			kept, _ := os.ReadFile("kept.txt")
			added, _ := os.ReadFile("added.txt")
			if string(kept) != "new\n" || string(added) != "hello\n" {
				t.Errorf("patch gave %q and %q", kept, added)
			}
			left, _ := filepath.Glob(filepath.Join(state, "worktrees", "*"))
			records, _ := filepath.Glob(".git/worktrees/*")
			if len(left) != 1 || len(records) != 0 {
				t.Error("worktree left behind: ", left, records)
			}
		})
	}
}

func TestAskUserAndTodos(t *testing.T) {
	var second string
	n := 0
	p := fakeClaude(t, func(body string) string {
		if n++; n == 1 {
			return calls("todo_write", `{"todos":[{"task":"look","status":"done"}]}`,
				"ask_user", `{"question":"Which?","options":["a","b"],"multiple":true}`)
		}
		second = body
		return says("ok")
	})
	a, _, asked := newAgent(t, standardPlugins(t, "interact"), p, true)
	var status []string
	a.Status = func(s string) { status = append(status, s) }
	a.Question = func(q Question) (string, bool) { return picked(q, "1,2"), true }
	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(second, "The user answered: a, b") || *asked != 0 {
		t.Error(second)
	}
	if !strings.Contains(strings.Join(status, "\n"), "[x] look") {
		t.Error("the list was not shown: ", status)
	}
}

func TestQuestionKeys(t *testing.T) {
	reply := make(chan string, 1)
	m := &tui{input: newInput(), view: newViewport()}
	ask := func(q Question) {
		m.update(questionMsg{q, reply})
	}
	press := func(keys ...tea.KeyType) {
		for _, k := range keys {
			m.update(tea.KeyMsg{Type: k})
		}
	}
	ask(Question{Text: "?", Options: []string{"a", "b"}})
	press(tea.KeyDown, tea.KeyEnter)
	if got := <-reply; got != "b" {
		t.Error("picked", got)
	}
	ask(Question{Text: "?", Options: []string{"a", "b", "c"}, Multiple: true})
	press(tea.KeySpace, tea.KeyDown, tea.KeyDown, tea.KeySpace, tea.KeyEnter)
	if got := <-reply; got != "a, c" {
		t.Error("picked", got)
	}
	ask(Question{Text: "?", Options: []string{"a"}})
	press(tea.KeyEsc)
	if got := <-reply; got != "" || m.question != nil {
		t.Error("Esc answered", got)
	}
}

func TestPasteImage(t *testing.T) {
	if runtime.GOOS != "linux" || isWSL() {
		t.Skip("tries the Linux clipboard tools")
	}
	bin, dir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	fake := func(script string) {
		os.WriteFile(filepath.Join(bin, "wl-paste"), []byte("#!/bin/sh\n"+script), 0o700)
		os.WriteFile(filepath.Join(bin, "xclip"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
	}
	fake(`printf '\211PNG\r\n\032\nxx'`)
	path, err := pasteImage(dir)
	if err != nil {
		t.Fatal(err)
	}
	if files, _, err := attachments(`see @"` + path + `"`); err != nil || len(files) != 1 {
		t.Error("the pasted image cannot be attached", err)
	}
	fake("echo just text")
	if _, err := pasteImage(dir); err != errNoImage {
		t.Error(err)
	}
}
