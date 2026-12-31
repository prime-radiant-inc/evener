package codemode

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
)

const (
	// WorkspaceDirName is the subdirectory under a session's work directory
	// that stores generation snapshots, head.json, and content-addressed blobs.
	WorkspaceDirName = "code_workspace"

	// MaxBlobBytes caps both a single blob stream and cumulative per-session
	// spilled blob storage (64 MiB).
	MaxBlobBytes int64 = codemodewire.MaxTotalBlobBytes

	// maxGenerationFileBytes bounds a single generations/<genID>.json file read.
	maxGenerationFileBytes int64 = codemodewire.MaxCheckpointGraphBytes * 4

	// maxHeadFileBytes bounds head.json reads.
	maxHeadFileBytes int64 = 4096
)

var (
	// ErrBlobQuotaExceeded is returned when a blob stream exceeds maxBytes or
	// the session's cumulative MaxBlobBytes quota.
	ErrBlobQuotaExceeded = errors.New("codemode: blob size or session quota exceeded")
	// ErrBlobDigestMismatch is returned when a stored blob's content does not
	// match its content-addressed SHA-256 filename.
	ErrBlobDigestMismatch = errors.New("codemode: blob sha256 digest mismatch")
	// ErrInvalidBlobHash is returned when a blob name is not a strict 64-char
	// lowercase hexadecimal SHA-256 digest.
	ErrInvalidBlobHash = errors.New("codemode: invalid blob sha256 hash")
	// ErrInvalidGenerationID is returned when a generation ID is empty or
	// contains unsafe path characters.
	ErrInvalidGenerationID = errors.New("codemode: invalid generation id")
	// ErrBlobNotFound is returned when a referenced blob does not exist.
	ErrBlobNotFound = errors.New("codemode: blob not found")
	// ErrGenerationNotFound is returned when a requested generation does not exist.
	ErrGenerationNotFound = errors.New("codemode: generation not found")
	// ErrPrunedGeneration is returned when a transcript- or head-referenced
	// generation (or one of its blobs) is missing because it was pruned.
	ErrPrunedGeneration = errors.New("codemode: referenced generation was pruned")
	// ErrSymlinkRefused is returned when a symlink is encountered inside code_workspace.
	ErrSymlinkRefused = errors.New("codemode: symlink refused in code_workspace")
	// ErrNonRegularFile is returned when a non-regular file is encountered where
	// a regular workspace file is required.
	ErrNonRegularFile = errors.New("codemode: non-regular file refused in code_workspace")
)

type generationRecord struct {
	GenID      string          `json:"gen_id"`
	BlobHashes []string        `json:"blob_hashes,omitempty"`
	Snapshot   json.RawMessage `json:"snapshot,omitempty"`
}

func (r generationRecord) snapshotBytes() []byte {
	if len(r.Snapshot) > 0 {
		return append([]byte(nil), r.Snapshot...)
	}
	return nil
}

type headRecord struct {
	GenID string `json:"gen_id"`
}

// WorkspaceStore manages generation-pinned snapshots, head.json, confined
// content-addressed blobs, and the in-memory round-local staged head for one
// session's code_workspace/.
type WorkspaceStore struct {
	root         string
	inMemory     bool
	sessionQuota int64 // package-internal override; zero uses MaxBlobBytes

	mu             sync.Mutex
	stagedGenID    string
	stagedSnapshot []byte

	// In-memory backing store (used when sessionDir == "").
	memBlobs       map[string][]byte
	memGenerations map[string]generationRecord
	memHeadGenID   string

	genSeq atomic.Uint64
}

// NewWorkspaceStore creates a WorkspaceStore rooted at
// <sessionDir>/code_workspace/. When sessionDir is empty, the store runs in
// in-memory mode while enforcing the same MaxBlobBytes cap.
func NewWorkspaceStore(sessionDir string) *WorkspaceStore {
	trimmed := strings.TrimSpace(sessionDir)
	if trimmed == "" {
		return &WorkspaceStore{
			inMemory:       true,
			memBlobs:       make(map[string][]byte),
			memGenerations: make(map[string]generationRecord),
		}
	}
	return &WorkspaceStore{
		root: filepath.Join(trimmed, WorkspaceDirName),
	}
}

