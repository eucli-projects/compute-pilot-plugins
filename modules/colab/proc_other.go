//go:build !windows

package colab

import (
	"os/exec"
	"time"
)

func configureCmdTreeCancel(cmd *exec.Cmd) {
	cmd.WaitDelay = 3 * time.Second
}
