package worktree

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/testfs"
)

func TestCheckoutLocationOf(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	path := addWorktree(t, root, "topic", base)
	run := makeGitRunner(t, root)
	if got, ok := CheckoutLocation(run, "topic"); !ok || got != CanonicalOrClean(path) {
		t.Fatalf("checkout for topic = %q, %v; want %s", got, ok, path)
	}
	runGit(t, path, "checkout", "--detach")
	if got, ok := CheckoutLocation(run, "topic"); ok || got != "" {
		t.Fatalf("detached checkout reported as %q, %v", got, ok)
	}
	if got, ok := CheckoutLocation(makeGitRunner(t, t.TempDir()), "topic"); ok || got != "" {
		t.Fatalf("failed lookup reported as %q, %v", got, ok)
	}
}

func TestResolveBaseFromActiveRootEmpty(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	lane := addWorktree(t, root, "topic", base)
	tip := commitFile(t, lane, "work", "content", "advance topic")
	sha, err := ResolveBase(makeGitRunner(t, root), lane, "")
	if err != nil || sha != tip {
		t.Fatalf("base = %q, %v; want active HEAD %s", sha, err, tip)
	}
}

func TestResolveBaseFromActiveRootWithRef(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	lane := addWorktree(t, root, "topic", base)
	tip := commitFile(t, lane, "work", "content", "advance topic")
	sha, err := ResolveBase(makeGitRunner(t, root), root, " topic ")
	if err != nil || sha != tip {
		t.Fatalf("base = %q, %v; want explicit ref %s", sha, err, tip)
	}
}

func TestResolveBaseFromActiveRootDashPrefix(t *testing.T) {
	t.Parallel()
	if _, err := ResolveBase(nil, "/repo", " --inject"); err == nil {
		t.Fatal("accepted a flag as a base ref")
	}
}

func TestResolveBaseFromActiveRootWhitespace(t *testing.T) {
	t.Parallel()
	if _, err := ResolveBase(nil, "/repo", "ref with space"); err == nil {
		t.Fatal("accepted whitespace within a base ref")
	}
}

func TestResolveBaseFromActiveRootUnresolvable(t *testing.T) {
	t.Parallel()
	root, _ := initRepo(t)
	if sha, err := ResolveBase(makeGitRunner(t, root), root, "badref"); err == nil || sha != "" {
		t.Fatalf("unknown ref resolved to %q, %v", sha, err)
	}
}

func TestResolveBaseFromActiveRootEmptySHA(t *testing.T) {
	t.Parallel()
	run := func(args ...string) (string, error) { return "  \n", nil }
	if _, err := ResolveBase(run, "/repo", ""); err == nil {
		t.Fatal("accepted empty Git output as a commit")
	}
}

func TestCovBranchAtRoot(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	lane := addWorktree(t, root, "topic", base)
	run := makeGitRunner(t, root)
	if got := BranchAtRoot(run, lane); got != "topic" {
		t.Fatalf("branch at %s = %q", lane, got)
	}
	runGit(t, lane, "checkout", "--detach")
	if got := BranchAtRoot(run, lane); got != "" {
		t.Fatalf("detached branch = %q", got)
	}
	if got := BranchAtRoot(run, t.TempDir()); got != "" {
		t.Fatalf("branch outside repo = %q", got)
	}
}

func TestCovBranchExists(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		branch string
		output string
		err    error
		want   bool
	}{
		{"nonexistent", "", &os.PathError{Op: "git", Path: ".", Err: os.ErrNotExist}, false},
		{"test-branch", "refs/heads/test-branch", nil, true},
	} {
		run := func(args ...string) (string, error) {
			want := []string{"show-ref", "--verify", "--quiet", "refs/heads/" + tc.branch}
			if !slices.Equal(args, want) {
				t.Fatalf("git args = %v, want %v", args, want)
			}
			return tc.output, tc.err
		}
		if got := BranchExists(run, tc.branch); got != tc.want {
			t.Errorf("BranchExists(%q) = %v, want %v", tc.branch, got, tc.want)
		}
	}
}