// validateBlobHash validates that hash is strictly 64 lowercase hexadecimal chars.
func validateBlobHash(hash string) error {
	if len(hash) != 64 {
		return fmt.Errorf("%w: length %d", ErrInvalidBlobHash, len(hash))
	}
	for i := range len(hash) {
		c := hash[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("%w: byte %#x at %d", ErrInvalidBlobHash, c, i)
		}
	}
	return nil
}

// validateGenerationID validates that genID is a safe filename stem.
func validateGenerationID(genID string) error {
	if genID == "" || len(genID) > 128 {
		return fmt.Errorf("%w: length %d", ErrInvalidGenerationID, len(genID))
	}
	for i := range len(genID) {
		c := genID[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '-' {
			return fmt.Errorf("%w: byte %#x at %d", ErrInvalidGenerationID, c, i)
		}
	}
	return nil
}

// PutBlobStream streams r into the content-addressed blob store while computing
// the SHA-256 digest daemon-side, enforcing both maxBytes and the per-session
// cumulative MaxBlobBytes quota. On Unix, files are written via confined
// O_NOFOLLOW directory descriptors and atomically renamed into place.
func (w *WorkspaceStore) PutBlobStream(r io.Reader, maxBytes int64) (string, int64, error) {
	hash, written, _, err := w.putBlobStreamTracked(r, maxBytes)
	return hash, written, err
}

func (w *WorkspaceStore) effectiveSessionQuota() int64 {
	if w != nil && w.sessionQuota > 0 {
		return w.sessionQuota
	}
	return MaxBlobBytes
}

func (w *WorkspaceStore) putBlobStreamTracked(r io.Reader, maxBytes int64) (string, int64, bool, error) {
	if w == nil {
		return "", 0, false, errors.New("codemode: nil workspace store")
	}
	quota := w.effectiveSessionQuota()
	if maxBytes <= 0 || maxBytes > quota {
		maxBytes = quota
	}

	if w.inMemory {
		return w.putBlobStreamMemory(r, maxBytes, quota)
	}

	unlock, err := lockWorkspaceGC(w.root, true)
	if err != nil {
		return "", 0, false, err
	}
	defer unlock()

	exempt := w.activeReferencedBlobsDiskLocked()
	return confinedWriteBlobStream(w.root, r, maxBytes, quota, exempt)
}

func (w *WorkspaceStore) putBlobStreamMemory(r io.Reader, maxBytes, quota int64) (string, int64, bool, error) {
	limited := io.LimitReader(r, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return "", 0, false, err
	}
	if int64(len(data)) > maxBytes {
		return "", 0, false, ErrBlobQuotaExceeded
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])

	w.mu.Lock()
	defer w.mu.Unlock()
	if existing, ok := w.memBlobs[hash]; ok {
		return hash, int64(len(existing)), false, nil
	}
	exempt := make(map[string]struct{})
	for _, id := range []string{w.memHeadGenID, w.stagedGenID} {
		if rec, ok := w.memGenerations[id]; ok {
			for _, h := range rec.BlobHashes {
				exempt[h] = struct{}{}
			}
		}
	}
	var unreferencedBytes int64
	for h, b := range w.memBlobs {
		if _, isActive := exempt[h]; isActive {
			continue
		}
		unreferencedBytes += int64(len(b))
	}
	if unreferencedBytes+int64(len(data)) > quota {
		return "", 0, false, ErrBlobQuotaExceeded
	}
	w.memBlobs[hash] = data
	return hash, int64(len(data)), true, nil
}

