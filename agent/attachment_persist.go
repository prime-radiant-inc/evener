package agent

// Durable materialization of user-input attachments into the session scratch.
// Pasted images reach the model as inline ContentImage parts, but a file that
// will not fit in context — a PDF, a CSV, a log, an oversized image — is only
// useful if its bytes exist somewhere the model can read again. Every accepted
// attachment is written under <scratchDir>/uploads/ so the model's file tools
// and shell commands reach it in every sandbox mode, and the recorded user
// message names a stable, re-readable path.
//
// The write is two-phase. Bytes stage into a unique 0600 ".staging-*" file
// inside uploads/, are flushed, and are then promoted by hard link to a
// sanitized name. os.Link never overwrites or follows an existing entry, so a
// planted symlink or a same-named file is refused rather than replaced; an
// existing regular file holding the same SHA-256 is reused, so retries and
// repeated pastes of identical bytes are idempotent.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/llm"
)

// uploadsSubdir is the per-session directory, under the session's scratch
// directory, where materialized attachments live. It is the directory the
// session prompt names as $EVENER_SCRATCH_DIR/uploads/.
const uploadsSubdir = "uploads"

// stagedAttachmentPrefix names an attachment's staging file. Session IDs and
// filenames never start with a dot, so the prefix cannot collide with a
// promoted attachment, and a restore sweep recognizes exactly these entries.
const stagedAttachmentPrefix = ".staging-"

const (
	// attachmentStemMaxBytes caps the sanitized stem. The extension is kept
	// within its own cap below, so a long page title cannot push the name past
	// the filesystem's per-component limit.
	attachmentStemMaxBytes = 120
	// attachmentCollisionSHALen is how many hex digest characters the
	// collision fallback carries: enough to separate distinct content, short
	// enough to stay readable.
	attachmentCollisionSHALen = 8
	// attachmentExtMaxBytes caps the sanitized extension, so a stem at its own
	// cap plus the collision suffix plus the extension still fits the
	// filesystem's per-component limit (NAME_MAX, 255).
	attachmentExtMaxBytes = 255 - attachmentStemMaxBytes - (1 + attachmentCollisionSHALen)
	// attachmentFallbackName is the stem an empty or unusable original name
	// degrades to, with a media-typed extension when one is known.
	attachmentFallbackName = "attachment"
)

// stagedAttachmentFile is one staged attachment awaiting promotion. TempPath
// names the unique staging file; the rest is the metadata promotion records.
type stagedAttachmentFile struct {
	TempPath  string
	OrigName  string
	MediaType string
	SHA       string
	Size      int64
	Marker    int
}

// persistInputImages materializes each image's bytes under the session
// scratch's uploads directory and returns copies of the attachments carrying
// their on-disk Path. Sessions without a state directory (library/test shape)
// get their input back untouched, and a write failure degrades the same way:
// the image still rides the turn inline and its Path stays empty, so nothing
// is announced that a reader could not fetch. Each failure is reported as a
// warning on the general channel — firing the Notification hook like every
// other session file I/O failure — instead of failing the turn. A stored path
// the session's own file tools cannot read also stays unannounced: the file is
// still written for unrestricted readers, but the note promising a read_file
// must only name a path the model can actually fetch.
func (s *Session) persistInputImages(images []ImageAttachment) []ImageAttachment {
	if s == nil || len(images) == 0 || s.stateDir == "" {
		return images
	}
	out := slices.Clone(images)
	// The note promises read_file; a session whose registry does not carry the
	// tool (role toolsets are plugin-configurable) must not hear that promise.
	// The stored bytes are for later readers regardless.
	announceStoredPath := s.reg.Get("read_file") != nil
	uploadsDir, createdScratch, err := s.ensureUploadsDir()
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("persist input attachments: %v", err)})
		return out
	}
	if createdScratch {
		// The session metadata that names the scratch must land before a turn
		// references a path inside it. A failed save degrades like a failed
		// write: the image still rides the turn inline, with a warning.
		if saveErr := s.saveMeta(); saveErr != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("persist session scratch: %v", saveErr)})
			return out
		}
	}
	for i := range out {
		if out[i].Path != "" {
			continue // already persisted by an earlier build of the same input
		}
		storedName := inlineImageStoredName(out[i].Name, out[i].MediaType, out[i].Data)
		name := sanitizeAttachmentFilename(storedName, out[i].MediaType)
		staged, err := stageAttachmentBytes(uploadsDir, out[i].Data, storedName, out[i].MediaType, 0)
		if err != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("persist input attachment %q: %v", name, err)})
			continue
		}
		file, err := promoteStagedAttachment(uploadsDir, staged)
		if err != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("persist input attachment %q: %v", name, err)})
			continue
		}
		if !announceStoredPath || !s.fileToolsCanRead(file.Path) {
			continue
		}
		out[i].Path = file.Path
	}
	return out
}

