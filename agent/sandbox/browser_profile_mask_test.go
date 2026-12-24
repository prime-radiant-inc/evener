package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

// TestResolveMasksBrowserProfilesFromFileTools proves the file tools cannot
// read a system browser's profile in a read-anywhere mode, whether or not the
// profile exists when the session starts, while the rest of home stays
// readable.
func TestResolveMasksBrowserProfilesFromFileTools(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cookies := filepath.Join(home, ".config", "google-chrome", "Default", "Cookies")
	writeBrowserFixture(t, cookies)
	notes := filepath.Join(home, "notes.txt")
	writeBrowserFixture(t, notes)
	cwd := materializeWorkspace(t, MainCheckout)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, bwrapFacts(home), cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if rp.FileToolCanRead(cookies) {
		t.Errorf("the file tools must not read a browser cookie store: %s", cookies)
	}
	absent := filepath.Join(home, "Library", "Safari", "History.db")
	if rp.FileToolCanRead(absent) {
		t.Errorf("a browser profile created after session start must stay masked: %s", absent)
	}
	// Every Chrome release channel keeps its own profile directory.
	for _, channel := range []string{
		filepath.Join(home, "Library", "Application Support", "Google", "Chrome Dev", "Default", "Cookies"),
		filepath.Join(home, ".config", "google-chrome-canary", "Default", "Cookies"),
	} {
		if rp.FileToolCanRead(channel) {
			t.Errorf("the file tools must not read a Chrome channel's cookie store: %s", channel)
		}
	}
	if !rp.FileToolCanRead(notes) {
		t.Errorf("an ordinary home file must stay readable in a read-anywhere mode: %s", notes)
	}
}

// writeBrowserFixture creates path and its parent directories with stand-in
// content, so a mask has a real file to hide.
func writeBrowserFixture(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
