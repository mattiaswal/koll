package qemu

import (
	"os/exec"
	"syscall"
)

// dieWithParent has the kernel end the process when the tool ends.
func dieWithParent(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
