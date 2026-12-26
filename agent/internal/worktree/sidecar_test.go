//go:build linux || darwin

package worktree

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func testSidecar() Sidecar {
	return Sidecar{
		Name:            "feature/foo",
		Branch:          "feature/foo",
		BaseSHA:         "abc123",
		MergeTarget:     "main",
		OriginalRoot:    "/home/jesse/git/prime-radiant/evener",
		CreatorSession:  "01HXYZ",
		DelegateID:      "dlg_01HXYZ",
		WorktreeRemoved: true,
		TipSHAAtRemoval: "def456",
		CreatedAt:       "2026-07-03T12:00:00Z",
	}
}

func TestWriteSidecarExclThenRead(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	got, err := ReadSidecar(dir, sc.Name)
	if err != nil {
		t.Fatalf("ReadSidecar: %v", err)
	}
	if got != sc {
		t.Fatalf("round trip mismatch: got %+v, want %+v", got, sc)
	}
}

// TestWriteSidecarExclRoundTripsAllFields guards every field individually so
// a future field addition that forgets the json tag or the struct-literal
// wiring shows up as a specific failure, not just a struct-equality diff.
func TestWriteSidecarExclRoundTripsAllFields(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	got, err := ReadSidecar(dir, sc.Name)
	if err != nil {
		t.Fatalf("ReadSidecar: %v", err)
	}
	switch {
	case got.Name != sc.Name:
		t.Errorf("Name = %q, want %q", got.Name, sc.Name)
	case got.Branch != sc.Branch:
		t.Errorf("Branch = %q, want %q", got.Branch, sc.Branch)
	case got.BaseSHA != sc.BaseSHA:
		t.Errorf("BaseSHA = %q, want %q", got.BaseSHA, sc.BaseSHA)
	case got.MergeTarget != sc.MergeTarget:
		t.Errorf("MergeTarget = %q, want %q", got.MergeTarget, sc.MergeTarget)
	case got.OriginalRoot != sc.OriginalRoot:
		t.Errorf("OriginalRoot = %q, want %q", got.OriginalRoot, sc.OriginalRoot)
	case got.CreatorSession != sc.CreatorSession:
		t.Errorf("CreatorSession = %q, want %q", got.CreatorSession, sc.CreatorSession)
	case got.DelegateID != sc.DelegateID:
		t.Errorf("DelegateID = %q, want %q", got.DelegateID, sc.DelegateID)
	case got.WorktreeRemoved != sc.WorktreeRemoved:
		t.Errorf("WorktreeRemoved = %v, want %v", got.WorktreeRemoved, sc.WorktreeRemoved)
	case got.TipSHAAtRemoval != sc.TipSHAAtRemoval:
		t.Errorf("TipSHAAtRemoval = %q, want %q", got.TipSHAAtRemoval, sc.TipSHAAtRemoval)
	case got.CreatedAt != sc.CreatedAt:
		t.Errorf("CreatedAt = %q, want %q", got.CreatedAt, sc.CreatedAt)
	}
}

// TestSidecarJSONOmitsEmptyOptionalFields locks the spec §6 wire shape: the
// four optional fields (merge_target, delegate_id, worktree_removed,
// tip_sha_at_removal) carry omitempty and must not appear when zero-valued
// (a detached-HEAD creation or a non-delegate creation should not leave
// misleading zero-value fields on disk).
func TestSidecarJSONOmitsEmptyOptionalFields(t *testing.T) {
	dir := t.TempDir()
	sc := Sidecar{
		Name:           "a",
		Branch:         "a",
		BaseSHA:        "abc123",
		OriginalRoot:   "/repo",
		CreatorSession: "01HXYZ",
		CreatedAt:      "2026-07-03T12:00:00Z",
	}
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, EncodeSidecarName(sc.Name)+".json"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	for _, field := range []string{"merge_target", "delegate_id", "worktree_removed", "tip_sha_at_removal"} {
		if _, present := m[field]; present {
			t.Errorf("field %q present in JSON with zero value, want omitted: %s", field, raw)
		}
	}
	for _, field := range []string{"name", "branch", "base_sha", "original_root", "creator_session", "created_at"} {
		if _, present := m[field]; !present {
			t.Errorf("required field %q missing from JSON: %s", field, raw)
		}
	}
}

// TestSidecarBranchOrName pins the single resolution rule for a lane's git
// branch: the recorded Branch when set, the Name for a legacy sidecar that
// records none. Every branch-acting consumer goes through this method, never
// through the name, so a lane whose branch differs from its directory name (a
// delegate lane created with an explicit branch) is judged and deleted by the
// branch git actually holds.
func TestSidecarBranchOrName(t *testing.T) {
	cases := []struct {
		branch, name, want string
	}{
		{"feat/mnemonic", "lane-dir", "feat/mnemonic"},
		{"", "dlg_01H", "dlg_01H"},
		{"same", "same", "same"},
	}
	for _, c := range cases {
		sc := Sidecar{Branch: c.branch, Name: c.name}
		if got := sc.BranchOrName(); got != c.want {
			t.Errorf("BranchOrName() with branch %q name %q = %q, want %q", c.branch, c.name, got, c.want)
		}
	}
}

