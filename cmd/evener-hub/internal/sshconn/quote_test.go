package sshconn

import (
	"strings"
	"testing"

	"primeradiant.com/evener/execsupport/shellquote"
)

// TestRemoteShellWordRendering pins the word sshconn puts into every remote
// command string it builds. It renders through execsupport/shellquote (there is one
// allow-list for the package, shared with the bridge's argv), and these cases
// are kept here because they were originally the local helper's contract: the
// tilde spelling a remote login shell must still expand, a hostile value
// arriving fully quoted, and the empty string as one empty word.
func TestRemoteShellWordRendering(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "''"},
		{"/opt/evener/bin/evener", "/opt/evener/bin/evener"},
		{"evener-hub.service", "evener-hub.service"},
		{"127.0.0.1:9180", "127.0.0.1:9180"},
		{"4242", "4242"},
		{"--stdio", "--stdio"},
		{"evener-appwire-v6", "evener-appwire-v6"},
		{"~/bin/evener", "~/bin/evener"},
		{"`id`", "'`id`'"},
		{"/home/dev/my hub.log", "'/home/dev/my hub.log'"},
		{"/tmp/a;rm -rf /", "'/tmp/a;rm -rf /'"},
		{"a'b", `'a'\''b'`},
		{"$(id -u)", "'$(id -u)'"},
		{"a\nb", "'a\nb'"},
	}
	for _, tc := range cases {
		if got := shellquote.RemoteWord(tc.in); got != tc.want {
			t.Errorf("shellquote.RemoteWord(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestDetachedStartCommandQuotesArgs proves every word passed to the detached
// start command is quoted individually and never re-parsed by `sh -c`.
func TestDetachedStartCommandQuotesArgs(t *testing.T) {
	argv := []string{"evener", "hub", "-config", "/home/dev/my hub.log; touch /tmp/pwned"}
	got := detachedStartCommand(argv)
	want := "nohup evener hub -config '/home/dev/my hub.log; touch /tmp/pwned' </dev/null >/dev/null 2>&1 &"
	if got != want {
		t.Fatalf("detachedStartCommand:\n got %q\nwant %q", got, want)
	}
	if strings.Contains(got, "sh -c") {
		t.Fatalf("detachedStartCommand re-parses the line with a shell: %q", got)
	}
}