func TestLaneAheadCount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		output string
		err    error
		want   int
		ok     bool
	}{
		{"valid count", "5\n", nil, 5, true},
		{"zero count", "0\n", nil, 0, true},
		{"git error", "", errors.New("git failed"), 0, false},
		{"non-numeric output", "not-a-number\n", nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(args ...string) (string, error) {
				want := []string{"-C", "/path", "rev-list", "--count", "baseSHA..HEAD"}
				if !slices.Equal(args, want) {
					t.Fatalf("git args = %v, want %v", args, want)
				}
				return tc.output, tc.err
			}
			if n, _, ok := AheadCount(run, "/path", "baseSHA", ""); n != tc.want || ok != tc.ok {
				t.Fatalf("n=%d ok=%v, want %d, %v", n, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestLaneAheadCountWhitespaceTrimmed(t *testing.T) {
	t.Parallel()
	run := func(args ...string) (string, error) { return "  42  \n", nil }
	if n, _, ok := AheadCount(run, "/path", "baseSHA", ""); !ok || n != 42 {
		t.Fatalf("n=%d ok=%v, want 42", n, ok)
	}
}

func TestValidateNameAccepts(t *testing.T) {
	cases := []string{
		"feature/foo",
		"dlg_01HXYZ",
		"my_feature",
		"a.json/b",
		"a",
		"_leading_underscore",
		"a-b-c",
		"a/b/c",
		"9numeric-start",
		strings.Repeat("a", 100), // exactly at the byte cap
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			if err := ValidateName(name); err != nil {
				t.Fatalf("ValidateName(%q) = %v, want nil", name, err)
			}
		})
	}
}

func TestValidateNameRejects(t *testing.T) {
	cases := []struct {
		name   string
		reason string
	}{
		{"..", "bare double-dot"},
		{"a..b", "double-dot substring"},
		{"a/../b", "double-dot path component"},
		{"-x", "leading dash"},
		{"a/", "trailing slash"},
		{"a@{1}", "reflog syntax"},
		{"a@{-1}", "branch-stack reflog syntax"},
		{"a b", "space"},
		{"", "empty"},
		{".hidden", "leading dot fails first-char class"},
		{strings.Repeat("a", 101), "101 bytes exceeds cap"},
		{"a//b", "empty path component / consecutive slashes"},
		{"a.lock", "component ends in .lock"},
		{"a/b.lock", "non-final component ends in .lock"},
		{"a/.b", "component starts with dot"},
		{"a/./b", "component is a bare dot"},
		{"foo.", "whole name ends with dot"},
		{"a@b", "raw @ is regex-illegal (only @{ is special-cased, but @ itself isn't in the alphabet)"},
		{"a~b", "tilde not in alphabet"},
		{"a:b", "colon not in alphabet"},
		{"a\\b", "backslash not in alphabet"},
	}
	for _, c := range cases {
		t.Run(c.reason, func(t *testing.T) {
			if err := ValidateName(c.name); err == nil {
				t.Fatalf("ValidateName(%q) = nil, want error (%s)", c.name, c.reason)
			}
		})
	}
}

func TestValidateNameNeverPanics(t *testing.T) {
	// A handful of adversarial inputs that must not panic, whatever they
	// return.
	inputs := []string{"", "/", "\x00", strings.Repeat("/", 200), "a\x7f"}
	for _, in := range inputs {
		_ = ValidateName(in)
	}
}

func TestEncodeDecodeSidecarNameRoundtrip(t *testing.T) {
	names := []string{
		"feature/foo",
		"dlg_01HXYZ",
		"my_feature",
		"a.json/b",
		"a",
		"a/b/c",
		"deeply/nested/name/here",
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			if err := ValidateName(name); err != nil {
				t.Fatalf("test bug: %q is not a legal name: %v", name, err)
			}
			encoded := EncodeSidecarName(name)
			if strings.Contains(encoded, "/") {
				t.Fatalf("EncodeSidecarName(%q) = %q still contains a slash", name, encoded)
			}
			decoded, ok := DecodeSidecarName(encoded)
			if !ok {
				t.Fatalf("DecodeSidecarName(%q) = ok=false, want true", encoded)
			}
			if decoded != name {
				t.Fatalf("round trip mismatch: encode(%q) = %q, decode -> %q", name, encoded, decoded)
			}
		})
	}
}

