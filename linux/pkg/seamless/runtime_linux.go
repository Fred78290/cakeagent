//go:build linux

package seamless

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	glog "github.com/sirupsen/logrus"
)

// LookupAccount finds name in /etc/passwd, or the first regular user when name is empty.
func LookupAccount(name string) (Account, error) {
	file, err := os.Open("/etc/passwd")

	if err != nil {
		return Account{}, err
	}

	defer file.Close()

	return PickAccount(ParsePasswd(file), name)
}

// ensureRuntimeDir is RuntimeDir, replaceable by tests.
var ensureRuntimeDir = RuntimeDir

// runtimeDirCandidates lists where the compositor's socket may be: the logind directory first, then our own.
func runtimeDirCandidates(a Account) []string {
	return []string{fmt.Sprintf("/run/user/%d", a.UID), filepath.Join("/run/caker-seamless", strconv.Itoa(int(a.UID)))}
}

// liveRuntimeDir returns the directory holding the socket of a running compositor, if any. The directory RuntimeDir
// would pick can change while the compositor runs (/run/user/<uid> appears when the user logs in), so what
// applications are given must follow the compositor, not the choice RuntimeDir makes now.
func liveRuntimeDir(cfg Config, a Account) (string, bool) {
	for _, dir := range runtimeDirCandidates(a) {
		if conn, err := net.DialTimeout("unix", filepath.Join(dir, cfg.SocketName), time.Second); err == nil {
			conn.Close()

			return dir, true
		}
	}

	return "", false
}

// appRuntimeDir is the runtime directory applications must use: the running compositor's, else RuntimeDir's.
func appRuntimeDir(cfg Config, a Account) (string, error) {
	if dir, ok := liveRuntimeDir(cfg, a); ok {
		return dir, nil
	}

	return ensureRuntimeDir(a)
}

// RuntimeDir returns the account's XDG runtime directory, creating it when nobody is logged in: /run/user/<uid> if
// logind can provide it (it also holds the user's D-Bus and audio sockets), else a private directory of ours.
func RuntimeDir(a Account) (string, error) {
	dir := runtimeDirCandidates(a)[0]

	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return dir, nil
	}

	if os.Getuid() == 0 {
		// Lingering makes systemd keep the user's manager, and its runtime directory, without a login.
		if path, err := exec.LookPath("loginctl"); err == nil {
			_ = exec.Command(path, "enable-linger", a.Name).Run()

			for i := 0; i < 50; i++ {
				if info, err := os.Stat(dir); err == nil && info.IsDir() {
					return dir, nil
				}

				time.Sleep(100 * time.Millisecond)
			}
		}
	}

	dir = runtimeDirCandidates(a)[1]

	// The parent is created apart from the user's directory: MkdirAll would give it 0700 too, and, owned by root, it
	// could not be traversed once the compositor drops privileges.
	parent := filepath.Dir(dir)

	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}

	// Only repair the parent when it cannot be traversed: an unprivileged caller may not chmod a parent owned by root,
	// and has no need to when it is already usable.
	info, err := os.Stat(parent)

	if err != nil {
		return "", err
	}

	if info.Mode().Perm()&0o001 == 0 {
		if err := os.Chmod(parent, 0o755); err != nil {
			return "", err
		}
	}

	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return "", err
	}

	if os.Getuid() == 0 {
		if err := os.Chown(dir, int(a.UID), int(a.GID)); err != nil {
			return "", err
		}
	}

	return dir, os.Chmod(dir, 0o700)
}

func credential(a Account) *syscall.Credential {
	if uint32(os.Getuid()) == a.UID {
		return nil
	}

	var groups []uint32

	if u, err := user.LookupId(strconv.Itoa(int(a.UID))); err == nil {
		if ids, err := u.GroupIds(); err == nil {
			for _, id := range ids {
				if gid, err := strconv.ParseUint(id, 10, 32); err == nil {
					groups = append(groups, uint32(gid))
				}
			}
		}
	}

	return &syscall.Credential{Uid: a.UID, Gid: a.GID, Groups: groups}
}

// systemLang is the guest's default locale, as set by /etc/default/locale or /etc/locale.conf.
func systemLang() string {
	for _, path := range []string{"/etc/default/locale", "/etc/locale.conf"} {
		if data, err := os.ReadFile(path); err == nil {
			if lang := ParseLang(string(data)); lang != "" {
				return lang
			}
		}
	}

	return "C.UTF-8"
}

