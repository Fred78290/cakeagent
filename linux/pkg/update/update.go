// Package update replaces the running cakeagent with the one of the latest GitHub release and restarts its service.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// LatestReleaseURL is where GitHub describes the latest release, the same one caker installs in its guests.
const LatestReleaseURL = "https://api.github.com/repos/Fred78290/cakeagent/releases/latest"

const (
	queryTimeout    = 15 * time.Second
	downloadTimeout = 10 * time.Minute
)

// Asset is one executable of a release.
type Asset struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
	URL    string `json:"browser_download_url"`
}

// Release is a `releases/latest` answer.
type Release struct {
	Version string  `json:"tag_name"`
	Assets  []Asset `json:"assets"`
}

// Options of an update.
type Options struct {
	// Force reinstalls the latest release when it is the running version. A newer agent is never downgraded.
	Force bool
	// CheckOnly reports whether there is an update, without installing it.
	CheckOnly bool
}

// Updater updates one installed agent.
type Updater struct {
	ReleaseURL     string
	CurrentVersion string
	OS             string
	Arch           string
	// Executable is the file to replace.
	Executable string
	Output     io.Writer
	// ServiceInstalled reports whether there is a service to restart. It fails when there is one that the caller
	// is not allowed to restart, so that nothing gets replaced.
	ServiceInstalled func() (bool, error)
	// Restart restarts the service, using the executable of the replaced agent to do it.
	Restart func(previous string) error
}

// AssetName is the name under which a release publishes the agent of a platform.
func AssetName(goos, goarch string) string {
	return fmt.Sprintf("cakeagent-%s-%s%s", goos, goarch, extension(goos))
}

func extension(goos string) string {
	if goos == "windows" {
		return ".exe"
	}

	return ""
}

// components returns the numbers of a `v1.2.3` tag, false for anything else. The tag ends up in messages and is
// compared with what the downloaded agent reports, so nothing else is accepted from GitHub.
func components(version string) ([]int, bool) {
	rest, found := strings.CutPrefix(version, "v")
	parts := strings.Split(rest, ".")

	if !found || len(parts) != 3 {
		return nil, false
	}

	numbers := make([]int, 0, len(parts))

	for _, part := range parts {
		number, err := strconv.ParseUint(part, 10, 31)
		if err != nil {
			return nil, false
		}

		numbers = append(numbers, int(number))
	}

	return numbers, true
}

// IsCurrent is true when an agent running `current` needs nothing from the release `latest`: the same build, or a newer
// release, which must not be downgraded. A development build is never current.
func IsCurrent(current, latest string) bool {
	if current == latest {
		return true
	}

	running, isRelease := components(current)
	published, ok := components(latest)

	return isRelease && ok && slices.Compare(running, published) >= 0
}

// Run installs the latest release and restarts the service, unless the agent is already up to date.
func (u *Updater) Run(ctx context.Context, options Options) error {
	release, asset, err := u.latest(ctx)
	if err != nil {
		return err
	}

	current := IsCurrent(u.CurrentVersion, release.Version)

	if options.CheckOnly {
		if current {
			fmt.Fprintf(u.Output, "cakeagent %s is up to date (latest release: %s)\n", u.CurrentVersion, release.Version)
		} else {
			fmt.Fprintf(u.Output, "Update available: %s -> %s\n", u.CurrentVersion, release.Version)
		}

		return nil
	}

	switch {
	case current && !options.Force:
		fmt.Fprintf(u.Output, "cakeagent %s is up to date (latest release: %s)\n", u.CurrentVersion, release.Version)

		return nil
	case current && u.CurrentVersion != release.Version:
		fmt.Fprintf(u.Output, "cakeagent %s is newer than the latest release %s, not downgrading\n", u.CurrentVersion, release.Version)

		return nil
	}

	installed, err := u.ServiceInstalled()
	if err != nil {
		return err
	}

	removePrevious(u.Executable, u.OS)

	fmt.Fprintf(u.Output, "Downloading %s %s\n", asset.Name, release.Version)

	downloaded, err := u.download(ctx, asset)
	if err != nil {
		return err
	}

	// Nothing left to remove once it has been moved over the executable
	defer os.Remove(downloaded)

	if err = verifyVersion(ctx, downloaded, release.Version); err != nil {
		return err
	}

	previous := previousPath(u.Executable, u.OS, strconv.Itoa(os.Getpid()))

	if err = replace(u.Executable, downloaded, previous); err != nil {
		return fmt.Errorf("failed to replace %s: %w", u.Executable, err)
	}

	fmt.Fprintf(u.Output, "Installed cakeagent %s in %s\n", release.Version, u.Executable)

	if installed {
		// Said before: the restart closes any shell opened through the agent, this one included
		fmt.Fprintln(u.Output, "Restarting the cakeagent service")

		if err = u.Restart(previous); err != nil {
			return fmt.Errorf("the new agent is installed but the service did not restart (previous agent kept in %s): %w", previous, err)
		}

		fmt.Fprintln(u.Output, "Service restarted")
	} else {
		fmt.Fprintln(u.Output, "The cakeagent service is not installed, nothing to restart")
	}

	// Windows keeps the running executable: the next update removes it
	_ = os.Remove(previous)

	return nil
}