func TestWriteSidecarExclOnFilesystem(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	wantPath := filepath.Join(dir, "feature%2Ffoo.json")
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("expected sidecar file at %s: %v", wantPath, err)
	}
}

// TestWriteSidecarExclLoserFailsWithIsExist is the spec §3 step 5 rationale:
// a second WriteSidecarExcl for the same name must fail cleanly with
// os.IsExist(err) true, never silently clobbering the winner's provenance.
func TestWriteSidecarExclLoserFailsWithIsExist(t *testing.T) {
	dir := t.TempDir()
	winner := testSidecar()
	winner.CreatorSession = "winner-session"
	if err := WriteSidecarExcl(dir, winner.Name, winner); err != nil {
		t.Fatalf("first WriteSidecarExcl: %v", err)
	}

	loser := testSidecar()
	loser.CreatorSession = "loser-session"
	err := WriteSidecarExcl(dir, loser.Name, loser)
	if err == nil {
		t.Fatalf("second WriteSidecarExcl succeeded, want os.IsExist error")
	}
	if !os.IsExist(err) {
		t.Fatalf("second WriteSidecarExcl error = %v, want os.IsExist(err) true", err)
	}

	// The winner's provenance must survive untouched.
	got, err := ReadSidecar(dir, winner.Name)
	if err != nil {
		t.Fatalf("ReadSidecar after loser: %v", err)
	}
	if got.CreatorSession != "winner-session" {
		t.Fatalf("winner's sidecar was clobbered: creator_session = %q, want %q", got.CreatorSession, "winner-session")
	}
}

func TestReadSidecarMissingFile(t *testing.T) {
	dir := t.TempDir()
	_, err := ReadSidecar(dir, "nonexistent")
	if err == nil {
		t.Fatalf("ReadSidecar on missing file = nil, want error")
	}
	if !os.IsNotExist(err) {
		t.Fatalf("ReadSidecar error = %v, want os.IsNotExist(err) true", err)
	}
}

func TestReadSidecarGarbageContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.json")
	if err := os.WriteFile(path, []byte("not json at all {{{"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	_, err := ReadSidecar(dir, "a")
	if err == nil {
		t.Fatalf("ReadSidecar on garbage content = nil, want error")
	}
}

func TestUpdateSidecarMutatesAndPersists(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	sc.WorktreeRemoved = false
	sc.TipSHAAtRemoval = ""
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}

	err := UpdateSidecar(dir, sc.Name, func(s *Sidecar) {
		s.WorktreeRemoved = true
		s.TipSHAAtRemoval = "removed-tip-sha"
	})
	if err != nil {
		t.Fatalf("UpdateSidecar: %v", err)
	}

	got, err := ReadSidecar(dir, sc.Name)
	if err != nil {
		t.Fatalf("ReadSidecar after update: %v", err)
	}
	if !got.WorktreeRemoved {
		t.Fatalf("WorktreeRemoved = false after update, want true")
	}
	if got.TipSHAAtRemoval != "removed-tip-sha" {
		t.Fatalf("TipSHAAtRemoval = %q, want %q", got.TipSHAAtRemoval, "removed-tip-sha")
	}
	// Untouched fields survive the read-mutate-write cycle.
	if got.CreatorSession != sc.CreatorSession {
		t.Fatalf("CreatorSession = %q, want %q (unmutated field must survive)", got.CreatorSession, sc.CreatorSession)
	}
}

func TestUpdateSidecarMissingFile(t *testing.T) {
	dir := t.TempDir()
	err := UpdateSidecar(dir, "nonexistent", func(s *Sidecar) { s.WorktreeRemoved = true })
	if err == nil {
		t.Fatalf("UpdateSidecar on missing file = nil, want error")
	}
}

func TestDeleteSidecar(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	if err := DeleteSidecar(dir, sc.Name); err != nil {
		t.Fatalf("DeleteSidecar: %v", err)
	}
	if _, err := ReadSidecar(dir, sc.Name); !os.IsNotExist(err) {
		t.Fatalf("ReadSidecar after delete = %v, want os.IsNotExist(err) true", err)
	}
}

func TestDeleteSidecarMissingFile(t *testing.T) {
	dir := t.TempDir()
	err := DeleteSidecar(dir, "nonexistent")
	if err == nil {
		t.Fatalf("DeleteSidecar on missing file = nil, want error")
	}
	if !os.IsNotExist(err) {
		t.Fatalf("DeleteSidecar error = %v, want os.IsNotExist(err) true", err)
	}
}

func TestListSidecarsReturnsAllManaged(t *testing.T) {
	dir := t.TempDir()
	names := []string{"a", "feature/foo", "dlg_01HXYZ"}
	for _, name := range names {
		sc := testSidecar()
		sc.Name = name
		if err := WriteSidecarExcl(dir, name, sc); err != nil {
			t.Fatalf("WriteSidecarExcl(%q): %v", name, err)
		}
	}

	got, err := ListSidecars(dir)
	if err != nil {
		t.Fatalf("ListSidecars: %v", err)
	}
	if len(got) != len(names) {
		t.Fatalf("ListSidecars returned %d entries, want %d: %+v", len(got), len(names), got)
	}
	seen := map[string]bool{}
	for _, sc := range got {
		seen[sc.Name] = true
	}
	for _, name := range names {
		if !seen[name] {
			t.Errorf("ListSidecars missing entry for %q, got %+v", name, got)
		}
	}
}

