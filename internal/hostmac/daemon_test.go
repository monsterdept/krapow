package hostmac

import (
	"strings"
	"testing"
)

// TestRenderDaemonPlist: a LaunchDaemon plist must name the account it runs
// as, and must not carry the Aqua-only session restriction or the log paths
// that the agent plist uses.
func TestRenderDaemonPlist(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	got, err := RenderPlist("test-runner", LaunchDaemon)
	if err != nil {
		t.Fatalf("RenderPlist: %v", err)
	}
	for _, want := range []string{"<key>UserName</key>", "<key>GroupName</key>", "<key>HOME</key>", "<key>KeepAlive</key>"} {
		if !strings.Contains(got, want) {
			t.Errorf("daemon plist missing %q\n%s", want, got)
		}
	}
	for _, bad := range []string{"LimitLoadToSessionType", "StandardOutPath", "Aqua"} {
		if strings.Contains(got, bad) {
			t.Errorf("daemon plist should not contain %q\n%s", bad, got)
		}
	}
}

// TestRenderAgentPlistHasNoDaemonKeys: the default agent plist must not gain
// the daemon-only keys.
func TestRenderAgentPlistHasNoDaemonKeys(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	got, err := RenderPlist("test-runner", LaunchAgent)
	if err != nil {
		t.Fatalf("RenderPlist: %v", err)
	}
	for _, bad := range []string{"<key>UserName</key>", "<key>GroupName</key>"} {
		if strings.Contains(got, bad) {
			t.Errorf("agent plist should not contain %q\n%s", bad, got)
		}
	}
}

// TestParseLaunch: the flag accepts the two modes, and empty means agent so
// records written before the flag existed keep their behavior.
func TestParseLaunch(t *testing.T) {
	cases := map[string]Launch{"": LaunchAgent, "agent": LaunchAgent, "daemon": LaunchDaemon}
	for in, want := range cases {
		got, err := ParseLaunch(in)
		if err != nil || got != want {
			t.Errorf("ParseLaunch(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseLaunch("cron"); err == nil {
		t.Error("ParseLaunch(\"cron\") should fail")
	}
}

// TestPlistPathDaemonIsSystemWide: daemon plists belong in /Library/LaunchDaemons,
// not in the user's LaunchAgents directory.
func TestPlistPathDaemonIsSystemWide(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	p, err := PlistPath("test-runner", LaunchDaemon)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p, LaunchDaemonsDir+"/") {
		t.Errorf("PlistPath(daemon) = %q; want a path under %s", p, LaunchDaemonsDir)
	}
}