// cleanupUnstagedBlobs removes newly published blob hashes from a failed cell
// checkpoint under the exclusive workspace GC lock, preserving every blob
// referenced by any staged or committed generation.
func (w *WorkspaceStore) cleanupUnstagedBlobs(hashes []string) {
	if w == nil || len(hashes) == 0 {
		return
	}
	deduped, err := validateAndDedupeBlobHashes(hashes)
	if err != nil || len(deduped) == 0 {
		return
	}

	if w.inMemory {
		w.mu.Lock()
		defer w.mu.Unlock()
		referenced := make(map[string]struct{})
		for _, rec := range w.memGenerations {
			for _, h := range rec.BlobHashes {
				referenced[h] = struct{}{}
			}
		}
		for _, h := range deduped {
			if _, used := referenced[h]; used {
				continue
			}
			delete(w.memBlobs, h)
		}
		return
	}

	unlock, err := lockWorkspaceGC(w.root, true)
	if err != nil {
		return
	}
	defer unlock()

	genFiles, err := confinedListGenerationFiles(w.root)
	if err != nil {
		return
	}
	referenced := make(map[string]struct{})
	for _, name := range genFiles {
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := confinedReadRegularFile(w.root, []string{"generations"}, name, maxGenerationFileBytes)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			// Fail safe: if we cannot read every generation file, do not unlink any blob.
			return
		}
		var rec generationRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return
		}
		for _, h := range rec.BlobHashes {
			referenced[h] = struct{}{}
		}
	}

	var toDelete []string
	for _, h := range deduped {
		if _, used := referenced[h]; !used {
			toDelete = append(toDelete, h)
		}
	}
	_ = confinedDeleteBlobs(w.root, toDelete)
}

// ReadBlob reads a content-addressed blob via confined O_NOFOLLOW open and
// verifies its SHA-256 digest before returning its bytes.
func (w *WorkspaceStore) ReadBlob(sha256Hex string) ([]byte, error) {
	if w == nil {
		return nil, errors.New("codemode: nil workspace store")
	}
	if err := validateBlobHash(sha256Hex); err != nil {
		return nil, err
	}
	if w.inMemory {
		w.mu.Lock()
		data, ok := w.memBlobs[sha256Hex]
		w.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrBlobNotFound, sha256Hex)
		}
		return verifyBlobDigest(sha256Hex, append([]byte(nil), data...))
	}

	return readBlobDisk(w.root, sha256Hex)
}

func readBlobDisk(root, sha256Hex string) ([]byte, error) {
	if err := validateBlobHash(sha256Hex); err != nil {
		return nil, err
	}
	data, err := confinedReadRegularFile(root, []string{"blobs"}, sha256Hex, MaxBlobBytes)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrBlobNotFound, sha256Hex)
		}
		return nil, err
	}
	return verifyBlobDigest(sha256Hex, data)
}

func verifyBlobDigest(expectedHex string, data []byte) ([]byte, error) {
	sum := sha256.Sum256(data)
	actualHex := hex.EncodeToString(sum[:])
	if actualHex != expectedHex {
		return nil, fmt.Errorf("%w: expected %s got %s", ErrBlobDigestMismatch, expectedHex, actualHex)
	}
	return data, nil
}