// TestListSidecarsSkipsNonJSONNoise covers spec §6's "unmanaged_meta"
// framing at the codec layer: any non-.json file in metaDir is noise (not a
// sidecar) and must not appear in the result or cause an error.
func TestListSidecarsSkipsNonJSONNoise(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	sc.Name = "a"
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	noise := []string{"README.md", ".DS_Store", "notes.txt", "a.json.bak"}
	for _, n := range noise {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("noise"), 0o644); err != nil {
			t.Fatalf("os.WriteFile(%q): %v", n, err)
		}
	}
	// A subdirectory must also be skipped, not descended into or errored on.
	if err := os.Mkdir(filepath.Join(dir, "subdir.json"), 0o755); err != nil {
		t.Fatalf("os.Mkdir: %v", err)
	}

	got, err := ListSidecars(dir)
	if err != nil {
		t.Fatalf("ListSidecars: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ListSidecars returned %d entries, want 1 (noise must be skipped): %+v", len(got), got)
	}
	if got[0].Name != "a" {
		t.Fatalf("ListSidecars entry = %+v, want Name %q", got[0], "a")
	}
}

// TestListSidecarsSkipsUndecodableNames covers a .json file whose basename
// is not valid EncodeSidecarName output (e.g. a stray "%" not part of a
// literal "%2F" triple) — this is exactly the unmanaged/stray sidecar case
// spec §6 calls out, and List must skip it rather than panic or error.
func TestListSidecarsSkipsUndecodableNames(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	sc.Name = "a"
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "100%done.json"), []byte("{}"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}

	got, err := ListSidecars(dir)
	if err != nil {
		t.Fatalf("ListSidecars: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ListSidecars returned %d entries, want 1 (undecodable name must be skipped): %+v", len(got), got)
	}
}

// TestListSidecarsSkipsGarbageJSON: a .json file with an encodable name but
// unparseable content must be skipped (List's contract is skip-with-no-panic,
// unlike ReadSidecar which errors for a single lookup).
func TestListSidecarsSkipsGarbageJSON(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	sc.Name = "a"
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.json"), []byte("{not valid json"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}

	got, err := ListSidecars(dir)
	if err != nil {
		t.Fatalf("ListSidecars: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ListSidecars returned %d entries, want 1 (garbage JSON must be skipped): %+v", len(got), got)
	}
	if got[0].Name != "a" {
		t.Fatalf("ListSidecars entry = %+v, want Name %q", got[0], "a")
	}
}

func TestListSidecarsEmptyDir(t *testing.T) {
	dir := t.TempDir()
	got, err := ListSidecars(dir)
	if err != nil {
		t.Fatalf("ListSidecars: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("ListSidecars on empty dir = %+v, want empty", got)
	}
}

func TestListSidecarsMissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "does-not-exist")
	_, err := ListSidecars(dir)
	if err == nil {
		t.Fatalf("ListSidecars on missing dir = nil, want error")
	}
}

// TestSidecarAgeReflectsMtime backdates the sidecar file's mtime with
// os.Chtimes (no sleeping) and checks SidecarAge reports at least that much
// elapsed time — spec §5 sweep 2: age is judged by file mtime, never the
// recorded created_at wall-clock string.
func TestSidecarAgeReflectsMtime(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	path := filepath.Join(dir, EncodeSidecarName(sc.Name)+".json")
	backdate := time.Now().Add(-30 * time.Minute)
	if err := os.Chtimes(path, backdate, backdate); err != nil {
		t.Fatalf("os.Chtimes: %v", err)
	}

	age, err := SidecarAge(dir, sc.Name)
	if err != nil {
		t.Fatalf("SidecarAge: %v", err)
	}
	if age < 29*time.Minute {
		t.Fatalf("SidecarAge = %v, want at least ~30m", age)
	}
}

// TestSidecarAgeIgnoresCreatedAtField: a sidecar whose recorded created_at
// field is wildly different from the file's actual mtime must still report
// age from the mtime (rev-7 review: created_at is the creator's clock and
// defeats the grace under cross-machine skew — spec §5 sweep 2).
func TestSidecarAgeIgnoresCreatedAtField(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	sc.CreatedAt = "1999-01-01T00:00:00Z" // wildly stale recorded timestamp
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	// File mtime is "now" (unmodified since write), so age must be small
	// despite the ancient recorded created_at.
	age, err := SidecarAge(dir, sc.Name)
	if err != nil {
		t.Fatalf("SidecarAge: %v", err)
	}
	if age > time.Minute {
		t.Fatalf("SidecarAge = %v, want well under a minute (mtime is fresh, created_at must be ignored)", age)
	}
}

func TestSidecarAgeMissingFile(t *testing.T) {
	dir := t.TempDir()
	_, err := SidecarAge(dir, "nonexistent")
	if err == nil {
		t.Fatalf("SidecarAge on missing file = nil, want error")
	}
}