func baseEnv(a Account, runtimeDir string) []string {
	home := a.Home

	if home == "" {
		home = "/"
	}

	return []string{
		"LANG=" + systemLang(),
		"HOME=" + home,
		"USER=" + a.Name,
		"LOGNAME=" + a.Name,
		"SHELL=" + a.Shell,
		"PATH=/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin",
		"XDG_RUNTIME_DIR=" + runtimeDir,
	}
}

// x11DisplayFile is the file the compositor writes its X display name to, next to its Wayland socket. The compositor
// writes it once its X side is settled, empty when it has no Xwayland, so its existence also means "initialised".
func x11DisplayFile(cfg Config, runtimeDir string) string {
	return filepath.Join(runtimeDir, cfg.SocketName+".display")
}

// x11DisplayPattern is what the compositor writes for an X display: ":" and its number.
var x11DisplayPattern = regexp.MustCompile(`^:[0-9]{1,5}$`)

// X11Display returns the X display the compositor serves for X11 applications (":1"), or "" when it has none: the guest
// has no Xwayland, or the compositor does not run yet. The compositor writes the name next to its Wayland socket when it
// starts, the display is chosen then (the first free one), so it is read, never assumed.
func X11Display(cfg Config, runtimeDir string) string {
	cfg = cfg.WithDefaults()

	data, err := os.ReadFile(x11DisplayFile(cfg, runtimeDir))

	if err != nil {
		return ""
	}

	display := strings.TrimSpace(string(data))

	if !x11DisplayPattern.MatchString(display) {
		return ""
	}

	return display
}

// toolkitBackends are the values of the toolkit variables: Wayland, and X11 as a fallback when the compositor serves
// an X display (an application written for X11 only, or a toolkit without a Wayland backend, then still shows up).
func toolkitBackends(x11 bool) (gdk, qt, sdl string) {
	if x11 {
		return "wayland,x11", "wayland;xcb", "wayland,x11"
	}

	return "wayland", "wayland", "wayland"
}

// AppEnv is the environment applications need to find the compositor.
func AppEnv(cfg Config, a Account, runtimeDir string) []string {
	cfg = cfg.WithDefaults()

	env := baseEnv(a, runtimeDir)

	// Applications started outside a login session find no bus address and would try to launch their own with X11
	// (Firefox's portal and accessibility lookups, GTK settings): point them at the user's bus.
	if bus := filepath.Join(runtimeDirCandidates(a)[0], "bus"); fileExists(bus) {
		env = append(env, "DBUS_SESSION_BUS_ADDRESS=unix:path="+bus)
	}

	display := X11Display(cfg, runtimeDir)
	gdk, qt, sdl := toolkitBackends(display != "")

	if display != "" {
		env = append(env, "DISPLAY="+display)
	}

	return append(env,
		"WAYLAND_DISPLAY="+cfg.SocketName,
		"XDG_SESSION_TYPE=wayland",
		"GDK_BACKEND="+gdk,
		"QT_QPA_PLATFORM="+qt,
		"SDL_VIDEODRIVER="+sdl,
		"MOZ_ENABLE_WAYLAND=1",
		"ELECTRON_OZONE_PLATFORM_HINT=wayland",
		"_JAVA_AWT_WM_NONREPARENTING=1",
	)
}

// maxLogLine bounds the part of a line that is logged; the rest of a longer line is discarded.
const maxLogLine = 64 * 1024