// TestEncodeSidecarNameFlatNamespaceNoCollision guards the rev-6 finding
// (spec §6): under mirrored nesting, the legal name pair "a" and "a.json/b"
// would collide as file .meta/a.json vs directory .meta/a.json/. The flat,
// "/"->"%2F" encoding must keep their sidecar file names distinct AND must
// not let one become a path-style prefix of the other (no literal "/" ever
// appears in an encoded name, so neither file name can be mistaken for a
// directory containing the other).
func TestEncodeSidecarNameFlatNamespaceNoCollision(t *testing.T) {
	nameA := "a"
	nameB := "a.json/b"
	encA := EncodeSidecarName(nameA)
	encB := EncodeSidecarName(nameB)

	fileA := encA + ".json"
	fileB := encB + ".json"

	if fileA == fileB {
		t.Fatalf("sidecar file names collide: %q", fileA)
	}
	if strings.Contains(fileA, "/") || strings.Contains(fileB, "/") {
		t.Fatalf("sidecar file names must never contain a slash: %q, %q", fileA, fileB)
	}
	// The historical mirrored-nesting collision was fileA (e.g. "a.json")
	// being exactly the directory-prefix of fileB (e.g. "a.json/b.json").
	// With flat encoding that can't happen because there is no "/" left in
	// either name to form a directory boundary.
	if strings.HasPrefix(fileB, fileA+"/") {
		t.Fatalf("fileB %q is nested under fileA %q as a directory", fileB, fileA)
	}
}

func TestDecodeSidecarNameRejectsStrayPercent(t *testing.T) {
	cases := []string{
		"a%2",
		"a%",
		"a%2Gb",
		"a%20b",
		"100%done",
	}
	for _, encoded := range cases {
		t.Run(encoded, func(t *testing.T) {
			if _, ok := DecodeSidecarName(encoded); ok {
				t.Fatalf("DecodeSidecarName(%q) = ok=true, want false (stray %%)", encoded)
			}
		})
	}
}

func TestDecodeSidecarNameAcceptsLiteralEncoding(t *testing.T) {
	got, ok := DecodeSidecarName("feature%2Ffoo")
	if !ok {
		t.Fatalf("DecodeSidecarName(feature%%2Ffoo) ok=false, want true")
	}
	if got != "feature/foo" {
		t.Fatalf("DecodeSidecarName(feature%%2Ffoo) = %q, want feature/foo", got)
	}
}

func TestFormatSessionMarker(t *testing.T) {
	got := FormatSessionMarker("01HXYZABCD0123456789ABCDEF")
	want := "evener:01HXYZABCD0123456789ABCDEF"
	if got != want {
		t.Errorf("FormatSessionMarker() = %q, want %q", got, want)
	}
}

func TestFormatDelegateMarker(t *testing.T) {
	got := FormatDelegateMarker("dlg_01JXYZABCD0123456789ABCDEF", "01HXYZABCD0123456789ABCDEF")
	want := "evener:dlg:dlg_01JXYZABCD0123456789ABCDEF:01HXYZABCD0123456789ABCDEF"
	if got != want {
		t.Errorf("FormatDelegateMarker() = %q, want %q", got, want)
	}
}