// ensureUploadsDir returns the session's uploads directory, provisioning the
// session scratch first when needed, and reports whether this call provisioned
// the scratch. It creates uploads/ 0700 and verifies the leaf is a real
// directory: MkdirAll's Stat follows a symlink planted there, so without the
// check a link would succeed and be written through.
//
// The directory's first use in this session sweeps leftover staging files: the
// tree can have been reopened after a crash. The sweep runs under
// uploadsInitMu and completes before any caller receives the directory, so a
// file another caller staged in that window is never mistaken for a leftover.
func (s *Session) ensureUploadsDir() (uploadsDir string, createdScratch bool, err error) {
	le, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return "", false, errors.New("attachment materialization requires a local execution environment")
	}
	scratch, created, err := le.EnsureSessionScratch()
	if err != nil {
		return "", false, err
	}
	if scratch == "" {
		return "", false, errors.New("attachment materialization requires a session scratch directory")
	}
	uploads := filepath.Join(scratch, uploadsSubdir)
	s.uploadsInitMu.Lock()
	defer s.uploadsInitMu.Unlock()
	uploadsRoot, err := openPrivateUploadsRoot(scratch)
	if err != nil {
		return "", created, err
	}
	defer func() { _ = uploadsRoot.Close() }()
	if !s.uploadsSweepDone {
		s.uploadsSweepDone = true
		if s.uploadsSweepHook != nil {
			s.uploadsSweepHook()
		}
		sweepStagedAttachmentTemps(uploadsRoot)
	}
	return uploads, created, nil
}

// openPrivateUploadsRoot creates uploads/ 0700 beneath scratchDir when absent,
// refuses any symlink at scratchDir or uploads/, tightens its mode through the
// opened root, and returns a directory-fd-confined os.Root for uploads/. A new
// uploads/ has its name on the disk before anything is staged in it.
func openPrivateUploadsRoot(scratchDir string) (*os.Root, error) {
	scratchInfo, err := os.Lstat(scratchDir)
	if err != nil {
		return nil, err
	}
	if !scratchInfo.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", scratchDir)
	}
	scratchRoot, err := os.OpenRoot(scratchDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = scratchRoot.Close() }()
	info, err := scratchRoot.Lstat(uploadsSubdir)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := fsatomic.MkdirAllFS(scratchRoot, uploadsSubdir, 0o700); mkErr != nil {
			return nil, mkErr
		}
		info, err = scratchRoot.Lstat(uploadsSubdir)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", filepath.Join(scratchDir, uploadsSubdir))
	}
	uploadsRoot, err := scratchRoot.OpenRoot(uploadsSubdir)
	if err != nil {
		return nil, err
	}
	if err := verifySameDirInRoot(scratchRoot, uploadsSubdir, uploadsRoot); err != nil {
		_ = uploadsRoot.Close()
		return nil, err
	}
	if err := uploadsRoot.Chmod(".", 0o700); err != nil {
		_ = uploadsRoot.Close()
		return nil, err
	}
	return uploadsRoot, nil
}

