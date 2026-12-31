package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/Fred78290/cakeagent/pkg/update"
	"github.com/Fred78290/cakeagent/service"
	"github.com/Fred78290/cakeagent/version"

	glog "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

var updateOptions update.Options

var updateCmd = &cobra.Command{
	Use:   "update",
	Short: "Update cakeagent from the latest GitHub release",
	Long: `Download the latest cakeagent release published on GitHub, replace this executable
with it and restart the cakeagent service.

Run it as root (administrator on Windows). When run from a shell opened through the
agent, the restart closes that shell.`,
	Args: cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		setupLogging()

		if err := updateAgent(cmd.Context()); err != nil {
			glog.Fatalf("failed to update: %v", err)
		}
	},
}

func updateAgent(ctx context.Context) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}

	// Replace the file itself, not a link to it
	if executable, err = filepath.EvalSymlinks(executable); err != nil {
		return err
	}

	updater := &update.Updater{
		ReleaseURL:     update.LatestReleaseURL,
		CurrentVersion: version.VERSION,
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		Executable:     executable,
		Output:         os.Stdout,
		ServiceInstalled: func() (bool, error) {
			installed, err := service.IsInstalled(cfg)

			// -1 on Windows, where the service manager does its own check
			if err == nil && installed && os.Geteuid() > 0 {
				err = fmt.Errorf("restarting the cakeagent service needs root: run `sudo %s update`", executable)
			}

			return installed, err
		},
		Restart: update.RestartDetached,
	}

	return updater.Run(ctx, updateOptions)
}

func init() {
	updateCmd.Flags().BoolVar(&updateOptions.Force, "force", false, "Install the latest release even if this version is as recent")
	updateCmd.Flags().BoolVar(&updateOptions.CheckOnly, "check", false, "Only report whether an update is available")

	rootCmd.AddCommand(updateCmd)
}
