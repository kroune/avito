//go:build unix

package agent

import (
	"os/exec"
	"syscall"
	"time"
)

// IsolateProcess puts the child in its own process group and makes
// cancellation kill the whole group, not only the direct child. Without this a
// shell pipeline that spawned grandchildren keeps the stdout pipe open after the
// shell is killed, and Wait blocks for as long as the grandchildren live. The
// WaitDelay is the last line of defence when even the group kill fails.
func IsolateProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
}