func TestReconcileGraceIs15Minutes(t *testing.T) {
	if ReconcileGrace != 15*time.Minute {
		t.Fatalf("ReconcileGrace = %v, want 15m", ReconcileGrace)
	}
}

// TestEncodeSidecarNameUsedForFilename is a narrow contract check: the
// on-disk filename is exactly EncodeSidecarName(name)+".json", not some
// other encoding, since prune's reconciliation sweep (spec §5 sweep 2) walks
// metaDir and must decode filenames back to names via DecodeSidecarName.
func TestEncodeSidecarNameUsedForFilename(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	sc.Name = "deeply/nested/name"
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly one file, got %d: %+v", len(entries), entries)
	}
	want := EncodeSidecarName(sc.Name) + ".json"
	if entries[0].Name() != want {
		t.Fatalf("filename = %q, want %q", entries[0].Name(), want)
	}
	encoded := want[:len(want)-len(".json")]
	decoded, ok := DecodeSidecarName(encoded)
	if !ok || decoded != sc.Name {
		t.Fatalf("DecodeSidecarName(%q) = %q, %v, want %q, true", encoded, decoded, ok, sc.Name)
	}
}

// withTinyFileSizeLimit lowers the process's RLIMIT_FSIZE to n bytes for the
// duration of fn, restoring the original limit afterward. It is the one
// portable way to force a genuine os-level write failure (EFBIG) against a
// real file — encoding/json can never fail to Marshal a Sidecar (every field
// is a plain string or bool; there is no channel, func, complex, or NaN
// value for it to choke on), so WriteSidecarExcl's and UpdateSidecar's
// "encode" error branches are only reachable via the underlying io.Writer
// actually failing, not via a marshal-time type error.
//
// Exceeding RLIMIT_FSIZE delivers SIGXFSZ to the process; left at its
// default disposition that SIGNAL TERMINATES THE PROCESS rather than just
// failing the write (POSIX: write() only returns EFBIG instead of killing
// the caller when SIGXFSZ is caught or ignored). So this helper ignores
// SIGXFSZ for the duration of fn and restores the default disposition
// afterward — without that, this test would crash the whole `go test`
// binary instead of exercising the error-return path it's here to cover.
func withTinyFileSizeLimit(t *testing.T, n uint64, fn func()) {
	t.Helper()
	var original syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &original); err != nil {
		t.Skipf("Getrlimit(RLIMIT_FSIZE): %v", err)
	}
	tiny := syscall.Rlimit{Cur: n, Max: original.Max}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &tiny); err != nil {
		t.Skipf("Setrlimit(RLIMIT_FSIZE, %d): %v", n, err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	defer func() {
		signal.Reset(syscall.SIGXFSZ)
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &original); err != nil {
			t.Fatalf("restore RLIMIT_FSIZE: %v", err)
		}
	}()
	fn()
}

// fsizeLimitedHelperProcessEnv marks a subprocess re-exec of this test
// binary spawned to run a single test under a lowered RLIMIT_FSIZE.
//
// RLIMIT_FSIZE is a process-wide limit, not scoped to a goroutine or a
// single file descriptor. Lowering it in-process — even briefly, even
// correctly restored afterward — also clips any OTHER write happening in
// this process during that window. In particular, go test's own buffered
// testlog writer (testing/internal/testdeps.testLog, which cmd/go reads to
// decide what to cache) logs every os.Open/os.Stat/os.Chdir call from every
// goroutine in the process through a shared bufio.Writer, autoflushing every
// 4096 bytes; the flush's write error is silently discarded by the logger
// and only resurfaces at process exit, as
// "testing: can't write .../testlog.txt: file too large" attributed to no
// particular test. This package does enough real filesystem work (git
// worktrees, many files) that the log crosses a flush boundary during the
// tiny-limit window often enough to turn a passing run flaky. Running the
// rlimit-lowering test in its own subprocess — one cmd/go didn't launch, so
// it has no -test.testlogfile of its own — confines the lowered limit (and
// anything it clips) to a throwaway process instead of the one being scored
// for the build cache.
const fsizeLimitedHelperProcessEnv = "EVENER_WORKTREE_FSIZE_HELPER_PROCESS"

// isFsizeLimitedHelperProcess reports whether the current process is the
// subprocess spawned by runFsizeLimitedHelperProcess. Test functions guarded
// by it are a no-op under a normal test run and only do their real work
// (which includes lowering RLIMIT_FSIZE) inside that subprocess.
func isFsizeLimitedHelperProcess() bool {
	return os.Getenv(fsizeLimitedHelperProcessEnv) == "1"
}

// runFsizeLimitedHelperProcess re-execs the test binary to run testName by
// itself in a fresh process, with fsizeLimitedHelperProcessEnv set. See
// fsizeLimitedHelperProcessEnv for why.
func runFsizeLimitedHelperProcess(t *testing.T, testName string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+testName+"$", "-test.v")
	cmd.Env = append(os.Environ(), fsizeLimitedHelperProcessEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s subprocess failed: %v\n%s", testName, err, out)
	}
}

