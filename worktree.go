package main

// A subagent can work in a git worktree of its own, with plugins of its own that
// are confined to it, so it cannot disturb your files. What it changed comes
// back as a patch, and the worktree is removed. omega runs git in the sandbox
// too, as a repository's config can make git run programs.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type worktree struct {
	top, state, id   string
	dir, work, admin string // the checkout, the folder in it to work in, git's record
}

func worktreeRoot(state string) string { return filepath.Join(state, "worktrees") }

// newWorktree checks out the last commit of the repository project is in.
func newWorktree(ctx context.Context, project, state, id string) (*worktree, error) {
	project = realPath(project)
	top := project
	for {
		info, err := os.Lstat(filepath.Join(top, ".git"))
		if err == nil && info.IsDir() {
			break
		}
		if err == nil || filepath.Dir(top) == top {
			return nil, errors.New("a worktree needs a git repository whose .git is a folder")
		}
		top = filepath.Dir(top)
	}
	if box != nil && within(box.home, top) {
		return nil, fmt.Errorf("the repository at %s holds your whole home folder", top)
	}
	rel, err := filepath.Rel(top, project)
	if err != nil {
		return nil, err
	}
	w := &worktree{top: top, state: realPath(state), id: id, admin: filepath.Join(top, ".git", "worktrees", id)}
	w.dir = filepath.Join(worktreeRoot(w.state), id)
	w.work = filepath.Join(w.dir, rel)
	if err := os.MkdirAll(worktreeRoot(w.state), 0o700); err != nil {
		return nil, err
	}
	if _, err := w.git(ctx, "worktree", "add", "--quiet", "--detach", w.dir, "HEAD"); err != nil {
		w.remove()
		return nil, err
	}
	if err := os.MkdirAll(w.work, 0o700); err != nil {
		w.remove()
		return nil, err
	}
	return w, nil
}

// git runs one git command on the repository and returns what it prints.
func (w *worktree) git(ctx context.Context, command ...string) ([]byte, error) {
	args := append([]string{"git", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}, command...)
	env := os.Environ()
	if box != nil {
		temp, err := os.MkdirTemp("", "omega-git-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(temp)
		temp = realPath(temp)
		s := *box
		s.project = w.top
		args[0] = s.program(args[0])
		grants := Grants{Project: "write", State: []string{"worktrees/" + w.id}}
		if args, err = s.Command(args, grants, temp, "", w.state, temp, nil); err != nil {
			return nil, err
		}
		env = append(append(env, sandboxEnv(temp)...), "PATH="+s.path(), "HOME="+s.home)
	}
	var out, errs bytes.Buffer
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = w.top, env, &out, &errs
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", command[len(command)-1], err, strings.TrimSpace(errs.String()))
	}
	return out.Bytes(), nil
}

// sandbox confines the worktree's plugins to it. They can read the repository,
// so that git log and diff work there.
func (w *worktree) sandbox() *Sandbox {
	if box == nil {
		return nil
	}
	s := *box
	s.project = w.work
	s.also = []string{filepath.Join(w.top, ".git"), filepath.Join(w.dir, ".git")}
	return &s
}

// finish saves the changes as a patch, removes the worktree and says where the
// patch is. Ignored files are left out, as git has it.
func (w *worktree) finish() string {
	ctx := context.Background() // also after a task was stopped
	// Named outright: the worktree's own .git file could have been rewritten.
	at := []string{"--git-dir=" + w.admin, "--work-tree=" + w.dir}
	run := func(args ...string) ([]byte, error) { return w.git(ctx, append(at[:2:2], args...)...) }
	kept := "\n\n[its changes could not be saved, so its worktree is kept at " + w.dir + ": "
	if _, err := run("add", "--all"); err != nil {
		return kept + err.Error() + "]"
	}
	diff := []string{"diff", "--cached", "--no-ext-diff", "--no-textconv"}
	stat, err := run(append(diff, "--stat", "HEAD")...)
	if err != nil {
		return kept + err.Error() + "]"
	}
	if len(stat) == 0 {
		w.remove()
		return "\n\n[worked in a worktree of its own and changed nothing]"
	}
	patch, err := run(append(diff, "--binary", "HEAD")...)
	file := w.dir + ".patch"
	if err == nil {
		err = writeFile(file, patch)
	}
	if err != nil {
		return kept + err.Error() + "]"
	}
	w.remove()
	return fmt.Sprintf("\n\n[its changes are NOT in your files. They are in the patch %s:\n%sApply it with: git apply %q]", file, stat, file)
}

func (w *worktree) remove() {
	os.RemoveAll(w.dir)
	os.RemoveAll(w.admin)
}

// fork starts the running plugins again for work in dir. Providers are left
// out, as the model is asked through the ones already running.
func (h *Host) fork(ctx context.Context, box *Sandbox, dir string) (*Host, error) {
	n := &Host{byName: map[string]Tool{}, dirs: h.dirs, stateDir: h.stateDir, offTools: h.offTools, Found: h.Found}
	for _, m := range h.Found {
		if p := h.Plugin(m.Name); p == nil || len(p.Providers) > 0 {
			continue
		}
		m.box, m.workdir = box, dir
		if err := n.start(ctx, m); err != nil {
			if m.FailClosed {
				n.Stop()
				return nil, fmt.Errorf("required plugin %s: %w", m.Name, err)
			}
			n.Status(fmt.Sprintf("skipped plugin %s in a worktree: %v", m.Name, err))
		}
	}
	return n, nil
}