// logLines forwards a process' output, line by line, to the agent's log. It always keeps draining the pipe, so the
// process never blocks on a full pipe: a line longer than maxLogLine is truncated, not fatal, and a read error is
// reported, then whatever remains is discarded.
func logLines(prefix string, r io.Reader) {
	reader := bufio.NewReaderSize(r, maxLogLine)

	var line []byte

	truncated := false

	for {
		chunk, isPrefix, err := reader.ReadLine()

		if len(line) < maxLogLine {
			line = append(line, chunk[:min(len(chunk), maxLogLine-len(line))]...)
		}

		if isPrefix {
			truncated = truncated || len(line) >= maxLogLine
		}

		if err == nil && isPrefix {
			continue
		}

		if len(line) > 0 || err == nil {
			if truncated {
				glog.Infof("%s: %s [line truncated]", prefix, line)
			} else {
				glog.Infof("%s: %s", prefix, line)
			}
		}

		line, truncated = line[:0], false

		if err != nil {
			if err != io.EOF {
				glog.Warnf("%s: reading output: %v", prefix, err)

				// Keep the pipe drained even after an error.
				_, _ = io.Copy(io.Discard, r)
			}

			return
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// systemXKBDirs are where a guest's xkb-data / xkeyboard-config package puts the XKB data, in the order libxkbcommon
// (the compositor's, 1.11 and later) tries them without XKB_CONFIG_ROOT: the versioned root, then the legacy one, which
// it only falls back to when the versioned directory does not exist; replaceable by tests.
var systemXKBDirs = []string{"/usr/share/xkeyboard-config-2", "/usr/share/X11/xkb"}

// hasXKBData tells whether dir holds the XKB data a keymap is compiled from.
func hasXKBData(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, "rules", "evdev"))

	return err == nil && info.Mode().IsRegular()
}

// systemXKBServes tells whether the compositor, left to its defaults, finds XKB data in the guest: only the first
// existing directory of systemXKBDirs is its root, so data in a later one is ignored while an earlier one exists.
func systemXKBServes() bool {
	for _, dir := range systemXKBDirs {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return hasXKBData(dir)
		}
	}

	return false
}

// xkbConfigRoot returns the XKB data directory the compositor must be told about (XKB_CONFIG_ROOT), or "" to leave
// the guest's own data in charge: the guest's data comes first, so its layouts and customisations keep applying; the
// copy installed beside the compositor only serves guests where the compositor would find none.
func xkbConfigRoot(binary string) string {
	if systemXKBServes() {
		return ""
	}

	if dir := XKBDir(binary); hasXKBData(dir) {
		return dir
	}

	return ""
}

// runOnce starts the compositor and waits for it to exit.
func runOnce(ctx context.Context, cfg Config, a Account, runtimeDir string) error {
	args := []string{"--connect", cfg.HubConnect(), "--socket", cfg.SocketName}
	cmd := exec.CommandContext(ctx, cfg.Binary, args...)

	// A file left by a compositor that did not exit cleanly must not pass for the new one's: it is rewritten once the
	// compositor has settled its X side.
	_ = os.Remove(x11DisplayFile(cfg.WithDefaults(), runtimeDir))

	cmd.Env = append(baseEnv(a, runtimeDir), "WLR_RENDERER=pixman")

	if cfg.Layout != "" {
		cmd.Env = append(cmd.Env, "XKB_DEFAULT_LAYOUT="+cfg.Layout)
	}

	if root := xkbConfigRoot(cfg.Binary); root != "" {
		cmd.Env = append(cmd.Env, "XKB_CONFIG_ROOT="+root)
	}

	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: credential(a), Setpgid: true, Pdeathsig: syscall.SIGTERM}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second

	stdout, err := cmd.StdoutPipe()

	if err != nil {
		return err
	}

	stderr, err := cmd.StderrPipe()

	if err != nil {
		return err
	}

	if err = cmd.Start(); err != nil {
		return err
	}

	glog.Infof("seamless: compositor started as %s (pid %d), hub on %s", a.Name, cmd.Process.Pid, cfg.HubConnect())

	go logLines("caker-seamlessd", stdout)
	go logLines("caker-seamlessd", stderr)

	actCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go exportActivationEnv(actCtx, cfg, a, runtimeDir)

	return cmd.Wait()
}

// activationVars is what a service that D-Bus or systemd starts on the user's behalf (gnome-terminal-server, the
// portals, Nautilus' and Files' services...) needs to reach the compositor. An application started by "launch" gets it
// from its own environment, but those services are children of the user's systemd and D-Bus, which have none.
func activationVars(cfg Config, runtimeDir string) []string {
	cfg = cfg.WithDefaults()

	display := X11Display(cfg, runtimeDir)
	gdk, qt, sdl := toolkitBackends(display != "")

	vars := []string{
		"WAYLAND_DISPLAY=" + cfg.SocketName,
		"XDG_SESSION_TYPE=wayland",
		"GDK_BACKEND=" + gdk,
		"QT_QPA_PLATFORM=" + qt,
		"SDL_VIDEODRIVER=" + sdl,
		"MOZ_ENABLE_WAYLAND=1",
		"ELECTRON_OZONE_PLATFORM_HINT=wayland",
	}

	if display != "" {
		vars = append(vars, "DISPLAY="+display)
	}

	return vars
}

