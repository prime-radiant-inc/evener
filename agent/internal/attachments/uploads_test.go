package attachments

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
)

func sha256Hex(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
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
	staged := make([]Staged, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			staged[i], errs[i] = Stage(uploads, data, "report.csv", "text/csv", 4)
		}(i)
	}
	wg.Wait()

	seen := make(map[string]bool, callers)
	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d Stage: %v", i, errs[i])
		}
		file := staged[i]
		if filepath.Dir(file.tempPath) != uploads {
			t.Errorf("caller %d staged outside uploads: %q", i, file.tempPath)
		}
		if !strings.HasPrefix(filepath.Base(file.tempPath), ".staging-") {
			t.Errorf("caller %d staged name %q does not carry the staging prefix", i, filepath.Base(file.tempPath))
		}
		if seen[file.tempPath] {
			t.Fatalf("caller %d reused temp path %q", i, file.tempPath)
		}
		seen[file.tempPath] = true
		info, err := os.Lstat(file.tempPath)
		if err != nil {
			t.Fatalf("stat staged file: %v", err)
		}
		if !info.Mode().IsRegular() {
			t.Errorf("staged entry %q is not a regular file: %v", file.tempPath, info.Mode())
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("staged file mode = %o, want 600", perm)
		}
		original := file.Original()
		if original.SHA != wantSHA {
			t.Errorf("staged SHA = %q, want %q", original.SHA, wantSHA)
		}
		if original.Size != int64(len(data)) {
			t.Errorf("staged Size = %d, want %d", original.Size, len(data))
		}
		if original.Name != "report.csv" || original.Marker != 4 {
			t.Errorf("staged descriptor = %+v, want the original name and marker", original)
		}
		if strings.TrimSpace(original.MediaType) == "" {
			t.Error("staged descriptor carries no media type")
		}
		got, err := os.ReadFile(file.tempPath)
		if err != nil || !bytes.Equal(got, data) {
			t.Errorf("staged bytes differ from the input: err=%v len=%d", err, len(got))
		}
	}

	empty, err := Stage(uploads, nil, "empty.bin", "", 0)
	if err != nil {
		t.Fatalf("stage empty file: %v", err)
	}
	original := empty.Original()
	if original.Size != 0 {
		t.Errorf("empty staged Size = %d, want 0", original.Size)
	}
	if original.SHA != sha256Hex(nil) {
		t.Errorf("empty staged SHA = %q, want %q", original.SHA, sha256Hex(nil))
	}
	if info, err := os.Stat(empty.tempPath); err != nil || info.Size() != 0 {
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

	staged, err := Stage(uploads, data, "report.csv", "text/csv", 2)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	temp, err := os.Stat(staged.tempPath)
	if err != nil {
		t.Fatal(err)
	}
	first, err := staged.Publish()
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
	if _, err := os.Lstat(staged.tempPath); !os.IsNotExist(err) {
		t.Fatalf("staging temp %q survived promotion: %v", staged.tempPath, err)
	}
	got, err := os.ReadFile(wantPath)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("promoted bytes differ: err=%v len=%d", err, len(got))
	}
	if info, err := os.Stat(wantPath); err != nil {
		t.Fatalf("stat promoted file: %v", err)
	} else if !os.SameFile(temp, info) {
		t.Error("published file does not refer to the staged inode")
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("promoted file mode = %o, want 600", perm)
	}

	stagedAgain, err := Stage(uploads, data, "report.csv", "text/csv", 2)
	if err != nil {
		t.Fatalf("second Stage: %v", err)
	}
	second, err := stagedAgain.Publish()
	if err != nil {
		t.Fatalf("second promoteStagedAttachment: %v", err)
	}
	if second.Path != wantPath {
		t.Errorf("dedupe promoted Path = %q, want the existing %q", second.Path, wantPath)
	}
	if info, err := os.Stat(wantPath); err != nil || !os.SameFile(temp, info) {
		t.Errorf("dedupe did not preserve the published file: %v", err)
	}
	if _, err := os.Lstat(stagedAgain.tempPath); !os.IsNotExist(err) {
		t.Errorf("staging temp %q survived a dedupe promotion: %v", stagedAgain.tempPath, err)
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
	firstStaged, err := Stage(uploads, firstBytes, "report.csv", "text/csv", 1)
	if err != nil {
		t.Fatalf("stage first: %v", err)
	}
	first, err := firstStaged.Publish()
	if err != nil {
		t.Fatalf("promote first: %v", err)
	}
	if want := filepath.Join(uploads, "report.csv"); first.Path != want {
		t.Fatalf("first promoted Path = %q, want %q", first.Path, want)
	}

	secondBytes := []byte("second, different bytes\n")
	secondStaged, err := Stage(uploads, secondBytes, "report.csv", "text/csv", 2)
	if err != nil {
		t.Fatalf("stage second: %v", err)
	}
	second, err := secondStaged.Publish()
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
	staged, err := Stage(uploads, data, "report.csv", "text/csv", 1)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	file, err := staged.Publish()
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

	staged, err := Stage(uploads, data, "report.csv", "text/csv", 1)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if _, err := staged.Publish(); err == nil {
		t.Fatal("promotion succeeded though both the name and the SHA fallback were taken")
	}
	if _, err := os.Lstat(staged.tempPath); !os.IsNotExist(err) {
		t.Errorf("staging temp %q survived a failed promotion: %v", staged.tempPath, err)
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

// TestPromoteStagedAttachmentLongExtensionFitsNameMax pins the length ceiling
// on the extension side: an absurdly long post-dot pseudo-extension must not
// push either the direct name or the collision fallback past NAME_MAX, so both
// promotions land instead of failing with ENAMETOOLONG.
func TestPromoteStagedAttachmentLongExtensionFitsNameMax(t *testing.T) {
	t.Parallel()
	uploads := t.TempDir()
	longName := "photo." + strings.Repeat("x", 300)

	directStaged, err := Stage(uploads, []byte("direct bytes"), longName, "", 1)
	if err != nil {
		t.Fatalf("Stage(direct): %v", err)
	}
	direct, err := directStaged.Publish()
	if err != nil {
		t.Fatalf("promote with a long pseudo-extension: %v", err)
	}
	if got := len(filepath.Base(direct.Path)); got > 255 {
		t.Fatalf("promoted name is %d bytes, want at most NAME_MAX (255)", got)
	}

	collidingStaged, err := Stage(uploads, []byte("different colliding bytes"), longName, "", 2)
	if err != nil {
		t.Fatalf("Stage(colliding): %v", err)
	}
	colliding, err := collidingStaged.Publish()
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
		{name: "photo.png", media: "application/octet-stream", data: agenttest.PNG(t), want: "image/png"},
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
	Sweep(uploadsRoot)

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

// TestInlineImageStoredName pins the naming decision itself, including the
// degenerate names the end-to-end test does not carry.
func TestInlineImageStoredName(t *testing.T) {
	t.Parallel()
	jpeg := agenttest.JPEG(t)
	png := agenttest.PNG(t)
	cases := []struct {
		label     string
		origName  string
		mediaType string
		data      []byte
		want      string
	}{
		{label: "re-encoded name takes the encoded extension", origName: "shot.png", mediaType: "image/jpeg", data: jpeg, want: "shot.jpg"},
		{label: "agreeing extension is kept", origName: "photo.jpeg", mediaType: "image/jpeg", data: jpeg, want: "photo.jpeg"},
		{label: "name without an extension gains one", origName: "screenshot", mediaType: "image/jpeg", data: jpeg, want: "screenshot.jpg"},
		{label: "all-extension name that agrees is kept", origName: ".png", mediaType: "image/png", data: png, want: ".png"},
		{label: "all-extension name that disagrees falls back", origName: ".png", mediaType: "image/jpeg", data: jpeg, want: "attachment.jpg"},
		{label: "no name falls back", origName: "", mediaType: "image/jpeg", data: jpeg, want: "attachment.jpg"},
		{label: "undeclared type follows the bytes", origName: "shot.png", data: jpeg, want: "shot.jpg"},
		{label: "opaque bytes keep the original name", origName: "notes.bin", mediaType: "application/octet-stream", data: []byte("plain text"), want: "notes.bin"},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			if got := inlineImageStoredName(tc.origName, tc.mediaType, tc.data); got != tc.want {
				t.Errorf("inlineImageStoredName(%q, %q) = %q, want %q", tc.origName, tc.mediaType, got, tc.want)
			}
		})
	}
}

// TestManifestLine pins the model manifest line contract: a marked line pairs
// the kind and marker before the attachment's name, and the line carries the
// recorded media type, exact byte size, and path only when the session can
// promise a read of that path. Wording is copy and is not pinned.
func TestManifestLine(t *testing.T) {
	t.Parallel()
	const path = "/scratch/uploads/report.csv"
	cases := []struct {
		label     string
		kind      string
		marker    int
		name      string
		mediaType string
		size      int64
		path      string
	}{
		{label: "marked file with media type and path", kind: "file", marker: 2, name: "report.csv", mediaType: "text/csv", size: 9, path: path},
		{label: "unmarked file", kind: "file", marker: 0, name: "report.csv", mediaType: "text/csv", size: 9, path: path},
		{label: "marked file without media type", kind: "file", marker: 1, name: "notes.bin", mediaType: "", size: 7, path: path},
		{label: "marked image without path", kind: "image", marker: 3, name: "shot.png", mediaType: "image/png", size: 1234, path: ""},
		{label: "unmarked file with no media type or path", kind: "file", marker: 0, name: "plain.txt", mediaType: "", size: 0, path: ""},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			line := ManifestLine(tc.kind, tc.marker, tc.name, tc.mediaType, tc.size, tc.path)
			at := strings.Index(line, tc.name)
			if at < 0 {
				t.Fatalf("ManifestLine() = %q, want the attachment name %q", line, tc.name)
			}
			label, tail := line[:at], line[at+len(tc.name):]
			if tc.marker > 0 {
				tokens := strings.Fields(label)
				if len(tokens) < 2 || !strings.Contains(label, tc.kind) || strings.TrimSuffix(tokens[len(tokens)-1], ":") != strconv.Itoa(tc.marker) {
					t.Errorf("ManifestLine() = %q, want the %s name paired with marker %d before %q", line, tc.kind, tc.marker, tc.name)
				}
			} else if strings.TrimSpace(label) != "" {
				t.Errorf("ManifestLine() = %q, want no marker label before an unmarked attachment", line)
			}
			size := strconv.FormatInt(tc.size, 10)
			if !strings.Contains(tail, size) {
				t.Errorf("ManifestLine() = %q, want the exact byte size %s after the name", line, size)
			}
			if tc.mediaType != "" {
				if !strings.Contains(tail, tc.mediaType) {
					t.Errorf("ManifestLine() = %q, want the media type %q after the name", line, tc.mediaType)
				}
			} else if strings.Contains(tail, ",") {
				t.Errorf("ManifestLine() = %q, want no media-type separator when the media type is blank", line)
			}
			if tc.path != "" {
				if !strings.HasSuffix(line, tc.path) || !strings.Contains(tail, tc.path) {
					t.Errorf("ManifestLine() = %q, want the path %q at the end", line, tc.path)
				}
			} else if !strings.HasSuffix(strings.TrimSpace(tail), ")") {
				t.Errorf("ManifestLine() = %q, want the details to end the line when the path is blank", line)
			}
		})
	}
}

// TestAttachedFileSummary pins the one-line attachment identity used when a
// turn has no prose: trimmed non-empty names keep their input order and blank
// names are omitted.
func TestAttachedFileSummary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		label string
		files []schema.AttachedFile
		want  string
	}{
		{label: "no files", files: nil, want: ""},
		{label: "single name", files: []schema.AttachedFile{{Name: "report.csv"}}, want: "report.csv"},
		{label: "multiple names keep order", files: []schema.AttachedFile{{Name: "report.csv"}, {Name: "notes.txt"}}, want: "report.csv, notes.txt"},
		{label: "names are trimmed and blanks skipped", files: []schema.AttachedFile{{Name: "   "}, {Name: " report.csv "}, {Name: ""}, {Name: "\tnotes.txt\n"}}, want: "report.csv, notes.txt"},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			if got := AttachedFileSummary(tc.files); got != tc.want {
				t.Errorf("AttachedFileSummary(%+v) = %q, want %q", tc.files, got, tc.want)
			}
		})
	}
}
