package codemode

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

func TestWorkspaceStore_StagePromoteActiveHeadAndCopyPrefix(t *testing.T) {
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

	t.Run("CopyPrefixGenerations copies listed generations and blobs and reports ErrPrunedGeneration", func(t *testing.T) {
		t.Parallel()
		srcDir := t.TempDir()
		dstDir := t.TempDir()
		src := NewWorkspaceStore(srcDir)

		b1Payload := []byte("blob-for-g1")
		b2Payload := []byte("blob-for-g2")
		b1, _, err := src.PutBlobStream(bytes.NewReader(b1Payload), MaxBlobBytes)
		if err != nil {
			t.Fatalf("PutBlobStream b1: %v", err)
		}
		g1, err := src.StageGeneration([]byte(`{"g":1}`), []string{b1})
		if err != nil {
			t.Fatalf("StageGeneration g1: %v", err)
		}
		if err := src.PromoteHead(g1); err != nil {
			t.Fatalf("PromoteHead g1: %v", err)
		}

		b2, _, err := src.PutBlobStream(bytes.NewReader(b2Payload), MaxBlobBytes)
		if err != nil {
			t.Fatalf("PutBlobStream b2: %v", err)
		}
		g2, err := src.StageGeneration([]byte(`{"g":2}`), []string{b2})
		if err != nil {
			t.Fatalf("StageGeneration g2: %v", err)
		}
		if err := src.PromoteHead(g2); err != nil {
			t.Fatalf("PromoteHead g2: %v", err)
		}

		// Copy only g1 under concurrent callers to exercise .gc.lock.
		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range errs {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				errs[idx] = CopyPrefixGenerations(srcDir, dstDir, []string{g1})
			}(i)
		}
		wg.Wait()
		for i, cerr := range errs {
			if cerr != nil {
				t.Fatalf("concurrent CopyPrefixGenerations[%d]: %v", i, cerr)
			}
		}

		// Promote destination head to g1, then delete srcDir completely.
		dst := NewWorkspaceStore(dstDir)
		if err := dst.PromoteHead(g1); err != nil {
			t.Fatalf("dst PromoteHead g1: %v", err)
		}
		if err := os.RemoveAll(srcDir); err != nil {
			t.Fatalf("remove srcDir: %v", err)
		}

		gotGen, gotSnap, err := dst.LoadHead()
		if err != nil || gotGen != g1 || string(gotSnap) != `{"g":1}` {
			t.Fatalf("dst LoadHead after deleting srcDir = (%q, %q, %v), want (%q, g1, nil)", gotGen, gotSnap, err, g1)
		}
		gotB1, err := dst.ReadBlob(b1)
		if err != nil || !bytes.Equal(gotB1, b1Payload) {
			t.Fatalf("dst ReadBlob(b1) = (%q, %v), want %q", gotB1, err, b1Payload)
		}
		if _, err := dst.LoadGeneration(g2); !errors.Is(err, ErrGenerationNotFound) {
			t.Fatalf("dst LoadGeneration(g2) err = %v, want ErrGenerationNotFound", err)
		}

		// Copying a pruned/missing generation must return typed ErrPrunedGeneration.
		dst2 := t.TempDir()
		if err := CopyPrefixGenerations(dstDir, dst2, []string{g1, "gen_pruned_missing"}); !errors.Is(err, ErrPrunedGeneration) {
			t.Fatalf("CopyPrefixGenerations for pruned gen err = %v, want ErrPrunedGeneration", err)
		}
	})
}
