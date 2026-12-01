package agent

// Tests pinning the unified attachment materialization contract: bytes stage
// into a unique private temp file inside the session scratch's uploads
// directory, promote by hard link without ever overwriting or following an
// existing entry, and reuse an identical file instead of accumulating copies.
// Filenames are sanitized to a filesystem-safe name under the uploads
// directory, and the session's file tools may read every materialized path in
// every sandbox mode once the scratch grant is folded into the policy.
//
// Assertions are structural: paths, bytes, SHA-256, sizes, file modes, and
// error presence — never human-readable message text.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/appwire"
)

// sha256Hex is the exact digest the attachment pipeline records.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// stagingEntries lists the uploads directory's leftover staging files.
func stagingEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	var out []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".staging-") {
			out = append(out, entry.Name())
		}
	}
	return out
}

// TestStageAttachmentBytesCreatesPrivateUniqueTempFiles pins the staging half:
// every call creates its own 0600 ".staging-*" file even when callers race with
// identical names and bytes, and the staged descriptor carries the exact digest
// and size, including for a 0-byte file.
func TestStageAttachmentBytesCreatesPrivateUniqueTempFiles(t *testing.T) {
	t.Parallel()
	uploads := t.TempDir()
	data := []byte("name,qty\nwidget,3\n")
	wantSHA := sha256Hex(data)

	const callers = 8
	staged := make([]stagedAttachmentFile, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			staged[i], errs[i] = stageAttachmentBytes(uploads, data, "report.csv", "text/csv", 4)
		}(i)
	}
	wg.Wait()

	seen := make(map[string]bool, callers)
	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d stageAttachmentBytes: %v", i, errs[i])
		}
		file := staged[i]
		if filepath.Dir(file.TempPath) != uploads {
			t.Errorf("caller %d staged outside uploads: %q", i, file.TempPath)
		}
		if !strings.HasPrefix(filepath.Base(file.TempPath), ".staging-") {
			t.Errorf("caller %d staged name %q does not carry the staging prefix", i, filepath.Base(file.TempPath))
		}
		if seen[file.TempPath] {
			t.Fatalf("caller %d reused temp path %q", i, file.TempPath)
		}
		seen[file.TempPath] = true
		info, err := os.Lstat(file.TempPath)
		if err != nil {
			t.Fatalf("stat staged file: %v", err)
		}
		if !info.Mode().IsRegular() {
			t.Errorf("staged entry %q is not a regular file: %v", file.TempPath, info.Mode())
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("staged file mode = %o, want 600", perm)
		}
		if file.SHA != wantSHA {
			t.Errorf("staged SHA = %q, want %q", file.SHA, wantSHA)
		}
		if file.Size != int64(len(data)) {
			t.Errorf("staged Size = %d, want %d", file.Size, len(data))
		}
		if file.OrigName != "report.csv" || file.Marker != 4 {
			t.Errorf("staged descriptor = %+v, want the original name and marker", file)
		}
		if strings.TrimSpace(file.MediaType) == "" {
			t.Error("staged descriptor carries no media type")
		}
		got, err := os.ReadFile(file.TempPath)
		if err != nil || !bytes.Equal(got, data) {
			t.Errorf("staged bytes differ from the input: err=%v len=%d", err, len(got))
		}
	}

	empty, err := stageAttachmentBytes(uploads, nil, "empty.bin", "", 0)
	if err != nil {
		t.Fatalf("stage empty file: %v", err)
	}
	if empty.Size != 0 {
		t.Errorf("empty staged Size = %d, want 0", empty.Size)
	}
	if empty.SHA != sha256Hex(nil) {
		t.Errorf("empty staged SHA = %q, want %q", empty.SHA, sha256Hex(nil))
	}
	if info, err := os.Stat(empty.TempPath); err != nil || info.Size() != 0 {
		t.Errorf("empty staged file on disk: size err=%v", err)
	}
}

