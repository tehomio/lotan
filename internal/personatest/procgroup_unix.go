//go:build unix

package personatest

import (
	"os"
	"os/exec"
	"syscall"
)

// isolate puts the command in its own process group and makes a context
// cancel kill the whole group.
func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return os.ErrProcessDone
		}
		return nil
	}
}

// teardown kills whatever is left of the group led by pid.
func teardown(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }
