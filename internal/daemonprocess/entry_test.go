package daemonprocess

import (
	"os/exec"
	"testing"
	"time"

	"primeradiant.com/evener/rendezvous"
)

// DaemonTarget resolves the session from either identity field and carries the
// state directory and start the verifier needs.
func TestDaemonTargetResolvesSessionIdentity(t *testing.T) {
	started := time.Now().UTC()
	cases := []struct {
		name  string
		entry rendezvous.Entry
		want  string
	}{
		{"session id wins", rendezvous.Entry{SessionID: "01SESSION", ThreadID: "01THREAD"}, "01SESSION"},
		{"thread id falls in", rendezvous.Entry{ThreadID: "01THREAD"}, "01THREAD"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.entry.PID, c.entry.StateDir, c.entry.StartedAt = 42, "/state", started
			target := DaemonTarget(c.entry)
			if target.SessionID != c.want || target.PID != 42 || target.StateDir != "/state" || !target.StartedAt.Equal(started) {
				t.Fatalf("DaemonTarget() = %+v, want session %q", target, c.want)
			}
		})
	}
}

// A reaped PID has no process behind it, so the entry is positively not owned.
func TestIdentifyEntryReportsDeadPIDAsNotOwner(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("reap stand-in process: %v", err)
	}
	entry := rendezvous.Entry{PID: cmd.Process.Pid, SessionID: "01DEAD", StateDir: t.TempDir(), StartedAt: time.Now().UTC()}
	if got := IdentifyEntry(entry); got != IdentityNotOwner {
		t.Fatalf("IdentifyEntry(dead PID) = %v, want NotOwner", got)
	}
}

// Supersession needs the same session, a different PID, and compatible state
// directories.
func TestSupersedesRequiresSameSessionDifferentPIDAndCompatibleStateDir(t *testing.T) {
	cases := []struct {
		name     string
		stateDir string
		stale    rendezvous.Entry
		want     bool
	}{
		{"same session other pid", "/state", rendezvous.Entry{PID: 2, SessionID: "01S", StateDir: "/state"}, true},
		{"thread id resolves session", "/state", rendezvous.Entry{PID: 2, ThreadID: "01S", StateDir: "/state"}, true},
		{"cleaned state dir matches", "/state", rendezvous.Entry{PID: 2, SessionID: "01S", StateDir: "/state/"}, true},
		{"stale dir unrecorded", "/state", rendezvous.Entry{PID: 2, SessionID: "01S"}, true},
		{"both dirs unrecorded", "", rendezvous.Entry{PID: 2, SessionID: "01S"}, true},
		{"same pid", "/state", rendezvous.Entry{PID: 1, SessionID: "01S", StateDir: "/state"}, false},
		{"different session", "/state", rendezvous.Entry{PID: 2, SessionID: "02S", StateDir: "/state"}, false},
		{"different state dir", "/state", rendezvous.Entry{PID: 2, SessionID: "01S", StateDir: "/other"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Supersedes("01S", 1, c.stateDir, c.stale); got != c.want {
				t.Fatalf("Supersedes() = %v, want %v", got, c.want)
			}
		})
	}
}