// TestPromoteStagedAttachmentLinksAndDedupes pins the promotion half: the
// sanitized name is linked into uploads, the staging temp is removed, and a
// second promotion of identical bytes reuses the same file instead of adding
// a copy.
func TestPromoteStagedAttachmentLinksAndDedupes(t *testing.T) {
	t.Parallel()
	uploads := t.TempDir()
	data := []byte("name,qty\nwidget,3\n")

	staged, err := stageAttachmentBytes(uploads, data, "report.csv", "text/csv", 2)
	if err != nil {
		t.Fatalf("stageAttachmentBytes: %v", err)
	}
	first, err := promoteStagedAttachment(uploads, staged)
	if err != nil {
		t.Fatalf("promoteStagedAttachment: %v", err)
	}
	wantPath := filepath.Join(uploads, "report.csv")
	if first.Path != wantPath {
		t.Fatalf("promoted Path = %q, want %q", first.Path, wantPath)
	}
	if first.Name != "report.csv" {
		t.Errorf("promoted Name = %q, want the sanitized original name", first.Name)
	}
	if first.MediaType != "text/csv" {
		t.Errorf("promoted MediaType = %q, want text/csv", first.MediaType)
	}
	if first.Size != int64(len(data)) || first.SHA != sha256Hex(data) || first.Marker != 2 {
		t.Errorf("promoted descriptor = %+v, want the staged size/SHA/marker", first)
	}
	if _, err := os.Lstat(staged.TempPath); !os.IsNotExist(err) {
		t.Fatalf("staging temp %q survived promotion: %v", staged.TempPath, err)
	}
	got, err := os.ReadFile(wantPath)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("promoted bytes differ: err=%v len=%d", err, len(got))
	}
	if info, err := os.Stat(wantPath); err != nil {
		t.Fatalf("stat promoted file: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("promoted file mode = %o, want 600", perm)
	}

	stagedAgain, err := stageAttachmentBytes(uploads, data, "report.csv", "text/csv", 2)
	if err != nil {
		t.Fatalf("second stageAttachmentBytes: %v", err)
	}
	second, err := promoteStagedAttachment(uploads, stagedAgain)
	if err != nil {
		t.Fatalf("second promoteStagedAttachment: %v", err)
	}
	if second.Path != wantPath {
		t.Errorf("dedupe promoted Path = %q, want the existing %q", second.Path, wantPath)
	}
	if _, err := os.Lstat(stagedAgain.TempPath); !os.IsNotExist(err) {
		t.Errorf("staging temp %q survived a dedupe promotion: %v", stagedAgain.TempPath, err)
	}
	if leftover := stagingEntries(t, uploads); len(leftover) != 0 {
		t.Errorf("uploads holds leftover staging files after promotion: %v", leftover)
	}
}

// TestPromoteStagedAttachmentCollisionFallsBackToSHA pins the collision rule:
// a different file already holding the sanitized name is never overwritten;
// the new bytes land at "<stem>-<sha8><ext>" beside it.
func TestPromoteStagedAttachmentCollisionFallsBackToSHA(t *testing.T) {
	t.Parallel()
	uploads := t.TempDir()
	firstBytes := []byte("first\n")
	firstStaged, err := stageAttachmentBytes(uploads, firstBytes, "report.csv", "text/csv", 1)
	if err != nil {
		t.Fatalf("stage first: %v", err)
	}
	first, err := promoteStagedAttachment(uploads, firstStaged)
	if err != nil {
		t.Fatalf("promote first: %v", err)
	}
	if want := filepath.Join(uploads, "report.csv"); first.Path != want {
		t.Fatalf("first promoted Path = %q, want %q", first.Path, want)
	}

	secondBytes := []byte("second, different bytes\n")
	secondStaged, err := stageAttachmentBytes(uploads, secondBytes, "report.csv", "text/csv", 2)
	if err != nil {
		t.Fatalf("stage second: %v", err)
	}
	second, err := promoteStagedAttachment(uploads, secondStaged)
	if err != nil {
		t.Fatalf("promote second: %v", err)
	}
	wantFallback := filepath.Join(uploads, "report-"+sha256Hex(secondBytes)[:8]+".csv")
	if second.Path != wantFallback {
		t.Fatalf("colliding promoted Path = %q, want %q", second.Path, wantFallback)
	}
	if got, err := os.ReadFile(first.Path); err != nil || !bytes.Equal(got, firstBytes) {
		t.Errorf("the existing file was replaced: err=%v bytes=%q", err, got)
	}
	if got, err := os.ReadFile(wantFallback); err != nil || !bytes.Equal(got, secondBytes) {
		t.Errorf("fallback file bytes differ: err=%v bytes=%q", err, got)
	}
}

