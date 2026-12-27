package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// darwinHostWithDeveloperTools is a Seatbelt-capable Mac whose probe found the
// given developer-toolchain roots.
func darwinHostWithDeveloperTools(roots ...string) HostFacts {
	h := darwinSeatbeltHost()
	h.DeveloperToolRoots = roots
	return h
}

// developerToolDirs materializes two real directories standing in for
// /Applications/Xcode.app and /Library/Developer/CommandLineTools. They must
// exist on disk because RootGuard stats a candidate to compare file identities.
func developerToolDirs(t *testing.T) (xcode, clt string) {
	t.Helper()
	base := t.TempDir()
	xcode = filepath.Join(base, "Xcode.app")
	clt = filepath.Join(base, "CommandLineTools")
	for _, d := range []string{xcode, clt} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return xcode, clt
}

// TestProbeDeveloperToolRootsHandlesAMissingToolchain: xcode-select failing, or
// naming a directory that does not exist, must contribute nothing rather than
// emit a bogus root.
func TestProbeDeveloperToolRootsHandlesAMissingToolchain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		system stubProbeSystem
	}{
		{"xcode-select fails", stubProbeSystem{xcodeSelectErr: errors.New("no developer dir")}},
		{"xcode-select is silent", stubProbeSystem{xcodeSelectOut: "\n"}},
		{"the named directory is absent", stubProbeSystem{xcodeSelectOut: "/nonexistent/Developer\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, root := range probeDeveloperToolRoots(tc.system) {
				if root != commandLineToolsRoot {
					t.Errorf("unexpected developer root %q", root)
				}
			}
		})
	}
}

// TestEnclosingAppBundleWidensToTheBundle: an Xcode install's active developer
// directory is inside the .app, but its tools dyld-load frameworks and stat an
// Info.plist from SIBLING bundle directories, so the bundle is the grant unit. A
// developer directory outside any bundle (the Command Line Tools) is unchanged.
func TestEnclosingAppBundleWidensToTheBundle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"/Applications/Xcode.app/Contents/Developer", "/Applications/Xcode.app"},
		{"/Applications/Xcode-beta.app/Contents/Developer", "/Applications/Xcode-beta.app"},
		{"/Library/Developer/CommandLineTools", "/Library/Developer/CommandLineTools"},
		{"", ""},
	} {
		if got := enclosingAppBundle(tc.in); got != tc.want {
			t.Errorf("enclosingAppBundle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