// TestWriteSidecarExclEncodeFailure exercises WriteSidecarExcl's write-error
// path (the file is created successfully, but the subsequent JSON write to
// it fails) via a real, genuine os-level I/O failure: RLIMIT_FSIZE capped
// below the encoded sidecar's byte size triggers a real EFBIG from the
// kernel on write, exactly the class of failure ("disk full", "quota
// exceeded") this branch exists to surface. The rlimit-lowering runs in a
// subprocess; see fsizeLimitedHelperProcessEnv for why.
func TestWriteSidecarExclEncodeFailure(t *testing.T) {
	runFsizeLimitedHelperProcess(t, "TestWriteSidecarExclEncodeFailureHelper")
}

func TestWriteSidecarExclEncodeFailureHelper(t *testing.T) {
	if !isFsizeLimitedHelperProcess() {
		return
	}
	dir := t.TempDir()
	sc := testSidecar()
	withTinyFileSizeLimit(t, 4, func() {
		err := WriteSidecarExcl(dir, sc.Name, sc)
		if err == nil {
			t.Fatalf("WriteSidecarExcl under a 4-byte RLIMIT_FSIZE = nil, want a write error")
		}
	})
	// A failed exclusive create must clean up the reservation it made: the
	// partially written file is ours (O_EXCL proved it), and leaving it behind
	// both hides it from ListSidecars and blocks every same-name retry with
	// EEXIST. Assert the name is immediately creatable again.
	if _, statErr := os.Stat(sidecarPath(dir, sc.Name)); !os.IsNotExist(statErr) {
		t.Fatalf("failed WriteSidecarExcl left residue at %s (stat err = %v); the name must stay creatable", sidecarPath(dir, sc.Name), statErr)
	}
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("retry after failed create: %v", err)
	}
	if got, err := ReadSidecar(dir, sc.Name); err != nil || got != sc {
		t.Fatalf("retry after failed create read = %+v, %v; want %+v", got, err, sc)
	}
}

// TestUpdateSidecarEncodeFailure exercises UpdateSidecar's encode-error path
// the same way: the read succeeds (the sidecar already exists, written
// before the limit is lowered), but re-marshaling and writing it back
// overflows the tiny file-size limit. The rlimit-lowering runs in a
// subprocess; see fsizeLimitedHelperProcessEnv for why.
func TestUpdateSidecarEncodeFailure(t *testing.T) {
	runFsizeLimitedHelperProcess(t, "TestUpdateSidecarEncodeFailureHelper")
}

func TestUpdateSidecarEncodeFailureHelper(t *testing.T) {
	if !isFsizeLimitedHelperProcess() {
		return
	}
	dir := t.TempDir()
	sc := testSidecar()
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	withTinyFileSizeLimit(t, 4, func() {
		err := UpdateSidecar(dir, sc.Name, func(s *Sidecar) { s.BaseSHA = "changed" })
		if err == nil {
			t.Fatalf("UpdateSidecar under a 4-byte RLIMIT_FSIZE = nil, want a write error")
		}
	})
	// A failed update must not destroy the only provenance record: the atomic
	// replace leaves the previous sidecar intact rather than truncating it,
	// and the update is retryable once the write can proceed.
	if got, err := ReadSidecar(dir, sc.Name); err != nil || got != sc {
		t.Fatalf("failed UpdateSidecar altered the record: got %+v, %v; want preserved %+v", got, err, sc)
	}
	if err := UpdateSidecar(dir, sc.Name, func(s *Sidecar) { s.BaseSHA = "changed" }); err != nil {
		t.Fatalf("retry UpdateSidecar: %v", err)
	}
	if got, err := ReadSidecar(dir, sc.Name); err != nil || got.BaseSHA != "changed" {
		t.Fatalf("retried update read = %+v, %v; want BaseSHA %q", got, err, "changed")
	}
}

