//go:build !windows

package dl

import (
	"os/exec"
	"syscall"
)

// setGroup makes cancel kill the tool and its children (ffmpeg, node).
func setGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
}