// StageGeneration verifies that every blob named in blobHashes exists, writes
// an immutable generations/<genID>.json file atomically + fsynced, and updates
// the in-memory round-local staged head WITHOUT modifying durable head.json.
// When the active generation already holds the identical snapshot bytes and
// blob hash set, StageGeneration reuses that generation ID without creating
// duplicate storage.
func (w *WorkspaceStore) StageGeneration(snapshot []byte, blobHashes []string) (string, error) {
	if w == nil {
		return "", errors.New("codemode: nil workspace store")
	}
	if len(snapshot) > 0 && !json.Valid(snapshot) {
		return "", errors.New("codemode: workspace snapshot must be valid JSON")
	}
	deduped, err := validateAndDedupeBlobHashes(blobHashes)
	if err != nil {
		return "", err
	}

	quota := w.effectiveSessionQuota()
	if w.inMemory {
		w.mu.Lock()
		defer w.mu.Unlock()
		var activeBytes int64
		for _, h := range deduped {
			data, ok := w.memBlobs[h]
			if !ok {
				return "", fmt.Errorf("%w: %s", ErrBlobNotFound, h)
			}
			activeBytes += int64(len(data))
			if activeBytes > quota {
				return "", ErrBlobQuotaExceeded
			}
		}
		activeID := w.stagedGenID
		if activeID == "" {
			activeID = w.memHeadGenID
		}
		if activeID != "" {
			if cur, ok := w.memGenerations[activeID]; ok && bytes.Equal(cur.snapshotBytes(), snapshot) && slices.Equal(cur.BlobHashes, deduped) {
				return activeID, nil
			}
		}
		genID := w.mintGenerationID()
		w.memGenerations[genID] = newGenerationRecord(genID, snapshot, deduped)
		w.stagedGenID = genID
		w.stagedSnapshot = append([]byte(nil), snapshot...)
		w.pruneInMemoryLocked(false)
		return genID, nil
	}

	unlock, err := lockWorkspaceGC(w.root, true)
	if err != nil {
		return "", err
	}
	defer unlock()

	var activeBytes int64
	for _, h := range deduped {
		ok, size, err := confinedStatBlob(w.root, h)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("%w: %s", ErrBlobNotFound, h)
		}
		activeBytes += size
		if activeBytes > quota {
			return "", ErrBlobQuotaExceeded
		}
	}

	// Reuse the active generation when the snapshot and blob set are unchanged.
	headGenID := w.readHeadGenIDDiskLocked()
	w.mu.Lock()
	activeID := w.stagedGenID
	w.mu.Unlock()
	if activeID == "" {
		activeID = headGenID
	}
	if activeID != "" {
		if curSnap, curBlobs, loadErr := w.loadGenerationWithBlobs(activeID); loadErr == nil &&
			bytes.Equal(curSnap, snapshot) && slices.Equal(curBlobs, deduped) {
			return activeID, nil
		}
	}

	genID := w.mintGenerationID()
	rec := newGenerationRecord(genID, snapshot, deduped)
	encoded, err := codemodewire.MarshalNoEscapeHTML(rec)
	if err != nil {
		return "", fmt.Errorf("codemode: marshal generation %s: %w", genID, err)
	}
	if err := confinedWriteRegularFileAtomic(w.root, []string{"generations"}, genID+".json", encoded); err != nil {
		return "", err
	}

	w.mu.Lock()
	w.stagedGenID = genID
	w.stagedSnapshot = append([]byte(nil), snapshot...)
	w.mu.Unlock()
	w.pruneDiskLocked(headGenID, genID, false)
	return genID, nil
}

// PromoteHead atomically promotes durable head.json to genID after confirming
// generations/<genID>.json exists, clears the round-local staged head, and
// reclaims superseded generations and unreferenced blobs.
func (w *WorkspaceStore) PromoteHead(genID string) error {
	if w == nil {
		return errors.New("codemode: nil workspace store")
	}
	if err := validateGenerationID(genID); err != nil {
		return err
	}

	if w.inMemory {
		w.mu.Lock()
		defer w.mu.Unlock()
		if _, ok := w.memGenerations[genID]; !ok {
			return fmt.Errorf("%w: %s", ErrGenerationNotFound, genID)
		}
		w.memHeadGenID = genID
		w.stagedGenID = ""
		w.stagedSnapshot = nil
		w.pruneInMemoryLocked(true)
		return nil
	}

	unlock, err := lockWorkspaceGCExisting(w.root, true)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s", ErrGenerationNotFound, genID)
		}
		return err
	}
	defer unlock()

	exists, err := confinedHasRegularFile(w.root, []string{"generations"}, genID+".json")
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%w: %s", ErrGenerationNotFound, genID)
	}

	encoded, err := json.Marshal(headRecord{GenID: genID})
	if err != nil {
		return fmt.Errorf("codemode: marshal head.json: %w", err)
	}
	if err := confinedWriteRegularFileAtomic(w.root, nil, "head.json", encoded); err != nil {
		return err
	}

	w.mu.Lock()
	w.stagedGenID = ""
	w.stagedSnapshot = nil
	w.mu.Unlock()
	w.pruneDiskLocked(genID, "", true)
	return nil
}

