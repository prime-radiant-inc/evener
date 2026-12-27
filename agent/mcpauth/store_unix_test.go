//go:build unix

package mcpauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testwait"
)

type fakeOwnerFileInfo struct {
	name string
	size int64
	mode os.FileMode
	uid  uint32
}

func (f fakeOwnerFileInfo) Name() string       { return f.name }
func (f fakeOwnerFileInfo) Size() int64        { return f.size }
func (f fakeOwnerFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeOwnerFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeOwnerFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeOwnerFileInfo) Sys() any           { return &syscall.Stat_t{Uid: f.uid} }

func runBoundedNoHang(t *testing.T, label string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	testwait.Receive(t, label+" to fail immediately", done)
}

func TestStore_LockAndGenerationHardening(t *testing.T) {
	t.Parallel()

	t.Run("AcquireTokenLock and TryTokenLock reject symlink and loose-mode lock files", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		_, lockPath := store.tokenLockPath(storeTestIssuer, storeTestEndpoint)

		outside := filepath.Join(t.TempDir(), "outside.lock")
		if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
			t.Fatalf("WriteFile outside: %v", err)
		}
		if err := os.Symlink(outside, lockPath); err != nil {
			t.Fatalf("Symlink lockPath: %v", err)
		}
		if lock, err := store.AcquireTokenLock(context.Background(), storeTestIssuer, storeTestEndpoint); err == nil {
			lock.Unlock()
			t.Fatal("AcquireTokenLock followed a symlink lock file")
		}
		if lock, acquired, err := store.TryTokenLock(storeTestIssuer, storeTestEndpoint); err == nil || acquired {
			if lock != nil {
				lock.Unlock()
			}
			t.Fatalf("TryTokenLock followed a symlink lock file: acquired=%v err=%v", acquired, err)
		}
		if err := os.Remove(lockPath); err != nil {
			t.Fatalf("Remove symlink lockPath: %v", err)
		}

		if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
			t.Fatalf("WriteFile loose lock: %v", err)
		}
		if err := os.Chmod(lockPath, 0o644); err != nil {
			t.Fatalf("Chmod loose lock: %v", err)
		}
		assertStoreTestPerm(t, lockPath, 0o644)
		if lock, err := store.AcquireTokenLock(context.Background(), storeTestIssuer, storeTestEndpoint); err == nil {
			lock.Unlock()
			t.Fatal("AcquireTokenLock accepted a mode 0644 lock file")
		}
		if lock, acquired, err := store.TryTokenLock(storeTestIssuer, storeTestEndpoint); err == nil || acquired {
			if lock != nil {
				lock.Unlock()
			}
			t.Fatalf("TryTokenLock accepted a mode 0644 lock file: acquired=%v err=%v", acquired, err)
		}

		// OpenStore must also reject pre-existing unsafe entries inside locks/.
		if _, err := OpenStore(root); err == nil {
			t.Fatal("OpenStore accepted a pre-existing mode 0644 file in locks/")
		}
		if err := os.Remove(lockPath); err != nil {
			t.Fatalf("Remove loose lock: %v", err)
		}
		if err := os.Symlink(outside, lockPath); err != nil {
			t.Fatalf("Symlink lockPath for OpenStore: %v", err)
		}
		if _, err := OpenStore(root); err == nil {
			t.Fatal("OpenStore accepted a pre-existing symlink in locks/")
		}
	})

	t.Run("challenge generation rejects symlink, loose mode, and oversized files", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		genPath := store.challengeGenPathForKey(EndpointKey(storeTestEndpoint))

		outside := filepath.Join(t.TempDir(), "outside.gen")
		if err := os.WriteFile(outside, []byte("42"), 0o600); err != nil {
			t.Fatalf("WriteFile outside gen: %v", err)
		}
		if err := os.Symlink(outside, genPath); err != nil {
			t.Fatalf("Symlink genPath: %v", err)
		}
		if gen, err := store.challengeClearGeneration(context.Background(), storeTestEndpoint); err == nil || !gen.unusable {
			t.Fatalf("challengeClearGeneration accepted symlink gen file: gen=%+v err=%v", gen, err)
		}
		if err := os.Remove(genPath); err != nil {
			t.Fatalf("Remove symlink genPath: %v", err)
		}

		if err := os.WriteFile(genPath, []byte("42"), 0o600); err != nil {
			t.Fatalf("WriteFile loose gen: %v", err)
		}
		if err := os.Chmod(genPath, 0o644); err != nil {
			t.Fatalf("Chmod loose gen: %v", err)
		}
		assertStoreTestPerm(t, genPath, 0o644)
		if gen, err := store.challengeClearGeneration(context.Background(), storeTestEndpoint); err == nil || !gen.unusable {
			t.Fatalf("challengeClearGeneration accepted mode 0644 gen file: gen=%+v err=%v", gen, err)
		}
		if _, err := readGenerationFile(genPath); !isUnsafeStoreFileError(err) {
			t.Fatalf("readGenerationFile(0644) err = %v, want unsafeStoreFileError", err)
		}
		assertStoreTestPerm(t, genPath, 0o644)

		oversized := strings.Repeat(" ", 200) + "42"
		if err := os.Chmod(genPath, 0o600); err != nil {
			t.Fatalf("Chmod genPath: %v", err)
		}
		if err := os.WriteFile(genPath, []byte(oversized), 0o600); err != nil {
			t.Fatalf("WriteFile oversized gen: %v", err)
		}
		if val, err := readGenerationFile(genPath); err == nil || isUnsafeStoreFileError(err) || val == 42 {
			t.Fatalf("readGenerationFile(oversized) = (%d, %v), want recoverable non-unsafe error without parsing 42", val, err)
		}
		gen, err := store.challengeClearGeneration(context.Background(), storeTestEndpoint)
		if err != nil || gen.unusable || gen.endpoint == 0 || gen.endpoint == 42 {
			t.Fatalf("challengeClearGeneration(oversized) = (%+v, %v), want self-healed fresh generation != 0 and != 42", gen, err)
		}
		if info, statErr := os.Stat(genPath); statErr != nil || info.Mode().Perm() != 0o600 || info.Size() > maxGenerationFileBytes {
			t.Fatalf("repaired gen file stat = (%v, %v), want bounded 0600 file", info, statErr)
		}
	})

	t.Run("readRecordFile rejects oversized record files without leaking contents", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		rec := storeTestTokenRecord(storeTestIssuer, storeTestEndpoint)
		const secretMarker = "oversized-record-secret-marker"
		rec.AccessToken = secretMarker
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		padded := append(bytes.Repeat([]byte(" "), (1<<20)+64), raw...)
		tokenPath := storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint)
		writeStoreTestRawBytes(t, tokenPath, padded)

		_, found, loadErr := store.LoadToken(storeTestIssuer, storeTestEndpoint)
		if loadErr == nil || found {
			t.Fatalf("LoadToken accepted oversized record file: found=%v err=%v", found, loadErr)
		}
		if strings.Contains(loadErr.Error(), secretMarker) {
			t.Fatalf("oversized record error leaked token contents: %v", loadErr)
		}
	})

	t.Run("FIFO lock, generation, and record files fail immediately without hanging", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)

		_, lockPath := store.tokenLockPath(storeTestIssuer, storeTestEndpoint)
		if err := syscall.Mkfifo(lockPath, 0o600); err != nil {
			t.Fatalf("Mkfifo lockPath: %v", err)
		}
		runBoundedNoHang(t, "AcquireTokenLock on FIFO", func() {
			lock, err := store.AcquireTokenLock(context.Background(), storeTestIssuer, storeTestEndpoint)
			if err == nil {
				lock.Unlock()
				t.Errorf("AcquireTokenLock accepted FIFO lock file")
			}
			if !isUnsafeStoreFileError(err) {
				t.Errorf("AcquireTokenLock FIFO err = %v, want unsafeStoreFileError", err)
			}
		})
		runBoundedNoHang(t, "TryTokenLock on FIFO", func() {
			lock, acquired, err := store.TryTokenLock(storeTestIssuer, storeTestEndpoint)
			if err == nil || acquired {
				if lock != nil {
					lock.Unlock()
				}
				t.Errorf("TryTokenLock accepted FIFO lock file: acquired=%v err=%v", acquired, err)
			}
		})
		if _, err := OpenStore(root); err == nil {
			t.Fatal("OpenStore accepted FIFO entry in locks/")
		}
		if err := os.Remove(lockPath); err != nil {
			t.Fatalf("Remove FIFO lockPath: %v", err)
		}

		genPath := store.challengeGenPathForKey(EndpointKey(storeTestEndpoint))
		if err := syscall.Mkfifo(genPath, 0o600); err != nil {
			t.Fatalf("Mkfifo genPath: %v", err)
		}
		runBoundedNoHang(t, "challengeClearGeneration on FIFO", func() {
			gen, err := store.challengeClearGeneration(context.Background(), storeTestEndpoint)
			if err == nil || !gen.unusable || !isUnsafeStoreFileError(err) {
				t.Errorf("challengeClearGeneration on FIFO = (%+v, %v), want unusable unsafeStoreFileError", gen, err)
			}
		})
		if err := os.Remove(genPath); err != nil {
			t.Fatalf("Remove FIFO genPath: %v", err)
		}

		tokenPath := storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint)
		if err := os.MkdirAll(filepath.Dir(tokenPath), 0o700); err != nil {
			t.Fatalf("MkdirAll token dir: %v", err)
		}
		if err := syscall.Mkfifo(tokenPath, 0o600); err != nil {
			t.Fatalf("Mkfifo tokenPath: %v", err)
		}
		runBoundedNoHang(t, "LoadToken on FIFO", func() {
			_, found, err := store.LoadToken(storeTestIssuer, storeTestEndpoint)
			if err == nil || found || !isUnsafeStoreFileError(err) {
				t.Errorf("LoadToken on FIFO = (found=%v, err=%v), want unsafeStoreFileError", found, err)
			}
		})
	})

	t.Run("symlink to /dev/zero for generation or record fails immediately without OOM", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)

		genPath := store.globalChallengeGenPath()
		if err := os.Symlink("/dev/zero", genPath); err != nil {
			t.Fatalf("Symlink genPath -> /dev/zero: %v", err)
		}
		runBoundedNoHang(t, "challengeClearGeneration on /dev/zero symlink", func() {
			gen, err := store.challengeClearGeneration(context.Background(), storeTestEndpoint)
			if err == nil || !gen.unusable || !isUnsafeStoreFileError(err) {
				t.Errorf("challengeClearGeneration(/dev/zero) = (%+v, %v), want unusable unsafeStoreFileError", gen, err)
			}
		})

		challengePath := storeTestChallengePath(root, storeTestEndpoint)
		if err := os.Symlink("/dev/zero", challengePath); err != nil {
			t.Fatalf("Symlink challengePath -> /dev/zero: %v", err)
		}
		runBoundedNoHang(t, "LoadChallenge on /dev/zero symlink", func() {
			_, found, err := store.LoadChallenge(storeTestEndpoint)
			if err == nil || found || !isUnsafeStoreFileError(err) {
				t.Errorf("LoadChallenge(/dev/zero) = (found=%v, err=%v), want unsafeStoreFileError", found, err)
			}
		})
	})

	t.Run("wrong-owner and special-bit modes are rejected by file validation", func(t *testing.T) {
		t.Parallel()
		foreignUID := uint32(os.Geteuid()) + 1
		foreign := fakeOwnerFileInfo{name: "lock", size: 8, mode: 0o600, uid: foreignUID}
		if err := validateOwnerOnlyRegularFile(foreign, "/tmp/fake.lock", "lock file"); !isUnsafeStoreFileError(err) {
			t.Fatalf("validateOwnerOnlyRegularFile(foreign owner) = %v, want unsafeStoreFileError", err)
		}
		setuid := fakeOwnerFileInfo{name: "lock", size: 8, mode: 0o600 | os.ModeSetuid, uid: uint32(os.Geteuid())}
		if err := validateOwnerOnlyRegularFile(setuid, "/tmp/fake.lock", "lock file"); !isUnsafeStoreFileError(err) {
			t.Fatalf("validateOwnerOnlyRegularFile(setuid) = %v, want unsafeStoreFileError", err)
		}
		valid := fakeOwnerFileInfo{name: "lock", size: 8, mode: 0o600, uid: uint32(os.Geteuid())}
		if err := validateOwnerOnlyRegularFile(valid, "/tmp/fake.lock", "lock file"); err != nil {
			t.Fatalf("validateOwnerOnlyRegularFile(valid) = %v, want nil", err)
		}
		foreignDir := fakeOwnerFileInfo{name: "locks", mode: os.ModeDir | 0o700, uid: foreignUID}
		if err := validateOwnerOnlyDirInfo(foreignDir, "/tmp/fake-locks"); !isUnsafeStoreFileError(err) {
			t.Fatalf("validateOwnerOnlyDirInfo(foreign owner) = %v, want unsafeStoreFileError", err)
		}
		looseDir := fakeOwnerFileInfo{name: "locks", mode: os.ModeDir | 0o755, uid: uint32(os.Geteuid())}
		if err := validateOwnerOnlyDirInfo(looseDir, "/tmp/fake-locks"); !isUnsafeStoreFileError(err) {
			t.Fatalf("validateOwnerOnlyDirInfo(0755) = %v, want unsafeStoreFileError", err)
		}
		validDir := fakeOwnerFileInfo{name: "locks", mode: os.ModeDir | 0o700, uid: uint32(os.Geteuid())}
		if err := validateOwnerOnlyDirInfo(validDir, "/tmp/fake-locks"); err != nil {
			t.Fatalf("validateOwnerOnlyDirInfo(valid) = %v, want nil", err)
		}
	})
}

