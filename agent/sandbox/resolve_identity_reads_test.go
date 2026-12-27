package sandbox

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// TestResolveDoesNotRereadPaths proves one resolution reads a directory's
// identity, and resolves a path through symlinks, a bounded number of times
// however many masks and content roots it judges. The same ancestors were once
// compared or resolved with every mask and every content root, rereading each
// of them per pair, and those reads were the larger part of what resolving a
// policy costs, which is what the test suite's CPU budget measures.
func TestResolveDoesNotRereadPaths(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	skills := filepath.Join(home, ".config", "evener", "skills")
	// A granted read root outside every mask, and a directory the user
	// denylists: both name paths the rest of this fixture does not.
	notes := filepath.Join(home, "notes")
	private := filepath.Join(home, ".private")
	for _, dir := range []string{filepath.Join(cache, "mkt", "plugin", "abc"), filepath.Join(skills, "mine"), notes, private} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	originalStat, originalLstat := identityStat, prefixLstat
	var mu sync.Mutex
	identities, links := map[string]int{}, map[string]int{}
	countReads := func(tally map[string]int, read func(string) (fs.FileInfo, error)) func(string) (fs.FileInfo, error) {
		return func(p string) (fs.FileInfo, error) {
			mu.Lock()
			tally[p]++
			mu.Unlock()
			return read(p)
		}
	}
	identityStat = countReads(identities, originalStat)
	prefixLstat = countReads(links, originalLstat)
	t.Cleanup(func() { identityStat, prefixLstat = originalStat, originalLstat })

	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{cache, skills}
	facts.EvenerManagedContentRoots = []string{cache}
	policy := SandboxPolicy{
		Mode: ModeRestricted, Network: new(true),
		ExtraReadRoots: []string{notes}, DenylistAdd: []string{".private"},
	}
	rp, err := Resolve(policy, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rp.FileTool.ReadRoots, notes) || !rp.Masks(filepath.Join(private, "token")) {
		t.Fatalf("the fixture must grant the extra read root and mask the denylisted directory: reads %v", rp.FileTool.ReadRoots)
	}

	mu.Lock()
	defer mu.Unlock()
	// A path's identity is read once per resolution. Its symlinks are also
	// resolved once per resolution: every judgment shares one walk. What
	// remains is the walk's own shape. It reads a path before it consults what
	// it resolved above, and a path not created yet is asked for again at its
	// parent, so the home directory is read once more for each missing direct
	// child of it that a mask, cache root or record names (12 here); every
	// other path is read once or twice.
	const mostIdentityReadsAllowed = 1
	const mostLinkReadsAllowed = 12
	for _, kind := range []struct {
		name  string
		tally map[string]int
		most  int
	}{{"the identity of", identities, mostIdentityReadsAllowed}, {"the symlinks above", links, mostLinkReadsAllowed}} {
		for _, p := range slices.Sorted(maps.Keys(kind.tally)) {
			if kind.tally[p] > kind.most {
				t.Errorf("resolution read %s %s %d times, at most %d allowed", kind.name, p, kind.tally[p], kind.most)
			}
		}
	}
}

// A mask's first identity read can fail for another reason than absence. Such
// a failure is not remembered as absence: the judgments that follow read the
// mask again, so a content root the mask overlaps is still refused. The
// overlap is one only file identity tells on a case-sensitive volume, a
// denylist entry in another letter case naming the content root's directory,
// so the mask's identity is supplied as a case-insensitive volume reports it.
func TestCarveOutIsRefusedWhenAMasksFirstIdentityReadFails(t *testing.T) {
	home := t.TempDir()
	skills := filepath.Join(home, ".config", "evener", "skills")
	if err := os.MkdirAll(filepath.Join(skills, "mine"), 0o755); err != nil {
		t.Fatal(err)
	}
	mask := filepath.Join(home, ".config", "evener", "SKILLS")

	originalStat := identityStat
	failed := false
	identityStat = func(p string) (fs.FileInfo, error) {
		if p != mask {
			return originalStat(p)
		}
		if !failed {
			failed = true
			return nil, &fs.PathError{Op: "stat", Path: p, Err: fs.ErrPermission}
		}
		return originalStat(skills)
	}
	t.Cleanup(func() { identityStat = originalStat })

	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{skills}
	policy := SandboxPolicy{Mode: ModeRestricted, Network: new(true), DenylistAdd: []string{".config/evener/SKILLS"}}
	rp, err := Resolve(policy, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	if !failed {
		t.Fatal("the mask's identity was never read, so nothing proved it was read again")
	}
	if slices.Contains(rp.UnmaskedRoots, skills) {
		t.Errorf("a content root overlapping a mask whose first identity read failed must be refused, got %v", rp.UnmaskedRoots)
	}
	if rp.FileToolCanRead(filepath.Join(skills, "mine", "SKILL.md")) {
		t.Error("the refused content root must stay masked")
	}
}