// TestPromoteStagedAttachmentRefusesPlantedSymlink pins the no-follow rule: a
// symlink at the sanitized name is neither followed nor replaced; the bytes
// land at the SHA fallback and the link's target is untouched.
func TestPromoteStagedAttachmentRefusesPlantedSymlink(t *testing.T) {
	t.Parallel()
	uploads := t.TempDir()
	canary := filepath.Join(t.TempDir(), "canary.csv")
	if err := os.WriteFile(canary, []byte("canary"), 0o600); err != nil {
		t.Fatalf("write canary: %v", err)
	}
	primary := filepath.Join(uploads, "report.csv")
	if err := os.Symlink(canary, primary); err != nil {
		t.Fatalf("plant symlink: %v", err)
	}

	data := []byte("linked\n")
	staged, err := stageAttachmentBytes(uploads, data, "report.csv", "text/csv", 1)
	if err != nil {
		t.Fatalf("stageAttachmentBytes: %v", err)
	}
	file, err := promoteStagedAttachment(uploads, staged)
	if err != nil {
		t.Fatalf("promoteStagedAttachment: %v", err)
	}
	wantFallback := filepath.Join(uploads, "report-"+sha256Hex(data)[:8]+".csv")
	if file.Path != wantFallback {
		t.Fatalf("promoted Path = %q, want the SHA fallback %q", file.Path, wantFallback)
	}
	if got, err := os.ReadFile(canary); err != nil || string(got) != "canary" {
		t.Errorf("the symlink target was followed or disturbed: bytes=%q err=%v", got, err)
	}
	if info, err := os.Lstat(primary); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the planted symlink at %q was replaced: err=%v mode=%v", primary, err, info)
	}
	if got, err := os.ReadFile(wantFallback); err != nil || !bytes.Equal(got, data) {
		t.Errorf("fallback file bytes differ: err=%v bytes=%q", err, got)
	}
}

// TestPromoteStagedAttachmentErrorsWhenEveryNameCollides pins the exhaustion
// rule: when the SHA fallback also holds something that is not an identical
// regular file, promotion refuses, removes its staging temp, and leaves every
// existing entry untouched.
func TestPromoteStagedAttachmentErrorsWhenEveryNameCollides(t *testing.T) {
	t.Parallel()
	uploads := t.TempDir()
	data := []byte("contested\n")
	sha8 := sha256Hex(data)[:8]
	primary := filepath.Join(uploads, "report.csv")
	fallback := filepath.Join(uploads, "report-"+sha8+".csv")
	canary := filepath.Join(t.TempDir(), "canary.csv")
	if err := os.WriteFile(canary, []byte("canary"), 0o600); err != nil {
		t.Fatalf("write canary: %v", err)
	}
	if err := os.Symlink(canary, primary); err != nil {
		t.Fatalf("plant primary symlink: %v", err)
	}
	if err := os.WriteFile(fallback, []byte("different bytes"), 0o600); err != nil {
		t.Fatalf("plant fallback file: %v", err)
	}

	staged, err := stageAttachmentBytes(uploads, data, "report.csv", "text/csv", 1)
	if err != nil {
		t.Fatalf("stageAttachmentBytes: %v", err)
	}
	if _, err := promoteStagedAttachment(uploads, staged); err == nil {
		t.Fatal("promotion succeeded though both the name and the SHA fallback were taken")
	}
	if _, err := os.Lstat(staged.TempPath); !os.IsNotExist(err) {
		t.Errorf("staging temp %q survived a failed promotion: %v", staged.TempPath, err)
	}
	if got, err := os.ReadFile(fallback); err != nil || string(got) != "different bytes" {
		t.Errorf("the colliding fallback file was disturbed: bytes=%q err=%v", got, err)
	}
	if got, err := os.ReadFile(canary); err != nil || string(got) != "canary" {
		t.Errorf("the symlink target was disturbed: bytes=%q err=%v", got, err)
	}
}

