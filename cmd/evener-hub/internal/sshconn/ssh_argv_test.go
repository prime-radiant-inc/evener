package sshconn

import (
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
)

// sshSplitArgv splits an ssh invocation of the form
// "ssh <options...> -- <dest> <remote...>" into the prefix through <dest> and
// the trailing remote command words. ok is false when argv has no option
// terminator followed by a destination.
func sshSplitArgv(argv []string) (prefix, remote []string, ok bool) {
	for i := 1; i < len(argv); i++ {
		switch argv[i] {
		// Skip values for the option-with-argument flags emitted by
		// sshBaseArgv and sshIdentityArgv so a value like "--" is not
		// mistaken for the option terminator.
		case "-o", "-i":
			i++
		case "--":
			if i+2 > len(argv) {
				return nil, nil, false
			}
			return argv[: i+2 : i+2], argv[i+2:], true
		}
	}
	return nil, nil, false
}

// sshRemoteArgv returns the remote command words an ssh argv carries after the
// "--" option terminator and destination argument.
func sshRemoteArgv(argv []string) []string {
	_, remote, _ := sshSplitArgv(argv)
	return remote
}

// sshRemoteCommand returns the remote command an ssh argv carries as a single
// space-joined string, locating it after "--" and the destination argument.
func sshRemoteCommand(argv []string) string {
	return strings.Join(sshRemoteArgv(argv), " ")
}

// sshWithRemoteCommand returns a new ssh argv that preserves argv's option
// prefix, "--" terminator, and destination while replacing the remote words.
func sshWithRemoteCommand(argv []string, remote ...string) []string {
	prefix, _, ok := sshSplitArgv(argv)
	if !ok {
		return nil
	}
	return slices.Concat(prefix, remote)
}

func TestSSHRemoteCommandAndArgv(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		argv       []string
		wantArgv   []string
		wantCmd    string
		wantPrefix []string
		wantOK     bool
	}{
		{
			name:       "no options",
			argv:       []string{"ssh", "--", "host", "uname -s"},
			wantArgv:   []string{"uname -s"},
			wantCmd:    "uname -s",
			wantPrefix: []string{"ssh", "--", "host"},
			wantOK:     true,
		},
		{
			name:       "options before terminator",
			argv:       []string{"ssh", "-T", "-o", "BatchMode=yes", "-o", "Compression=yes", "-i", "/keys/alpha", "--", "user@host", "/opt/evener", "hub", "attach", "--stdio"},
			wantArgv:   []string{"/opt/evener", "hub", "attach", "--stdio"},
			wantCmd:    "/opt/evener hub attach --stdio",
			wantPrefix: []string{"ssh", "-T", "-o", "BatchMode=yes", "-o", "Compression=yes", "-i", "/keys/alpha", "--", "user@host"},
			wantOK:     true,
		},
		{
			name:       "option value equals terminator",
			argv:       []string{"ssh", "-T", "-i", "--", "--", "host", "uname -s"},
			wantArgv:   []string{"uname -s"},
			wantCmd:    "uname -s",
			wantPrefix: []string{"ssh", "-T", "-i", "--", "--", "host"},
			wantOK:     true,
		},
		{
			name:       "dash-leading destination",
			argv:       []string{"ssh", "-T", "--", "-oProxyCommand=id", "uname -s"},
			wantArgv:   []string{"uname -s"},
			wantCmd:    "uname -s",
			wantPrefix: []string{"ssh", "-T", "--", "-oProxyCommand=id"},
			wantOK:     true,
		},
		{
			name:       "option-looking words inside single remote string",
			argv:       []string{"ssh", "--", "host", "cd -P -- /srv"},
			wantArgv:   []string{"cd -P -- /srv"},
			wantCmd:    "cd -P -- /srv",
			wantPrefix: []string{"ssh", "--", "host"},
			wantOK:     true,
		},
		{
			name:       "terminator inside multi-word remote command",
			argv:       []string{"ssh", "--", "host", "systemctl", "show", "--", "evener-hub.service"},
			wantArgv:   []string{"systemctl", "show", "--", "evener-hub.service"},
			wantCmd:    "systemctl show -- evener-hub.service",
			wantPrefix: []string{"ssh", "--", "host"},
			wantOK:     true,
		},
		{
			name:       "empty remote command",
			argv:       []string{"ssh", "--", "host"},
			wantArgv:   nil,
			wantCmd:    "",
			wantPrefix: []string{"ssh", "--", "host"},
			wantOK:     true,
		},
		{
			name:   "missing destination",
			argv:   []string{"ssh", "--"},
			wantOK: false,
		},
		{
			name:   "missing terminator",
			argv:   []string{"ssh", "-T", "host", "uname -s"},
			wantOK: false,
		},
		{
			name:   "dangling option value",
			argv:   []string{"ssh", "-i", "--"},
			wantOK: false,
		},
		{
			name:   "terminator as argv[0]",
			argv:   []string{"--", "host", "uname -s"},
			wantOK: false,
		},
		{
			name:   "empty argv",
			argv:   nil,
			wantOK: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prefix, remote, ok := sshSplitArgv(tc.argv)
			if ok != tc.wantOK {
				t.Fatalf("sshSplitArgv(%v) ok = %t, want %t", tc.argv, ok, tc.wantOK)
			}
			if !slices.Equal(prefix, tc.wantPrefix) {
				t.Fatalf("sshSplitArgv(%v) prefix = %v, want %v", tc.argv, prefix, tc.wantPrefix)
			}
			if !slices.Equal(remote, tc.wantArgv) {
				t.Fatalf("sshSplitArgv(%v) remote = %v, want %v", tc.argv, remote, tc.wantArgv)
			}
			if got := sshRemoteArgv(tc.argv); !slices.Equal(got, tc.wantArgv) {
				t.Fatalf("sshRemoteArgv(%v) = %v, want %v", tc.argv, got, tc.wantArgv)
			}
			if got := sshRemoteCommand(tc.argv); got != tc.wantCmd {
				t.Fatalf("sshRemoteCommand(%v) = %q, want %q", tc.argv, got, tc.wantCmd)
			}
		})
	}
}

