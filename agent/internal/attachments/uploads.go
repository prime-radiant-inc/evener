// Package attachments stages and publishes user input under session scratch.
//
// The write is two-phase. Bytes stage into a unique 0600 ".staging-*" file
// inside uploads/, are flushed, and are then promoted by hard link to a
// sanitized name. os.Link never overwrites or follows an existing entry, so a
// planted symlink or a same-named file is refused rather than replaced; an
// existing regular file holding the same SHA-256 is reused, so retries and
// repeated pastes of identical bytes are idempotent.
package attachments

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/fsatomic"
)

// uploadsSubdir is the per-session directory, under the session's scratch
// directory, where materialized attachments live. It is the directory the
// session prompt names as $EVENER_SCRATCH_DIR/uploads/.
const uploadsSubdir = "uploads"

// stagedAttachmentPrefix names an attachment's staging file. Session IDs and
// filenames never start with a dot, so the prefix cannot collide with a
// promoted attachment, and a restore sweep recognizes exactly these entries.
const stagedAttachmentPrefix = ".staging-"

// Staged is a private temporary file awaiting publication.
type Staged struct {
	tempPath string
	original schema.AttachedFile
}

// Original describes the input before filename sanitization or publication.
func (staged Staged) Original() schema.AttachedFile {
	return staged.original
}

// Open creates uploads/ 0700 beneath scratchDir when absent,
// refuses any symlink at scratchDir or uploads/, tightens its mode through the
// opened root, and returns a directory-fd-confined os.Root for uploads/. A new
// uploads/ has its name on the disk before anything is staged in it.
func Open(scratchDir string) (*os.Root, error) {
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

// Stage writes data into a unique 0600 ".staging-*" file in
// uploadsDir, flushes it, and returns the staged descriptor. os.CreateTemp
// supplies a name with no client-controlled characters, so identical names and
// bytes from concurrent callers can never collide, and the file is durable
// before promotion can publish it. The caller owns the temp file: promotion
// removes it, and a failed staging attempt removes its own.
func Stage(uploadsDir string, data []byte, origName, mediaType string, marker int) (Staged, error) {
	f, err := os.CreateTemp(uploadsDir, stagedAttachmentPrefix+"*")
	if err != nil {
		return Staged{}, err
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
		return Staged{}, err
	}
	if _, err := f.Write(data); err != nil {
		return Staged{}, err
	}
	// The bytes must be on disk before the note naming them can be recorded:
	// a crash right after the turn is persisted would otherwise leave the
	// model holding a promised path whose bytes never landed.
	if err := f.Sync(); err != nil {
		return Staged{}, err
	}
	if err := f.Close(); err != nil {
		return Staged{}, err
	}
	remove = false
	return Staged{tempPath: tempPath, original: Describe(data, origName, mediaType, marker)}, nil
}

// Describe computes the same input metadata for staging and for replays that
// must not write the bytes again.
func Describe(data []byte, origName, mediaType string, marker int) schema.AttachedFile {
	sum := sha256.Sum256(data)
	return schema.AttachedFile{
		Name:      origName,
		MediaType: detectAttachmentMediaType(origName, mediaType, data),
		SHA:       hex.EncodeToString(sum[:]),
		Size:      int64(len(data)),
		Marker:    marker,
	}
}

// StoreImage publishes an inline image under its encoded type. The caller
// needs the sanitized name even when staging or publication fails.
func StoreImage(uploadsDir string, data []byte, origName, mediaType string) (path, name string, err error) {
	storedName := inlineImageStoredName(origName, mediaType, data)
	name = sanitizeAttachmentFilename(storedName, mediaType)
	staged, err := Stage(uploadsDir, data, storedName, mediaType, 0)
	if err != nil {
		return "", name, err
	}
	file, err := staged.Publish()
	return file.Path, name, err
}

// Publish links a staged file into its uploads directory under its
// sanitized name, reusing an identical existing file, and returns the recorded
// descriptor. The staging temp is always removed, whether promotion succeeded
// or not.
//
// When the sanitized name already holds anything that is not an identical
// regular file, promotion falls back to "<stem>-<sha8><ext>"; when that is
// taken too, it refuses rather than overwrite. The directory entry is then
// flushed so a crash cannot leave the transcript naming a path whose name
// never landed.
func (staged Staged) Publish() (schema.AttachedFile, error) {
	defer func() { _ = os.Remove(staged.tempPath) }()
	uploadsDir := filepath.Dir(staged.tempPath)
	file := staged.original
	file.Name = sanitizeAttachmentFilename(file.Name, file.MediaType)
	finalName, err := linkAttachment(uploadsDir, file.Name, staged)
	if err != nil {
		return schema.AttachedFile{}, err
	}
	if err := fsatomic.SyncDir(uploadsDir); err != nil {
		return schema.AttachedFile{}, err
	}
	file.Path = filepath.Join(uploadsDir, finalName)
	return file, nil
}

// linkAttachment publishes the staged bytes under name, or under the SHA
// fallback when name is taken by something else. It returns the filename used.
func linkAttachment(uploadsDir, name string, staged Staged) (string, error) {
	outcome, err := linkAttachmentAt(filepath.Join(uploadsDir, name), staged)
	if err != nil {
		return "", err
	}
	if outcome != attachmentNameTaken {
		return name, nil
	}
	fallback := attachmentCollisionName(name, staged.original.SHA)
	outcome, err = linkAttachmentAt(filepath.Join(uploadsDir, fallback), staged)
	if err != nil {
		return "", err
	}
	if outcome == attachmentNameTaken {
		return "", fmt.Errorf("attachment %q: both %q and %q are taken by other entries", staged.original.Name, name, fallback)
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
func linkAttachmentAt(path string, staged Staged) (attachmentLinkOutcome, error) {
	err := os.Link(staged.tempPath, path)
	if err == nil {
		return attachmentLinked, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return attachmentNameTaken, err
	}
	if match, verifyErr := attachmentFileMatches(path, staged.original.SHA, staged.original.Size); verifyErr == nil && match {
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

// Sweep removes leftover staging files strictly inside
// the opened uploadsRoot directory descriptor. A crash between staging and
// promotion leaves them behind; a promoted attachment never carries the
// staging prefix. A symlink planted under the staging prefix is unlinked
// itself, never followed.
func Sweep(uploadsRoot *os.Root) {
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

// Batch holds files in input order. Defer Discard to clean up any that never
// reach publication.
type Batch []Staged

// Discard removes only staging temps, leaving published files in place.
func (staged Batch) Discard() {
	for _, file := range staged {
		_ = os.Remove(file.tempPath)
	}
}

// Publish links the staged files into place and returns the
// recorded attachments. Promotion dedupes identical bytes, so a crash takeover
// that stages and promotes again lands on the same paths.
func (staged Batch) Publish() ([]schema.AttachedFile, error) {
	if len(staged) == 0 {
		return nil, nil
	}
	files := make([]schema.AttachedFile, 0, len(staged))
	for _, file := range staged {
		promoted, err := file.Publish()
		if err != nil {
			return nil, err
		}
		files = append(files, promoted)
	}
	return files, nil
}