// TestListSidecarsWithErrorsSurfacesCorruptReservation: a reserved name whose
// bytes do not decode — a crash-torn write that no error path could clean up —
// is invisible to the tolerant ListSidecars, which is exactly how a reserved-but-
// unusable name becomes unreconcilable. The WithErrors view names it so repair is
// discoverable, while the tolerant listing keeps its documented contract of
// dropping undecodable metadata rather than failing the whole sweep.
func TestListSidecarsWithErrorsSurfacesCorruptReservation(t *testing.T) {
	dir := t.TempDir()
	good := testSidecar()
	if err := WriteSidecarExcl(dir, good.Name, good); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	if err := os.WriteFile(sidecarPath(dir, "torn"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	sidecars, failures, err := ListSidecarsWithErrors(dir)
	if err != nil {
		t.Fatalf("ListSidecarsWithErrors: %v", err)
	}
	if len(sidecars) != 1 || sidecars[0].Name != good.Name {
		t.Fatalf("decodable sidecars = %+v, want only %q", sidecars, good.Name)
	}
	if len(failures) != 1 || failures[0].Name != "torn" || failures[0].Error == nil {
		t.Fatalf("failures = %+v, want exactly one for %q carrying its decode error", failures, "torn")
	}

	tolerant, err := ListSidecars(dir)
	if err != nil || len(tolerant) != 1 {
		t.Fatalf("ListSidecars = %+v, %v; want the tolerant view unchanged (one entry)", tolerant, err)
	}
}

// TestCorruptStaleReservation nails the classifier the create path uses to
// tell a repairable torn record from a live concurrent create. Only an
// undecodable file past the grace is reported: a valid record, a missing file,
// and a fresh (possibly mid-write) undecodable file all yield nil.
func TestCorruptStaleReservation(t *testing.T) {
	dir := t.TempDir()
	grace := ReconcileGrace

	if err := CorruptStaleReservation(dir, "missing", grace); err != nil {
		t.Fatalf("CorruptStaleReservation(missing) = %v, want nil", err)
	}

	good := testSidecar()
	if err := WriteSidecarExcl(dir, good.Name, good); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	if err := CorruptStaleReservation(dir, good.Name, grace); err != nil {
		t.Fatalf("CorruptStaleReservation(valid) = %v, want nil", err)
	}

	torn := sidecarPath(dir, "torn")
	if err := os.WriteFile(torn, []byte("{torn"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CorruptStaleReservation(dir, "torn", grace); err != nil {
		t.Fatalf("CorruptStaleReservation(fresh corrupt) = %v, want nil (may be a live create mid-write)", err)
	}

	old := time.Now().Add(-(grace + time.Minute))
	if err := os.Chtimes(torn, old, old); err != nil {
		t.Fatal(err)
	}
	err := CorruptStaleReservation(dir, "torn", grace)
	if !errors.Is(err, ErrCorruptSidecar) {
		t.Fatalf("CorruptStaleReservation(stale corrupt) = %v, want an ErrCorruptSidecar error", err)
	}

	// A file that vanishes between the read and the age probe is indeterminate,
	// not corruption: reporting it would send repair at a name that is already
	// free.
	if err := os.Remove(torn); err != nil {
		t.Fatal(err)
	}
	if err := CorruptStaleReservation(dir, "torn", grace); err != nil {
		t.Fatalf("CorruptStaleReservation(deleted after read) = %v, want nil", err)
	}
}

// TestClassifyCorruptReservation pins the shared classification the create and
// prune paths both rely on: a torn record is stale only when it is undecodable,
// past the grace, and its age could be read. A probe that misses the file (a
// concurrent delete) is indeterminate, a fresh record may be a live create, and
// a non-decode read error is not corruption at all.
func TestClassifyCorruptReservation(t *testing.T) {
	corrupt := fmt.Errorf("%w: boom", ErrCorruptSidecar)
	grace := ReconcileGrace
	cases := []struct {
		name    string
		readErr error
		age     time.Duration
		ageErr  error
		want    CorruptReservationState
	}{
		{"valid read", nil, grace + time.Minute, nil, CorruptReservationNone},
		{"non-decode read error", os.ErrPermission, 0, nil, CorruptReservationNone},
		{"stale and readable", corrupt, grace + time.Minute, nil, CorruptReservationStaleCorrupt},
		{"fresh may be a live create", corrupt, time.Second, nil, CorruptReservationInGrace},
		{"vanished between read and probe", corrupt, 0, os.ErrNotExist, CorruptReservationIndeterminate},
		{"probe failed otherwise", corrupt, 0, os.ErrPermission, CorruptReservationIndeterminate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyCorruptReservation(tc.readErr, tc.age, tc.ageErr, grace); got != tc.want {
				t.Fatalf("ClassifyCorruptReservation(readErr=%v, age=%v, ageErr=%v) = %d, want %d", tc.readErr, tc.age, tc.ageErr, got, tc.want)
			}
		})
	}
}

// TestWriteSidecarExclCleanupSparesAReplacedFile: the failed-create cleanup
// removes the file this call created, not whatever sits at that path. If a
// concurrent actor unlinks the reservation and recreates the path before
// cleanup runs, the identity check must leave the other file alone — otherwise
// a failed create could delete a sidecar it does not own.
func TestWriteSidecarExclCleanupSparesAReplacedFile(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	path := sidecarPath(dir, sc.Name)

	orig := sidecarWrite
	t.Cleanup(func() { sidecarWrite = orig })
	sidecarWrite = func(f *os.File, raw []byte) (int, error) {
		// Replace the path with a different file, then fail the write.
		if err := os.Remove(path); err != nil {
			t.Fatalf("simulate concurrent unlink: %v", err)
		}
		if err := os.WriteFile(path, []byte("someone else's sidecar"), 0o644); err != nil {
			t.Fatalf("simulate concurrent recreate: %v", err)
		}
		return 0, errors.New("scripted write fault")
	}

	if err := WriteSidecarExcl(dir, sc.Name, sc); err == nil {
		t.Fatal("WriteSidecarExcl write fault did not propagate")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("cleanup deleted a concurrently replaced sidecar: %v", err)
	}
	if string(got) != "someone else's sidecar" {
		t.Fatalf("concurrently replaced sidecar changed: %q", got)
	}
}

// TestUpdateSidecarPreservesFileMode: the atomic replace must keep the
// target's existing permission bits, exactly as a plain rewrite would, so a
// deliberately set sidecar mode is not silently widened to 0o644. The asserted
// mode (0o640) is deliberately distinct from the temp's own 0600 default, so
// the test actually exercises the mode restoration rather than passing on
// os.CreateTemp's default.
func TestUpdateSidecarPreservesFileMode(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	path := sidecarPath(dir, sc.Name)
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if err := UpdateSidecar(dir, sc.Name, func(s *Sidecar) { s.BaseSHA = "changed" }); err != nil {
		t.Fatalf("UpdateSidecar: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o640 {
		t.Fatalf("sidecar mode after update = %o, want 640", got)
	}
}

// TestUpdateSidecarRefusesReadOnlyTarget: the atomic replace must keep the
// plain-write contract — a target this process cannot write is not silently
// replaced by the rename, which needs only directory write permission. The
// previous record must survive the refused update.
func TestUpdateSidecarRefusesReadOnlyTarget(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root: file permissions do not restrict writes")
	}
	dir := t.TempDir()
	sc := testSidecar()
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	path := sidecarPath(dir, sc.Name)
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })

	if err := UpdateSidecar(dir, sc.Name, func(s *Sidecar) { s.BaseSHA = "changed" }); err == nil {
		t.Fatal("UpdateSidecar over a read-only target = nil, want a permission error")
	}
	if got, err := ReadSidecar(dir, sc.Name); err != nil || got != sc {
		t.Fatalf("read-only target changed: got %+v, %v; want the original %+v", got, err, sc)
	}
}

// TestUpdateSidecarToleratesStaleTemp: a temp file orphaned by an interrupted
// update neither blocks nor corrupts a later update (the temp namespace is
// random and O_EXCL, so the new update takes its own name), and it stays
// invisible to the sidecar listings because it has no ".json" suffix.
func TestUpdateSidecarToleratesStaleTemp(t *testing.T) {
	dir := t.TempDir()
	sc := testSidecar()
	if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
	stale := filepath.Join(dir, ".sidecar-tmp-orphan")
	if err := os.WriteFile(stale, []byte("orphaned partial temp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSidecar(dir, sc.Name, func(s *Sidecar) { s.BaseSHA = "changed" }); err != nil {
		t.Fatalf("UpdateSidecar with a stale temp present: %v", err)
	}
	if got, err := ReadSidecar(dir, sc.Name); err != nil || got.BaseSHA != "changed" {
		t.Fatalf("update with a stale temp present read = %+v, %v; want BaseSHA changed", got, err)
	}
	list, err := ListSidecars(dir)
	if err != nil || len(list) != 1 || list[0].Name != sc.Name {
		t.Fatalf("stale temp leaked into the listing: %+v, %v", list, err)
	}
}

func assertSidecarFieldsEqual(t *testing.T, got, want Sidecar) {
	t.Helper()
	switch {
	case got.Name != want.Name:
		t.Errorf("Name = %q, want %q", got.Name, want.Name)
	case got.Branch != want.Branch:
		t.Errorf("Branch = %q, want %q", got.Branch, want.Branch)
	case got.BaseSHA != want.BaseSHA:
		t.Errorf("BaseSHA = %q, want %q", got.BaseSHA, want.BaseSHA)
	case got.MergeTarget != want.MergeTarget:
		t.Errorf("MergeTarget = %q, want %q", got.MergeTarget, want.MergeTarget)
	case got.OriginalRoot != want.OriginalRoot:
		t.Errorf("OriginalRoot = %q, want %q", got.OriginalRoot, want.OriginalRoot)
	case got.CreatorSession != want.CreatorSession:
		t.Errorf("CreatorSession = %q, want %q", got.CreatorSession, want.CreatorSession)
	case got.DelegateID != want.DelegateID:
		t.Errorf("DelegateID = %q, want %q", got.DelegateID, want.DelegateID)
	case got.WorktreeRemoved != want.WorktreeRemoved:
		t.Errorf("WorktreeRemoved = %v, want %v", got.WorktreeRemoved, want.WorktreeRemoved)
	case got.TipSHAAtRemoval != want.TipSHAAtRemoval:
		t.Errorf("TipSHAAtRemoval = %q, want %q", got.TipSHAAtRemoval, want.TipSHAAtRemoval)
	case got.CreatedAt != want.CreatedAt:
		t.Errorf("CreatedAt = %q, want %q", got.CreatedAt, want.CreatedAt)
	}
}

func TestWriteSidecarExclFilesAndRoundTrip(t *testing.T) {
	tests := []struct {
		name      string
		nameValue string
		wantFile  string
	}{
		{
			name:      "slash name encoded in filename",
			nameValue: "feature/foo",
			wantFile:  "feature%2Ffoo.json",
		},
		{
			name:      "deeply nested name encoded in filename",
			nameValue: "deeply/nested/name",
			wantFile:  EncodeSidecarName("deeply/nested/name") + ".json",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			sc := testSidecar()
			sc.Name = tt.nameValue
			if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
				t.Fatalf("WriteSidecarExcl: %v", err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("os.ReadDir: %v", err)
			}
			if len(entries) != 1 {
				t.Fatalf("expected exactly one file, got %d: %+v", len(entries), entries)
			}
			if entries[0].Name() != tt.wantFile {
				t.Fatalf("filename = %q, want %q", entries[0].Name(), tt.wantFile)
			}
			encoded := tt.wantFile[:len(tt.wantFile)-len(".json")]
			decoded, ok := DecodeSidecarName(encoded)
			if !ok || decoded != sc.Name {
				t.Fatalf("DecodeSidecarName(%q) = %q, %v, want %q, true", encoded, decoded, ok, sc.Name)
			}
			got, err := ReadSidecar(dir, sc.Name)
			if err != nil {
				t.Fatalf("ReadSidecar: %v", err)
			}
			if got != sc {
				t.Fatalf("round trip mismatch: got %+v, want %+v", got, sc)
			}
			assertSidecarFieldsEqual(t, got, sc)
		})
	}
}

func TestListSidecarsSkipsUnmanagedEntries(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, dir string)
	}{
		{
			name: "non json files and subdirectory",
			prepare: func(t *testing.T, dir string) {
				for _, n := range []string{"README.md", ".DS_Store", "notes.txt", "a.json.bak"} {
					if err := os.WriteFile(filepath.Join(dir, n), []byte("noise"), 0o644); err != nil {
						t.Fatalf("os.WriteFile(%q): %v", n, err)
					}
				}
				if err := os.Mkdir(filepath.Join(dir, "subdir.json"), 0o755); err != nil {
					t.Fatalf("os.Mkdir: %v", err)
				}
			},
		},
		{
			name: "undecodable filename",
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "100%done.json"), []byte("{}"), 0o644); err != nil {
					t.Fatalf("os.WriteFile: %v", err)
				}
			},
		},
		{
			name: "garbage json content",
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "b.json"), []byte("{not valid json"), 0o644); err != nil {
					t.Fatalf("os.WriteFile: %v", err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			sc := testSidecar()
			sc.Name = "a"
			if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
				t.Fatalf("WriteSidecarExcl: %v", err)
			}
			tt.prepare(t, dir)
			got, err := ListSidecars(dir)
			if err != nil {
				t.Fatalf("ListSidecars: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("ListSidecars returned %d entries, want 1 (unmanaged entries must be skipped): %+v", len(got), got)
			}
			if got[0].Name != "a" {
				t.Fatalf("ListSidecars entry = %+v, want Name %q", got[0], "a")
			}
		})
	}
}