func verifySameDirInRoot(parentRoot *os.Root, name string, childRoot *os.Root) error {
	lstatInfo, err := parentRoot.Lstat(name)
	if err != nil {
		return err
	}
	if !lstatInfo.IsDir() {
		return fmt.Errorf("%q is not a directory", name)
	}
	openInfo, err := childRoot.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(lstatInfo, openInfo) {
		return fmt.Errorf("%q changed during open", name)
	}
	return nil
}

// stageAttachmentBytes writes data into a unique 0600 ".staging-*" file in
// uploadsDir, flushes it, and returns the staged descriptor. os.CreateTemp
// supplies a name with no client-controlled characters, so identical names and
// bytes from concurrent callers can never collide, and the file is durable
// before promotion can publish it. The caller owns the temp file: promotion
// removes it, and a failed staging attempt removes its own.
func stageAttachmentBytes(uploadsDir string, data []byte, origName, mediaType string, marker int) (stagedAttachmentFile, error) {
	f, err := os.CreateTemp(uploadsDir, stagedAttachmentPrefix+"*")
	if err != nil {
		return stagedAttachmentFile{}, err
	}
	tempPath := f.Name()
	remove := true
	defer func() {
		if remove {
			_ = f.Close()
			_ = os.Remove(tempPath)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return stagedAttachmentFile{}, err
	}
	if _, err := f.Write(data); err != nil {
		return stagedAttachmentFile{}, err
	}
	// The bytes must be on disk before the note naming them can be recorded:
	// a crash right after the turn is persisted would otherwise leave the
	// model holding a promised path whose bytes never landed.
	if err := f.Sync(); err != nil {
		return stagedAttachmentFile{}, err
	}
	if err := f.Close(); err != nil {
		return stagedAttachmentFile{}, err
	}
	remove = false
	sum := sha256.Sum256(data)
	return stagedAttachmentFile{
		TempPath:  tempPath,
		OrigName:  origName,
		MediaType: detectAttachmentMediaType(origName, mediaType, data),
		SHA:       hex.EncodeToString(sum[:]),
		Size:      int64(len(data)),
		Marker:    marker,
	}, nil
}

// promoteStagedAttachment links a staged file into uploadsDir under its
// sanitized name, reusing an identical existing file, and returns the recorded
// descriptor. The staging temp is always removed, whether promotion succeeded
// or not.
//
// When the sanitized name already holds anything that is not an identical
// regular file, promotion falls back to "<stem>-<sha8><ext>"; when that is
// taken too, it refuses rather than overwrite. The directory entry is then
// flushed so a crash cannot leave the transcript naming a path whose name
// never landed.
func promoteStagedAttachment(uploadsDir string, staged stagedAttachmentFile) (schema.AttachedFile, error) {
	defer func() { _ = os.Remove(staged.TempPath) }()
	name := sanitizeAttachmentFilename(staged.OrigName, staged.MediaType)
	finalName, err := linkAttachment(uploadsDir, name, staged)
	if err != nil {
		return schema.AttachedFile{}, err
	}
	if err := fsatomic.SyncDir(uploadsDir); err != nil {
		return schema.AttachedFile{}, err
	}
	return schema.AttachedFile{
		Name:      name,
		MediaType: staged.MediaType,
		Size:      staged.Size,
		SHA:       staged.SHA,
		Path:      filepath.Join(uploadsDir, finalName),
		Marker:    staged.Marker,
	}, nil
}

// linkAttachment publishes the staged bytes under name, or under the SHA
// fallback when name is taken by something else. It returns the filename used.
func linkAttachment(uploadsDir, name string, staged stagedAttachmentFile) (string, error) {
	outcome, err := linkAttachmentAt(filepath.Join(uploadsDir, name), staged)
	if err != nil {
		return "", err
	}
	if outcome != attachmentNameTaken {
		return name, nil
	}
	fallback := attachmentCollisionName(name, staged.SHA)
	outcome, err = linkAttachmentAt(filepath.Join(uploadsDir, fallback), staged)
	if err != nil {
		return "", err
	}
	if outcome == attachmentNameTaken {
		return "", fmt.Errorf("attachment %q: both %q and %q are taken by other entries", staged.OrigName, name, fallback)
	}
	return fallback, nil
}

// attachmentLinkOutcome is what a hard-link attempt found at its target.
type attachmentLinkOutcome int

const (
	// attachmentLinked means the staging file was linked into place.
	attachmentLinked attachmentLinkOutcome = iota
	// attachmentDeduped means the target already held an identical regular
	// file, so the existing entry is reused and the staging file is dropped.
	attachmentDeduped
	// attachmentNameTaken means the target holds something else: a different
	// regular file, a symlink, or another non-regular entry.
	attachmentNameTaken
)

// linkAttachmentAt makes one hard-link attempt. os.Link is atomic against the
// directory entry and never overwrites or follows an existing one, so a
// planted symlink is refused with EEXIST and left untouched. An EEXIST target
// is validated through the no-follow open: only a regular file whose digest
// and size match is a dedupe hit.
func linkAttachmentAt(path string, staged stagedAttachmentFile) (attachmentLinkOutcome, error) {
	err := os.Link(staged.TempPath, path)
	if err == nil {
		return attachmentLinked, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return attachmentNameTaken, err
	}
	if match, verifyErr := attachmentFileMatches(path, staged.SHA, staged.Size); verifyErr == nil && match {
		return attachmentDeduped, nil
	}
	return attachmentNameTaken, nil
}

// attachmentFileMatches reports whether path is a regular file (never a
// symlink or other non-regular entry) whose size and SHA-256 equal want. The
// entry is opened once through the no-follow guard, so nothing can be swapped
// between the check and the read.
func attachmentFileMatches(path, wantSHA string, wantSize int64) (bool, error) {
	f, err := execenv.OpenRegularNoFollow(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }() // read-only handle; close error is immaterial
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if info.Size() != wantSize {
		return false, nil
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(digest.Sum(nil)) == wantSHA, nil
}

// attachmentCollisionName returns "<stem>-<sha8><ext>", preserving the
// attachment's extension (including a compound archive suffix).
func attachmentCollisionName(name, sha string) string {
	short := sha
	if len(short) > attachmentCollisionSHALen {
		short = short[:attachmentCollisionSHALen]
	}
	stem, ext := splitAttachmentExtension(name)
	return stem + "-" + short + ext
}

// sweepStagedAttachmentTemps removes leftover staging files strictly inside
// the opened uploadsRoot directory descriptor. A crash between staging and
// promotion leaves them behind; a promoted attachment never carries the
// staging prefix. A symlink planted under the staging prefix is unlinked
// itself, never followed.
func sweepStagedAttachmentTemps(uploadsRoot *os.Root) {
	dir, err := uploadsRoot.Open(".")
	if err != nil {
		return
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), stagedAttachmentPrefix) {
			continue
		}
		_ = uploadsRoot.Remove(entry.Name())
	}
}