// TestSanitizeAttachmentFilename pins the filename contract: directory
// components are stripped (both separators), unsafe characters become "_",
// leading dots and trailing punctuation cannot produce a hidden or empty name,
// compound archive extensions survive, the stem is capped at 120 bytes, and an
// empty name falls back to a media-typed "attachment".
func TestSanitizeAttachmentFilename(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 300)
	cases := []struct {
		name  string
		media string
		want  string
	}{
		{name: "report.csv", media: "text/csv", want: "report.csv"},
		{name: "photo.jpeg", media: "image/jpeg", want: "photo.jpeg"},
		{name: "../../etc/passwd", media: "", want: "passwd"},
		{name: `..\..\windows\system32\config`, media: "", want: "config"},
		{name: "my report.csv", media: "text/csv", want: "my_report.csv"},
		{name: "weird<>name.csv", media: "", want: "weird__name.csv"},
		{name: ".staging-secret", media: "", want: "staging-secret"},
		{name: ".png", media: "image/png", want: "png"},
		{name: "...", media: "", want: "attachment"},
		{name: "", media: "", want: "attachment"},
		{name: "", media: "image/png", want: "attachment.png"},
		{name: "", media: "image/jpeg", want: "attachment.jpg"},
		{name: "archive.tar.gz", media: "application/gzip", want: "archive.tar.gz"},
		{name: "backup.tar.bz2", media: "", want: "backup.tar.bz2"},
		{name: "backup.tar.xz", media: "", want: "backup.tar.xz"},
		{name: "backup.tar.zst", media: "", want: "backup.tar.zst"},
		{name: "notes.txt", media: "", want: "notes.txt"},
		{name: "read me", media: "", want: "read_me"},
		{name: "r\u00e9port.csv", media: "", want: "r_port.csv"},
		{name: "tabs\there.csv", media: "", want: "tabs_here.csv"},
		{name: long + ".txt", media: "", want: strings.Repeat("a", 120) + ".txt"},
		{name: "trailing...csv", media: "", want: "trailing.csv"},
	}
	for _, tc := range cases {
		if got := sanitizeAttachmentFilename(tc.name, tc.media); got != tc.want {
			t.Errorf("sanitizeAttachmentFilename(%q, %q) = %q, want %q", tc.name, tc.media, got, tc.want)
		}
	}
	if got := sanitizeAttachmentFilename(strings.Repeat("a", 300)+".txt", ""); len(got) != len(strings.Repeat("a", 120))+len(".txt") {
		t.Errorf("capped name %q does not fit the 120-byte stem plus extension", got)
	}
}

// TestStageClientMutationFiles_GenericAttachmentKeepsOriginalExtension pins
// the scope of the encoded-type rename: a generic file attachment's bytes are
// sent as-is (never re-encoded), so its original name, extension included, is
// the file's identity and is preserved verbatim even when the extension's
// usual media type differs from the declared one.
func TestStageClientMutationFiles_GenericAttachmentKeepsOriginalExtension(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir())
	data := validJPEGFixture(t)

	uploadsDir, staged, err := sess.stageClientMutationFiles([]appwire.InputItem{{
		Type: "file", Name: "photo.png", MediaType: "image/jpeg", Data: data,
	}})
	if err != nil {
		t.Fatalf("stageClientMutationFiles: %v", err)
	}
	files, err := promoteClientMutationFiles(uploadsDir, staged)
	if err != nil {
		t.Fatalf("promoteClientMutationFiles: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("promoted %d files, want 1", len(files))
	}
	if want := "photo.png"; filepath.Base(files[0].Path) != want {
		t.Errorf("generic attachment stored as %q, want the original name %q", filepath.Base(files[0].Path), want)
	}
	if got, err := os.ReadFile(files[0].Path); err != nil || !bytes.Equal(got, data) {
		t.Errorf("generic attachment bytes differ: err=%v len=%d", err, len(got))
	}
}