func TestParseMarker_SessionMarker(t *testing.T) {
	m, ok := ParseMarker("evener:01HXYZABCD0123456789ABCDEF")
	if !ok {
		t.Fatalf("ParseMarker() ok = false, want true")
	}
	want := Marker{SessionID: "01HXYZABCD0123456789ABCDEF"}
	if m != want {
		t.Errorf("ParseMarker() = %+v, want %+v", m, want)
	}
}

func TestParseMarker_DelegateMarker(t *testing.T) {
	m, ok := ParseMarker("evener:dlg:dlg_01JXYZABCD0123456789ABCDEF:01HXYZABCD0123456789ABCDEF")
	if !ok {
		t.Fatalf("ParseMarker() ok = false, want true")
	}
	want := Marker{SessionID: "01HXYZABCD0123456789ABCDEF", DelegateID: "dlg_01JXYZABCD0123456789ABCDEF"}
	if m != want {
		t.Errorf("ParseMarker() = %+v, want %+v", m, want)
	}
}

func TestParseMarker_RoundTrip(t *testing.T) {
	sessionReason := FormatSessionMarker("01HXYZABCD0123456789ABCDEF")
	m, ok := ParseMarker(sessionReason)
	if !ok || m.DelegateID != "" || m.SessionID != "01HXYZABCD0123456789ABCDEF" {
		t.Fatalf("session round-trip: got %+v, %v", m, ok)
	}
	if FormatSessionMarker(m.SessionID) != sessionReason {
		t.Errorf("session round-trip did not reproduce original reason")
	}

	delegateReason := FormatDelegateMarker("dlg_01JXYZABCD0123456789ABCDEF", "01HXYZABCD0123456789ABCDEF")
	m, ok = ParseMarker(delegateReason)
	if !ok || m.DelegateID != "dlg_01JXYZABCD0123456789ABCDEF" || m.SessionID != "01HXYZABCD0123456789ABCDEF" {
		t.Fatalf("delegate round-trip: got %+v, %v", m, ok)
	}
	if FormatDelegateMarker(m.DelegateID, m.SessionID) != delegateReason {
		t.Errorf("delegate round-trip did not reproduce original reason")
	}
}

func TestParseMarker_Foreign(t *testing.T) {
	cases := []string{
		"",                                   // reasonless lock (git's bare `locked`)
		"evener:",                            // trailing colon, no session id
		"evener",                             // no colon at all
		"evener:dlg:x",                       // missing the parent-session segment
		"evener:dlg::",                       // both dlg and parent segments empty
		"evener:dlg:x:",                      // parent segment present but empty
		"evener:dlg::y",                      // dlg segment present but empty
		"evener:dlg:a:b:c",                   // five segments — over-long, not guessed at
		"evener:a:b",                         // three segments, not a "dlg" marker
		"random text",                        // not a evener marker at all
		"evenerx:01HXYZABCD0123456789ABCDEF", // looks close but wrong prefix token
		" evener:01HXYZABCD0123456789ABCDEF", // leading whitespace corrupts the prefix
		"EVENER:01HXYZABCD0123456789ABCDEF",  // case-sensitive: not a match
	}
	for _, reason := range cases {
		if m, ok := ParseMarker(reason); ok {
			t.Errorf("ParseMarker(%q) = %+v, true; want foreign (false)", reason, m)
		}
	}
}

func TestLockStateFromPorcelain(t *testing.T) {
	t.Parallel()
	if entry, ok := EntryAt(nil, "/path"); ok || entry.Locked || entry.LockReason != "" {
		t.Fatalf("empty listing: entry=%+v found=%v", entry, ok)
	}
	root, base := initRepo(t)
	path := addWorktree(t, root, "topic", base)
	alias := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	run := makeGitRunner(t, root)
	reason := FormatSessionMarker("s")
	runGit(t, root, "worktree", "lock", "--reason", reason, path)
	entry, err := ReadEntry(run, filepath.Join(alias, "topic"))
	if err != nil || !entry.Locked || entry.LockReason != reason {
		t.Fatalf("aliased checkout: entry=%+v err=%v", entry, err)
	}
	missing := filepath.Join(root, "missing", "nested")
	if CanonicalOrClean(filepath.Join(alias, "missing", "nested")) != CanonicalOrClean(missing) {
		t.Fatal("lost alias for missing checkout")
	}
	if entry, err := ReadEntry(run, missing); err != nil || entry.Path != "" || entry.Locked {
		t.Fatalf("unregistered path: entry=%+v err=%v", entry, err)
	}
	if _, err := ReadEntry(makeGitRunner(t, missing), path); err == nil {
		t.Fatal("treated a failed listing as an unregistered checkout")
	}
}

