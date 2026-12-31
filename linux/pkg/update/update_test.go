package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	oldAgent = "#!/bin/sh\necho 'The current version is: v1.0.1, build at: then'\n"
	newAgent = "#!/bin/sh\necho 'The current version is: v1.0.2, build at: now'\n"
)

type fixture struct {
	updater    *Updater
	output     bytes.Buffer
	downloads  int
	restarted  []string
	restartErr error
}

// newFixture installs oldAgent and publishes content as release v1.0.2. The agents are shell scripts.
func newFixture(t *testing.T, content, digest string) *fixture {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("the fake agents are shell scripts")
	}

	if digest == "" {
		digest = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content)))
	}

	f := &fixture{}
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	mux.HandleFunc("/latest", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(Release{Version: "v1.0.2", Assets: []Asset{{
			Name: "cakeagent-linux-arm64", State: "uploaded", Digest: digest, Size: int64(len(content)), URL: server.URL + "/agent",
		}}})
	})
	mux.HandleFunc("/agent", func(w http.ResponseWriter, r *http.Request) {
		f.downloads++
		w.Write([]byte(content))
	})

	executable := filepath.Join(t.TempDir(), "cakeagent")

	if err := os.WriteFile(executable, []byte(oldAgent), 0o750); err != nil {
		t.Fatal(err)
	}

	f.updater = &Updater{
		ReleaseURL:       server.URL + "/latest",
		CurrentVersion:   "v1.0.1",
		OS:               "linux",
		Arch:             "arm64",
		Executable:       executable,
		Output:           &f.output,
		ServiceInstalled: func() (bool, error) { return true, nil },
		Restart: func(previous string) error {
			content, err := os.ReadFile(previous)
			if err != nil {
				t.Fatal(err)
			}

			f.restarted = append(f.restarted, string(content))

			return f.restartErr
		},
	}

	return f
}

// files lists what is left next to the executable, which must be checked for leftovers.
func (f *fixture) files(t *testing.T) []string {
	t.Helper()

	entries, err := os.ReadDir(filepath.Dir(f.updater.Executable))
	if err != nil {
		t.Fatal(err)
	}

	names := []string{}

	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}

func (f *fixture) expect(t *testing.T, content string, files int) {
	t.Helper()

	got, err := os.ReadFile(f.updater.Executable)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != content {
		t.Errorf("executable is %q", got)
	}

	if names := f.files(t); len(names) != files {
		t.Errorf("directory holds %v", names)
	}
}

func TestIsCurrent(t *testing.T) {
	for _, test := range []struct {
		current, latest string
		want            bool
	}{
		{"v1.0.361", "v1.0.361", true},
		{"v1.0.362", "v1.0.361", true},
		{"v1.0.99", "v1.0.361", false},
		{"v1.0.361", "v1.1.0", false},
		{"v0.0.0-unset", "v1.0.361", false},
		{"SNAPSHOT", "v1.0.361", false},
	} {
		if got := IsCurrent(test.current, test.latest); got != test.want {
			t.Errorf("IsCurrent(%q, %q) = %v", test.current, test.latest, got)
		}
	}
}

func TestAssetName(t *testing.T) {
	if got := AssetName("windows", "amd64"); got != "cakeagent-windows-amd64.exe" {
		t.Error(got)
	}

	if got := previousPath(`C:\cakeagent\cakeagent.exe`, "windows", "42"); got != `C:\cakeagent\cakeagent.old-42.exe` {
		t.Error(got)
	}
}

func TestRestartCommand(t *testing.T) {
	for systemdRun, want := range map[string]string{
		"":                     "/bin/cakeagent.old-1 service restart",
		"/usr/bin/systemd-run": "/usr/bin/systemd-run --scope --quiet -- /bin/cakeagent.old-1 service restart",
	} {
		if got := strings.Join(restartCommand("/bin/cakeagent.old-1", systemdRun), " "); got != want {
			t.Errorf("restartCommand with %q = %q", systemdRun, got)
		}
	}
}

func TestRunInstallsAndRestarts(t *testing.T) {
	f := newFixture(t, newAgent, "")
	stale := previousPath(f.updater.Executable, "linux", "1")

	if err := os.WriteFile(stale, []byte("stale"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := f.updater.Run(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}

	f.expect(t, newAgent, 1)

	if len(f.restarted) != 1 || f.restarted[0] != oldAgent {
		t.Errorf("restarted with %q", f.restarted)
	}

	if info, err := os.Stat(f.updater.Executable); err != nil || info.Mode().Perm() != 0o750 {
		t.Errorf("mode not kept: %v %v", info.Mode(), err)
	}
}

func TestRunWithoutService(t *testing.T) {
	f := newFixture(t, newAgent, "")
	f.updater.ServiceInstalled = func() (bool, error) { return false, nil }

	if err := f.updater.Run(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}

	f.expect(t, newAgent, 1)

	if len(f.restarted) != 0 {
		t.Error("restarted a service that is not installed")
	}
}

func TestRunLeavesTheAgentAlone(t *testing.T) {
	for name, test := range map[string]struct {
		current string
		options Options
		message string
	}{
		"same version": {"v1.0.2", Options{}, "up to date"},
		"newer":        {"v1.0.3", Options{}, "up to date"},
		"check only":   {"v1.0.1", Options{CheckOnly: true}, "Update available: v1.0.1 -> v1.0.2"},
		"newer forced": {"v1.0.3", Options{Force: true}, "not downgrading"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, newAgent, "")
			f.updater.CurrentVersion = test.current

			if err := f.updater.Run(context.Background(), test.options); err != nil {
				t.Fatal(err)
			}

			f.expect(t, oldAgent, 1)

			if f.downloads != 0 || len(f.restarted) != 0 || !strings.Contains(f.output.String(), test.message) {
				t.Errorf("downloads=%d restarts=%d output=%q", f.downloads, len(f.restarted), f.output.String())
			}
		})
	}
}

func TestRunForced(t *testing.T) {
	f := newFixture(t, newAgent, "")
	f.updater.CurrentVersion = "v1.0.2"

	if err := f.updater.Run(context.Background(), Options{Force: true}); err != nil {
		t.Fatal(err)
	}

	f.expect(t, newAgent, 1)
}

func TestRunRejects(t *testing.T) {
	for name, test := range map[string]struct {
		content, digest, message string
	}{
		"bad digest":    {newAgent, "sha256:00", "digest"},
		"wrong version": {oldAgent + "# other\n", "", "is not v1.0.2"},
		"broken binary": {"not an executable", "", "does not run"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, test.content, test.digest)

			err := f.updater.Run(context.Background(), Options{})
			if err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("error is %v", err)
			}

			f.expect(t, oldAgent, 1)
		})
	}
}

func TestRunStopsWhenTheServiceCannotBeRestarted(t *testing.T) {
	f := newFixture(t, newAgent, "")
	f.updater.ServiceInstalled = func() (bool, error) { return true, errors.New("needs root") }

	if err := f.updater.Run(context.Background(), Options{}); err == nil {
		t.Fatal("no error")
	}

	f.expect(t, oldAgent, 1)

	if f.downloads != 0 {
		t.Error("downloaded anyway")
	}
}

func TestRunKeepsThePreviousAgentWhenTheRestartFails(t *testing.T) {
	f := newFixture(t, newAgent, "")
	f.restartErr = errors.New("boom")

	if err := f.updater.Run(context.Background(), Options{}); !errors.Is(err, f.restartErr) {
		t.Fatalf("error is %v", err)
	}

	f.expect(t, newAgent, 2)
}