// activationCommands returns the commands that put vars into the user's D-Bus activation environment and systemd user
// manager, the first one that works is enough: dbus-update-activation-environment --systemd does both, the second
// is the systemd half alone.
func activationCommands(vars []string) [][]string {
	names := make([]string, 0, len(vars))

	for _, kv := range vars {
		if name, _, ok := strings.Cut(kv, "="); ok {
			names = append(names, name)
		}
	}

	return [][]string{
		append([]string{"dbus-update-activation-environment", "--systemd"}, vars...),
		append([]string{"systemctl", "--user", "import-environment"}, names...),
	}
}

// exportActivationEnv publishes the compositor's address to the user's session bus and systemd, so that services
// started by activation open their windows on it. The user manager can start after the agent (the account is lingering
// at boot), hence the retries.
func exportActivationEnv(ctx context.Context, cfg Config, a Account, runtimeDir string) {
	cfg = cfg.WithDefaults()

	bus := filepath.Join(runtimeDir, "bus")
	socket := filepath.Join(runtimeDir, cfg.SocketName)

	for attempt := 0; attempt < 30 && ctx.Err() == nil; attempt++ {
		// The services only matter once the compositor listens and the user's bus exists. The socket appears before the
		// compositor has started its X side, so the display file, which it writes last (empty without Xwayland), is what
		// says the display name is final.
		if _, err := os.Stat(socket); err == nil && fileExists(x11DisplayFile(cfg, runtimeDir)) {
			vars := activationVars(cfg, runtimeDir)

			if _, err = os.Stat(bus); err == nil && runActivationCommands(ctx, a, runtimeDir, bus, vars) {
				glog.Infof("seamless: Wayland display exported to %s's session services", a.Name)
				return
			}
		}

		sleep(ctx, 2*time.Second)
	}

	if ctx.Err() == nil {
		glog.Warnf("seamless: could not export the Wayland display to %s's session services, applications that D-Bus starts (gnome-terminal, Files...) won't find the compositor", a.Name)
	}
}

func runActivationCommands(ctx context.Context, a Account, runtimeDir, bus string, vars []string) bool {
	for _, args := range activationCommands(vars) {
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)

		cmd.Env = append(baseEnv(a, runtimeDir), "DBUS_SESSION_BUS_ADDRESS=unix:path="+bus)

		// systemctl --user import-environment reads the values from its own environment.
		cmd.Env = append(cmd.Env, vars...)
		cmd.Dir = "/"
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: credential(a), Setpgid: true}

		if out, err := cmd.CombinedOutput(); err != nil {
			glog.Debugf("seamless: %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
			continue
		}

		return true
	}

	return false
}

// Run keeps the compositor running for the guest's user until ctx is cancelled: it waits for the user to exist,
// restarts the compositor when it exits (slowing down while it keeps failing) and stops it with ctx.
//
// Other users get a compositor when EnsureUser is asked for one. They all reach the host through the Hub Run serves.
func Run(ctx context.Context, cfg Config) error {
	cfg = cfg.WithDefaults()

	// A command typed in a guest shell reaches the compositor too, not only what "launch" starts.
	if _, err := InstallSessionProfile(cfg); err != nil {
		glog.Warnf("seamless: shell profile not installed: %v", err)
	}

	hub, listener, err := newGuestHub(cfg)

	if err != nil {
		return err
	}

	// A hub that cannot recover stops the whole supervisor: compositors that cannot reach it would run for nothing.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sup := &supervisor{ctx: ctx, cfg: cfg, hub: hub, users: map[string]bool{}}
	var hubErr error

	// Registered before the supervisor is visible to EnsureUser.
	sup.wg.Add(2)

	setActiveSupervisor(sup)

	defer setActiveSupervisor(nil)

	go func() {
		defer sup.wg.Done()

		if err := serveHub(ctx, hub, listener, func() (net.Listener, error) { return listenGuestHub(cfg) }); err != nil {
			glog.Errorf("seamless: %v", err)

			hubErr = err

			cancel()
		}
	}()

	go func() {
		defer sup.wg.Done()

		sup.userLoop(cfg.User, true)
	}()

	<-ctx.Done()

	// Clear the global first so new EnsureUser calls cannot obtain this supervisor.
	setActiveSupervisor(nil)

	// No already-obtained worker is admitted from here on, so Wait never races with an Add.
	sup.shutdown()
	sup.wg.Wait()

	// hubErr is written before the goroutine that sets it is done, which Wait has waited for.
	return hubErr
}

