//go:build !linux

package qemu

import "os/exec"

// dieWithParent does nothing here. Only Linux can end a process with
// the one that started it.
func dieWithParent(cmd *exec.Cmd) {}
