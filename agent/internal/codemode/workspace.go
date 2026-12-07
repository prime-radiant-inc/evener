package codemode

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

	// SpillThreshold is the size above which values spill to content-addressed
	// blobs instead of embedding inline in snapshots (256 KiB).
	SpillThreshold int64 = codemodewire.BlobSpillThreshold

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
	GenID       string          `json:"gen_id"`
	BlobHashes  []string        `json:"blob_hashes,omitempty"`
	Snapshot    json.RawMessage `json:"snapshot,omitempty"`
	RawSnapshot []byte          `json:"raw_snapshot,omitempty"`
}

func (r generationRecord) snapshotBytes() []byte {
	if len(r.Snapshot) > 0 {
		return append([]byte(nil), r.Snapshot...)
	}
	if len(r.RawSnapshot) > 0 {
		return append([]byte(nil), r.RawSnapshot...)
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
	root     string
	inMemory bool

	mu             sync.Mutex
	stagedGenID    string
	stagedSnapshot []byte
	stagedBlobs    []string

	// In-memory backing store (used when sessionDir == "").
	memBlobs          map[string][]byte
	memTotalBlobBytes int64
	memGenerations    map[string]generationRecord
	memHeadGenID      string

	genSeq atomic.Uint64
}

// NewWorkspaceStore creates a WorkspaceStore rooted at
// <sessionDir>/code_workspace/. When sessionDir is empty, the store runs in
// in-memory mode while enforcing the same MaxBlobBytes and SpillThreshold caps.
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

// ValidateBlobHash validates that hash is strictly 64 lowercase hexadecimal chars.
func ValidateBlobHash(hash string) error {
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

// ValidateGenerationID validates that genID is a safe filename stem.
func ValidateGenerationID(genID string) error {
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
	if w == nil {
		return "", 0, errors.New("codemode: nil workspace store")
	}
	if maxBytes <= 0 || maxBytes > MaxBlobBytes {
		maxBytes = MaxBlobBytes
	}

	if w.inMemory {
		return w.putBlobStreamMemory(r, maxBytes)
	}

	unlock, err := lockWorkspaceGC(w.root, true)
	if err != nil {
		return "", 0, err
	}
	defer unlock()

	return confinedWriteBlobStream(w.root, r, maxBytes, MaxBlobBytes)
}

func (w *WorkspaceStore) putBlobStreamMemory(r io.Reader, maxBytes int64) (string, int64, error) {
	limited := io.LimitReader(r, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return "", 0, err
	}
	if int64(len(data)) > maxBytes {
		return "", 0, ErrBlobQuotaExceeded
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])

	w.mu.Lock()
	defer w.mu.Unlock()
	if existing, ok := w.memBlobs[hash]; ok {
		return hash, int64(len(existing)), nil
	}
	if w.memTotalBlobBytes+int64(len(data)) > MaxBlobBytes {
		return "", 0, ErrBlobQuotaExceeded
	}
	w.memBlobs[hash] = data
	w.memTotalBlobBytes += int64(len(data))
	return hash, int64(len(data)), nil
}

// ReadBlob reads a content-addressed blob via confined O_NOFOLLOW open and
// verifies its SHA-256 digest before returning its bytes.
func (w *WorkspaceStore) ReadBlob(sha256Hex string) ([]byte, error) {
	if w == nil {
		return nil, errors.New("codemode: nil workspace store")
	}
	if err := ValidateBlobHash(sha256Hex); err != nil {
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

	data, err := confinedReadRegularFile(w.root, []string{"blobs"}, sha256Hex, MaxBlobBytes)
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
func (w *WorkspaceStore) StageGeneration(snapshot []byte, blobHashes []string) (string, error) {
	if w == nil {
		return "", errors.New("codemode: nil workspace store")
	}
	deduped, err := validateAndDedupeBlobHashes(blobHashes)
	if err != nil {
		return "", err
	}

	genID := w.mintGenerationID()
	rec := newGenerationRecord(genID, snapshot, deduped)

	if w.inMemory {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, h := range deduped {
			if _, ok := w.memBlobs[h]; !ok {
				return "", fmt.Errorf("%w: %s", ErrBlobNotFound, h)
			}
		}
		w.memGenerations[genID] = rec
		w.stagedGenID = genID
		w.stagedSnapshot = append([]byte(nil), snapshot...)
		w.stagedBlobs = deduped
		return genID, nil
	}

	unlock, err := lockWorkspaceGC(w.root, false)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", err
		}
		unlock, err = lockWorkspaceGC(w.root, true)
		if err != nil {
			return "", err
		}
	}
	defer unlock()

	for _, h := range deduped {
		ok, err := confinedHasRegularFile(w.root, []string{"blobs"}, h)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("%w: %s", ErrBlobNotFound, h)
		}
	}

	encoded, err := json.Marshal(rec)
	if err != nil {
		return "", fmt.Errorf("codemode: marshal generation %s: %w", genID, err)
	}
	if err := confinedWriteRegularFileAtomic(w.root, []string{"generations"}, genID+".json", encoded); err != nil {
		return "", err
	}

	w.mu.Lock()
	w.stagedGenID = genID
	w.stagedSnapshot = append([]byte(nil), snapshot...)
	w.stagedBlobs = deduped
	w.mu.Unlock()
	return genID, nil
}