// TestPromoteStagedAttachmentLongExtensionFitsNameMax pins the length ceiling
// on the extension side: an absurdly long post-dot pseudo-extension must not
// push either the direct name or the collision fallback past NAME_MAX, so both
// promotions land instead of failing with ENAMETOOLONG.
func TestPromoteStagedAttachmentLongExtensionFitsNameMax(t *testing.T) {
	t.Parallel()
	uploads := t.TempDir()
	longName := "photo." + strings.Repeat("x", 300)

	directStaged, err := stageAttachmentBytes(uploads, []byte("direct bytes"), longName, "", 1)
	if err != nil {
		t.Fatalf("stageAttachmentBytes(direct): %v", err)
	}
	direct, err := promoteStagedAttachment(uploads, directStaged)
	if err != nil {
		t.Fatalf("promote with a long pseudo-extension: %v", err)
	}
	if got := len(filepath.Base(direct.Path)); got > 255 {
		t.Fatalf("promoted name is %d bytes, want at most NAME_MAX (255)", got)
	}

	collidingStaged, err := stageAttachmentBytes(uploads, []byte("different colliding bytes"), longName, "", 2)
	if err != nil {
		t.Fatalf("stageAttachmentBytes(colliding): %v", err)
	}
	colliding, err := promoteStagedAttachment(uploads, collidingStaged)
	if err != nil {
		t.Fatalf("promote the collision fallback with a long pseudo-extension: %v", err)
	}
	if colliding.Path == direct.Path {
		t.Fatal("the colliding attachment reused the direct name")
	}
	if got := len(filepath.Base(colliding.Path)); got > 255 {
		t.Fatalf("collision fallback name is %d bytes, want at most NAME_MAX (255)", got)
	}
}

// TestDetectAttachmentMediaType pins the media-type fallback chain: an explicit
// type wins, a blank or octet-stream type falls back to the extension, then to
// content sniffing, then to application/octet-stream.
func TestDetectAttachmentMediaType(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		media string
		data  []byte
		want  string
	}{
		{name: "photo.jpg", media: " image/jpeg ", data: []byte("not really a jpeg"), want: "image/jpeg"},
		{name: "scan.pdf", media: "", data: []byte("%PDF-1.7\n"), want: "application/pdf"},
		{name: "scan.pdf", media: "application/octet-stream", data: []byte("%PDF-1.7\n"), want: "application/pdf"},
		{name: "blob", media: "", data: []byte("plain text body"), want: "text/plain; charset=utf-8"},
		{name: "blob", media: "", data: []byte{0x00, 0x01, 0x02, 0x03}, want: "application/octet-stream"},
		{name: "blob", media: "", data: nil, want: "application/octet-stream"},
		{name: "photo.png", media: "application/octet-stream", data: validPNGFixture(t), want: "image/png"},
	}
	for _, tc := range cases {
		if got := detectAttachmentMediaType(tc.name, tc.media, tc.data); got != tc.want {
			t.Errorf("detectAttachmentMediaType(%q, %q) = %q, want %q", tc.name, tc.media, got, tc.want)
		}
	}
}

// TestSweepStagedAttachmentTemps pins the restore sweep: leftover staging
// files are removed, while promoted attachments, unrelated names, and a
// symlink's target all survive. A planted symlink is removed itself, never
// followed.
func TestSweepStagedAttachmentTemps(t *testing.T) {
	t.Parallel()
	uploads := t.TempDir()
	leftover := filepath.Join(uploads, ".staging-leftover")
	if err := os.WriteFile(leftover, []byte("partial"), 0o600); err != nil {
		t.Fatalf("write leftover: %v", err)
	}
	kept := filepath.Join(uploads, "report.csv")
	if err := os.WriteFile(kept, []byte("kept"), 0o600); err != nil {
		t.Fatalf("write kept attachment: %v", err)
	}
	canary := filepath.Join(t.TempDir(), "canary")
	if err := os.WriteFile(canary, []byte("canary"), 0o600); err != nil {
		t.Fatalf("write canary: %v", err)
	}
	planted := filepath.Join(uploads, ".staging-link")
	if err := os.Symlink(canary, planted); err != nil {
		t.Fatalf("plant staging symlink: %v", err)
	}
	if err := os.Mkdir(filepath.Join(uploads, "sub"), 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	uploadsRoot, err := os.OpenRoot(uploads)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = uploadsRoot.Close() }()
	sweepStagedAttachmentTemps(uploadsRoot)

	if _, err := os.Lstat(leftover); !os.IsNotExist(err) {
		t.Errorf("leftover staging file survived the sweep: %v", err)
	}
	if _, err := os.Lstat(planted); !os.IsNotExist(err) {
		t.Errorf("planted staging symlink survived the sweep: %v", err)
	}
	if got, err := os.ReadFile(canary); err != nil || string(got) != "canary" {
		t.Errorf("the sweep followed a staging symlink: bytes=%q err=%v", got, err)
	}
	if got, err := os.ReadFile(kept); err != nil || string(got) != "kept" {
		t.Errorf("the sweep removed a promoted attachment: bytes=%q err=%v", got, err)
	}
	if info, err := os.Lstat(filepath.Join(uploads, "sub")); err != nil || !info.IsDir() {
		t.Errorf("the sweep disturbed an unrelated directory: err=%v", err)
	}
}