// ClearStagedHead drops the round-local staged head so ActiveHead falls back
// to durable head.json, and reclaims the discarded staged generation and its
// unreferenced blobs.
func (w *WorkspaceStore) ClearStagedHead() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.stagedGenID = ""
	w.stagedSnapshot = nil
	if w.inMemory {
		w.pruneInMemoryLocked(true)
		w.mu.Unlock()
		return
	}
	w.mu.Unlock()

	unlock, err := lockWorkspaceGCExisting(w.root, true)
	if err != nil {
		return
	}
	defer unlock()

	headGenID := w.readHeadGenIDDiskLocked()
	w.pruneDiskLocked(headGenID, "", true)
}

func (w *WorkspaceStore) readHeadGenIDDiskLocked() string {
	rawHead, err := confinedReadRegularFile(w.root, nil, "head.json", maxHeadFileBytes)
	if err != nil {
		return ""
	}
	var head headRecord
	if json.Unmarshal(rawHead, &head) != nil {
		return ""
	}
	return head.GenID
}

// activeReferencedBlobsDiskLocked returns blob hashes referenced by the
// committed durable head and/or current round-local staged generation.
// Caller holds the workspace GC lock.
func (w *WorkspaceStore) activeReferencedBlobsDiskLocked() map[string]struct{} {
	w.mu.Lock()
	stagedID := w.stagedGenID
	w.mu.Unlock()
	headID := w.readHeadGenIDDiskLocked()

	referenced := make(map[string]struct{})
	for _, id := range []string{headID, stagedID} {
		if id == "" {
			continue
		}
		_, blobs, err := w.loadGenerationWithBlobs(id)
		if err != nil {
			continue
		}
		for _, h := range blobs {
			referenced[h] = struct{}{}
		}
	}
	return referenced
}

// pruneInMemoryLocked drops superseded in-memory generations so only the
// committed head and active staged generation remain, and releases blobs no
// longer needed by surviving generations. Caller holds w.mu.
func (w *WorkspaceStore) pruneInMemoryLocked(sweepAllUnreferenced bool) {
	var evictedBlobs []string
	for id, rec := range w.memGenerations {
		if id == w.memHeadGenID || id == w.stagedGenID {
			continue
		}
		evictedBlobs = append(evictedBlobs, rec.BlobHashes...)
		delete(w.memGenerations, id)
	}
	if !sweepAllUnreferenced && len(evictedBlobs) == 0 {
		return
	}
	referenced := make(map[string]struct{})
	for _, rec := range w.memGenerations {
		for _, h := range rec.BlobHashes {
			referenced[h] = struct{}{}
		}
	}
	if sweepAllUnreferenced {
		for h := range w.memBlobs {
			if _, used := referenced[h]; !used {
				delete(w.memBlobs, h)
			}
		}
		return
	}
	for _, h := range evictedBlobs {
		if _, used := referenced[h]; !used {
			delete(w.memBlobs, h)
		}
	}
}

// pruneDiskLocked drops superseded generation files on disk so only keepGenA
// and keepGenB remain, and unlinks blobs no longer needed by them.
// Caller holds the exclusive workspace GC lock.
func (w *WorkspaceStore) pruneDiskLocked(keepGenA, keepGenB string, sweepAllUnreferenced bool) {
	genFiles, err := confinedListGenerationFiles(w.root)
	if err != nil {
		return
	}

	referenced := make(map[string]struct{})
	var staleGens []string
	var evictedBlobs []string
	sawKeepA := keepGenA == ""
	sawKeepB := keepGenB == ""

	for _, name := range genFiles {
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		isKept := (keepGenA != "" && id == keepGenA) || (keepGenB != "" && id == keepGenB)
		raw, err := confinedReadRegularFile(w.root, []string{"generations"}, name, maxGenerationFileBytes)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			// Fail safe: if any kept generation cannot be read, do not unlink blobs.
			if isKept {
				return
			}
			staleGens = append(staleGens, name)
			continue
		}
		var rec generationRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			if isKept {
				return
			}
			staleGens = append(staleGens, name)
			continue
		}
		if isKept {
			if id == keepGenA {
				sawKeepA = true
			}
			if id == keepGenB {
				sawKeepB = true
			}
			for _, h := range rec.BlobHashes {
				referenced[h] = struct{}{}
			}
			continue
		}
		staleGens = append(staleGens, name)
		evictedBlobs = append(evictedBlobs, rec.BlobHashes...)
	}

	if !sawKeepA || !sawKeepB {
		return
	}
	if len(staleGens) > 0 {
		if err := confinedDeleteGenerations(w.root, staleGens); err != nil {
			return
		}
	}

	var candidates []string
	if sweepAllUnreferenced {
		blobFiles, err := confinedListBlobFiles(w.root)
		if err != nil {
			return
		}
		for _, name := range blobFiles {
			if validateBlobHash(name) != nil {
				continue
			}
			if _, used := referenced[name]; !used {
				candidates = append(candidates, name)
			}
		}
	} else {
		seen := make(map[string]struct{}, len(evictedBlobs))
		for _, h := range evictedBlobs {
			if _, used := referenced[h]; used {
				continue
			}
			if _, dup := seen[h]; dup {
				continue
			}
			seen[h] = struct{}{}
			candidates = append(candidates, h)
		}
	}
	_ = confinedDeleteBlobs(w.root, candidates)
}

