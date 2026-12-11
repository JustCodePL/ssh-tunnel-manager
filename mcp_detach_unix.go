//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// detachProcess puts the app in a session of its own, so the MCP client
// closing the bridge's terminal or process group does not end it.
func detachProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
