package sandbox

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestBwrapCleanManagedRootSkipsWalkButUserSkillsStillWalk(t *testing.T) {
	home := canonicalTempDir(t)
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	skills := filepath.Join(home, ".config", "evener", "skills")
	cacheGit := filepath.Join(cache, "mkt", "plugin", "abc", ".git")
	skillGit := filepath.Join(skills, "mine", ".git")
	for _, dir := range []string{cacheGit, skillGit} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{cache, skills}
	facts.EvenerManagedContentRoots = []string{cache}
	facts.EvenerManagedContentClean = true
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
	if !hasSeq(args, "--ro-bind", cache, cache) {
		t.Errorf("clean managed root must stay granted: %v", args)
	}
	if hasSeq(args, "--tmpfs", cacheGit) {
		t.Errorf("clean managed root was still walked and masked: %v", args)
	}
	if !hasSeq(args, "--tmpfs", skillGit) {
		t.Errorf("user skills .git must still be masked: %v", args)
	}
}

func TestBwrapUnverifiedManagedRootKeepsWalk(t *testing.T) {
	home := canonicalTempDir(t)
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	skills := filepath.Join(home, ".config", "evener", "skills")
	cacheGit := filepath.Join(cache, "mkt", "plugin", "abc", ".git")
	skillGit := filepath.Join(skills, "mine", ".git")
	for _, dir := range []string{cacheGit, skillGit} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{cache, skills}
	facts.EvenerManagedContentRoots = []string{cache}
	facts.EvenerManagedContentClean = false
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
	if !hasSeq(args, "--ro-bind", cache, cache) || !hasSeq(args, "--tmpfs", cacheGit) {
		t.Errorf("unverified managed root must keep its grant and walk: %v", args)
	}
	if !hasSeq(args, "--tmpfs", skillGit) {
		t.Errorf("user skills .git must still be masked: %v", args)
	}
}