// ActiveHead returns the round-local staged head if present (for mid-batch
// worker respawn recovery), otherwise the durable head from LoadHead.
func (w *WorkspaceStore) ActiveHead() (string, []byte, error) {
	if w == nil {
		return "", nil, errors.New("codemode: nil workspace store")
	}
	w.mu.Lock()
	if w.stagedGenID != "" {
		genID := w.stagedGenID
		snap := append([]byte(nil), w.stagedSnapshot...)
		w.mu.Unlock()
		return genID, snap, nil
	}
	w.mu.Unlock()
	return w.LoadHead()
}

// loadGeneration reads the snapshot bytes for one generation ID.
func (w *WorkspaceStore) loadGeneration(genID string) ([]byte, error) {
	snap, _, err := w.loadGenerationWithBlobs(genID)
	return snap, err
}

// loadGenerationWithBlobs reads both snapshot bytes and referenced blob hashes
// for one generation ID.
func (w *WorkspaceStore) loadGenerationWithBlobs(genID string) ([]byte, []string, error) {
	if w == nil {
		return nil, nil, errors.New("codemode: nil workspace store")
	}
	if err := validateGenerationID(genID); err != nil {
		return nil, nil, err
	}
	if w.inMemory {
		w.mu.Lock()
		rec, ok := w.memGenerations[genID]
		w.mu.Unlock()
		if !ok {
			return nil, nil, fmt.Errorf("%w: %s", ErrGenerationNotFound, genID)
		}
		return rec.snapshotBytes(), append([]string(nil), rec.BlobHashes...), nil
	}

	rec, _, err := readGenerationDisk(w.root, genID)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, fmt.Errorf("%w: %s", ErrGenerationNotFound, genID)
		}
		return nil, nil, err
	}
	return rec.snapshotBytes(), append([]string(nil), rec.BlobHashes...), nil
}

func readGenerationDisk(root, genID string) (generationRecord, []byte, error) {
	var rec generationRecord
	raw, err := confinedReadRegularFile(root, []string{"generations"}, genID+".json", maxGenerationFileBytes)
	if err != nil {
		return rec, nil, err
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return rec, nil, fmt.Errorf("codemode: decode generation %s: %w", genID, err)
	}
	return rec, raw, nil
}

// GenerationHasBindings reports whether the stored generation genID carries at
// least one persisted binding or blob (as opposed to an empty initial snapshot).
// ok is false when genID cannot be loaded.
func (w *WorkspaceStore) GenerationHasBindings(genID string) (hasBindings bool, ok bool) {
	snap, blobs, err := w.loadGenerationWithBlobs(genID)
	if err != nil {
		return false, false
	}
	if len(blobs) > 0 {
		return true, true
	}
	trimmed := bytes.TrimSpace(snap)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) {
		return false, true
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &envelope); err == nil {
		if rawBindings, exists := envelope["bindings"]; exists {
			var bindings []json.RawMessage
			if err := json.Unmarshal(rawBindings, &bindings); err == nil {
				return len(bindings) > 0, true
			}
		}
	}
	return true, true
}

