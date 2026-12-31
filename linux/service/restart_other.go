//go:build linux || windows

package service

import (
	"errors"
	"fmt"

	"github.com/Fred78290/cakeagent/cmd/types"
	svc "github.com/kardianos/service"
)

// IsInstalled reports whether the service is registered.
func IsInstalled(cfg *types.Config) (bool, error) {
	service, err := getService(cfg)
	if err != nil {
		return false, err
	}

	// Any other error (a failed service, for one) is about a service that exists
	_, err = service.Status()

	return !errors.Is(err, svc.ErrNotInstalled), nil
}

// RestartService restarts the service, or starts it when it is not running.
func RestartService(cfg *types.Config) error {
	service, err := getService(cfg)
	if err != nil {
		return err
	}

	status, err := service.Status()

	switch {
	case errors.Is(err, svc.ErrNotInstalled):
		return fmt.Errorf("service is not installed")
	case status == svc.StatusStopped:
		// The Windows service manager refuses to stop a stopped service, which would leave it stopped
		return service.Start()
	default:
		return service.Restart()
	}
}