func TestSSHWithRemoteCommand(t *testing.T) {
	t.Parallel()
	orig := []string{"ssh", "-T", "-o", "BatchMode=yes", "-o", "Compression=yes", "--", "dev@remote", "./evener", "hub", "endpoint", "--json"}
	snapshot := slices.Clone(orig)

	got := sshWithRemoteCommand(orig, "/opt/evener hub endpoint --json")
	want := []string{"ssh", "-T", "-o", "BatchMode=yes", "-o", "Compression=yes", "--", "dev@remote", "/opt/evener hub endpoint --json"}
	if !slices.Equal(got, want) {
		t.Fatalf("sshWithRemoteCommand = %v, want %v", got, want)
	}
	if !slices.Equal(orig, snapshot) {
		t.Fatalf("sshWithRemoteCommand mutated input argv: got %v, want %v", orig, snapshot)
	}
	// Mutating the returned prefix must not alias the caller's slice.
	got[0] = "mutated"
	if orig[0] != "ssh" {
		t.Fatalf("mutating result aliased input argv: %v", orig)
	}

	if bad := sshWithRemoteCommand([]string{"ssh", "-T", "host", "uname -s"}, "id"); bad != nil {
		t.Fatalf("sshWithRemoteCommand without terminator = %v, want nil", bad)
	}
}

func TestSSHArgvHelpersMatchBuildersWithExtraOptions(t *testing.T) {
	t.Parallel()
	host := hostreg.Host{
		Name:       "alpha",
		SSH:        "alpha.example",
		User:       "dev",
		KeyPath:    "/keys/alpha",
		EvenerPath: "/opt/evener",
		ConfigPath: "/srv/selected.toml",
	}
	for _, tc := range []struct {
		name     string
		argv     []string
		wantArgv []string
		wantCmd  string
	}{
		{
			name:     "rawCommandArgv",
			argv:     rawCommandArgv(Options{}, host, "cd -P -- /srv && pwd -P"),
			wantArgv: []string{"cd -P -- /srv && pwd -P"},
			wantCmd:  "cd -P -- /srv && pwd -P",
		},
		{
			name:     "evenerCommandArgv",
			argv:     evenerCommandArgv(Options{}, host, "launch-check", "--json"),
			wantArgv: []string{"/opt/evener", "launch-check", "--json"},
			wantCmd:  "/opt/evener launch-check --json",
		},
		{
			name:     "channelArgv",
			argv:     channelArgv(Options{}, host),
			wantArgv: []string{"/opt/evener", "hub", "attach", "--stdio", "--config", "/srv/selected.toml"},
			wantCmd:  "/opt/evener hub attach --stdio --config /srv/selected.toml",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Verify both the current builder output and a copy with an extra
			// option inserted before "--" (such as -o Compression=yes).
			term := slices.Index(tc.argv, "--")
			withExtra := slices.Concat(tc.argv[:term], []string{"-o", "Compression=yes"}, tc.argv[term:])
			for _, candidate := range [][]string{tc.argv, withExtra} {
				if got := sshRemoteArgv(candidate); !slices.Equal(got, tc.wantArgv) {
					t.Fatalf("sshRemoteArgv(%v) = %v, want %v", candidate, got, tc.wantArgv)
				}
				if got := sshRemoteCommand(candidate); got != tc.wantCmd {
					t.Fatalf("sshRemoteCommand(%v) = %q, want %q", candidate, got, tc.wantCmd)
				}
				rewritten := sshWithRemoteCommand(candidate, "id -u")
				if got := sshRemoteCommand(rewritten); got != "id -u" {
					t.Fatalf("sshWithRemoteCommand(%v) remote = %q, want %q", candidate, got, "id -u")
				}
			}
		})
	}
}
