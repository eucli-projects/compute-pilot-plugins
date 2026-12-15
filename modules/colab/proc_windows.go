//go:build windows

package colab

import (
	"os/exec"
	"strconv"
	"time"
)

// configureCmdTreeCancel configures an exec.Cmd so cancelling its context terminates
// the entire Windows child process tree (e.g. uv colab.exe -> python.exe -> python.exe)
// instead of stranding grandchild processes holding stdout/stderr pipes open.
func configureCmdTreeCancel(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		killCmd := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
		if err := killCmd.Run(); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = 3 * time.Second
}
