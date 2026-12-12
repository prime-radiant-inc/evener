package codemode

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestWorkspaceStore_DaemonHashedConfinedBlobsRejectSymlinks(t *testing.T) {
	t.Parallel()

	t.Run("daemon hashes stream and verifies digest on read", func(t *testing.T) {
		t.Parallel()
		sessionDir := t.TempDir()
		store := NewWorkspaceStore(sessionDir)

		payload := bytes.Repeat([]byte("alpha-beta-"), 1024)
		wantSum := sha256.Sum256(payload)
		wantHash := hex.EncodeToString(wantSum[:])

		gotHash, size, err := store.PutBlobStream(bytes.NewReader(payload), MaxBlobBytes)
		if err != nil {
			t.Fatalf("PutBlobStream: %v", err)
		}
		if gotHash != wantHash {
			t.Fatalf("PutBlobStream hash = %q, want %q", gotHash, wantHash)
		}
		if size != int64(len(payload)) {
			t.Fatalf("PutBlobStream size = %d, want %d", size, len(payload))
		}

		got, err := store.ReadBlob(gotHash)
		if err != nil {
			t.Fatalf("ReadBlob: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("ReadBlob bytes mismatch: got %d bytes, want %d", len(got), len(payload))
		}

		// Corrupt one byte on disk; ReadBlob must fail closed with ErrBlobDigestMismatch.
		blobPath := filepath.Join(sessionDir, WorkspaceDirName, "blobs", gotHash)
		corrupted := append([]byte(nil), payload...)
		corrupted[0] ^= 0xff
		if err := os.WriteFile(blobPath, corrupted, 0o600); err != nil {
			t.Fatalf("corrupt blob on disk: %v", err)
		}
		if _, err := store.ReadBlob(gotHash); !errors.Is(err, ErrBlobDigestMismatch) {
			t.Fatalf("ReadBlob on corrupted file err = %v, want errors.Is(ErrBlobDigestMismatch)", err)
		}
	})

	t.Run("invalid blob hash rejected", func(t *testing.T) {
		t.Parallel()
		store := NewWorkspaceStore(t.TempDir())
		for _, bad := range []string{
			"",
			"../escape",
			"0123456789abcdef",
			"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
			"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
		} {
			if _, err := store.ReadBlob(bad); !errors.Is(err, ErrInvalidBlobHash) {
				t.Errorf("ReadBlob(%q) err = %v, want ErrInvalidBlobHash", bad, err)
			}
		}
	})

	t.Run("symlink planted in blobs is refused via O_NOFOLLOW", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("unix O_NOFOLLOW symlink confinement")
		}
		sessionDir := t.TempDir()
		store := NewWorkspaceStore(sessionDir)

		outside := filepath.Join(t.TempDir(), "secret.txt")
		secretPayload := []byte("outside-secret-payload")
		if err := os.WriteFile(outside, secretPayload, 0o600); err != nil {
			t.Fatalf("write outside file: %v", err)
		}
		sum := sha256.Sum256(secretPayload)
		targetHash := hex.EncodeToString(sum[:])

		blobsDir := filepath.Join(sessionDir, WorkspaceDirName, "blobs")
		if err := os.MkdirAll(blobsDir, 0o700); err != nil {
			t.Fatalf("mkdir blobs: %v", err)
		}
		symlinkPath := filepath.Join(blobsDir, targetHash)
		if err := os.Symlink(outside, symlinkPath); err != nil {
			t.Fatalf("symlink blob: %v", err)
		}

		// ReadBlob must refuse the symlink via O_NOFOLLOW.
		if _, err := store.ReadBlob(targetHash); !errors.Is(err, ErrSymlinkRefused) {
			t.Fatalf("ReadBlob on symlinked blob err = %v, want ErrSymlinkRefused", err)
		}

		// PutBlobStream targeting the same hash must also refuse the planted symlink.
		if _, _, err := store.PutBlobStream(bytes.NewReader(secretPayload), MaxBlobBytes); !errors.Is(err, ErrSymlinkRefused) {
			t.Fatalf("PutBlobStream over symlinked blob err = %v, want ErrSymlinkRefused", err)
		}

		// A symlinked blobs/ directory itself must also be refused.
		sessionDir2 := t.TempDir()
		wsRoot2 := filepath.Join(sessionDir2, WorkspaceDirName)
		if err := os.MkdirAll(wsRoot2, 0o700); err != nil {
			t.Fatalf("mkdir wsRoot2: %v", err)
		}
		realOutsideDir := t.TempDir()
		if err := os.Symlink(realOutsideDir, filepath.Join(wsRoot2, "blobs")); err != nil {
			t.Fatalf("symlink blobs dir: %v", err)
		}
		store2 := NewWorkspaceStore(sessionDir2)
		if _, _, err := store2.PutBlobStream(bytes.NewReader([]byte("probe")), MaxBlobBytes); !errors.Is(err, ErrSymlinkRefused) {
			t.Fatalf("PutBlobStream with symlinked blobs/ dir err = %v, want ErrSymlinkRefused", err)
		}
	})

	t.Run("non-regular file in blobs refused", func(t *testing.T) {
		t.Parallel()
		sessionDir := t.TempDir()
		store := NewWorkspaceStore(sessionDir)
		sum := sha256.Sum256([]byte("dir-collision"))
		hash := hex.EncodeToString(sum[:])

		dirEntry := filepath.Join(sessionDir, WorkspaceDirName, "blobs", hash)
		if err := os.MkdirAll(dirEntry, 0o700); err != nil {
			t.Fatalf("mkdir blob dir: %v", err)
		}
		if _, err := store.ReadBlob(hash); !errors.Is(err, ErrNonRegularFile) {
			t.Fatalf("ReadBlob on directory err = %v, want ErrNonRegularFile", err)
		}
	})

	t.Run("64 MiB session quota and per-stream maxBytes enforced", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			sessionDir string
		}{
			{name: "disk", sessionDir: t.TempDir()},
			{name: "memory", sessionDir: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store := NewWorkspaceStore(tc.sessionDir)

				// Explicit per-stream cap smaller than MaxBlobBytes.
				if _, _, err := store.PutBlobStream(bytes.NewReader(make([]byte, 1025)), 1024); !errors.Is(err, ErrBlobQuotaExceeded) {
					t.Fatalf("PutBlobStream exceeding maxBytes err = %v, want ErrBlobQuotaExceeded", err)
				}

				// Cumulative 64 MiB quota: two 32 MiB distinct blobs fit (64 MiB exact),
				// any additional non-duplicate byte exceeds MaxBlobBytes.
				chunk1 := bytes.Repeat([]byte{0x11}, 32<<20)
				h1, n1, err := store.PutBlobStream(bytes.NewReader(chunk1), MaxBlobBytes)
				if err != nil {
					t.Fatalf("first 32 MiB blob failed: %v", err)
				}
				if n1 != 32<<20 {
					t.Fatalf("first blob size = %d, want %d", n1, 32<<20)
				}

				// Content-addressed duplicate of chunk1 must not consume extra quota.
				h1Dup, _, err := store.PutBlobStream(bytes.NewReader(chunk1), MaxBlobBytes)
				if err != nil {
					t.Fatalf("duplicate 32 MiB blob failed: %v", err)
				}
				if h1Dup != h1 {
					t.Fatalf("duplicate hash = %q, want %q", h1Dup, h1)
				}

				chunk2 := bytes.Repeat([]byte{0x22}, 32<<20)
				if _, _, err := store.PutBlobStream(bytes.NewReader(chunk2), MaxBlobBytes); err != nil {
					t.Fatalf("second 32 MiB blob failed: %v", err)
				}

				// Now at 64 MiB exact; 1 more distinct byte must fail with ErrBlobQuotaExceeded.
				if _, _, err := store.PutBlobStream(bytes.NewReader([]byte{0x33}), MaxBlobBytes); !errors.Is(err, ErrBlobQuotaExceeded) {
					t.Fatalf("blob past 64 MiB session quota err = %v, want ErrBlobQuotaExceeded", err)
				}
			})
		}
	})
}