const (
	hubMaxFailures    = 5
	hubInitialBackoff = 100 * time.Millisecond
	hubMaxBackoff     = 5 * time.Second
	// hubHealthyAfter is how long a Serve must have lasted for its failure not to count with the previous ones.
	hubHealthyAfter = time.Minute
)

// serveHub serves the hub until ctx is done. When Serve fails (the listener broke: no file descriptors left, the
// socket was removed...) the listener is closed and a new one opened with relisten, after a growing pause, so that the
// compositors can connect again. It gives up, returning the error, once failures follow one another too closely
// (hubMaxFailures without a Serve that lasted hubHealthyAfter), or when ctx ends, which is not an error.
func serveHub(ctx context.Context, hub *Hub, listener net.Listener, relisten func() (net.Listener, error)) error {
	backoff := hubInitialBackoff
	failures := 0

	for {
		started := time.Now()
		err := hub.Serve(ctx, listener)

		// Serve only closes the listener when ctx ends.
		listener.Close()

		if ctx.Err() != nil {
			return nil
		}

		if time.Since(started) > hubHealthyAfter {
			failures, backoff = 0, hubInitialBackoff
		}

		for {
			failures++

			if failures > hubMaxFailures {
				return fmt.Errorf("seamless hub: giving up after %d consecutive failures: %w", failures-1, err)
			}

			glog.Warnf("seamless: hub failed (%v), listening again in %s", err, backoff)
			sleep(ctx, backoff)

			backoff = min(backoff*2, hubMaxBackoff)

			if ctx.Err() != nil {
				return nil
			}

			if listener, err = relisten(); err == nil {
				break
			}
		}
	}
}

// supervisor runs one compositor per guest user.
type supervisor struct {
	ctx context.Context
	cfg Config
	hub *Hub
	wg  sync.WaitGroup

	mu     sync.Mutex
	users  map[string]bool
	closed bool
}

var (
	activeMu         sync.Mutex
	activeSupervisor *supervisor
)

func setActiveSupervisor(s *supervisor) {
	activeMu.Lock()
	activeSupervisor = s
	activeMu.Unlock()
}

func currentSupervisor() *supervisor {
	activeMu.Lock()
	defer activeMu.Unlock()

	return activeSupervisor
}

// claim says the caller is the one to run name's compositor. A user has at most one.
func (s *supervisor) claim(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.users[name] {
		return false
	}

	s.users[name] = true

	return true
}

// shutdown stops admitting workers: after it returns, spawn refuses and wg only goes down.
func (s *supervisor) shutdown() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

// spawn makes sure a worker runs name's compositor, started on demand. It returns false when the supervisor is shutting
// down. The check, the claim and the registration with wg happen under one lock, so Run's Wait cannot start between them.
func (s *supervisor) spawn(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return false
	}

	if s.users[name] {
		return true
	}

	s.users[name] = true
	s.wg.Add(1)

	go func() {
		defer s.wg.Done()

		s.runUser(name, false)
	}()

	return true
}

func (s *supervisor) release(name string) {
	s.mu.Lock()
	delete(s.users, name)
	s.mu.Unlock()
}

// EnsureUser makes sure the compositor of name runs and accepts connections (a few seconds at most: its
// runtime directory may have to be created), so that what is started for that user shows its windows on the host.
// It does nothing, and succeeds, when no Run is active (the agent is not serving seamless windows).
//
// The wait ends as soon as ctx does, with ctx's error: the compositor keeps starting in the background, only the caller
// stops waiting for it.
func EnsureUser(ctx context.Context, name string) error {
	s := currentSupervisor()

	if s == nil || name == "" {
		return nil
	}

	a, err := LookupAccount(name)

	if err != nil {
		return err
	}

	if !s.spawn(a.Name) {
		return fmt.Errorf("seamless is shutting down")
	}

	timeout := time.NewTimer(15 * time.Second)
	defer timeout.Stop()

	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()

	for s.ctx.Err() == nil {
		// Ready means the compositor identified itself to the hub, whether or not a host shows its windows, and its Wayland
		// socket answers: a socket alone could be anyone's listener, and a compositor that said hello may be gone since.
		if s.hub.Identified(a.UID) {
			if _, ok := liveRuntimeDir(s.cfg, a); ok {
				return nil
			}
		}

		select {
		case <-tick.C:
		case <-ctx.Done():
			return fmt.Errorf("stopped waiting for the compositor of %s: %w", a.Name, ctx.Err())
		case <-s.ctx.Done():
		case <-timeout.C:
			return fmt.Errorf("the compositor of %s did not start", a.Name)
		}
	}

	return fmt.Errorf("the compositor of %s did not start", a.Name)
}