func TestSafeDiagnostic(t *testing.T) {
	t.Parallel()
	store, root := newStoreTestRoot(t)

	// Loose lock file reports mode and entry name without store root.
	looseLock := filepath.Join(root, "locks", "diag.lock")
	if err := os.WriteFile(looseLock, nil, 0o600); err != nil {
		t.Fatalf("WriteFile diag.lock: %v", err)
	}
	if err := os.Chmod(looseLock, 0o644); err != nil {
		t.Fatalf("Chmod diag.lock: %v", err)
	}
	_, openErr := OpenStore(root)
	diag := SafeDiagnostic(openErr)
	if !strings.Contains(diag, "0644") || !strings.Contains(diag, "diag.lock") || strings.Contains(diag, root) {
		t.Fatalf("SafeDiagnostic(OpenStore loose lock) = %q, want 0644 + diag.lock without root %q", diag, root)
	}
	if err := os.Remove(looseLock); err != nil {
		t.Fatalf("Remove diag.lock: %v", err)
	}

	// Loose token record reports mode without leaking token path.
	rec := storeTestTokenRecord(storeTestIssuer, storeTestEndpoint)
	saveStoreTestToken(t, store, rec)
	tokenPath := storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint)
	if err := os.Chmod(tokenPath, 0o644); err != nil {
		t.Fatalf("Chmod tokenPath: %v", err)
	}
	_, _, loadErr := store.LoadToken(storeTestIssuer, storeTestEndpoint)
	tokDiag := SafeDiagnostic(loadErr)
	if !strings.Contains(tokDiag, "0644") || strings.Contains(tokDiag, tokenPath) || strings.Contains(tokDiag, root) {
		t.Fatalf("SafeDiagnostic(LoadToken loose record) = %q, want 0644 without path %q", tokDiag, tokenPath)
	}

	// Arbitrary error carrying AS body/secret returns empty diagnostic.
	if got := SafeDiagnostic(errors.New("http 400 body=RAW-AS-SECRET-TOKEN")); got != "" {
		t.Fatalf("SafeDiagnostic(arbitrary error) = %q, want empty", got)
	}
}
