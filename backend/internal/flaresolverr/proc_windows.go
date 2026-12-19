//go:build windows

package flaresolverr

import (
	"os/exec"
	"strconv"
	"syscall"
)

func childSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true}
}

// taskkill /T takes the Chrome children down with the solver. Keep the
// helper itself hidden too, so shutdown never flashes a console window.
func killTree(c *exec.Cmd) error {
	cmd := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(c.Process.Pid))
	cmd.SysProcAttr = childSysProcAttr()
	return cmd.Run()
}