func TestCanonicalOrCleanNonExistent(t *testing.T) {
	t.Parallel()
	result := CanonicalOrClean("/nonexistent/path")
	if result != filepath.Clean("/nonexistent/path") {
		t.Fatalf("expected cleaned path, got %q", result)
	}
}

// What is gone, or a link to nowhere, keeps its name; what is above it resolves.
func TestCanonicalOrCleanResolvesTheParentsOfWhatIsMissing(t *testing.T) {
	t.Parallel()
	target := testfs.CanonicalTempDir(t)
	link := filepath.Join(testfs.CanonicalTempDir(t), "link")
	if err := errors.Join(os.Symlink(target, link), os.Symlink("nowhere", filepath.Join(target, "dangling"))); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	for _, rest := range []string{"gone", "gone/deeper", "dangling", "dangling/deeper"} {
		if got, want := CanonicalOrClean(filepath.Join(link, rest)), filepath.Join(target, rest); got != want {
			t.Errorf("CanonicalOrClean(link/%s) = %s, want %s", rest, got, want)
		}
	}
}

func TestCanonicalOrCleanExisting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	result := CanonicalOrClean(dir)
	if result == "" {
		t.Fatalf("expected non-empty result")
	}
}

func TestLaneWorktreePresent(t *testing.T) {
	t.Parallel()
	t.Run("present", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /somewhere"), 0644); err != nil {
			t.Fatalf("write .git: %v", err)
		}
		if !CheckoutPresent(dir) {
			t.Fatalf("expected lane to be present")
		}
	})
	t.Run("absent", func(t *testing.T) {
		dir := t.TempDir()
		if CheckoutPresent(dir) {
			t.Fatalf("expected lane to be absent")
		}
	})
	t.Run("nonexistent dir", func(t *testing.T) {
		if CheckoutPresent(filepath.Join(t.TempDir(), "missing")) {
			t.Fatalf("expected false for nonexistent path")
		}
	})
}

