//go:build !unix

package pipeline

import (
	"os/exec"
	"time"
)

// setProcessGroup only bounds the wait: without process groups a timed-out
// command's children may outlive it.
func setProcessGroup(c *exec.Cmd) {
	c.WaitDelay = 2 * time.Second
}