func TestCopyGeneration(t *testing.T) {
	t.Parallel()

	t.Run("copies the generation and only its referenced blobs", func(t *testing.T) {
		t.Parallel()
		srcDir := t.TempDir()
		dstDir := t.TempDir()
		src := NewWorkspaceStore(srcDir)

		b1Payload := []byte("blob-for-g1")
		b1, _, err := src.PutBlobStream(bytes.NewReader(b1Payload), MaxBlobBytes)
		if err != nil {
			t.Fatalf("PutBlobStream b1: %v", err)
		}
		g1 := stageAndPromote(t, src, `{"g":1}`, []string{b1})

		b2Payload := []byte("blob-for-g2")
		b2, _, err := src.PutBlobStream(bytes.NewReader(b2Payload), MaxBlobBytes)
		if err != nil {
			t.Fatalf("PutBlobStream b2: %v", err)
		}
		// g2 stays staged: it is a live generation and blob that this copy was
		// not asked to carry.
		g2, err := src.StageGeneration([]byte(`{"g":2}`), []string{b2})
		if err != nil {
			t.Fatalf("StageGeneration g2: %v", err)
		}

		if err := CopyGeneration(srcDir, dstDir, g1); err != nil {
			t.Fatalf("CopyGeneration: %v", err)
		}

		dst := NewWorkspaceStore(dstDir)
		if err := dst.PromoteHead(g1); err != nil {
			t.Fatalf("dst PromoteHead: %v", err)
		}
		gotGen, gotSnap, err := dst.LoadHead()
		if err != nil || gotGen != g1 || string(gotSnap) != `{"g":1}` {
			t.Fatalf("dst LoadHead = (%q, %q, %v), want (%q, g1, nil)", gotGen, gotSnap, err, g1)
		}
		gotB1, err := dst.ReadBlob(b1)
		if err != nil || !bytes.Equal(gotB1, b1Payload) {
			t.Fatalf("dst ReadBlob(b1) = (%q, %v), want %q", gotB1, err, b1Payload)
		}
		if _, err := dst.ReadBlob(b2); !errors.Is(err, ErrBlobNotFound) {
			t.Fatalf("dst ReadBlob(uncopied b2) err = %v, want ErrBlobNotFound", err)
		}
		if _, err := dst.loadGeneration(g2); !errors.Is(err, ErrGenerationNotFound) {
			t.Fatalf("dst LoadGeneration(uncopied g2) err = %v, want ErrGenerationNotFound", err)
		}

		genEntries, err := os.ReadDir(filepath.Join(dstDir, WorkspaceDirName, "generations"))
		if err != nil {
			t.Fatalf("ReadDir dst generations: %v", err)
		}
		if len(genEntries) != 1 || genEntries[0].Name() != g1+".json" {
			t.Fatalf("dst generations = %v, want only %s.json", names(genEntries), g1)
		}
		blobEntries, err := os.ReadDir(filepath.Join(dstDir, WorkspaceDirName, "blobs"))
		if err != nil {
			t.Fatalf("ReadDir dst blobs: %v", err)
		}
		if len(blobEntries) != 1 || blobEntries[0].Name() != b1 {
			t.Fatalf("dst blobs = %v, want only %s", names(blobEntries), b1)
		}

		for _, path := range []string{
			filepath.Join(dstDir, WorkspaceDirName),
			filepath.Join(dstDir, WorkspaceDirName, "generations"),
			filepath.Join(dstDir, WorkspaceDirName, "blobs"),
		} {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat %s: %v", path, err)
			}
			if info.Mode().Perm() != 0o700 {
				t.Fatalf("mode of %s = %#o, want 0o700", path, info.Mode().Perm())
			}
		}
		for _, path := range []string{
			filepath.Join(dstDir, WorkspaceDirName, "generations", g1+".json"),
			filepath.Join(dstDir, WorkspaceDirName, "blobs", b1),
		} {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat %s: %v", path, err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("mode of %s = %#o, want 0o600", path, info.Mode().Perm())
			}
		}

		// The destination must be self-contained once the source is gone.
		if err := os.RemoveAll(srcDir); err != nil {
			t.Fatalf("remove srcDir: %v", err)
		}
		gotGen, gotSnap, err = dst.LoadHead()
		if err != nil || gotGen != g1 || string(gotSnap) != `{"g":1}` {
			t.Fatalf("dst LoadHead after deleting srcDir = (%q, %q, %v), want (%q, g1, nil)", gotGen, gotSnap, err, g1)
		}
		if gotB1, err := dst.ReadBlob(b1); err != nil || !bytes.Equal(gotB1, b1Payload) {
			t.Fatalf("dst ReadBlob(b1) after deleting srcDir = (%q, %v), want %q", gotB1, err, b1Payload)
		}

		if err := CopyGeneration(dstDir, dstDir, g1); err != nil {
			t.Fatalf("same-directory CopyGeneration: %v", err)
		}
	})

	t.Run("missing source generation returns ErrPrunedGeneration", func(t *testing.T) {
		t.Parallel()
		srcDir, src := newCopySource(t)
		stageAndPromote(t, src, `{"g":1}`, nil)

		dstDir := t.TempDir()
		if err := CopyGeneration(srcDir, dstDir, "gen_missing"); !errors.Is(err, ErrPrunedGeneration) {
			t.Fatalf("missing generation err = %v, want ErrPrunedGeneration", err)
		}

		emptySrcDir := t.TempDir()
		if err := CopyGeneration(emptySrcDir, dstDir, "gen_missing"); !errors.Is(err, ErrPrunedGeneration) {
			t.Fatalf("missing source workspace err = %v, want ErrPrunedGeneration", err)
		}
	})

	t.Run("missing referenced blob returns ErrPrunedGeneration", func(t *testing.T) {
		t.Parallel()
		srcDir, src := newCopySource(t)
		hash, _, err := src.PutBlobStream(bytes.NewReader([]byte("soon-missing")), MaxBlobBytes)
		if err != nil {
			t.Fatalf("PutBlobStream: %v", err)
		}
		g1 := stageAndPromote(t, src, `{"g":1}`, []string{hash})
		if err := os.Remove(filepath.Join(srcDir, WorkspaceDirName, "blobs", hash)); err != nil {
			t.Fatalf("remove blob: %v", err)
		}
		if err := CopyGeneration(srcDir, t.TempDir(), g1); !errors.Is(err, ErrPrunedGeneration) {
			t.Fatalf("missing blob err = %v, want ErrPrunedGeneration", err)
		}
	})

	t.Run("corrupt referenced blob returns ErrBlobDigestMismatch", func(t *testing.T) {
		t.Parallel()
		srcDir, src := newCopySource(t)
		payload := []byte("blob-that-will-be-corrupted")
		hash, _, err := src.PutBlobStream(bytes.NewReader(payload), MaxBlobBytes)
		if err != nil {
			t.Fatalf("PutBlobStream: %v", err)
		}
		g1 := stageAndPromote(t, src, `{"g":1}`, []string{hash})
		corrupted := append([]byte(nil), payload...)
		corrupted[0] ^= 0xff
		if err := os.WriteFile(filepath.Join(srcDir, WorkspaceDirName, "blobs", hash), corrupted, 0o600); err != nil {
			t.Fatalf("corrupt blob: %v", err)
		}
		if err := CopyGeneration(srcDir, t.TempDir(), g1); !errors.Is(err, ErrBlobDigestMismatch) {
			t.Fatalf("corrupt blob err = %v, want ErrBlobDigestMismatch", err)
		}
	})

	t.Run("rejects invalid generation and blob identifiers", func(t *testing.T) {
		t.Parallel()
		srcDir, _ := newCopySource(t)

		if err := CopyGeneration(srcDir, t.TempDir(), "../escape"); !errors.Is(err, ErrInvalidGenerationID) {
			t.Fatalf("invalid generation err = %v, want ErrInvalidGenerationID", err)
		}
		if err := CopyGeneration(srcDir, t.TempDir(), ""); !errors.Is(err, ErrInvalidGenerationID) {
			t.Fatalf("empty generation ID err = %v, want ErrInvalidGenerationID", err)
		}

		badGenID := "gen_badblob"
		badHash := strings.Repeat("z", 64)
		rec := generationRecord{GenID: badGenID, BlobHashes: []string{badHash}, Snapshot: json.RawMessage(`{}`)}
		encoded, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal generation: %v", err)
		}
		genDir := filepath.Join(srcDir, WorkspaceDirName, "generations")
		if err := os.MkdirAll(genDir, 0o700); err != nil {
			t.Fatalf("mkdir generations: %v", err)
		}
		if err := os.WriteFile(filepath.Join(genDir, badGenID+".json"), encoded, 0o600); err != nil {
			t.Fatalf("write bad generation: %v", err)
		}
		if err := CopyGeneration(srcDir, t.TempDir(), badGenID); !errors.Is(err, ErrInvalidBlobHash) {
			t.Fatalf("invalid blob hash err = %v, want ErrInvalidBlobHash", err)
		}
	})

	t.Run("concurrent copies of one generation serialize under the gc lock", func(t *testing.T) {
		t.Parallel()
		srcDir, src := newCopySource(t)
		g1 := stageAndPromote(t, src, `{"g":1}`, nil)
		dstDir := t.TempDir()

		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range errs {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				errs[idx] = CopyGeneration(srcDir, dstDir, g1)
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("concurrent CopyGeneration[%d]: %v", i, err)
			}
		}
		dst := NewWorkspaceStore(dstDir)
		if err := dst.PromoteHead(g1); err != nil {
			t.Fatalf("dst PromoteHead: %v", err)
		}
		if gotGen, _, err := dst.LoadHead(); err != nil || gotGen != g1 {
			t.Fatalf("dst LoadHead = (%q, %v), want %q", gotGen, err, g1)
		}
	})
}