// TestRestoreAndSweepDoNotFollowSymlinkedUploadsDir pins that neither session
// restore nor first-use/direct staging sweeps follow a symlink planted at
// $EVENER_SCRATCH_DIR/uploads to delete files in another directory.
func TestRestoreAndSweepDoNotFollowSymlinkedUploadsDir(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	outsideVictim := filepath.Join(outside, ".staging-victim")
	if err := os.WriteFile(outsideVictim, []byte("precious"), 0o600); err != nil {
		t.Fatalf("write outside victim: %v", err)
	}

	sess := newImagePersistenceSession(t, t.TempDir())
	scratch := sessionScratchDir(t, sess)
	uploads := filepath.Join(scratch, uploadsSubdir)
	if err := os.Symlink(outside, uploads); err != nil {
		t.Fatalf("symlink uploads -> outside: %v", err)
	}

	sess.restoreDurableClientMutationQueues()
	if _, err := os.Lstat(outsideVictim); err != nil {
		t.Fatalf("restoreDurableClientMutationQueues followed symlinked uploads and removed %q: %v", outsideVictim, err)
	}

	if _, _, err := sess.ensureUploadsDir(); err == nil {
		t.Fatal("ensureUploadsDir accepted a symlinked uploads directory, want error")
	}
	if _, err := os.Lstat(outsideVictim); err != nil {
		t.Fatalf("ensureUploadsDir followed symlinked uploads and removed %q: %v", outsideVictim, err)
	}
	if root, err := openPrivateUploadsRoot(scratch); err == nil {
		_ = root.Close()
		t.Fatal("openPrivateUploadsRoot accepted a symlinked uploads directory, want error")
	}

	// Also verify a symlink pointing to a sibling directory inside scratch is refused.
	sibling := filepath.Join(scratch, "sibling")
	if err := os.Mkdir(sibling, 0o700); err != nil {
		t.Fatalf("mkdir sibling: %v", err)
	}
	siblingVictim := filepath.Join(sibling, ".staging-sibling")
	if err := os.WriteFile(siblingVictim, []byte("sibling"), 0o600); err != nil {
		t.Fatalf("write sibling victim: %v", err)
	}
	if err := os.Remove(uploads); err != nil {
		t.Fatalf("remove outside symlink: %v", err)
	}
	if err := os.Symlink(sibling, uploads); err != nil {
		t.Fatalf("symlink uploads -> sibling: %v", err)
	}
	if _, _, err := sess.ensureUploadsDir(); err == nil {
		t.Fatal("ensureUploadsDir accepted an in-scratch symlinked uploads directory, want error")
	}
	if _, err := os.Lstat(siblingVictim); err != nil {
		t.Fatalf("ensureUploadsDir followed in-scratch symlink and removed %q: %v", siblingVictim, err)
	}
}

