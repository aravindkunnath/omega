//go:build unix

package main

import (
	"os/exec"
	"syscall"
)

// Give plugins their own process group, so Ctrl-C cancels the current turn
// in omega instead of killing every plugin.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