func TestSidecarMissingEntries(t *testing.T) {
	tests := []struct {
		name           string
		missingDir     bool
		call           func(t *testing.T, dir string) error
		wantIsNotExist bool
	}{
		{
			name: "read missing file",
			call: func(t *testing.T, dir string) error {
				_, err := ReadSidecar(dir, "nonexistent")
				return err
			},
			wantIsNotExist: true,
		},
		{
			name: "update missing file",
			call: func(t *testing.T, dir string) error {
				return UpdateSidecar(dir, "nonexistent", func(s *Sidecar) { s.WorktreeRemoved = true })
			},
		},
		{
			name: "delete missing file",
			call: func(t *testing.T, dir string) error {
				return DeleteSidecar(dir, "nonexistent")
			},
			wantIsNotExist: true,
		},
		{
			name: "age missing file",
			call: func(t *testing.T, dir string) error {
				_, err := SidecarAge(dir, "nonexistent")
				return err
			},
		},
		{
			name:       "list missing dir",
			missingDir: true,
			call: func(t *testing.T, dir string) error {
				_, err := ListSidecars(dir)
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.missingDir {
				dir = filepath.Join(dir, "does-not-exist")
			}
			err := tt.call(t, dir)
			if err == nil {
				t.Fatalf("call on missing entry = nil error, want error")
			}
			if tt.wantIsNotExist && !os.IsNotExist(err) {
				t.Fatalf("error = %v, want os.IsNotExist(err) true", err)
			}
		})
	}
}

