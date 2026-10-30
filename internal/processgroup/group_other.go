//go:build !unix && !windows

package processgroup

import (
	"os"
	"os/exec"
)

func Configure(cmd *exec.Cmd) {}

func Kill(cmd *exec.Cmd) error {
	if cmd.Process == nil || cmd.Process.Pid <= 0 {
		return os.ErrProcessDone
	}
	return cmd.Process.Kill()
}