// inlineImageStoredName returns the filename an inline image is materialized
// under. The browser composer downsizes and re-encodes an oversized image
// before sending it, so the attachment's bytes and media type are
// authoritative while its name may still carry the type it was read from
// ("shot.png" for bytes now encoded as image/jpeg). The stored extension
// follows the encoded type, because a download's filename and Content-Type are
// derived from that extension. A name whose extension already names the same
// type is kept verbatim, and an omitted media type falls back to the bytes'
// own image type rather than to the stale extension. Generic file attachments
// never reach this: their bytes are not re-encoded, so they keep their original
// name and extension.
func inlineImageStoredName(origName, mediaType string, data []byte) string {
	want := attachmentParsedMediaType(mediaType)
	if want == "" || want == "application/octet-stream" {
		// Nothing declared that storage can key on: the bytes are the only
		// authority left, and extension-first detection would pin the stale
		// name's type instead of theirs.
		want = sniffedImageMediaType(data)
		if want == "" {
			return origName
		}
	}
	stem, ext := splitAttachmentExtension(attachmentBaseName(origName))
	if ext == "" && strings.HasPrefix(stem, ".") {
		// splitAttachmentExtension folds an all-extension name (".png") into
		// the stem; it still names the stored type and nothing else.
		stem, ext = "", stem
	}
	if ext != "" && llm.InferMimeTypeFromPath(ext) == want {
		return origName
	}
	wantExt := attachmentExtensionForMediaType(want)
	if wantExt == "" {
		return origName
	}
	if stem == "" {
		return attachmentFallbackName + wantExt
	}
	return stem + wantExt
}

