//go:build !windows

package web

import "os/exec"

// hideConsole is pointless where there are no console windows.
func hideConsole(cmd *exec.Cmd) {}