func TestSidecarAgeUsesFileMtime(t *testing.T) {
	tests := []struct {
		name      string
		backdate  time.Duration
		createdAt string
		minAge    time.Duration
		maxAge    time.Duration
	}{
		{
			name:     "backdated mtime reports elapsed file age",
			backdate: 30 * time.Minute,
			minAge:   29 * time.Minute,
		},
		{
			name:      "stale created_at field is ignored",
			createdAt: "1999-01-01T00:00:00Z",
			maxAge:    time.Minute,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			sc := testSidecar()
			if tt.createdAt != "" {
				sc.CreatedAt = tt.createdAt
			}
			if err := WriteSidecarExcl(dir, sc.Name, sc); err != nil {
				t.Fatalf("WriteSidecarExcl: %v", err)
			}
			if tt.backdate > 0 {
				path := filepath.Join(dir, EncodeSidecarName(sc.Name)+".json")
				backdate := time.Now().Add(-tt.backdate)
				if err := os.Chtimes(path, backdate, backdate); err != nil {
					t.Fatalf("os.Chtimes: %v", err)
				}
			}
			age, err := SidecarAge(dir, sc.Name)
			if err != nil {
				t.Fatalf("SidecarAge: %v", err)
			}
			if tt.minAge > 0 && age < tt.minAge {
				t.Fatalf("SidecarAge = %v, want at least %v", age, tt.minAge)
			}
			if tt.maxAge > 0 && age > tt.maxAge {
				t.Fatalf("SidecarAge = %v, want at most %v", age, tt.maxAge)
			}
		})
	}
}