func (u *Updater) get(ctx context.Context, url, accept string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	request.Header.Set("Accept", accept)

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}

	if response.StatusCode != http.StatusOK {
		response.Body.Close()

		return nil, fmt.Errorf("%s answered %s", url, response.Status)
	}

	return response, nil
}

// latest returns the latest release and its agent for this platform.
func (u *Updater) latest(ctx context.Context) (*Release, *Asset, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	response, err := u.get(ctx, u.ReleaseURL, "application/vnd.github+json")
	if err != nil {
		return nil, nil, fmt.Errorf("unable to get the latest release: %w", err)
	}

	defer response.Body.Close()

	release := &Release{}

	if err = json.NewDecoder(response.Body).Decode(release); err != nil {
		return nil, nil, fmt.Errorf("unable to read the latest release: %w", err)
	}

	if _, ok := components(release.Version); !ok {
		return nil, nil, fmt.Errorf("unexpected release tag %q", release.Version)
	}

	name := AssetName(u.OS, u.Arch)

	// The assets are uploaded after the release is created, and a failed upload leaves one in another state
	for i := range release.Assets {
		if release.Assets[i].Name == name && release.Assets[i].State == "uploaded" {
			return release, &release.Assets[i], nil
		}
	}

	return nil, nil, fmt.Errorf("release %s has no %s", release.Version, name)
}

// download stores the asset next to the executable, so that it can be moved over it, and checks its size and digest.
func (u *Updater) download(ctx context.Context, asset *Asset) (path string, err error) {
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()

	file, err := os.CreateTemp(filepath.Dir(u.Executable), ".cakeagent-update-*"+extension(u.OS))
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return "", fmt.Errorf("not allowed to write in %s, run the update as administrator: %w", filepath.Dir(u.Executable), err)
		}

		return "", err
	}

	defer func() {
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}

		if err != nil {
			os.Remove(file.Name())
			path = ""
		}
	}()

	response, err := u.get(ctx, asset.URL, "application/octet-stream")
	if err != nil {
		return "", fmt.Errorf("unable to download %s: %w", asset.Name, err)
	}

	defer response.Body.Close()

	hash := sha256.New()

	written, err := io.Copy(io.MultiWriter(file, hash), response.Body)
	if err != nil {
		return "", fmt.Errorf("unable to download %s: %w", asset.Name, err)
	}

	if written != asset.Size {
		return "", fmt.Errorf("%s is %d bytes, expected %d", asset.Name, written, asset.Size)
	}

	if digest := "sha256:" + hex.EncodeToString(hash.Sum(nil)); asset.Digest != "" && asset.Digest != digest {
		return "", fmt.Errorf("%s has digest %s, expected %s", asset.Name, digest, asset.Digest)
	}

	if err = file.Chmod(0o755); err != nil && u.OS != "windows" {
		return "", err
	}

	return file.Name(), nil
}

// verifyVersion runs the downloaded agent before it replaces the current one: it must work here and be the release.
func verifyVersion(ctx context.Context, executable, version string) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	output, err := exec.CommandContext(ctx, executable, "version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("the downloaded agent does not run: %w: %s", err, strings.TrimSpace(string(output)))
	}

	if !strings.Contains(string(output), "is: "+version+",") {
		return fmt.Errorf("the downloaded agent is not %s: %s", version, strings.TrimSpace(string(output)))
	}

	return nil
}

// previousPath is where the replaced agent is kept. It keeps the `.exe` that Windows needs to run it.
func previousPath(executable, goos, suffix string) string {
	ext := extension(goos)

	return strings.TrimSuffix(executable, ext) + ".old-" + suffix + ext
}

// removePrevious deletes the agents that earlier updates could not delete.
func removePrevious(executable, goos string) {
	if matches, err := filepath.Glob(previousPath(executable, goos, "*")); err == nil {
		for _, match := range matches {
			_ = os.Remove(match)
		}
	}
}

// restartCommand is `<executable> service restart`, in a transient scope when systemdRun is given: stopping a systemd
// service kills everything left in its cgroup, which a new session does not leave.
func restartCommand(executable, systemdRun string) []string {
	command := []string{executable, "service", "restart"}

	if systemdRun != "" {
		command = append([]string{systemdRun, "--scope", "--quiet", "--"}, command...)
	}

	return command
}

// findSystemdRun returns systemd-run when systemd is the init system, "" otherwise.
func findSystemdRun() string {
	// What sd_booted(3) checks, never true outside Linux
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return ""
	}

	path, err := exec.LookPath("systemd-run")
	if err != nil {
		return ""
	}

	return path
}

// RestartDetached restarts the service from a process that survives the agent being stopped: the update is often run
// through the agent itself, which takes its shells down with it.
func RestartDetached(executable string) error {
	log, err := os.CreateTemp("", "cakeagent-restart-*.log")
	if err != nil {
		return err
	}

	defer os.Remove(log.Name())
	defer log.Close()

	// A file rather than a pipe: the restart must not break when the process reading it is gone
	command := restartCommand(executable, findSystemdRun())
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdout = log
	cmd.Stderr = log

	detach(cmd)

	if err = cmd.Run(); err != nil {
		output, _ := os.ReadFile(log.Name())

		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
	}

	return nil
}