// LoadHead reads the durable head.json and its referenced generation snapshot.
// An absent head.json (empty workspace) returns ("", nil, nil), distinct from
// ErrPrunedGeneration when head.json names a missing generation file.
func (w *WorkspaceStore) LoadHead() (string, []byte, error) {
	if w == nil {
		return "", nil, errors.New("codemode: nil workspace store")
	}
	if w.inMemory {
		w.mu.Lock()
		genID := w.memHeadGenID
		if genID == "" {
			w.mu.Unlock()
			return "", nil, nil
		}
		rec, ok := w.memGenerations[genID]
		w.mu.Unlock()
		if !ok {
			return "", nil, fmt.Errorf("%w: %s", ErrPrunedGeneration, genID)
		}
		return genID, rec.snapshotBytes(), nil
	}

	raw, err := confinedReadRegularFile(w.root, nil, "head.json", maxHeadFileBytes)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, nil
		}
		return "", nil, err
	}
	var head headRecord
	if err := json.Unmarshal(raw, &head); err != nil {
		return "", nil, fmt.Errorf("codemode: decode head.json: %w", err)
	}
	if head.GenID == "" {
		return "", nil, nil
	}
	snap, err := w.loadGeneration(head.GenID)
	if err != nil {
		if errors.Is(err, ErrGenerationNotFound) {
			return "", nil, fmt.Errorf("%w: %s", ErrPrunedGeneration, head.GenID)
		}
		return "", nil, err
	}
	return head.GenID, snap, nil
}

// RecoverForkHead needs the parent only until the child's generation is
// complete. Never replace another head or collect earlier work on a retry.
func RecoverForkHead(srcSessionDir, dstSessionDir, genID string) error {
	if err := validateGenerationID(genID); err != nil {
		return err
	}
	root := filepath.Join(dstSessionDir, WorkspaceDirName)
	// Probe before locking the child: copying locks the parent first and
	// checks the destination again under its exclusive lock.
	exists, err := confinedHasRegularFile(root, []string{"generations"}, genID+".json")
	if err != nil {
		return err
	}
	if !exists {
		if err := copyGeneration(srcSessionDir, dstSessionDir, genID, true); err != nil {
			return err
		}
	}
	// The generation ID alone does not identify the manifest's contents.
	// Compare the immutable parent copy unless it has already been pruned.
	srcRoot := filepath.Join(srcSessionDir, WorkspaceDirName)
	expected, err := confinedReadRegularFile(srcRoot, []string{"generations"}, genID+".json", maxGenerationFileBytes)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	unlock, err := lockWorkspaceGCExisting(root, true)
	if err != nil {
		return err
	}
	defer unlock()

	raw, err := confinedReadRegularFile(root, nil, "head.json", maxHeadFileBytes)
	missing := os.IsNotExist(err)
	if !missing {
		if err != nil {
			return err
		}
		var head headRecord
		if err := json.Unmarshal(raw, &head); err != nil {
			return err
		}
		if head.GenID != genID {
			return os.ErrExist
		}
	}
	rec, actual, err := readGenerationDisk(root, genID)
	if err != nil {
		return err
	}
	if rec.GenID != genID || (expected != nil && !bytes.Equal(expected, actual)) {
		return os.ErrExist
	}
	for _, hash := range rec.BlobHashes {
		if _, err := readBlobDisk(root, hash); err != nil {
			return err
		}
	}
	if !missing {
		return nil
	}
	encoded, err := json.Marshal(headRecord{GenID: genID})
	if err != nil {
		return err
	}
	return confinedWriteRegularFileAtomic(root, nil, "head.json", encoded)
}

// CopyGeneration copies one generation and every blob it references from
// srcSessionDir/code_workspace/ into dstSessionDir/code_workspace/ under shared
// (source) and exclusive (destination) .gc.lock advisory locks. If the
// generation or any referenced blob is missing from the source, it returns a
// typed ErrPrunedGeneration error distinct from an empty workspace.
func CopyGeneration(srcSessionDir, dstSessionDir, genID string) error {
	return copyGeneration(srcSessionDir, dstSessionDir, genID, false)
}

