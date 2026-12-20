package web

import (
	"os/exec"
	"syscall"
)

// hideConsole stops a child process from flashing a console window: tgvault
// is a GUI program, and console children (ffmpeg, ffprobe) would each pop a
// black window for as long as they run.
func hideConsole(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
}
