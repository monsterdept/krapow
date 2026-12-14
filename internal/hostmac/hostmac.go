// Package hostmac runs a GitHub Actions runner on the macOS host itself,
// supervised by launchd. Each runner gets a per-name working directory at
// ~/.krapow/runners/<name>/ where the actions-runner agent is installed and
// where _work/ workspaces live.
//
// Two launchd modes are supported:
//
//   - LaunchAgent (default): a per-user job in ~/Library/LaunchAgents. It
//     starts at login, so the Mac needs a desktop or auto-login session.
//   - LaunchDaemon (opt-in, --launch daemon): a system job in
//     /Library/LaunchDaemons that runs as the current user. It starts at boot
//     with no login. Installing and removing it needs sudo.
//
// No service users, no VM. The runner runs as the current user with the
// user's real HOME — codesign/notarize/keychain access all work out of the
// box. The only env override is TMPDIR (so per-runner temp files don't pile
// up in /var/folders). State pollution (gh auth, gitconfig, npm caches) is the
// accepted cost of --isolation host; users who want hard isolation use
// --isolation vm.
package hostmac

import (
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"
)

//go:embed launchagent.plist.tmpl
var plistTmpl string

// wrapperScript is dropped into each runner's home as `krapow-runner`. macOS
// reports background launchd jobs by ProgramArguments[0]'s basename — pointing
// launchd at this wrapper means notifications and Login Items both show
// "krapow-runner" instead of the generic "run.sh".
//
//go:embed krapow-runner.sh
var wrapperScript []byte

// LabelPrefix is the launchd label namespace for krapow-managed runners.
// Used both to build per-runner labels and to enumerate orphans in `clean`.
const LabelPrefix = "com.monsterdept.krapow."

// LaunchDaemonsDir is the system-wide directory launchd loads daemons from.
const LaunchDaemonsDir = "/Library/LaunchDaemons"

// Launch selects how launchd supervises a host-isolated runner.
type Launch string

const (
	// LaunchAgent runs the runner in the user's launchd domain and starts it
	// at login. This is the default.
	LaunchAgent Launch = "agent"
	// LaunchDaemon runs the runner in the system domain, as the current user,
	// and starts it at boot without a login.
	LaunchDaemon Launch = "daemon"
)

// ParseLaunch maps the --launch flag to a Launch. The empty string means
// LaunchAgent, so state written before the flag existed keeps its behavior.
func ParseLaunch(s string) (Launch, error) {
	switch s {
	case "", string(LaunchAgent):
		return LaunchAgent, nil
	case string(LaunchDaemon):
		return LaunchDaemon, nil
	}
	return "", fmt.Errorf("--launch %q is not valid; allowed: agent, daemon", s)
}

// domain returns the launchctl domain target a job of this mode lives in.
func (l Launch) domain() string {
	if l == LaunchDaemon {
		return "system"
	}
	return userDomain()
}

// Label returns the launchd label for a runner (e.g. com.monsterdept.krapow.foo).
func Label(name string) string { return LabelPrefix + name }

// RunnerHome returns the per-runner working directory under
// ~/.krapow/runners/<name>/. The actions-runner agent is installed here
// and _work/ workspaces live here, but the runner process's HOME is the
// user's real home — so codesign and other keychain-aware tools work.
func RunnerHome(name string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".krapow", "runners", name), nil
}

// LaunchAgentsDir is the user's ~/Library/LaunchAgents — where launchd
// auto-loads plists at login.
func LaunchAgentsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents"), nil
}

// LaunchAgentPath returns the plist path for a runner under the real
// LaunchAgents dir.
func LaunchAgentPath(name string) (string, error) {
	d, err := LaunchAgentsDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, Label(name)+".plist"), nil
}

// PlistPath returns where a runner's plist is installed for the given mode.
func PlistPath(name string, l Launch) (string, error) {
	if l == LaunchDaemon {
		return filepath.Join(LaunchDaemonsDir, Label(name)+".plist"), nil
	}
	return LaunchAgentPath(name)
}

// PrepareHome creates the per-runner working directory and its private
// TMPDIR, and drops in the `krapow-runner` wrapper script that the launchd
// job's ProgramArguments points at. Idempotent.
func PrepareHome(name string) error {
	rh, err := RunnerHome(name)
	if err != nil {
		return err
	}
	for _, sub := range []string{"", "tmp"} {
		if err := os.MkdirAll(filepath.Join(rh, sub), 0o755); err != nil {
			return err
		}
	}
	wrapper := filepath.Join(rh, "krapow-runner")
	if err := os.WriteFile(wrapper, wrapperScript, 0o755); err != nil {
		return fmt.Errorf("write %s: %w", wrapper, err)
	}
	return nil
}