func copyGeneration(srcSessionDir, dstSessionDir, genID string, interrupted bool) error {
	if err := validateGenerationID(genID); err != nil {
		return err
	}
	srcTrimmed := strings.TrimSpace(srcSessionDir)
	dstTrimmed := strings.TrimSpace(dstSessionDir)
	if srcTrimmed == "" || dstTrimmed == "" {
		return errors.New("codemode: copy generation requires non-empty session directories")
	}

	srcRoot := filepath.Join(srcTrimmed, WorkspaceDirName)
	dstRoot := filepath.Join(dstTrimmed, WorkspaceDirName)
	if filepath.Clean(srcRoot) == filepath.Clean(dstRoot) {
		return nil
	}

	unlockSrc, err := lockWorkspaceGC(srcRoot, false)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s", ErrPrunedGeneration, genID)
		}
		return err
	}
	defer unlockSrc()

	rec, rawGen, err := readGenerationDisk(srcRoot, genID)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s", ErrPrunedGeneration, genID)
		}
		return err
	}
	unlockDst, err := lockWorkspaceGCWithCreate(dstRoot, true, !interrupted)
	if err != nil {
		return err
	}
	defer unlockDst()

	if interrupted {
		if rec.GenID != genID {
			return os.ErrExist
		}
		rec.BlobHashes, err = missingForkBlobs(dstRoot, rec.BlobHashes)
		if err != nil {
			return err
		}
	}
	for _, hash := range rec.BlobHashes {
		blobData, err := readBlobDisk(srcRoot, hash)
		if err != nil {
			if errors.Is(err, ErrBlobNotFound) {
				return fmt.Errorf("%w: generation %s missing blob %s", ErrPrunedGeneration, genID, hash)
			}
			return err
		}
		if err := confinedWriteRegularFileAtomic(dstRoot, []string{"blobs"}, hash, blobData); err != nil {
			return err
		}
	}

	return confinedWriteRegularFileAtomic(dstRoot, []string{"generations"}, genID+".json", rawGen)
}

// Before a manifest is installed, the child may hold only a subset of the
// expected blobs and interrupted atomic writes. Validate before adding files.
func missingForkBlobs(root string, hashes []string) ([]string, error) {
	head, err := confinedHasRegularFile(root, nil, "head.json")
	if err != nil {
		return nil, err
	}
	if head {
		return nil, os.ErrExist
	}
	generations, err := confinedListGenerationFiles(root)
	if err != nil {
		return nil, err
	}
	for _, name := range generations {
		if !strings.HasPrefix(name, ".tmp-") {
			return nil, os.ErrExist
		}
	}
	blobs, err := confinedListBlobFiles(root)
	if err != nil {
		return nil, err
	}
	missing := make(map[string]bool, len(hashes))
	for _, hash := range hashes {
		missing[hash] = true
	}
	for _, hash := range blobs {
		if strings.HasPrefix(hash, ".tmp-") {
			continue
		}
		if !missing[hash] {
			return nil, os.ErrExist
		}
		if _, err := readBlobDisk(root, hash); err != nil {
			return nil, err
		}
		delete(missing, hash)
	}
	return slices.DeleteFunc(hashes, func(hash string) bool { return !missing[hash] }), nil
}

func newGenerationRecord(genID string, snapshot []byte, blobHashes []string) generationRecord {
	rec := generationRecord{
		GenID:      genID,
		BlobHashes: blobHashes,
	}
	if len(snapshot) > 0 {
		rec.Snapshot = append(json.RawMessage(nil), snapshot...)
	}
	return rec
}

func validateAndDedupeBlobHashes(hashes []string) ([]string, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(hashes))
	seen := make(map[string]struct{}, len(hashes))
	for _, h := range hashes {
		if err := validateBlobHash(h); err != nil {
			return nil, err
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	slices.Sort(out)
	return out, nil
}

func (w *WorkspaceStore) mintGenerationID() string {
	seq := w.genSeq.Add(1)
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("gen_%016x_%04d_%s", time.Now().UTC().UnixNano(), seq, hex.EncodeToString(rnd[:]))
}

func randomTempSuffix() string {
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	return hex.EncodeToString(rnd[:])
}
