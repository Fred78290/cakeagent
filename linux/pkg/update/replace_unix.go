//go:build !windows

package update

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// replace puts source in place of target, keeping target's permissions and owner, and the replaced file in previous.
func replace(target, source, previous string) error {
	info, err := os.Stat(target)
	if err != nil {
		return err
	}

	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		// Only root can give a file away: an unprivileged update keeps its own owner
		if err = os.Chown(source, int(stat.Uid), int(stat.Gid)); err != nil && !errors.Is(err, os.ErrPermission) {
			return err
		}
	}

	if err = os.Chmod(source, info.Mode().Perm()); err != nil {
		return err
	}

	// A hard link keeps the old agent while the rename swaps the new one in: target never goes missing
	if err = os.Link(target, previous); err != nil {
		return err
	}

	if err = os.Rename(source, target); err != nil {
		os.Remove(previous)

		return err
	}

	return nil
}

// detach starts cmd in a session of its own, out of reach of the terminal closing.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