// RunProvision pipes `script` to `bash -s` with cwd set to the runner's
// working directory and TMPDIR pointed at its private tmp/. HOME stays
// inherited from the parent (the user's real home) so the runner agent's
// install and any keychain-touching steps see the user's real Library/.
// stdout/stderr go to the writers (typically the TUI logger).
func RunProvision(name, script string, stdout, stderr io.Writer) error {
	rh, err := RunnerHome(name)
	if err != nil {
		return err
	}
	cmd := exec.Command("bash", "-s")
	cmd.Dir = rh
	cmd.Env = sandboxEnv(rh)
	cmd.Stdin = strings.NewReader(script)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// sandboxEnv returns the parent env with TMPDIR overridden to the runner's
// private tmp/. HOME is NOT overridden — macOS's keychain search list is
// HOME-relative (~/Library/Preferences/com.apple.security.plist), so an
// overridden HOME makes codesign / xcrun notarytool / iOS provisioning all
// fail. Per-runner state still lives in rh because cwd points there and the
// actions-runner agent stores its config relative to cwd.
func sandboxEnv(rh string) []string {
	out := make([]string, 0, len(os.Environ()))
	for _, e := range os.Environ() {
		k, _, _ := strings.Cut(e, "=")
		if k == "TMPDIR" {
			continue
		}
		out = append(out, e)
	}
	out = append(out, "TMPDIR="+filepath.Join(rh, "tmp"))
	return out
}

// SandboxEnv returns the env the runner's processes should see — parent env
// with TMPDIR pointed at the per-runner tmp/. Exposed so `krapow shell` can
// drop the user into an interactive shell with the same env the runner
// agent itself runs under.
func SandboxEnv(name string) ([]string, error) {
	rh, err := RunnerHome(name)
	if err != nil {
		return nil, err
	}
	return sandboxEnv(rh), nil
}

// PlistVars is the template input for the embedded launchd plist.
type PlistVars struct {
	Label      string
	RunnerHome string
	PATH       string
	// Daemon is set for LaunchDaemon plists. Those name the user the job runs
	// as, and they drop the session-type restriction and the log paths.
	Daemon    bool
	UserName  string
	GroupName string
	Home      string
}

// RenderPlist returns the plist XML for a runner in the given mode. Exposed
// for testability (no filesystem side effects) — callers usually want
// WritePlist.
func RenderPlist(name string, l Launch) (string, error) {
	rh, err := RunnerHome(name)
	if err != nil {
		return "", err
	}
	vars := PlistVars{
		Label:      Label(name),
		RunnerHome: rh,
		PATH:       os.Getenv("PATH"),
		Daemon:     l == LaunchDaemon,
	}
	if vars.Daemon {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		u, err := currentUser()
		if err != nil {
			return "", err
		}
		vars.UserName = u.Username
		vars.GroupName = u.GroupName
		vars.Home = home
	}
	t, err := template.New("plist").Parse(plistTmpl)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	err = t.Execute(&sb, vars)
	return sb.String(), err
}

// WritePlist generates and installs the launchd plist for a runner in the
// given mode. An agent plist goes straight into ~/Library/LaunchAgents. A
// daemon plist is staged in the runner home and then installed into
// /Library/LaunchDaemons with `sudo`.
func WritePlist(name string, l Launch) error {
	content, err := RenderPlist(name, l)
	if err != nil {
		return err
	}
	if l == LaunchDaemon {
		rh, err := RunnerHome(name)
		if err != nil {
			return err
		}
		stage := filepath.Join(rh, Label(name)+".plist")
		if err := os.WriteFile(stage, []byte(content), 0o644); err != nil {
			return err
		}
		dest, err := PlistPath(name, l)
		if err != nil {
			return err
		}
		if out, err := runPrivileged("install", "-o", "root", "-g", "wheel", "-m", "0644", stage, dest); err != nil {
			return fmt.Errorf("install %s: %w: %s", dest, err, strings.TrimSpace(out))
		}
		return nil
	}
	pp, err := LaunchAgentPath(name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(pp), 0o755); err != nil {
		return err
	}
	return os.WriteFile(pp, []byte(content), 0o644)
}

// userDomain returns the launchctl per-user domain target for the current
// uid. We use user/<uid> rather than gui/<uid> because the latter requires
// an Aqua session — `krapow init mac` over SSH would otherwise fail with
// "Domain does not support specified action". user/<uid> works in both
// SSH and GUI contexts. Runners don't need GUI access (codesign etc.
// reach the keychain via Security.framework, not the WindowServer).
func userDomain() string {
	return "user/" + strconv.Itoa(os.Getuid())
}

// runPrivileged runs a command as root through `sudo -n`, so it never waits
// for a password. Callers that may need one call EnsureSudo first, from
// outside any TUI.
func runPrivileged(args ...string) (string, error) {
	out, err := exec.Command("sudo", append([]string{"-n"}, args...)...).CombinedOutput()
	return string(out), err
}

// EnsureSudo asks for the sudo password on the terminal and caches it for
// the runPrivileged calls that follow. Call it before a TUI starts or before
// a command that touches /Library/LaunchDaemons.
func EnsureSudo() error {
	cmd := exec.Command("sudo", "-v")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// Bootstrap loads a runner's plist into launchd. Treats already-loaded as
// success so `krapow start` is idempotent.
func Bootstrap(name string, l Launch) error {
	pp, err := PlistPath(name, l)
	if err != nil {
		return err
	}
	if l == LaunchDaemon {
		out, err := runPrivileged("launchctl", "bootstrap", "system", pp)
		if err == nil || alreadyLoaded(out) {
			return nil
		}
		return fmt.Errorf("sudo launchctl bootstrap %s: %w: %s", pp, err, strings.TrimSpace(out))
	}
	out, err := exec.Command("launchctl", "bootstrap", l.domain(), pp).CombinedOutput()
	if err == nil || alreadyLoaded(string(out)) {
		return nil
	}
	return fmt.Errorf("launchctl bootstrap %s: %w: %s", pp, err, strings.TrimSpace(string(out)))
}

func alreadyLoaded(out string) bool {
	return strings.Contains(out, "already") || strings.Contains(out, "exists")
}

// Bootout unloads a runner's job. Returns nil if it wasn't loaded.
func Bootout(name string, l Launch) error {
	target := l.domain() + "/" + Label(name)
	if l == LaunchDaemon {
		out, err := runPrivileged("launchctl", "bootout", target)
		if err == nil || notLoaded(out) {
			return nil
		}
		return fmt.Errorf("sudo launchctl bootout %s: %w: %s", target, err, strings.TrimSpace(out))
	}
	out, err := exec.Command("launchctl", "bootout", target).CombinedOutput()
	if err == nil || notLoaded(string(out)) {
		return nil
	}
	return fmt.Errorf("launchctl bootout %s: %w: %s", target, err, strings.TrimSpace(string(out)))
}

func notLoaded(out string) bool {
	return strings.Contains(out, "No such process") || strings.Contains(out, "Could not find")
}

// State reports whether a runner's job is loaded in launchd: "running"
// (loaded), "stopped" (plist on disk but not loaded), or "absent".
//
// "running" here means "launchd has the job"; if the supervised process
// itself is crash-looping, GitHub will show the runner as Offline anyway.
func State(name string, l Launch) string {
	target := l.domain() + "/" + Label(name)
	cmd := exec.Command("launchctl", "print", target)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err == nil {
		return "running"
	}
	pp, err := PlistPath(name, l)
	if err != nil {
		return "absent"
	}
	if _, err := os.Stat(pp); err == nil {
		return "stopped"
	}
	return "absent"
}

// Destroy unloads the runner's job and removes its plist + runner home.
// Best-effort: returns the first error but always tries every step so a
// partial install leaves no stragglers behind.
func Destroy(name string, l Launch) error {
	var firstErr error
	if err := Bootout(name, l); err != nil && firstErr == nil {
		firstErr = err
	}
	if pp, err := PlistPath(name, l); err == nil {
		if l == LaunchDaemon {
			if out, rerr := runPrivileged("rm", "-f", pp); rerr != nil && firstErr == nil {
				firstErr = fmt.Errorf("sudo rm %s: %w: %s", pp, rerr, strings.TrimSpace(out))
			}
		} else if rerr := os.Remove(pp); rerr != nil && !os.IsNotExist(rerr) && firstErr == nil {
			firstErr = fmt.Errorf("rm %s: %w", pp, rerr)
		}
	}
	if rh, err := RunnerHome(name); err == nil {
		if rerr := os.RemoveAll(rh); rerr != nil && firstErr == nil {
			firstErr = fmt.Errorf("rm -rf %s: %w", rh, rerr)
		}
	}
	return firstErr
}

// LocalRunners enumerates names of host-isolated runners visible on disk —
// either via a plist in ~/Library/LaunchAgents or a runner home directory.
// Used by `clean` to find orphans not tracked in state. Daemon plists are not
// scanned, so an orphaned daemon must be removed by hand.
func LocalRunners() ([]string, error) {
	seen := map[string]struct{}{}

	if d, err := LaunchAgentsDir(); err == nil {
		entries, err := os.ReadDir(d)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, e := range entries {
			n := e.Name()
			if !strings.HasPrefix(n, LabelPrefix) || !strings.HasSuffix(n, ".plist") {
				continue
			}
			name := strings.TrimSuffix(strings.TrimPrefix(n, LabelPrefix), ".plist")
			if name != "" {
				seen[name] = struct{}{}
			}
		}
	}

	if home, err := os.UserHomeDir(); err == nil {
		runnersDir := filepath.Join(home, ".krapow", "runners")
		entries, err := os.ReadDir(runnersDir)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() {
				seen[e.Name()] = struct{}{}
			}
		}
	}

	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	return out, nil
}