// userLoop runs the compositor of name, or of the first regular user when name is empty, waiting for the user to
// exist. primary tells the hub whose window titles are left alone.
func (s *supervisor) userLoop(name string, primary bool) {
	for s.ctx.Err() == nil {
		a, err := LookupAccount(name)

		if err != nil {
			glog.Debugf("seamless: waiting for a user: %v", err)
			sleep(s.ctx, 5*time.Second)

			continue
		}

		if primary {
			s.hub.SetPrimary(a.Name)
		}

		if s.claim(a.Name) {
			s.runUser(a.Name, primary)

			return
		}

		// Someone already started this user's compositor on demand: it keeps running and is reused, but its worker
		// does not wait for a primary account that goes away, so the primary loop must not end with this claim. Wait
		// for the claim to be released, then take over.
		if !primary {
			return
		}

		sleep(s.ctx, time.Second)
	}
}

// installMu serializes installations: the primary and the on-demand workers share one binary and one XKB tree, and
// installXKB removes the completion marker while it copies, so two of them installing at once would corrupt each other.
var installMu sync.Mutex

// outdated tells whether the installed compositor differs from the embedded one. Nothing embedded means nothing to compare.
func outdated(embedded, installed []byte) bool {
	return len(embedded) > 0 && sha256.Sum256(embedded) != sha256.Sum256(installed)
}

// installNeeded tells whether the compositor at binary, or its XKB data, is missing, was not copied completely, or is
// not the compositor embedded in this agent: an agent updated in place finds the binary of the previous one, which
// speaks the previous protocol and would never be replaced if only its presence were checked. Only an embedded
// compositor is compared: a development build, or a binary the operator pointed --seamless-binary at, is left alone.
func installNeeded(binary string) bool {
	current, err := os.ReadFile(binary)

	if err != nil {
		return true
	}

	if outdated(embeddedBinary(runtime.GOARCH), current) {
		return true
	}

	return embeddedXKB() != nil && !XKBInstalled(binary)
}

// ensureInstalled makes sure the compositor and its XKB data are fully in place at binary. It always takes the lock,
// even when it finds nothing to do: an installation under way may not have removed the completion marker yet, so a
// check made outside the lock could pass while the tree is about to be rewritten. A caller that waited then sees the
// installation complete and does not repeat it, so no compositor starts on a half-copied tree.
func ensureInstalled(binary string) error {
	installMu.Lock()
	defer installMu.Unlock()

	if !installNeeded(binary) {
		return nil
	}

	_, _, err := Install(binary)

	return err
}

// runUser keeps the compositor of an account that this supervisor has claimed running, until the context ends, or
// the account is gone (unless it is the primary one, which waits for it to come back).
func (s *supervisor) runUser(name string, primary bool) {
	defer s.release(name)

	cfg := s.cfg
	cfg.User = name
	backoff := time.Second

	for s.ctx.Err() == nil {
		a, err := LookupAccount(name)

		if err != nil {
			if !primary {
				glog.Infof("seamless: %s is gone, stopping its compositor", name)

				return
			}

			glog.Debugf("seamless: waiting for a user: %v", err)
			sleep(s.ctx, 5*time.Second)

			continue
		}

		// An agent updated in place finds the binary of the previous one: its XKB data is still to come, or its copy was interrupted.
		if err = ensureInstalled(cfg.Binary); err != nil {
			glog.Errorf("seamless: %v", err)
			sleep(s.ctx, 30*time.Second)

			continue
		}

		runtimeDir, err := ensureRuntimeDir(a)

		if err != nil {
			glog.Errorf("seamless: no runtime directory for %s: %v", a.Name, err)
			sleep(s.ctx, 10*time.Second)

			continue
		}

		// The new compositor has to say hello itself.
		s.hub.forget(a.UID)

		started := time.Now()
		err = runOnce(s.ctx, cfg, a, runtimeDir)

		if s.ctx.Err() != nil {
			return
		}

		wait := backoff

		if time.Since(started) > time.Minute {
			backoff, wait = time.Second, time.Second
		} else if backoff < 30*time.Second {
			backoff *= 2
		}

		glog.Warnf("seamless: compositor of %s exited (%v), restarting in %s", a.Name, err, wait)
		sleep(s.ctx, wait)
	}
}