// TestEnsureUploadsDirSweepDoesNotDeleteActiveStaging pins the ordering on a
// fresh session: the one-time leftover sweep must finish before any other
// caller receives the uploads directory, so a file another caller staged in
// that window is never mistaken for a leftover and removed.
func TestEnsureUploadsDirSweepDoesNotDeleteActiveStaging(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir())
	// Session construction overlays the environment variables, which mints the
	// env's scratch eagerly. The bug lives on the create path, so start from an
	// environment whose scratch has not been minted yet.
	sess.env = execenv.NewLocalExecutionEnvironment(t.TempDir())

	sweepStarted := make(chan struct{})
	allowSweep := make(chan struct{})
	sess.uploadsSweepHook = func() {
		close(sweepStarted)
		<-allowSweep
	}

	initDone := make(chan error, 1)
	go func() {
		_, _, err := sess.ensureUploadsDir()
		initDone <- err
	}()
	select {
	case <-sweepStarted:
	// TRIPWIRE: ensureUploadsDir reaches the one-time sweep immediately on an
	// empty test directory; 5s bounds only a wedged goroutine.
	case <-time.After(5 * time.Second):
		t.Fatal("the first ensureUploadsDir never reached the one-time sweep")
	}

	stagedPath := make(chan string, 1)
	stageErr := make(chan error, 1)
	go func() {
		uploads, _, err := sess.ensureUploadsDir()
		if err != nil {
			stageErr <- err
			return
		}
		staged, err := stageAttachmentBytes(uploads, []byte("active"), "active.csv", "text/csv", 1)
		if err != nil {
			stageErr <- err
			return
		}
		stagedPath <- staged.TempPath
	}()

	var path string
	progressed := false
	select {
	case path = <-stagedPath:
		progressed = true
	case err := <-stageErr:
		close(allowSweep)
		<-initDone
		t.Fatalf("racing caller: %v", err)
	// TRIPWIRE: the racing caller must stay blocked behind uploadsInitMu while
	// allowSweep is held; 250ms is a negative wait proving serialization.
	case <-time.After(250 * time.Millisecond):
		// Expected: the racing caller is blocked until the sweep completes.
	}
	close(allowSweep)
	if err := <-initDone; err != nil {
		t.Fatalf("first ensureUploadsDir: %v", err)
	}
	if !progressed {
		select {
		case path = <-stagedPath:
		case err := <-stageErr:
			t.Fatalf("racing caller: %v", err)
		// TRIPWIRE: after allowSweep closes, staging completes in microseconds;
		// 5s bounds only a deadlocked caller.
		case <-time.After(5 * time.Second):
			t.Fatal("the racing ensureUploadsDir never returned after the sweep")
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the one-time sweep deleted another caller's active staging file %q: %v", path, err)
	}
}

// TestFileToolsCanReadScratchUploads pins the sandbox half: a path under the
// session's uploads directory is readable by the file tools in restricted and
// read-only modes, because fileToolsCanRead folds the scratch grant exactly as
// the live file-tool layer does. Under restricted the bare policy cannot read
// it, so the fold is what makes the announcement true.
func TestFileToolsCanReadScratchUploads(t *testing.T) {
	t.Parallel()
	for _, mode := range []sandbox.Mode{sandbox.ModeRestricted, sandbox.ModeReadOnly} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			sess := newSandboxedImagePersistenceSession(t, t.TempDir(), sandbox.SandboxPolicy{Mode: mode})
			uploads, _, err := sess.ensureUploadsDir()
			if err != nil {
				t.Fatalf("ensureUploadsDir: %v", err)
			}
			path := filepath.Join(uploads, "report.csv")

			env, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
			if !ok {
				t.Fatalf("session environment is %T, want a local execution environment", sess.currentEnv())
			}
			if mode == sandbox.ModeRestricted && env.Sandbox.FileToolCanRead(path) {
				t.Fatal("test premise: the restricted policy without the scratch grant already reads uploads")
			}
			if !sess.fileToolsCanRead(path) {
				t.Errorf("%s: file tools cannot read the materialized upload %q", mode, path)
			}
			if outside := filepath.Join(t.TempDir(), "report.csv"); mode == sandbox.ModeRestricted && sess.fileToolsCanRead(outside) {
				t.Errorf("restricted file tools claim to read %q outside the worktree", outside)
			}
		})
	}
}