// OutputIsParsed classifies a command's stdout as records a truncated capture
// must refuse, versus progress diagnostic whose completed mutation stays
// successful.
func TestOutputIsParsed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{"empty", nil, true},
		{"worktree without subcommand", []string{"worktree"}, true},
		{"worktree list", []string{"worktree", "list", "--porcelain"}, true},
		{"worktree add", []string{"worktree", "add", "/p"}, false},
		{"worktree remove", []string{"worktree", "remove", "/p"}, false},
		{"worktree prune", []string{"worktree", "prune"}, false},
		{"worktree lock", []string{"worktree", "lock", "/p"}, false},
		{"worktree unlock", []string{"worktree", "unlock", "/p"}, false},
		{"worktree move", []string{"worktree", "move", "/p", "/q"}, false},
		{"worktree repair", []string{"worktree", "repair"}, false},
		{"branch list", []string{"branch", "--list"}, true},
		{"branch delete short", []string{"branch", "-d", "x"}, false},
		{"branch delete force", []string{"branch", "-D", "x"}, false},
		{"branch delete long", []string{"branch", "--delete", "x"}, false},
		{"branch move short", []string{"branch", "-m", "x"}, false},
		{"branch move force", []string{"branch", "-M", "x"}, false},
		{"branch move long", []string{"branch", "--move", "x"}, false},
		{"branch copy short", []string{"branch", "-c", "x"}, false},
		{"branch copy force", []string{"branch", "-C", "x"}, false},
		{"branch copy long", []string{"branch", "--copy", "x"}, false},
		{"unknown command defaults parsed", []string{"status", "--porcelain"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := OutputIsParsed(tc.args); got != tc.want {
				t.Fatalf("OutputIsParsed(%v) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

func TestLockStateSeparatesBareAndAbsentLocks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		entry PorcelainEntry
		dlg   string
		want  LockState
	}{
		{PorcelainEntry{}, "", Unlocked},
		{PorcelainEntry{Locked: true}, "", Foreign},
		{PorcelainEntry{Locked: true, LockReason: FormatSessionMarker("s")}, "", OwnSession},
		{PorcelainEntry{Locked: true, LockReason: FormatDelegateMarker("d", "s")}, "", Foreign},
		{PorcelainEntry{Locked: true, LockReason: FormatDelegateMarker("d", "prior")}, "d", OwnDelegate},
	} {
		if got := tc.entry.LockState("s", tc.dlg); got != tc.want {
			t.Errorf("entry %+v, acting delegate %q: got %v, want %v", tc.entry, tc.dlg, got, tc.want)
		}
	}
}

func TestOccupancyAcquiresAdoptsAndReleasesOnlyItsOwnLock(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	path := addWorktree(t, root, "topic", base)
	run := makeGitRunner(t, root)
	observe := func() PorcelainEntry {
		t.Helper()
		entry, err := ReadEntry(run, path)
		if err != nil || entry.Path == "" {
			t.Fatalf("checkout: entry=%+v err=%v", entry, err)
		}
		return entry
	}
	free := observe().Occupancy(path, "s")
	if free.CheckCurrent() == nil {
		t.Fatal("accepted unlocked current checkout")
	}
	if taken, err := free.Enter(run); err != nil || !taken {
		t.Fatalf("first switch: taken=%v, err=%v", taken, err)
	}
	if taken, err := free.Enter(run); err == nil || taken {
		t.Fatalf("stale unlocked observation won a second lock: taken=%v, err=%v", taken, err)
	}
	own := observe().Occupancy(path, "s")
	if err := own.CheckCurrent(); err != nil {
		t.Fatal(err)
	}
	if taken, err := own.Enter(run); err != nil || taken {
		t.Fatalf("adopted lock must survive a failed switch: taken=%v, err=%v", taken, err)
	}
	foreign := observe().Occupancy(path, "other")
	if taken, err := foreign.Enter(run); err == nil || taken {
		t.Fatalf("foreign switch: taken=%v, err=%v", taken, err)
	}
	if warning, err := foreign.Restore(run); err != nil || warning == "" {
		t.Fatalf("foreign restore: warning=%q, err=%v", warning, err)
	}
	if err := foreign.Leave(run); err != nil || observe().LockState("s", "") != OwnSession {
		t.Fatalf("another session's leave disturbed the marker: %v", err)
	}
	if later, err := foreign.BeforeRemoval(run, false); err == nil || later {
		t.Fatalf("accepted foreign marker: unlock at restore=%v, err=%v", later, err)
	}
	if later, err := own.BeforeRemoval(run, true); err != nil || !later || !observe().Locked {
		t.Fatalf("current marker must stay until restore: unlock at restore=%v, err=%v", later, err)
	}
	if later, err := own.BeforeRemoval(run, false); err != nil || later || observe().Locked {
		t.Fatalf("stale marker: unlock at restore=%v, err=%v", later, err)
	}
	if warning, err := observe().Occupancy(path, "s").Restore(run); err != nil || warning != "" || observe().LockState("s", "") != OwnSession {
		t.Fatalf("restore: warning=%q, err=%v", warning, err)
	}
	if err := observe().Occupancy(path, "s").Leave(run); err != nil || observe().Locked {
		t.Fatalf("leave: %v", err)
	}
}