// Launch starts a command as the guest's user, detached, with the compositor's environment. It returns the pid.
func Launch(cfg Config, command []string) (int, error) {
	cfg = cfg.WithDefaults()

	if len(command) == 0 {
		return 0, fmt.Errorf("nothing to launch")
	}

	a, err := LookupAccount(cfg.User)

	if err != nil {
		return 0, err
	}

	runtimeDir, err := appRuntimeDir(cfg, a)

	if err != nil {
		return 0, err
	}

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)

	if err != nil {
		return 0, err
	}

	defer devNull.Close()

	cmd := exec.Command(command[0], command[1:]...)

	cmd.Env = AppEnv(cfg, a, runtimeDir)
	cmd.Dir = a.Home

	if cmd.Dir == "" {
		cmd.Dir = "/"
	}

	cmd.Stdin, cmd.Stdout, cmd.Stderr = devNull, devNull, devNull
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: credential(a), Setsid: true}

	if err = cmd.Start(); err != nil {
		return 0, err
	}

	pid := cmd.Process.Pid

	// Reap it when it exits, the launcher is not waiting.
	go func() { _ = cmd.Wait() }()

	return pid, nil
}

// LaunchDesktop launches an application by desktop file ID.
func LaunchDesktop(cfg Config, id string) (int, error) {
	a, err := LookupAccount(cfg.User)

	if err != nil {
		return 0, err
	}

	app, ok := FindApp(ListApps(ApplicationDirs(a.Home)), id)

	if !ok {
		return 0, fmt.Errorf("application %q not found", id)
	}

	// The Exec line has quoting rules of its own: decode them, no shell must interpret the line.
	command, err := SplitExec(app.Exec)

	if err != nil {
		return 0, err
	}

	return Launch(cfg, command)
}

// Status describes what is installed and running.
type Status struct {
	Binary         string `json:"binary"`
	Installed      bool   `json:"installed"`
	Version        string `json:"version,omitempty"`
	User           string `json:"user,omitempty"`
	RuntimeDir     string `json:"runtimeDir,omitempty"`
	WaylandDisplay string `json:"waylandDisplay"`
	Running        bool   `json:"running"`
}

// CurrentStatus checks the binary and whether the compositor's Wayland socket answers.
func CurrentStatus(cfg Config) Status {
	cfg = cfg.WithDefaults()
	st := Status{Binary: cfg.Binary, WaylandDisplay: cfg.SocketName}

	if _, err := os.Stat(cfg.Binary); err == nil {
		st.Installed = true
		st.Version, _ = InstalledVersion(cfg.Binary)
	}

	a, err := LookupAccount(cfg.User)

	if err != nil {
		return st
	}

	st.User = a.Name

	for _, dir := range runtimeDirCandidates(a) {
		path := filepath.Join(dir, cfg.SocketName)

		if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
			conn.Close()
			st.RuntimeDir = dir
			st.Running = true

			return st
		}

		if _, err := os.Stat(dir); err == nil && st.RuntimeDir == "" {
			st.RuntimeDir = dir
		}
	}

	return st
}

// Shell quoting for display of an environment line.
func Env(cfg Config) ([]string, error) {
	cfg = cfg.WithDefaults()

	a, err := LookupAccount(cfg.User)

	if err != nil {
		return nil, err
	}

	runtimeDir, err := appRuntimeDir(cfg, a)

	if err != nil {
		return nil, err
	}

	var out []string

	for _, kv := range AppEnv(cfg, a, runtimeDir) {
		if strings.HasPrefix(kv, "XDG_RUNTIME_DIR=") || strings.HasPrefix(kv, "WAYLAND_DISPLAY=") || strings.HasPrefix(kv, "DISPLAY=") || strings.HasPrefix(kv, "XDG_SESSION_TYPE=") || strings.Contains(kv, "WAYLAND=") || strings.HasPrefix(kv, "GDK_") || strings.HasPrefix(kv, "QT_") || strings.HasPrefix(kv, "MOZ_") || strings.HasPrefix(kv, "ELECTRON_") || strings.HasPrefix(kv, "SDL_") {
			out = append(out, kv)
		}
	}

	return out, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}