func TestSeatbeltCleanManagedRootSkipsLinkedTargetWalk(t *testing.T) {
	host := seatbeltHost()
	host.Home = canonicalTempDir(t)
	config := filepath.Join(host.Home, ".config", "evener")
	cache := filepath.Join(config, "plugins", "cache")
	skills := filepath.Join(config, "skills")
	cacheTarget := filepath.Join(cache, "mkt", "plugin", "abc", "metadata")
	skillTarget := filepath.Join(skills, "mine", "metadata")
	for _, dir := range []string{cacheTarget, skillTarget} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("metadata", filepath.Join(cache, "mkt", "plugin", "abc", ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("metadata", filepath.Join(skills, "mine", ".git")); err != nil {
		t.Fatal(err)
	}
	host.EvenerContentRoots = []string{cache, skills}
	host.EvenerManagedContentRoots = []string{cache}
	host.EvenerManagedContentClean = true
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
		if !strings.Contains(text, `regex #"`+gitBelowRootRegex(cache)+`"`) {
			t.Errorf("Seatbelt must keep its path-free .git name rule for a clean managed root:\n%s", text)
		}
		for _, p := range params {
			if p.Path == cacheTarget {
				t.Errorf("clean managed root was still walked to %q", cacheTarget)
			}
		}
		foundSkill := false
		for _, p := range params {
			if p.Path == skillTarget {
				foundSkill = true
			}
		}
		if !foundSkill {
			t.Error("user skills linked .git target was not walked")
		}
	}

	host.EvenerManagedContentClean = false
	unverified, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
	if err != nil {
		t.Fatal(err)
	}
	_, unverifiedParams := SeatbeltPolicy(unverified, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
	foundCache := false
	foundSkill := false
	for _, p := range unverifiedParams {
		if p.Path == cacheTarget {
			foundCache = true
		}
		if p.Path == skillTarget {
			foundSkill = true
		}
	}
	if !foundCache || !foundSkill {
		t.Errorf("unverified store must walk managed and user roots: cache=%v skills=%v", foundCache, foundSkill)
	}
}

type managedProbeSystem struct {
	stubProbeSystem
	home string
}

func (s managedProbeSystem) environ() []string             { return nil }
func (s managedProbeSystem) userHomeDir() (string, error)  { return s.home, nil }
func (s managedProbeSystem) loginHomeDir() (string, error) { return s.home, nil }
func (s managedProbeSystem) nonDirectoryFile(path string) bool {
	return path == "/usr/bin/sandbox-exec"
}
func (s managedProbeSystem) readFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}
func (s managedProbeSystem) output(context.Context, string, ...string) ([]byte, error) {
	return nil, errors.New("no")
}

// A symlinked config root reaches cache and bundled by a different spelling
// than the probe records. The exemption must still match, and a user-skills
// root that resolves elsewhere must keep its walk.
func TestProbeResolveSeatbeltWithASymlinkedManagedRoot(t *testing.T) {
	home := t.TempDir()
	configBase := t.TempDir()
	realConfig := t.TempDir()
	if err := os.MkdirAll(configBase, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realConfig, filepath.Join(configBase, "evener")); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(realConfig, "plugins", "cache")
	skills := filepath.Join(realConfig, "skills")
	cacheTarget := filepath.Join(cache, "mkt", "plugin", "abc", "metadata")
	skillTarget := filepath.Join(skills, "mine", "metadata")
	for _, dir := range []string{cacheTarget, skillTarget} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("metadata", filepath.Join(cache, "mkt", "plugin", "abc", ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("metadata", filepath.Join(skills, "mine", ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realConfig, "plugins", "store-format.json"), []byte(`{"version":1,"managed_content":"clean"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stubProbe := stubProbeSystem{env: map[string]string{"XDG_CONFIG_HOME": configBase}}
	facts := probeHost(managedProbeSystem{home: home, stubProbeSystem: stubProbe})
	if !facts.EvenerManagedContentClean {
		t.Fatal("probe did not read the clean store marker through the symlinked config root")
	}
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(p string) string {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return resolved
		}
		return p
	}
	lexicalCache := filepath.Join(configBase, "evener", "plugins", "cache")
	if !rp.ManagedWalkExempt(lexicalCache) || !rp.ManagedWalkExempt(resolve(lexicalCache)) {
		t.Fatalf("managed root exemption missed lexical or resolved spelling: %+v", rp.ManagedContentRoots)
	}
	if rp.ManagedWalkExempt(resolve(filepath.Join(configBase, "evener", "skills"))) {
		t.Fatal("user-skills root was exempted")
	}
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, resolve)
	for _, p := range params {
		if p.Path == resolve(cacheTarget) {
			t.Errorf("symlinked managed root was still walked: %s", p.Path)
		}
	}
	foundSkill := false
	for _, p := range params {
		if p.Path == resolve(skillTarget) {
			foundSkill = true
		}
	}
	if !foundSkill {
		t.Errorf("user-skills linked .git target was not walked:\n%s", text)
	}
}

// probeReader overrides only the file read, so the table below proves
// managedContentCleanAt's own parsing and version/word checks rather than a
// test double of the whole host boundary.
type probeReader struct {
	managedProbeSystem
	data []byte
	err  error
}

func (s probeReader) readFile(string) ([]byte, error) { return s.data, s.err }

func TestManagedContentCleanAtFailsClosed(t *testing.T) {
	tests := []struct {
		name string
		data string
		err  error
		want bool
	}{
		{name: "missing file", err: fs.ErrNotExist, want: false},
		{name: "malformed JSON", data: `{`, want: false},
		{name: "wrong version", data: `{"version":2,"managed_content":"clean"}`, want: false},
		{name: "unknown word", data: `{"version":1,"managed_content":"unverified"}`, want: false},
		{name: "non-object JSON", data: `[]`, want: false},
		{name: "exact", data: `{"version":1,"managed_content":"clean"}`, want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			system := probeReader{data: []byte(test.data), err: test.err}
			if got := managedContentCleanAt(system, "/store"); got != test.want {
				t.Fatalf("managedContentCleanAt(%q) = %v, want %v", test.data, got, test.want)
			}
		})
	}

	system := probeReader{managedProbeSystem: managedProbeSystem{}, data: []byte(`{"version":1,"managed_content":"clean"}`)}
	if managedContentCleanAt(system, "") {
		t.Fatal("an empty store root was claimed clean")
	}
}

func TestMissingManagedRootUsesProspectiveResolvedSpelling(t *testing.T) {
	home := canonicalTempDir(t)
	realConfig := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(home, ".config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realConfig, filepath.Join(home, ".config", "evener")); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{cache}
	facts.EvenerManagedContentRoots = []string{cache}
	facts.EvenerManagedContentClean = true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	resolved := filepath.Join(realConfig, "plugins", "cache")
	if !rp.ManagedWalkExempt(resolved) {
		t.Fatalf("a managed root created after resolution was not exempt at %q", resolved)
	}
}

func TestManagedWalkExemptUsesRecordedOnDiskSpelling(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{cache}
	facts.EvenerManagedContentRoots = []string{cache}
	facts.EvenerManagedContentClean = true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	disk := onDiskSpelling(resolveExistingPrefix(cache))
	if !rp.ManagedWalkExempt(disk) {
		t.Fatalf("recorded on-disk spelling %q is not exempt", disk)
	}
	found := false
	for _, recorded := range rp.managedContentRootsOnDisk {
		if recorded == disk {
			found = true
		}
	}
	if !found {
		t.Fatalf("on-disk spelling %q was not recorded: %v", disk, rp.managedContentRootsOnDisk)
	}
	sibling := filepath.Join(home, ".config", "evener", "plugins", "cache2")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	if rp.ManagedWalkExempt(sibling) {
		t.Fatal("a non-managed sibling was exempted")
	}
	facts.EvenerManagedContentClean = false
	unverified, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	if unverified.ManagedWalkExempt(disk) {
		t.Fatal("an unverified store exempted its managed root")
	}

	// On Linux the filesystem spelling equals the lexical one, so a separate
	// literal policy proves the recorded list is consulted, not only populated.
	literal := ResolvedPolicy{
		ManagedContentClean:         true,
		ManagedContentRoots:         []string{"/fixture/configured"},
		managedContentRootsOnDisk:   []string{"/fixture/on-disk"},
		managedContentRootsResolved: nil,
	}
	if !literal.ManagedWalkExempt("/fixture/on-disk") {
		t.Fatal("the recorded on-disk spelling was not consulted")
	}
	if literal.ManagedWalkExempt("/fixture/not-recorded") {
		t.Fatal("a spelling not recorded in any list was exempted")
	}
}

// APFS may return the filesystem's own case or Unicode spelling to a backend.
// These tests run only on a volume that actually exhibits the behavior; Linux
// CI is case-sensitive and skips them.
func TestManagedWalkExemptNativeCaseSpelling(t *testing.T) {
	home := canonicalTempDir(t)
	actual := filepath.Join(home, ".config", "evener", "plugins", "Cache")
	if err := os.MkdirAll(actual, 0o755); err != nil {
		t.Fatal(err)
	}
	variant := filepath.Join(home, ".config", "evener", "plugins", "cache")
	if _, err := os.Stat(variant); err != nil {
		t.Skip("filesystem is case-sensitive; APFS case spelling not available")
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{variant}
	facts.EvenerManagedContentRoots = []string{variant}
	facts.EvenerManagedContentClean = true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	if !rp.ManagedWalkExempt(actual) {
		t.Fatalf("actual case spelling %q is not exempt", actual)
	}
}

func TestManagedWalkExemptNativeUnicodeSpelling(t *testing.T) {
	home := canonicalTempDir(t)
	actual := filepath.Join(home, ".config", "evener", "plugins", "café")
	if err := os.MkdirAll(actual, 0o755); err != nil {
		t.Fatal(err)
	}
	const combiningAcute = string(rune(0x0301))
	variant := filepath.Join(home, ".config", "evener", "plugins", "cafe"+combiningAcute)
	if _, err := os.Stat(variant); err != nil {
		t.Skip("filesystem does not normalize Unicode; APFS spelling not available")
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{variant}
	facts.EvenerManagedContentRoots = []string{variant}
	facts.EvenerManagedContentClean = true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	if !rp.ManagedWalkExempt(actual) {
		t.Fatalf("actual Unicode spelling %q is not exempt", actual)
	}
}

// A backend can receive either APFS spelling of an admitted managed root.
// Comparing spelling instead of identity must not restart its metadata walk.
func TestManagedWalkExemptDataVolumeAliases(t *testing.T) {
	t.Parallel()
	const plain = "/Users/fixture/.config/evener/plugins/cache"
	const alias = "/System/Volumes/Data/Users/fixture/.config/evener/plugins/cache"
	for _, root := range []string{plain, alias} {
		for _, clean := range []bool{false, true} {
			policy := ResolvedPolicy{ManagedContentClean: clean, ManagedContentRoots: []string{root}}
			for _, path := range []string{plain, alias} {
				if got := policy.ManagedWalkExempt(path); got != clean {
					t.Errorf("root %q, path %q, clean %v: exemption = %v", root, path, clean, got)
				}
			}
			for _, path := range []string{
				"/System/Volumes/Data/Users/fixture/.config/evener/skills",
				alias + "/plugin",
				alias + "-other",
			} {
				if policy.ManagedWalkExempt(path) {
					t.Errorf("non-managed root %q was exempted", path)
				}
			}
		}
	}
}

func TestSeatbeltManagedAliasSkipsLinkedTargetWalk(t *testing.T) {
	t.Parallel()
	host := seatbeltHost()
	host.Home = canonicalTempDir(t)
	cache := filepath.Join(host.Home, ".config", "evener", "plugins", "cache")
	target := filepath.Join(cache, "market", "plugin", "revision", "metadata")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("metadata", filepath.Join(filepath.Dir(target), ".git")); err != nil {
		t.Fatal(err)
	}
	host.EvenerContentRoots = []string{cache}
	// The backend opens the plain spelling while the probe records its alias.
	host.EvenerManagedContentRoots = []string{"/System/Volumes/Data" + cache}
	cwd := materializeWorkspace(t, MainCheckout)
	for _, clean := range []bool{false, true} {
		host.EvenerManagedContentClean = clean
		policy, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
		if err != nil {
			t.Fatal(err)
		}
		// Exercise the backend boundary with only the alternate managed-root
		// spelling. Resolve also supplies a plain spelling on this test host.
		policy.managedContentRootsResolved = nil
		policy.managedContentRootsOnDisk = nil
		for range 2 {
			_, params := SeatbeltPolicy(policy, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
			walked := false
			for _, param := range params {
				if param.Path == target {
					walked = true
				}
			}
			if walked == clean {
				t.Errorf("clean %v: backend traversed managed alias = %v", clean, walked)
			}
		}
	}
}

// TestSpawnPolicyWalkCount counts the roots actually passed to the .git walk by
// both backends, twice each, for a clean and an unverified managed store. The
// clean store must skip its managed root while still walking user skills; the
// unverified store must walk both.
func TestSpawnPolicyWalkCount(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	skills := filepath.Join(home, ".config", "evener", "skills")
	for _, dir := range []string{
		filepath.Join(cache, "mkt", "plugin", "abc", ".git"),
		filepath.Join(skills, "mine", ".git"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	original := gitReadDirChunk
	var mu sync.Mutex
	var walked []string
	gitReadDirChunk = func(f *os.File, n int) ([]os.DirEntry, error) {
		mu.Lock()
		walked = append(walked, f.Name())
		mu.Unlock()
		return original(f, n)
	}
	t.Cleanup(func() { gitReadDirChunk = original })

	// Compare identity, not raw spelling: a resolved root has its own name.
	normalize := func(p string) string {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return resolved
		}
		return filepath.Clean(p)
	}
	count := func(target string) int {
		mu.Lock()
		defer mu.Unlock()
		want := normalize(target)
		n := 0
		for _, root := range walked {
			if normalize(root) == want {
				n++
			}
		}
		return n
	}

	cwd := materializeWorkspace(t, MainCheckout)
	for _, clean := range []bool{true, false} {
		mu.Lock()
		walked = nil
		mu.Unlock()

		facts := bwrapFacts(home)
		facts.EvenerContentRoots = []string{cache, skills}
		facts.EvenerManagedContentRoots = []string{cache}
		facts.EvenerManagedContentClean = clean
		rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, cwd)
		if err != nil {
			t.Fatal(err)
		}
		sessionTmp := t.TempDir()
		for range 2 {
			buildBwrapArgv(rp, SessionDirs{Scratch: sessionTmp}, cwd)
		}

		host := seatbeltHost()
		host.Home = home
		host.EvenerContentRoots = []string{cache, skills}
		host.EvenerManagedContentRoots = []string{cache}
		host.EvenerManagedContentClean = clean
		rp2, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			SeatbeltPolicy(rp2, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
		}

		cacheCount, skillsCount := count(cache), count(skills)
		if clean {
			if cacheCount != 0 {
				t.Errorf("clean managed root was walked %d times, want 0", cacheCount)
			}
			if skillsCount < 2 {
				t.Errorf("user skills root was walked %d times, want at least 2", skillsCount)
			}
		} else {
			if cacheCount < 2 {
				t.Errorf("unverified managed root was walked %d times, want at least 2", cacheCount)
			}
			if skillsCount < 2 {
				t.Errorf("user skills root was walked %d times, want at least 2", skillsCount)
			}
		}
		t.Logf("clean=%v: managed root walked %d times, skills root walked %d times", clean, cacheCount, skillsCount)
	}
}
