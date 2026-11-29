package hub

import (
	"strings"
	"testing"
)

// sshRemoteCommand returns the remote command an ssh argv carries: the words
// after the "--" option terminator and its destination argument, joined with
// spaces. A fake sshconn.Runner keys on this instead of a fixed argv offset, so
// an option added to the shared ssh prefix cannot silently change what the fake
// sees.
func sshRemoteCommand(argv []string) string {
	for i, arg := range argv {
		if arg != "--" {
			continue
		}
		if i+2 > len(argv) {
			return ""
		}
		return strings.Join(argv[i+2:], " ")
	}
	return ""
}

func TestSSHRemoteCommand(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{"no options", []string{"ssh", "--", "host", "uname -s"}, "uname -s"},
		{"options before the terminator", []string{"ssh", "-T", "-o", "Compression=yes", "--", "user@host", "hub", "attach", "--stdio"}, "hub attach --stdio"},
		{"option-looking words inside the command", []string{"ssh", "--", "host", "cd -P -- /srv"}, "cd -P -- /srv"},
		{"empty command", []string{"ssh", "--", "host"}, ""},
		{"no terminator", []string{"ssh", "-T", "host", "uname -s"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sshRemoteCommand(tc.argv); got != tc.want {
				t.Fatalf("sshRemoteCommand(%v) = %q, want %q", tc.argv, got, tc.want)
			}
		})
	}
}