func newCopySource(t *testing.T) (string, *WorkspaceStore) {
	t.Helper()
	dir := t.TempDir()
	return dir, NewWorkspaceStore(dir)
}

func stageAndPromote(t *testing.T, store *WorkspaceStore, snapshot string, blobHashes []string) string {
	t.Helper()
	genID, err := store.StageGeneration([]byte(snapshot), blobHashes)
	if err != nil {
		t.Fatalf("StageGeneration(%s): %v", snapshot, err)
	}
	if err := store.PromoteHead(genID); err != nil {
		t.Fatalf("PromoteHead(%s): %v", genID, err)
	}
	return genID
}

func names(entries []os.DirEntry) []string {
	out := make([]string, len(entries))
	for i, entry := range entries {
		out[i] = entry.Name()
	}
	return out
}

func TestWorkspaceStore_StagePromoteAndActiveHead(t *testing.T) {
	t.Parallel()

	t.Run("stage updates round-local active head without promoting durable head", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			sessionDir string
		}{
			{name: "disk", sessionDir: t.TempDir()},
			{name: "memory", sessionDir: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store := NewWorkspaceStore(tc.sessionDir)

				// Empty workspace: LoadHead returns empty, nil error (distinct from ErrPrunedGeneration).
				genID, snap, err := store.LoadHead()
				if err != nil {
					t.Fatalf("empty LoadHead err = %v, want nil", err)
				}
				if genID != "" || snap != nil {
					t.Fatalf("empty LoadHead = (%q, %q), want empty", genID, snap)
				}

				// StageGeneration rejects missing blob hashes.
				missingHash := hex.EncodeToString(make([]byte, 32))
				if _, err := store.StageGeneration([]byte(`{"x":1}`), []string{missingHash}); !errors.Is(err, ErrBlobNotFound) {
					t.Fatalf("StageGeneration with missing blob err = %v, want ErrBlobNotFound", err)
				}

				b1Hash, _, err := store.PutBlobStream(bytes.NewReader([]byte("blob-one")), MaxBlobBytes)
				if err != nil {
					t.Fatalf("PutBlobStream: %v", err)
				}
				g1, err := store.StageGeneration([]byte(`{"step":1}`), []string{b1Hash})
				if err != nil {
					t.Fatalf("StageGeneration g1: %v", err)
				}

				// Durable head is still empty; ActiveHead sees staged g1.
				durGen, durSnap, err := store.LoadHead()
				if err != nil || durGen != "" || durSnap != nil {
					t.Fatalf("LoadHead before PromoteHead = (%q, %q, %v), want empty/nil", durGen, durSnap, err)
				}
				actGen, actSnap, err := store.ActiveHead()
				if err != nil || actGen != g1 || string(actSnap) != `{"step":1}` {
					t.Fatalf("ActiveHead after StageGeneration = (%q, %q, %v), want (%q, step 1, nil)", actGen, actSnap, err, g1)
				}

				// PromoteHead commits durable head.json.
				if err := store.PromoteHead(g1); err != nil {
					t.Fatalf("PromoteHead g1: %v", err)
				}
				durGen, durSnap, err = store.LoadHead()
				if err != nil || durGen != g1 || string(durSnap) != `{"step":1}` {
					t.Fatalf("LoadHead after PromoteHead = (%q, %q, %v), want (%q, step 1, nil)", durGen, durSnap, err, g1)
				}

				// Stage g2, then ClearStagedHead -> ActiveHead reverts to durable g1.
				g2, err := store.StageGeneration([]byte(`{"step":2}`), []string{b1Hash})
				if err != nil {
					t.Fatalf("StageGeneration g2: %v", err)
				}
				actGen, _, err = store.ActiveHead()
				if err != nil || actGen != g2 {
					t.Fatalf("ActiveHead with staged g2 = (%q, %v), want %q", actGen, err, g2)
				}
				store.ClearStagedHead()
				actGen, actSnap, err = store.ActiveHead()
				if err != nil || actGen != g1 || string(actSnap) != `{"step":1}` {
					t.Fatalf("ActiveHead after ClearStagedHead = (%q, %q, %v), want (%q, step 1, nil)", actGen, actSnap, err, g1)
				}
			})
		}
	})

	t.Run("identical snapshot and blobs reuse active generation without growing storage", func(t *testing.T) {
		t.Parallel()
		for _, inMemory := range []bool{true, false} {
			name := "disk"
			if inMemory {
				name = "memory"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				sessionDir := ""
				if !inMemory {
					sessionDir = t.TempDir()
				}
				store := NewWorkspaceStore(sessionDir)

				b1, _, err := store.PutBlobStream(bytes.NewReader([]byte("dataset")), MaxBlobBytes)
				if err != nil {
					t.Fatalf("PutBlobStream: %v", err)
				}
				snap := []byte(`{"schema_version":1,"bindings":[["x",1]]}`)

				g1, err := store.StageGeneration(snap, []string{b1})
				if err != nil {
					t.Fatalf("StageGeneration 1: %v", err)
				}
				g1Dup, err := store.StageGeneration(snap, []string{b1})
				if err != nil {
					t.Fatalf("StageGeneration dup staged: %v", err)
				}
				if g1Dup != g1 {
					t.Fatalf("identical staged snapshot minted %q, want reused %q", g1Dup, g1)
				}
				if err := store.PromoteHead(g1); err != nil {
					t.Fatalf("PromoteHead: %v", err)
				}
				g1AfterPromote, err := store.StageGeneration(snap, []string{b1})
				if err != nil {
					t.Fatalf("StageGeneration dup durable: %v", err)
				}
				if g1AfterPromote != g1 {
					t.Fatalf("identical durable snapshot minted %q, want reused %q", g1AfterPromote, g1)
				}
				if !inMemory {
					entries, err := os.ReadDir(filepath.Join(sessionDir, WorkspaceDirName, "generations"))
					if err != nil {
						t.Fatalf("ReadDir generations: %v", err)
					}
					if len(entries) != 1 {
						t.Fatalf("generations dir has %d files after repeated identical reads, want 1", len(entries))
					}
				} else if len(store.memGenerations) != 1 {
					t.Fatalf("memGenerations len = %d after repeated identical reads, want 1", len(store.memGenerations))
				}

				g2, err := store.StageGeneration([]byte(`{"schema_version":1,"bindings":[["x",2]]}`), []string{b1})
				if err != nil {
					t.Fatalf("StageGeneration changed: %v", err)
				}
				if g2 == g1 {
					t.Fatalf("mutated snapshot unexpectedly reused %q", g1)
				}
			})
		}
	})

	t.Run("store prunes superseded generations and unreferenced blobs on promote and rollback", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			sessionDir string
		}{
			{name: "disk", sessionDir: t.TempDir()},
			{name: "memory", sessionDir: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store := NewWorkspaceStore(tc.sessionDir)
				inMemory := tc.sessionDir == ""

				countGenerations := func() int {
					if inMemory {
						return len(store.memGenerations)
					}
					entries, err := os.ReadDir(filepath.Join(tc.sessionDir, WorkspaceDirName, "generations"))
					if err != nil {
						t.Fatalf("ReadDir generations: %v", err)
					}
					return len(entries)
				}

				sharedBlob, _, err := store.PutBlobStream(bytes.NewReader([]byte("shared-dataset")), MaxBlobBytes)
				if err != nil {
					t.Fatalf("PutBlobStream(shared): %v", err)
				}
				var prevOnlyBlob string
				for i := range 5 {
					onlyBlob, _, err := store.PutBlobStream(bytes.NewReader([]byte{byte('a' + i), byte('0' + i)}), MaxBlobBytes)
					if err != nil {
						t.Fatalf("PutBlobStream(iter %d): %v", i, err)
					}
					snap := []byte(`{"counter":` + string(rune('0'+i)) + `}`)
					gen, err := store.StageGeneration(snap, []string{sharedBlob, onlyBlob})
					if err != nil {
						t.Fatalf("StageGeneration(iter %d): %v", i, err)
					}
					if n := countGenerations(); n > 2 {
						t.Fatalf("iter %d generations len = %d while staged, want <= 2", i, n)
					}
					if err := store.PromoteHead(gen); err != nil {
						t.Fatalf("PromoteHead(iter %d): %v", i, err)
					}
					if n := countGenerations(); n != 1 {
						t.Fatalf("iter %d generations len = %d after promote, want 1", i, n)
					}
					if prevOnlyBlob != "" {
						if _, err := store.ReadBlob(prevOnlyBlob); !errors.Is(err, ErrBlobNotFound) {
							t.Fatalf("iter %d superseded blob %s still readable (err=%v), want ErrBlobNotFound", i, prevOnlyBlob, err)
						}
					}
					if _, err := store.ReadBlob(sharedBlob); err != nil {
						t.Fatalf("iter %d shared blob missing: %v", i, err)
					}
					prevOnlyBlob = onlyBlob
				}

				// Stage a new generation with a temporary blob, then roll it back via ClearStagedHead.
				rolledBlob, _, err := store.PutBlobStream(bytes.NewReader([]byte("rolled-back-blob")), MaxBlobBytes)
				if err != nil {
					t.Fatalf("PutBlobStream(rolled): %v", err)
				}
				if _, err := store.StageGeneration([]byte(`{"counter":99}`), []string{sharedBlob, rolledBlob}); err != nil {
					t.Fatalf("StageGeneration(rolled): %v", err)
				}
				if n := countGenerations(); n != 2 {
					t.Fatalf("generations len with staged rollback candidate = %d, want 2", n)
				}
				store.ClearStagedHead()
				if n := countGenerations(); n != 1 {
					t.Fatalf("generations len after ClearStagedHead = %d, want 1", n)
				}
				if _, err := store.ReadBlob(rolledBlob); !errors.Is(err, ErrBlobNotFound) {
					t.Fatalf("rolled-back blob still readable after ClearStagedHead (err=%v), want ErrBlobNotFound", err)
				}
				if _, err := store.ReadBlob(sharedBlob); err != nil {
					t.Fatalf("committed shared blob damaged by ClearStagedHead: %v", err)
				}
				if _, err := store.ReadBlob(prevOnlyBlob); err != nil {
					t.Fatalf("committed head blob damaged by ClearStagedHead: %v", err)
				}
			})
		}
	})

	t.Run("replacing 40 MiB blob with a different 40 MiB blob succeeds within 64 MiB active quota", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			sessionDir string
		}{
			{name: "disk", sessionDir: t.TempDir()},
			{name: "memory", sessionDir: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store := NewWorkspaceStore(tc.sessionDir)
				// Scale 64 MiB -> 640 KiB so the 40 MiB -> 40 MiB sequence runs fast under -race.
				store.sessionQuota = 640 << 10

				blob1 := bytes.Repeat([]byte{0xA1}, 400<<10)
				h1, _, err := store.PutBlobStream(bytes.NewReader(blob1), MaxBlobBytes)
				if err != nil {
					t.Fatalf("PutBlobStream(blob1): %v", err)
				}
				g1, err := store.StageGeneration([]byte(`{"v":1}`), []string{h1})
				if err != nil {
					t.Fatalf("StageGeneration(g1): %v", err)
				}
				if err := store.PromoteHead(g1); err != nil {
					t.Fatalf("PromoteHead(g1): %v", err)
				}

				// Direct replacement without an intermediate reset: active set is 400 KiB <= 640 KiB,
				// while g1 stays recoverable until PromoteHead commits g2.
				blob2 := bytes.Repeat([]byte{0xB2}, 400<<10)
				h2, _, err := store.PutBlobStream(bytes.NewReader(blob2), MaxBlobBytes)
				if err != nil {
					t.Fatalf("PutBlobStream(blob2 replacement): %v", err)
				}
				if _, err := store.StageGeneration([]byte(`{"v":2}`), []string{h2}); err != nil {
					t.Fatalf("StageGeneration(g2 replacement): %v", err)
				}
				// Rollback before promote must keep g1+h1 intact and reclaim g2+h2.
				store.ClearStagedHead()
				if got, err := store.ReadBlob(h1); err != nil || len(got) != len(blob1) {
					t.Fatalf("committed h1 damaged after replacement rollback: len=%d err=%v", len(got), err)
				}
				if _, err := store.ReadBlob(h2); !errors.Is(err, ErrBlobNotFound) {
					t.Fatalf("rolled-back replacement h2 still present (err=%v), want ErrBlobNotFound", err)
				}

				// Re-stage replacement and commit it: g1+h1 must be reclaimed.
				h2, _, err = store.PutBlobStream(bytes.NewReader(blob2), MaxBlobBytes)
				if err != nil {
					t.Fatalf("PutBlobStream(blob2 commit): %v", err)
				}
				g2, err := store.StageGeneration([]byte(`{"v":2}`), []string{h2})
				if err != nil {
					t.Fatalf("StageGeneration(g2 commit): %v", err)
				}
				if err := store.PromoteHead(g2); err != nil {
					t.Fatalf("PromoteHead(g2): %v", err)
				}
				if _, err := store.ReadBlob(h1); !errors.Is(err, ErrBlobNotFound) {
					t.Fatalf("superseded h1 still present after PromoteHead(g2) (err=%v), want ErrBlobNotFound", err)
				}
				if got, err := store.ReadBlob(h2); err != nil || len(got) != len(blob2) {
					t.Fatalf("committed h2 unreadable after PromoteHead(g2): len=%d err=%v", len(got), err)
				}

				// Attempting to keep h2 (400 KiB) AND add 300 KiB (700 KiB > 640 KiB active quota) must fail.
				blobExtra := bytes.Repeat([]byte{0xC3}, 300<<10)
				hExtra, _, err := store.PutBlobStream(bytes.NewReader(blobExtra), MaxBlobBytes)
				if err != nil {
					t.Fatalf("PutBlobStream(blobExtra): %v", err)
				}
				if _, err := store.StageGeneration([]byte(`{"v":3}`), []string{h2, hExtra}); !errors.Is(err, ErrBlobQuotaExceeded) {
					t.Fatalf("StageGeneration exceeding active quota err = %v, want ErrBlobQuotaExceeded", err)
				}

				// Separately committed reset frees space for another 400 KiB replacement.
				gEmpty, err := store.StageGeneration([]byte(`{"v":"reset"}`), nil)
				if err != nil {
					t.Fatalf("StageGeneration(reset): %v", err)
				}
				if err := store.PromoteHead(gEmpty); err != nil {
					t.Fatalf("PromoteHead(reset): %v", err)
				}
				if _, err := store.ReadBlob(h2); !errors.Is(err, ErrBlobNotFound) {
					t.Fatalf("h2 still present after committed reset (err=%v), want ErrBlobNotFound", err)
				}
				blob3 := bytes.Repeat([]byte{0xD4}, 400<<10)
				h3, _, err := store.PutBlobStream(bytes.NewReader(blob3), MaxBlobBytes)
				if err != nil {
					t.Fatalf("PutBlobStream(blob3 after reset): %v", err)
				}
				g3, err := store.StageGeneration([]byte(`{"v":4}`), []string{h3})
				if err != nil {
					t.Fatalf("StageGeneration(g3 after reset): %v", err)
				}
				if err := store.PromoteHead(g3); err != nil {
					t.Fatalf("PromoteHead(g3): %v", err)
				}
			})
		}
	})
}
