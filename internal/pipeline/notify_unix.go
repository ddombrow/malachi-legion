//go:build unix

package pipeline

import (
	"os/exec"
	"syscall"
	"time"
)

// setProcessGroup makes a timed-out notify command take its children with
// it: the command runs in its own group, which is killed as a whole.
func setProcessGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	// If a grandchild still holds the output open, stop waiting for it.
	c.WaitDelay = 2 * time.Second
}
