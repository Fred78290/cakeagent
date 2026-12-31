package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/Fred78290/cakeagent/cmd/types"
)

const (
	daemonPlist  = "/Library/LaunchDaemons/com.aldunelabs.cakeagent.plist"
	daemonTarget = "system/com.aldunelabs.cakeagent"
)

// IsInstalled reports whether the service is registered.
func IsInstalled(cfg *types.Config) (bool, error) {
	if _, err := os.Stat(daemonPlist); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}

	return true, nil
}

// RestartService restarts the service, or starts it when it is not running.
func RestartService(cfg *types.Config) error {
	installed, err := IsInstalled(cfg)
	if err != nil {
		return err
	}

	if !installed {
		return fmt.Errorf("service is not installed")
	}

	// launchd kills and relaunches a loaded daemon by itself, so it completes even if the caller dies with the service
	args := []string{"kickstart", "-k", daemonTarget}

	if exec.Command("launchctl", "print", daemonTarget).Run() != nil {
		args = []string{"load", daemonPlist}
	}

	if output, err := exec.Command("launchctl", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl %s failed: %w, output: %s", args[0], err, output)
	}

	return nil
}
