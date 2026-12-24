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

// TestResolveMasksBrowserProfilesUnderRelocatedConfigHome proves a Linux
// browser profile stays masked when XDG_CONFIG_HOME moves it out of
// ~/.config, since Chromium-family browsers and Firefox follow that variable.
func TestResolveMasksBrowserProfilesUnderRelocatedConfigHome(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	configHome := filepath.Join(t.TempDir(), "xdg-config")
	chrome := filepath.Join(configHome, "google-chrome", "Default", "Cookies")
	firefox := filepath.Join(configHome, "mozilla", "firefox", "profiles.ini")
	writeBrowserFixture(t, chrome)
	writeBrowserFixture(t, firefox)
	other := filepath.Join(configHome, "editor", "settings.json")
	writeBrowserFixture(t, other)
	facts := bwrapFacts(home)
	facts.EvenerConfigRoot = filepath.Join(configHome, "evener")
	cwd := materializeWorkspace(t, MainCheckout)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	for _, profile := range []string{chrome, firefox} {
		if rp.FileToolCanRead(profile) {
			t.Errorf("the file tools must not read a browser profile under a relocated config home: %s", profile)
		}
	}
	if !rp.FileToolCanRead(other) {
		t.Errorf("an ordinary file under a relocated config home must stay readable: %s", other)
	}
}