// sniffedImageMediaType returns the media type the image bytes themselves
// name, or "" when the bytes do not carry a recognizable image magic number.
func sniffedImageMediaType(data []byte) string {
	media, _, err := mime.ParseMediaType(http.DetectContentType(data))
	if err != nil || !llm.IsImageMediaType(media) {
		return ""
	}
	return media
}

// attachmentParsedMediaType normalizes a declared media type to its bare,
// lower-cased type, dropping parameters; it returns "" when the value is empty
// or unparseable.
func attachmentParsedMediaType(mediaType string) string {
	media, _, err := mime.ParseMediaType(strings.ToLower(strings.TrimSpace(mediaType)))
	if err != nil {
		return ""
	}
	return media
}

// attachmentBaseName strips both path separators and returns the final
// element, so a client-supplied name never reaches the filesystem with a
// directory component.
func attachmentBaseName(origName string) string {
	return filepath.Base(strings.ReplaceAll(origName, `\`, "/"))
}

// sanitizeAttachmentFilename derives the stored filename for an attachment:
// the original basename — both separators stripped — restricted to
// filesystem-safe ASCII, capped in length, plus the extension the original
// name carried. A name with nothing usable falls back to "attachment" with a
// media-typed extension when one is known. The result never names a parent
// directory, never begins with a dot (so a planted ".staging-*" cannot be
// impersonated), and never ends in a bare dot or underscore.
func sanitizeAttachmentFilename(origName, mediaType string) string {
	stem, ext := splitAttachmentExtension(attachmentBaseName(origName))
	stem = sanitizeAttachmentComponent(stem)
	ext = sanitizeAttachmentExtension(ext)
	if stem == "" {
		stem = attachmentFallbackName
		if ext == "" {
			ext = attachmentExtensionForMediaType(mediaType)
		}
	}
	return truncateAttachmentStem(stem) + ext
}

// splitAttachmentExtension separates a filename's stem from its extension,
// keeping the compound archive suffixes a single filepath.Ext would split.
func splitAttachmentExtension(base string) (stem, ext string) {
	lower := strings.ToLower(base)
	for _, compound := range []string{".tar.gz", ".tar.bz2", ".tar.xz", ".tar.zst"} {
		if strings.HasSuffix(lower, compound) {
			cut := len(base) - len(compound)
			return base[:cut], base[cut:]
		}
	}
	ext = filepath.Ext(base)
	stem = strings.TrimSuffix(base, ext)
	if stem == "" {
		// A name that is all extension (".bashrc") keeps the whole name as its
		// stem so the result is a usable name rather than a bare dot.
		stem, ext = base, ""
	}
	return stem, ext
}

// sanitizeAttachmentComponent restricts s to filesystem-safe ASCII, replacing
// every other rune with "_", and trims the leading/trailing dots and
// underscores that would produce a hidden or empty name. Every emitted rune is
// one ASCII byte, so the cap is byte-accurate.
func sanitizeAttachmentComponent(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return strings.Trim(b.String(), "._")
}

// sanitizeAttachmentExtension keeps an extension's leading dot and restricts
// its body the same way as a stem, dropping the dot when nothing is left. The
// body is capped so a long pseudo-extension cannot push a promoted name past
// NAME_MAX; compound extensions like .tar.gz are well inside the cap.
func sanitizeAttachmentExtension(ext string) string {
	if !strings.HasPrefix(ext, ".") {
		return ""
	}
	body := sanitizeAttachmentComponent(strings.TrimPrefix(ext, "."))
	if len(body) > attachmentExtMaxBytes-1 {
		body = strings.TrimRight(body[:attachmentExtMaxBytes-1], "._")
	}
	if body == "" {
		return ""
	}
	return "." + body
}

// truncateAttachmentStem caps a sanitized stem at attachmentStemMaxBytes,
// trimming a trailing partial rune and the punctuation that would otherwise
// dangle before the extension.
func truncateAttachmentStem(stem string) string {
	if len(stem) <= attachmentStemMaxBytes {
		return stem
	}
	stem = stem[:attachmentStemMaxBytes]
	for !utf8.ValidString(stem) {
		stem = stem[:len(stem)-1]
	}
	return strings.TrimRight(stem, "._")
}

// attachmentExtensionForMediaType maps a MIME type to its canonical extension
// for a stored filename, or "" when the platform's MIME table knows none. The
// common image spellings are pinned because the platform table lists several
// for JPEG (".jfif", ".jpe", ".jpeg", ".jpg") and its first entry is not the
// name a person expects.
var canonicalAttachmentExtensions = map[string]string{
	"image/jpeg": ".jpg",
	"image/png":  ".png",
	"image/gif":  ".gif",
	"image/webp": ".webp",
}

func attachmentExtensionForMediaType(mediaType string) string {
	trimmed := strings.ToLower(strings.TrimSpace(mediaType))
	if trimmed == "" {
		return ""
	}
	if ext, ok := canonicalAttachmentExtensions[trimmed]; ok {
		return ext
	}
	exts, err := mime.ExtensionsByType(trimmed)
	if err != nil {
		return ""
	}
	for _, ext := range exts {
		if sanitized := sanitizeAttachmentExtension(ext); sanitized != "" {
			return sanitized
		}
	}
	return ""
}

// detectAttachmentMediaType fills in a best-effort MIME type when the caller
// supplied none: the original name's extension first, then the bytes' own
// sniffed type (http.DetectContentType reads at most the first 512 bytes), and
// application/octet-stream for opaque binaries.
func detectAttachmentMediaType(origName, mediaType string, data []byte) string {
	trimmed := strings.ToLower(strings.TrimSpace(mediaType))
	if trimmed != "" && trimmed != "application/octet-stream" {
		return trimmed
	}
	base := attachmentBaseName(origName)
	if ext := filepath.Ext(base); ext != "" {
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			return byExt
		}
	}
	if len(data) > 0 {
		return http.DetectContentType(data)
	}
	return "application/octet-stream"
}

// fileToolsCanRead reports whether the session's in-process file tools — the
// layer read_file runs under — may read path, so the attachment note only
// promises what a tool call can fetch. An unconfined session (no sandbox
// policy, or an environment other than the local one) reads with plain os.
//
// The resolved policy alone does not know the session scratch, which is
// provisioned after resolution; folding it in with WithSessionScratch is what
// makes a path under $EVENER_SCRATCH_DIR/uploads/ readable in restricted and
// read-only sandboxes, as LocalExecutionEnvironment.sandbox() does for the live
// file-tool layer. That layer also grants the session temp directory, which
// holds no uploads and is left out here. persistInputImages always runs without s.mu held,
// so taking the lock here via currentEnv is safe.
func (s *Session) fileToolsCanRead(path string) bool {
	le, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok || le.Sandbox == nil {
		return true
	}
	policy := *le.Sandbox
	if scratch := le.SessionScratchDir(); scratch != "" {
		policy = policy.WithSessionScratch(scratch)
	}
	return policy.FileToolCanRead(path)
}