// PromoteHead atomically promotes durable head.json to genID after confirming
// generations/<genID>.json exists, and clears the round-local staged head.
func (w *WorkspaceStore) PromoteHead(genID string) error {
	if w == nil {
		return errors.New("codemode: nil workspace store")
	}
	if err := ValidateGenerationID(genID); err != nil {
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
		w.stagedBlobs = nil
		return nil
	}

	unlock, err := lockWorkspaceGC(w.root, false)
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
	w.stagedBlobs = nil
	w.mu.Unlock()
	return nil
}

// ClearStagedHead drops the round-local staged head so ActiveHead falls back
// to durable head.json.
func (w *WorkspaceStore) ClearStagedHead() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.stagedGenID = ""
	w.stagedSnapshot = nil
	w.stagedBlobs = nil
	w.mu.Unlock()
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

// LoadGeneration reads the snapshot bytes for one generation ID.
func (w *WorkspaceStore) LoadGeneration(genID string) ([]byte, error) {
	snap, _, err := w.LoadGenerationWithBlobs(genID)
	return snap, err
}

// LoadGenerationWithBlobs reads both snapshot bytes and referenced blob hashes
// for one generation ID.
func (w *WorkspaceStore) LoadGenerationWithBlobs(genID string) ([]byte, []string, error) {
	if w == nil {
		return nil, nil, errors.New("codemode: nil workspace store")
	}
	if err := ValidateGenerationID(genID); err != nil {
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

	raw, err := confinedReadRegularFile(w.root, []string{"generations"}, genID+".json", maxGenerationFileBytes)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, fmt.Errorf("%w: %s", ErrGenerationNotFound, genID)
		}
		return nil, nil, err
	}
	var rec generationRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, nil, fmt.Errorf("codemode: decode generation %s: %w", genID, err)
	}
	return rec.snapshotBytes(), append([]string(nil), rec.BlobHashes...), nil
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
	snap, err := w.LoadGeneration(head.GenID)
	if err != nil {
		if errors.Is(err, ErrGenerationNotFound) {
			return "", nil, fmt.Errorf("%w: %s", ErrPrunedGeneration, head.GenID)
		}
		return "", nil, err
	}
	return head.GenID, snap, nil
}

// CopyPrefixGenerations copies every listed generation and all blobs referenced
// by those generations from srcSessionDir/code_workspace/ into
// dstSessionDir/code_workspace/ under shared (source) and exclusive
// (destination) .gc.lock advisory locks. If any listed generation or referenced
// blob is missing from the source, it returns a typed ErrPrunedGeneration error
// distinct from an empty workspace.
func CopyPrefixGenerations(srcSessionDir, dstSessionDir string, genIDs []string) error {
	if len(genIDs) == 0 {
		return nil
	}
	deduped := make([]string, 0, len(genIDs))
	seen := make(map[string]struct{}, len(genIDs))
	for _, genID := range genIDs {
		if err := ValidateGenerationID(genID); err != nil {
			return err
		}
		if _, dup := seen[genID]; dup {
			continue
		}
		seen[genID] = struct{}{}
		deduped = append(deduped, genID)
	}

	srcRoot := filepath.Join(strings.TrimSpace(srcSessionDir), WorkspaceDirName)
	dstRoot := filepath.Join(strings.TrimSpace(dstSessionDir), WorkspaceDirName)
	if filepath.Clean(srcRoot) == filepath.Clean(dstRoot) {
		return nil
	}

	unlockSrc, err := lockWorkspaceGC(srcRoot, false)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s", ErrPrunedGeneration, deduped[0])
		}
		return err
	}
	defer unlockSrc()

	unlockDst, err := lockWorkspaceGC(dstRoot, true)
	if err != nil {
		return err
	}
	defer unlockDst()

	copiedBlobs := make(map[string]struct{})
	for _, genID := range deduped {
		rawGen, err := confinedReadRegularFile(srcRoot, []string{"generations"}, genID+".json", maxGenerationFileBytes)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("%w: %s", ErrPrunedGeneration, genID)
			}
			return err
		}
		var rec generationRecord
		if err := json.Unmarshal(rawGen, &rec); err != nil {
			return fmt.Errorf("codemode: decode source generation %s: %w", genID, err)
		}

		for _, hash := range rec.BlobHashes {
			if err := ValidateBlobHash(hash); err != nil {
				return err
			}
			if _, done := copiedBlobs[hash]; done {
				continue
			}
			blobData, err := confinedReadRegularFile(srcRoot, []string{"blobs"}, hash, MaxBlobBytes)
			if err != nil {
				if os.IsNotExist(err) {
					return fmt.Errorf("%w: generation %s missing blob %s", ErrPrunedGeneration, genID, hash)
				}
				return err
			}
			if _, err := verifyBlobDigest(hash, blobData); err != nil {
				return err
			}
			if err := confinedWriteRegularFileAtomic(dstRoot, []string{"blobs"}, hash, blobData); err != nil {
				return err
			}
			copiedBlobs[hash] = struct{}{}
		}

		if err := confinedWriteRegularFileAtomic(dstRoot, []string{"generations"}, genID+".json", rawGen); err != nil {
			return err
		}
	}
	return nil
}

func newGenerationRecord(genID string, snapshot []byte, blobHashes []string) generationRecord {
	rec := generationRecord{
		GenID:      genID,
		BlobHashes: blobHashes,
	}
	if len(snapshot) > 0 {
		if json.Valid(snapshot) {
			rec.Snapshot = append(json.RawMessage(nil), snapshot...)
		} else {
			rec.RawSnapshot = append([]byte(nil), snapshot...)
		}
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
		if err := ValidateBlobHash(h); err != nil {
			return nil, err
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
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
