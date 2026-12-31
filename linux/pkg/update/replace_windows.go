//go:build windows

package update

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// replace puts source in place of target and keeps the replaced file in previous. Windows does not let a running
// executable be overwritten, but it can be renamed.
func replace(target, source, previous string) error {
	if err := os.Rename(target, previous); err != nil {
		return err
	}

	if err := os.Rename(source, target); err != nil {
		return errors.Join(err, os.Rename(previous, target))
	}

	return nil
}

// detach starts cmd without a console, so closing the one of the agent's shell does not terminate it.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
	}
}
