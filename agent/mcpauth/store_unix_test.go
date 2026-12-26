//go:build unix

package mcpauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

func TestAuthenticator_WarmRequestTokenStorageErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		sabotage   func(t *testing.T, tokenPath string)
		wantUnsafe bool
	}{
		{
			name: "corrupt JSON token file",
			sabotage: func(t *testing.T, tokenPath string) {
				if err := os.WriteFile(tokenPath, []byte("{corrupt-json"), 0o600); err != nil {
					t.Fatalf("WriteFile corrupt token: %v", err)
				}
			},
			wantUnsafe: false,
		},
		{
			name: "loose-mode 0644 token file",
			sabotage: func(t *testing.T, tokenPath string) {
				if err := os.Chmod(tokenPath, 0o644); err != nil {
					t.Fatalf("Chmod 0644 token: %v", err)
				}
				assertStoreTestPerm(t, tokenPath, 0o644)
			},
			wantUnsafe: true,
		},
	} {
		t.Run("warm RoundTrip "+tc.name, func(t *testing.T) {
			t.Parallel()
			store, root := newStoreTestRoot(t)
			cfg := transportTestConfig()
			oauthServer, script := newTransportOAuthServer(t)
			endpoint := oauthServer.URL + "/mcp"
			transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
			script.handle("/mcp",
				transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
				transportOKResponse(),
			)
			seedTransportToken(t, store, oauthServer.URL, endpoint, "tok-warm", "ref-warm")

			client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
			// First request binds the transport with a warm credential.
			resp, err := client.Get(endpoint)
			if err != nil {
				t.Fatalf("initial warm bind GET: %v", err)
			}
			transportReadAllAndClose(t, resp)
			beforeReqs := len(oauthServer.Requests())

			tokenPath := storeTestTokenPath(root, oauthServer.URL, endpoint)
			tc.sabotage(t, tokenPath)

			resp2, err2 := client.Get(endpoint)
			if resp2 != nil {
				closeResponse(resp2)
			}
			authErr := requireAuthErrorKind(t, err2, ErrKindConfiguration)
			if tc.wantUnsafe && !isUnsafeStoreFileError(err2) {
				t.Fatalf("warm RoundTrip (%s) err = %v, want wrapped unsafeStoreFileError", tc.name, err2)
			}
			if authErr.Err == nil {
				t.Fatalf("warm RoundTrip (%s) dropped storage diagnostic cause", tc.name)
			}
			if got := len(oauthServer.Requests()); got != beforeReqs {
				t.Fatalf("warm RoundTrip (%s) sent %d extra HTTP requests, want 0", tc.name, got-beforeReqs)
			}
			// Subsequent request on the cleared transport stays configuration error without sending HTTP.
			resp3, err3 := client.Get(endpoint)
			if resp3 != nil {
				closeResponse(resp3)
			}
			requireAuthErrorKind(t, err3, ErrKindConfiguration)
		})

		t.Run("handleColdAfterBind and reconcileColdTarget "+tc.name, func(t *testing.T) {
			t.Parallel()
			store, root := newStoreTestRoot(t)
			cfg := transportTestConfig()
			oauthServer, script := newTransportOAuthServer(t)
			endpoint := oauthServer.URL + "/mcp"
			transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
			rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "tok-cold-bind", "ref-cold-bind")
			cred := credentialFromRecord(rec)
			snap, err := store.endpointSnapshotWithOptions(endpoint, EndpointKey(endpoint), false)
			if err != nil {
				t.Fatalf("endpointSnapshotWithOptions: %v", err)
			}
			otherFP := snap.otherTokensFP(cred.issuer)

			client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
			rt := client.Transport.(*authenticatingTransport)
			rt.setCredential(cred, otherFP)

			tokenPath := storeTestTokenPath(root, oauthServer.URL, endpoint)
			tc.sabotage(t, tokenPath)

			// Direct reconcileColdTarget check.
			_, _, recErr := rt.reconcileColdTarget(cred, endpoint, otherFP, []string{"files:read"})
			if recErr == nil || recErr.Kind != ErrKindConfiguration || recErr.Err == nil || (tc.wantUnsafe && !isUnsafeStoreFileError(recErr)) {
				t.Fatalf("reconcileColdTarget (%s) = %#v, want configuration error (unsafe=%v) with cause", tc.name, recErr, tc.wantUnsafe)
			}

			// Direct handleColdAfterBind check on a fresh bound transport.
			client2 := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
			rt2 := client2.Transport.(*authenticatingTransport)
			rt2.setCredential(cred, otherFP)
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, endpoint, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			attempt, err := prepareRequestAttempt(req)
			if err != nil {
				t.Fatalf("prepareRequestAttempt: %v", err)
			}
			defer attempt.closeUnsent()
			challengeResp := &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Www-Authenticate": []string{`Bearer resource_metadata="` + oauthServer.URL + `/prm", scope="files:read"`}},
				Body:       http.NoBody,
			}
			gotResp, bindErr := rt2.handleColdAfterBind(context.Background(), challengeResp, attempt, cred, "", nil, challengeClearGen{})
			if gotResp != nil {
				closeResponse(gotResp)
			}
			bindAuthErr := requireAuthErrorKind(t, bindErr, ErrKindConfiguration)
			if bindAuthErr.Err == nil || (tc.wantUnsafe && !isUnsafeStoreFileError(bindErr)) {
				t.Fatalf("handleColdAfterBind (%s) = %#v, want configuration error (unsafe=%v) with cause", tc.name, bindAuthErr, tc.wantUnsafe)
			}
		})
	}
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

func requireStoreUnreadablePathEnforced(t *testing.T) {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "unreadable")
	if err := os.WriteFile(probe, []byte("probe"), 0o600); err != nil {
		t.Fatalf("WriteFile probe: %v", err)
	}
	if err := os.Chmod(probe, 0o000); err != nil {
		t.Fatalf("Chmod probe: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(probe, 0o600) })
	if f, err := os.Open(probe); err == nil {
		_ = f.Close()
		t.Skipf("POSIX mode-0000 read denial is not enforced on this host (euid=%d)", os.Geteuid())
	}
}

func requireStoreUnwritableDirEnforced(t *testing.T) {
	t.Helper()
	probeDir := filepath.Join(t.TempDir(), "unwritable")
	if err := os.MkdirAll(probeDir, 0o700); err != nil {
		t.Fatalf("MkdirAll probeDir: %v", err)
	}
	if err := os.Chmod(probeDir, 0o500); err != nil {
		t.Fatalf("Chmod probeDir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(probeDir, 0o700) })
	probeFile := filepath.Join(probeDir, "probe")
	if err := os.WriteFile(probeFile, []byte("probe"), 0o600); err == nil {
		_ = os.Remove(probeFile)
		t.Skipf("POSIX mode-0500 dir write denial is not enforced on this host (euid=%d)", os.Geteuid())
	}
}

func TestStore_ChallengeGenerationErrorsSurfaceInsteadOfDropping(t *testing.T) {
	t.Parallel()

	t.Run("unbounded context hitting global challenge lock timeout surfaces transient error", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		store.lockWaitTimeout = 40 * time.Millisecond
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
		script.handle("/mcp", transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"))

		releaseGlobal, err := store.acquireGlobalChallengeLock(context.Background())
		if err != nil {
			t.Fatalf("acquireGlobalChallengeLock: %v", err)
		}
		defer releaseGlobal()

		if gen, genErr := store.challengeClearGeneration(context.Background(), endpoint); genErr == nil || !gen.unusable || !errors.Is(genErr, context.DeadlineExceeded) {
			t.Fatalf("challengeClearGeneration under contended global lock = (%+v, %v), want unusable DeadlineExceeded error", gen, genErr)
		}

		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		resp, reqErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		requireAuthErrorKind(t, reqErr, ErrKindTransient)
		if !errors.Is(reqErr, context.DeadlineExceeded) {
			t.Fatalf("RoundTrip global lock timeout = %v, want DeadlineExceeded", reqErr)
		}

		svc := NewService(store, oauthServer.Client, func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		})
		if _, loginErr := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "locked-login"}); loginErr == nil {
			t.Fatal("BeginLogin succeeded while global challenge lock timed out")
		} else {
			loginAuthErr := requireAuthErrorKind(t, loginErr, ErrKindTransient)
			if !errors.Is(loginAuthErr, context.DeadlineExceeded) {
				t.Fatalf("BeginLogin global lock timeout err = %v, want wrapped DeadlineExceeded", loginAuthErr)
			}
		}
	})

	t.Run("unsafe locks directory surfaces configuration unsafeStoreFileError on request and login", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, locksDir string)
		}{
			{
				name: "regular file instead of directory",
				setup: func(t *testing.T, locksDir string) {
					if err := os.RemoveAll(locksDir); err != nil {
						t.Fatalf("RemoveAll locksDir: %v", err)
					}
					if err := os.WriteFile(locksDir, []byte("not-a-dir"), 0o600); err != nil {
						t.Fatalf("WriteFile locksDir: %v", err)
					}
				},
			},
			{
				name: "symlink to external directory",
				setup: func(t *testing.T, locksDir string) {
					target := t.TempDir()
					if err := os.Chmod(target, 0o700); err != nil {
						t.Fatalf("Chmod target: %v", err)
					}
					if err := os.RemoveAll(locksDir); err != nil {
						t.Fatalf("RemoveAll locksDir: %v", err)
					}
					if err := os.Symlink(target, locksDir); err != nil {
						t.Fatalf("Symlink locksDir: %v", err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store, root := newStoreTestRoot(t)
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
				script.handle("/mcp", transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"))

				locksDir := filepath.Join(root, "locks")
				tc.setup(t, locksDir)

				if gen, genErr := store.challengeClearGeneration(context.Background(), endpoint); genErr == nil || !gen.unusable || !isUnsafeStoreFileError(genErr) {
					t.Fatalf("challengeClearGeneration(unsafe locks/) = (%+v, %v), want unusable unsafeStoreFileError", gen, genErr)
				}

				client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
				resp, reqErr := client.Get(endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				reqAuthErr := requireAuthErrorKind(t, reqErr, ErrKindConfiguration)
				if !isUnsafeStoreFileError(reqErr) {
					t.Fatalf("RoundTrip unsafe locks/ = %v, want unsafeStoreFileError", reqErr)
				}
				if strings.Contains(reqAuthErr.Error(), root) {
					t.Fatalf("RoundTrip unsafe locks/ leaked store root: %v", reqAuthErr)
				}

				svc := NewService(store, oauthServer.Client, func(_ context.Context, name, _ string) (ResolvedServer, error) {
					return flowTestResolved(t, name, endpoint, cfg), nil
				})
				_, loginErr := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "unsafe-locks"})
				loginAuthErr := requireAuthErrorKind(t, loginErr, ErrKindConfiguration)
				if !isUnsafeStoreFileError(loginErr) {
					t.Fatalf("BeginLogin unsafe locks/ = %v, want wrapped unsafeStoreFileError", loginErr)
				}
				if strings.Contains(loginAuthErr.Error(), root) {
					t.Fatalf("BeginLogin unsafe locks/ leaked store root: %v", loginAuthErr)
				}
			})
		}
	})

	t.Run("unwritable locks directory open error surfaces configuration error", func(t *testing.T) {
		t.Parallel()
		requireStoreUnwritableDirEnforced(t)
		store, root := newStoreTestRoot(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		script.handle("/mcp", transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"))

		locksDir := filepath.Join(root, "locks")
		if err := os.Chmod(locksDir, 0o500); err != nil {
			t.Fatalf("Chmod locksDir 0500: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(locksDir, 0o700) })

		if gen, genErr := store.challengeClearGeneration(context.Background(), endpoint); genErr == nil || !gen.unusable {
			t.Fatalf("challengeClearGeneration(0500 locks/) = (%+v, %v), want error", gen, genErr)
		}
		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		resp, reqErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		requireAuthErrorKind(t, reqErr, ErrKindConfiguration)
	})

	t.Run("ChallengeLock clearGeneration read and safety errors surface instead of silently dropping challenge", func(t *testing.T) {
		t.Parallel()
		requireStoreUnreadablePathEnforced(t)
		store, _ := newStoreTestRoot(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))

		preGen, err := store.challengeClearGeneration(context.Background(), endpoint)
		if err != nil || preGen.unusable {
			t.Fatalf("initial challengeClearGeneration = (%+v, %v)", preGen, err)
		}

		epGenPath := store.challengeGenPathForKey(EndpointKey(endpoint))
		if err := os.WriteFile(epGenPath, []byte("0"), 0o600); err != nil {
			t.Fatalf("WriteFile epGenPath: %v", err)
		}
		if err := os.Chmod(epGenPath, 0o644); err != nil {
			t.Fatalf("Chmod epGenPath 0644: %v", err)
		}

		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		rt := client.Transport.(*authenticatingTransport)
		ch := Challenge{Scheme: "bearer", Params: map[string]string{"resource_metadata": oauthServer.URL + "/prm", "scope": "files:read"}}
		if saveErr := rt.recordChallenge(context.Background(), ch, true, http.StatusUnauthorized, nil, preGen, nil); saveErr == nil {
			t.Fatal("recordChallenge silently dropped challenge on loose-mode generation file")
		} else {
			authErr := requireAuthErrorKind(t, saveErr, ErrKindConfiguration)
			if !isUnsafeStoreFileError(authErr) {
				t.Fatalf("recordChallenge loose-mode gen err = %v, want wrapped unsafeStoreFileError", authErr)
			}
		}

		svc := NewService(store, oauthServer.Client, func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		})
		probed := ChallengeRecord{
			Version:             recordVersion,
			Endpoint:            endpoint,
			ConfigFingerprint:   EndpointFingerprint(endpoint, &cfg),
			ResourceMetadataURL: oauthServer.URL + "/prm",
			Scopes:              []string{"files:read"},
			ObservedAt:          time.Now(),
		}
		if saveErr := svc.saveProbedChallenge(context.Background(), store, probed, preGen); saveErr == nil {
			t.Fatal("saveProbedChallenge silently dropped challenge on loose-mode generation file")
		} else {
			authErr := requireAuthErrorKind(t, saveErr, ErrKindConfiguration)
			if !isUnsafeStoreFileError(authErr) {
				t.Fatalf("saveProbedChallenge loose-mode gen err = %v, want wrapped unsafeStoreFileError", authErr)
			}
		}

		// Unreadable 0000 generation file must also surface a configuration error.
		if err := os.Chmod(epGenPath, 0o000); err != nil {
			t.Fatalf("Chmod epGenPath 0000: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(epGenPath, 0o600) })
		if saveErr := rt.recordChallenge(context.Background(), ch, true, http.StatusUnauthorized, nil, preGen, nil); saveErr == nil {
			t.Fatal("recordChallenge silently dropped challenge on unreadable generation file")
		} else {
			requireAuthErrorKind(t, saveErr, ErrKindConfiguration)
		}
		if saveErr := svc.saveProbedChallenge(context.Background(), store, probed, preGen); saveErr == nil {
			t.Fatal("saveProbedChallenge silently dropped challenge on unreadable generation file")
		} else {
			requireAuthErrorKind(t, saveErr, ErrKindConfiguration)
		}

		// Restore a valid generation file and verify a benign concurrent clear
		// (generation mismatch) still returns nil without saving the stale challenge.
		if err := os.Chmod(epGenPath, 0o600); err != nil {
			t.Fatalf("Chmod epGenPath 0600: %v", err)
		}
		if err := os.WriteFile(epGenPath, []byte("99"), 0o600); err != nil {
			t.Fatalf("WriteFile bumped epGenPath: %v", err)
		}
		if saveErr := rt.recordChallenge(context.Background(), ch, true, http.StatusUnauthorized, nil, preGen, nil); saveErr != nil {
			t.Fatalf("recordChallenge(benign concurrent gen mismatch) = %v, want nil", saveErr)
		}
		if saveErr := svc.saveProbedChallenge(context.Background(), store, probed, preGen); saveErr != nil {
			t.Fatalf("saveProbedChallenge(benign concurrent gen mismatch) = %v, want nil", saveErr)
		}
		if loaded, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
			t.Fatalf("stale challenge persisted after benign concurrent gen bump: loaded=%+v found=%v err=%v", loaded, found, loadErr)
		}
	})

	t.Run("mid-request unsafe generation file on cold 401 surfaces unsafeStoreFileError instead of dropping challenge", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		cfg := transportTestConfig()
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			endpoint := srv.URL + "/mcp"
			switch r.URL.Path {
			case "/mcp":
				epGenPath := store.challengeGenPathForKey(EndpointKey(endpoint))
				if err := os.WriteFile(epGenPath, []byte("0"), 0o600); err != nil {
					t.Errorf("WriteFile epGenPath: %v", err)
				}
				if err := os.Chmod(epGenPath, 0o644); err != nil {
					t.Errorf("Chmod epGenPath: %v", err)
				}
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/prm", scope="files:read"`)
				w.WriteHeader(http.StatusUnauthorized)
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srv.URL))
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srv.URL, srv.URL))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		endpoint := srv.URL + "/mcp"
		client := transportNewClient(t, store, srv.Client(), endpoint, cfg)
		resp, reqErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		if reqErr == nil {
			t.Fatal("RoundTrip returned nil error on cold 401 with mid-request unsafe gen file")
		}
		if !isUnsafeStoreFileError(reqErr) {
			t.Fatalf("RoundTrip mid-request unsafe gen err = %v, want wrapped unsafeStoreFileError", reqErr)
		}
		requireAuthErrorKind(t, reqErr, ErrKindConfiguration)
		if authErrorKind(reqErr) != ErrKindConfiguration {
			t.Fatalf("cold 401 loose gen authErrorKind = %q, want %q", authErrorKind(reqErr), ErrKindConfiguration)
		}
	})

	t.Run("mid-request unsafe generation file on cold 403 makes configuration primary while transient contention preserves needs_auth", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		cfg := transportTestConfig()
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			endpoint := srv.URL + "/mcp"
			if r.URL.Path == "/mcp" {
				epGenPath := store.challengeGenPathForKey(EndpointKey(endpoint))
				if err := os.WriteFile(epGenPath, []byte("0"), 0o600); err != nil {
					t.Errorf("WriteFile epGenPath: %v", err)
				}
				if err := os.Chmod(epGenPath, 0o644); err != nil {
					t.Errorf("Chmod epGenPath: %v", err)
				}
				w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="files:write"`)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		endpoint := srv.URL + "/mcp"
		client := transportNewClient(t, store, srv.Client(), endpoint, cfg)
		resp, reqErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		requireAuthErrorKind(t, reqErr, ErrKindConfiguration)
		if authErrorKind(reqErr) != ErrKindConfiguration || !isUnsafeStoreFileError(reqErr) {
			t.Fatalf("cold 403 loose gen = (authErrorKind=%q, err=%v), want configuration + unsafeStoreFileError", authErrorKind(reqErr), reqErr)
		}

		// Pure transient challenge-generation contention on cold 401 keeps needs_auth primary.
		contendStore, _ := newStoreTestRoot(t)
		contendStore.lockWaitTimeout = 40 * time.Millisecond
		var contendSrv *httptest.Server
		var holdRelease func()
		contendSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			endpoint := contendSrv.URL + "/mcp"
			switch r.URL.Path {
			case "/mcp":
				release, lockErr := contendStore.acquireGlobalChallengeLock(context.Background())
				if lockErr != nil {
					t.Errorf("acquireGlobalChallengeLock: %v", lockErr)
				} else {
					holdRelease = release
				}
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+contendSrv.URL+`/prm", scope="files:read"`)
				w.WriteHeader(http.StatusUnauthorized)
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, contendSrv.URL))
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(contendSrv.URL, contendSrv.URL))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer contendSrv.Close()
		defer func() {
			if holdRelease != nil {
				holdRelease()
			}
		}()

		contendEndpoint := contendSrv.URL + "/mcp"
		contendClient := transportNewClient(t, contendStore, contendSrv.Client(), contendEndpoint, cfg)
		contendResp, contendErr := contendClient.Get(contendEndpoint)
		if contendResp != nil {
			closeResponse(contendResp)
		}
		requireAuthErrorKind(t, contendErr, ErrKindNeedsAuth)
		if authErrorKind(contendErr) != ErrKindNeedsAuth {
			t.Fatalf("cold 401 transient gen contention authErrorKind = %q, want needs_auth (err=%v)", authErrorKind(contendErr), contendErr)
		}
	})

	t.Run("authErrorKind prefers joined configuration over leading auth errors while preserving transient and wrapped causes", func(t *testing.T) {
		t.Parallel()
		needsErr := &AuthError{Kind: ErrKindNeedsAuth, Message: "needs auth"}
		scopeErr := &AuthError{Kind: ErrKindInsufficientScope, Message: "scope"}
		cfgErr := &AuthError{Kind: ErrKindConfiguration, Message: "unsafe store"}
		transientErr := &AuthError{Kind: ErrKindTransient, Message: "lock wait"}
		wrappedReauth := &AuthError{Kind: ErrKindReauthRequired, Message: "reauth", Err: cfgErr}

		if got := authErrorKind(errors.Join(needsErr, cfgErr)); got != ErrKindConfiguration {
			t.Fatalf("authErrorKind(needs+cfg) = %q, want %q", got, ErrKindConfiguration)
		}
		if got := authErrorKind(errors.Join(scopeErr, cfgErr)); got != ErrKindConfiguration {
			t.Fatalf("authErrorKind(scope+cfg) = %q, want %q", got, ErrKindConfiguration)
		}
		if got := authErrorKind(errors.Join(needsErr, transientErr)); got != ErrKindNeedsAuth {
			t.Fatalf("authErrorKind(needs+transient) = %q, want %q", got, ErrKindNeedsAuth)
		}
		if got := authErrorKind(errors.Join(scopeErr, transientErr)); got != ErrKindInsufficientScope {
			t.Fatalf("authErrorKind(scope+transient) = %q, want %q", got, ErrKindInsufficientScope)
		}
		if got := authErrorKind(wrappedReauth); got != ErrKindReauthRequired {
			t.Fatalf("authErrorKind(wrappedReauth) = %q, want %q", got, ErrKindReauthRequired)
		}
	})

	t.Run("cold attach with usable token surfaces mid-request unsafe generation file instead of swallowing", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		cfg := transportTestConfig()
		var srv *httptest.Server
		var mcpCalls atomic.Int32
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			endpoint := srv.URL + "/mcp"
			switch r.URL.Path {
			case "/mcp":
				if mcpCalls.Add(1) == 1 {
					epGenPath := store.challengeGenPathForKey(EndpointKey(endpoint))
					if err := os.WriteFile(epGenPath, []byte("0"), 0o600); err != nil {
						t.Errorf("WriteFile epGenPath: %v", err)
					}
					if err := os.Chmod(epGenPath, 0o644); err != nil {
						t.Errorf("Chmod epGenPath: %v", err)
					}
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/header-only-prm", scope="files:read"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.Header.Get("Authorization") != "Bearer usable-tok-cold" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.WriteHeader(http.StatusOK)
			case "/header-only-prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srv.URL))
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srv.URL, srv.URL))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		endpoint := srv.URL + "/mcp"
		rec := seedTransportToken(t, store, srv.URL, endpoint, "usable-tok-cold", "ref-cold")
		rec.SignInID = "signin-cold-unsafe-gen"
		saveStoreTestToken(t, store, rec)

		client := transportNewClient(t, store, srv.Client(), endpoint, cfg)
		resp, reqErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		if reqErr == nil {
			t.Fatal("cold attach with usable token returned nil error despite loose generation file")
		}
		requireAuthErrorKind(t, reqErr, ErrKindConfiguration)
		if !isUnsafeStoreFileError(reqErr) {
			t.Fatalf("cold attach err = %v, want unsafeStoreFileError", reqErr)
		}
	})

	t.Run("cold attach with usable token still succeeds under benign transient challenge lock contention", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)
		rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "usable-tok-contended", "ref-contended")
		rec.SignInID = "signin-cold-contended"
		saveStoreTestToken(t, store, rec)

		holder, err := store.AcquireChallengeLock(context.Background(), endpoint)
		if err != nil {
			t.Fatalf("AcquireChallengeLock: %v", err)
		}
		defer holder.Unlock()

		auth := NewAuthenticator(store, oauthServer.Client)
		auth.Now = func() time.Time { return transportTestNow }
		auth.Manager = NewTokenManager(store, ManagerOptions{
			HTTPClient:      oauthServer.Client,
			Now:             auth.Now,
			LockWaitTimeout: 40 * time.Millisecond,
		})
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		resp, reqErr := client.Get(endpoint)
		if reqErr != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("cold attach under benign lock contention = (%v, %v), want 200 OK", resp, reqErr)
		}
		transportReadAllAndClose(t, resp)
	})

	t.Run("refreshAndRetry surfaces mid-refresh unsafe generation file instead of swallowing", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		cfg := transportTestConfig()
		var srv *httptest.Server
		var mcpCalls atomic.Int32
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			endpoint := srv.URL + "/mcp"
			switch r.URL.Path {
			case "/mcp":
				switch mcpCalls.Add(1) {
				case 1:
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/prm", scope="files:read"`)
					w.WriteHeader(http.StatusUnauthorized)
				case 2:
					w.WriteHeader(http.StatusOK)
				case 3:
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/header-only-prm", error="invalid_token", scope="audit:refresh"`)
					w.WriteHeader(http.StatusUnauthorized)
				default:
					w.WriteHeader(http.StatusOK)
				}
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srv.URL))
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srv.URL, srv.URL))
			case "/token":
				epGenPath := store.challengeGenPathForKey(EndpointKey(endpoint))
				if err := os.WriteFile(epGenPath, []byte("0"), 0o600); err != nil {
					t.Errorf("WriteFile epGenPath: %v", err)
				}
				if err := os.Chmod(epGenPath, 0o644); err != nil {
					t.Errorf("Chmod epGenPath: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(flowTestTokenSuccess("refreshed-tok-v2", "refreshed-ref-v2", "files:read"))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		endpoint := srv.URL + "/mcp"
		rec := seedTransportToken(t, store, srv.URL, endpoint, "warm-tok-v1", "warm-ref-v1")
		rec.SignInID = "signin-refresh-unsafe-gen"
		saveStoreTestToken(t, store, rec)

		client := transportNewClient(t, store, srv.Client(), endpoint, cfg)
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)

		resp, reqErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		if reqErr == nil {
			t.Fatal("refreshAndRetry returned nil error despite loose generation file")
		}
		requireAuthErrorKind(t, reqErr, ErrKindConfiguration)
		if !isUnsafeStoreFileError(reqErr) {
			t.Fatalf("refreshAndRetry err = %v, want unsafeStoreFileError", reqErr)
		}
	})
}

func TestStore_CorruptChallengeGenerationSelfHealsWithoutResurrection(t *testing.T) {
	t.Parallel()

	corruptPayloads := []struct {
		name    string
		content []byte
	}{
		{name: "non-numeric", content: []byte("not-a-number\n")},
		{name: "empty", content: []byte("")},
		{name: "oversized", content: []byte(strings.Repeat("x", 200))},
	}

	for _, tc := range corruptPayloads {
		t.Run("endpoint and global corrupt "+tc.name+" self-heal across request, login, and logout without resurrection", func(t *testing.T) {
			t.Parallel()
			store, _ := newStoreTestRoot(t)
			cfg := transportTestConfig()
			oauthServer, script := newTransportOAuthServer(t)
			endpoint := oauthServer.URL + "/mcp"
			script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
			script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
			script.handle("/mcp",
				transportOKResponse(),
			)

			// Capture a pre-corruption generation representing an in-flight late writer.
			lock, err := store.AcquireChallengeLock(context.Background(), endpoint)
			if err != nil {
				t.Fatalf("AcquireChallengeLock: %v", err)
			}
			if err := lock.bumpClearGeneration(); err != nil {
				t.Fatalf("bumpClearGeneration: %v", err)
			}
			lock.Unlock()
			staleGen, err := store.challengeClearGeneration(context.Background(), endpoint)
			if err != nil || staleGen.unusable || staleGen.endpoint == 0 {
				t.Fatalf("initial challengeClearGeneration = (%+v, %v)", staleGen, err)
			}

			// Corrupt both endpoint and global generation files as regular owner-only 0600 files.
			epGenPath := store.challengeGenPathForKey(EndpointKey(endpoint))
			globalGenPath := store.globalChallengeGenPath()
			if err := os.WriteFile(epGenPath, tc.content, 0o600); err != nil {
				t.Fatalf("WriteFile corrupt epGenPath: %v", err)
			}
			if err := os.WriteFile(globalGenPath, tc.content, 0o600); err != nil {
				t.Fatalf("WriteFile corrupt globalGenPath: %v", err)
			}

			// OAuth transport request must recover without manual file deletion.
			client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
			resp, reqErr := client.Get(endpoint)
			if reqErr != nil {
				t.Fatalf("RoundTrip failed on corrupt generation file: %v", reqErr)
			}
			transportReadAllAndClose(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("RoundTrip status = %d, want 200", resp.StatusCode)
			}

			// Stale late writer holding pre-corruption generation must NOT resurrect a cleared challenge.
			repairedGen, err := store.challengeClearGeneration(context.Background(), endpoint)
			if err != nil || repairedGen.unusable {
				t.Fatalf("repaired challengeClearGeneration = (%+v, %v)", repairedGen, err)
			}
			if repairedGen == staleGen || repairedGen.endpoint == staleGen.endpoint || repairedGen.global == staleGen.global {
				t.Fatalf("repaired generation %+v collided with stale %+v", repairedGen, staleGen)
			}
			rt := client.Transport.(*authenticatingTransport)
			staleChallenge := Challenge{
				Scheme: "bearer",
				Params: map[string]string{
					"resource_metadata": oauthServer.URL + "/prm",
					"scope":             "stale:resurrected",
				},
			}
			if saveErr := rt.recordChallenge(context.Background(), staleChallenge, true, http.StatusUnauthorized, nil, staleGen, nil); saveErr != nil {
				t.Fatalf("recordChallenge(staleGen): %v", saveErr)
			}
			if ch, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
				t.Fatalf("stale writer resurrected challenge after corrupt-gen self-heal: ch=%+v found=%v err=%v", ch, found, loadErr)
			}

			// Corrupt again and verify BeginLogin recovers without manual deletion.
			if err := os.WriteFile(epGenPath, tc.content, 0o600); err != nil {
				t.Fatalf("WriteFile corrupt epGenPath before login: %v", err)
			}
			if err := os.WriteFile(globalGenPath, tc.content, 0o600); err != nil {
				t.Fatalf("WriteFile corrupt globalGenPath before login: %v", err)
			}
			script.handleJSON("/.well-known/oauth-protected-resource/mcp", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
			svc := NewService(store, oauthServer.Client, func(_ context.Context, name, _ string) (ResolvedServer, error) {
				return flowTestResolved(t, name, endpoint, cfg), nil
			})
			login, loginErr := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "recover-login"})
			if loginErr != nil {
				t.Fatalf("BeginLogin failed on corrupt generation file: %v", loginErr)
			}
			if login.AuthURL == "" || !slices.Contains(login.Scopes, "files:read") {
				t.Fatalf("BeginLogin = %+v, want valid authorize flow", login)
			}

			// Corrupt again and verify Logout and LogoutAll repair the files.
			if err := os.WriteFile(epGenPath, tc.content, 0o600); err != nil {
				t.Fatalf("WriteFile corrupt epGenPath before logout: %v", err)
			}
			mgr := NewTokenManager(store, ManagerOptions{HTTPClient: oauthServer.Client})
			if _, logoutErr := mgr.Logout(context.Background(), endpoint); logoutErr != nil {
				t.Fatalf("Logout failed on corrupt endpoint generation file: %v", logoutErr)
			}
			if val, readErr := readGenerationFile(epGenPath); readErr != nil || val == 0 {
				t.Fatalf("endpoint gen after Logout = (%d, %v), want repaired non-zero value", val, readErr)
			}

			if err := os.WriteFile(globalGenPath, tc.content, 0o600); err != nil {
				t.Fatalf("WriteFile corrupt globalGenPath before logout-all: %v", err)
			}
			if _, logoutAllErr := mgr.LogoutAll(context.Background()); logoutAllErr != nil {
				t.Fatalf("LogoutAll failed on corrupt global generation file: %v", logoutAllErr)
			}
			if val, readErr := readGenerationFile(globalGenPath); readErr != nil || val == 0 {
				t.Fatalf("global gen after LogoutAll = (%d, %v), want repaired non-zero value", val, readErr)
			}
		})
	}

	t.Run("unsafe symlink or loose-mode generation file still fails closed on login and request with sanitized error", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, genPath string)
		}{
			{
				name: "symlink",
				setup: func(t *testing.T, genPath string) {
					outside := filepath.Join(t.TempDir(), "outside.gen")
					if err := os.WriteFile(outside, []byte("5"), 0o600); err != nil {
						t.Fatalf("WriteFile outside: %v", err)
					}
					if err := os.Symlink(outside, genPath); err != nil {
						t.Fatalf("Symlink: %v", err)
					}
				},
			},
			{
				name: "loose mode 0644",
				setup: func(t *testing.T, genPath string) {
					if err := os.WriteFile(genPath, []byte("5"), 0o600); err != nil {
						t.Fatalf("WriteFile genPath: %v", err)
					}
					if err := os.Chmod(genPath, 0o644); err != nil {
						t.Fatalf("Chmod genPath: %v", err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store, root := newStoreTestRoot(t)
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				script.handle("/mcp", transportOKResponse())
				genPath := store.challengeGenPathForKey(EndpointKey(endpoint))
				tc.setup(t, genPath)

				client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
				resp, reqErr := client.Get(endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				reqAuthErr := requireAuthErrorKind(t, reqErr, ErrKindConfiguration)
				if !isUnsafeStoreFileError(reqErr) {
					t.Fatalf("RoundTrip unsafe gen err = %v, want wrapped unsafeStoreFileError", reqErr)
				}
				if strings.Contains(reqAuthErr.Error(), root) {
					t.Fatalf("RoundTrip unsafe gen error leaked store root: %v", reqAuthErr)
				}

				svc := NewService(store, oauthServer.Client, func(_ context.Context, name, _ string) (ResolvedServer, error) {
					return flowTestResolved(t, name, endpoint, cfg), nil
				})
				_, loginErr := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "unsafe-gen"})
				loginAuthErr := requireAuthErrorKind(t, loginErr, ErrKindConfiguration)
				if !isUnsafeStoreFileError(loginErr) {
					t.Fatalf("BeginLogin unsafe gen err = %v, want wrapped unsafeStoreFileError", loginErr)
				}
				if strings.Contains(loginAuthErr.Error(), root) {
					t.Fatalf("BeginLogin unsafe gen error leaked store root: %v", loginAuthErr)
				}
			})
		}
	})
}

func writeLooseChallengeGenerationFile(t *testing.T, store *Store, endpoint string) {
	t.Helper()
	epGenPath := store.challengeGenPathForKey(EndpointKey(endpoint))
	if err := os.WriteFile(epGenPath, []byte("0"), 0o600); err != nil {
		t.Errorf("WriteFile epGenPath: %v", err)
	}
	if err := os.Chmod(epGenPath, 0o644); err != nil {
		t.Errorf("Chmod epGenPath: %v", err)
	}
}

func TestAuthenticator_MidRequestChallengeGenerationErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		setup      func(t *testing.T) (*http.Client, string)
		beforeGet  func(t *testing.T, client *http.Client, endpoint string)
		wantKind   AuthErrorKind
		wantUnsafe bool
	}{
		{
			name: "cold 401 with loose generation file surfaces unsafeStoreFileError",
			setup: func(t *testing.T) (*http.Client, string) {
				store, _ := newStoreTestRoot(t)
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
				script.handle("/mcp", oauthScriptResponse{
					Status:  http.StatusUnauthorized,
					Headers: map[string]string{"WWW-Authenticate": transportChallengeHeader(oauthServer.URL+"/prm", "", "files:read")},
					Before: func(_ http.ResponseWriter, _ *http.Request) bool {
						writeLooseChallengeGenerationFile(t, store, endpoint)
						return false
					},
				})
				return transportNewClient(t, store, oauthServer.Client, endpoint, cfg), endpoint
			},
			wantKind:   ErrKindConfiguration,
			wantUnsafe: true,
		},
		{
			name: "cold 403 with loose generation file keeps configuration primary",
			setup: func(t *testing.T) (*http.Client, string) {
				store, _ := newStoreTestRoot(t)
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				script.handle("/mcp", oauthScriptResponse{
					Status:  http.StatusForbidden,
					Headers: map[string]string{"WWW-Authenticate": `Bearer error="insufficient_scope", scope="files:write"`},
					Before: func(_ http.ResponseWriter, _ *http.Request) bool {
						writeLooseChallengeGenerationFile(t, store, endpoint)
						return false
					},
				})
				return transportNewClient(t, store, oauthServer.Client, endpoint, cfg), endpoint
			},
			wantKind:   ErrKindConfiguration,
			wantUnsafe: true,
		},
		{
			name: "cold 401 transient generation lock contention preserves needs_auth",
			setup: func(t *testing.T) (*http.Client, string) {
				store, _ := newStoreTestRoot(t)
				store.lockWaitTimeout = 40 * time.Millisecond
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
				var (
					releaseMu     sync.Mutex
					releaseGlobal func()
				)
				t.Cleanup(func() {
					releaseMu.Lock()
					release := releaseGlobal
					releaseGlobal = nil
					releaseMu.Unlock()
					if release != nil {
						release()
					}
				})
				script.handle("/mcp", oauthScriptResponse{
					Status:  http.StatusUnauthorized,
					Headers: map[string]string{"WWW-Authenticate": transportChallengeHeader(oauthServer.URL+"/prm", "", "files:read")},
					Before: func(_ http.ResponseWriter, _ *http.Request) bool {
						release, lockErr := store.acquireGlobalChallengeLock(context.Background())
						if lockErr != nil {
							t.Errorf("acquireGlobalChallengeLock: %v", lockErr)
							return false
						}
						releaseMu.Lock()
						releaseGlobal = release
						releaseMu.Unlock()
						return false
					},
				})
				return transportNewClient(t, store, oauthServer.Client, endpoint, cfg), endpoint
			},
			wantKind: ErrKindNeedsAuth,
		},
		{
			name: "cold attach with usable token surfaces loose generation file",
			setup: func(t *testing.T) (*http.Client, string) {
				store, _ := newStoreTestRoot(t)
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				headerPRM := oauthServer.URL + "/header-only-prm"
				script.handleJSON("/header-only-prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
				script.handle("/mcp",
					oauthScriptResponse{
						Status:  http.StatusUnauthorized,
						Headers: map[string]string{"WWW-Authenticate": transportChallengeHeader(headerPRM, "", "files:read")},
						Before: func(_ http.ResponseWriter, _ *http.Request) bool {
							writeLooseChallengeGenerationFile(t, store, endpoint)
							return false
						},
					},
					oauthScriptResponse{
						Before: func(_ http.ResponseWriter, r *http.Request) bool {
							if got := r.Header.Get("Authorization"); got != "Bearer usable-tok-cold" {
								t.Errorf("cold attach /mcp Authorization = %q, want %q", got, "Bearer usable-tok-cold")
							}
							return false
						},
					},
				)
				rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "usable-tok-cold", "ref-cold")
				rec.SignInID = "signin-cold-unsafe-gen"
				saveStoreTestToken(t, store, rec)
				return transportNewClient(t, store, oauthServer.Client, endpoint, cfg), endpoint
			},
			wantKind:   ErrKindConfiguration,
			wantUnsafe: true,
		},
		{
			name: "refreshAndRetry surfaces loose generation file",
			setup: func(t *testing.T) (*http.Client, string) {
				store, _ := newStoreTestRoot(t)
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				headerPRM := oauthServer.URL + "/header-only-prm"
				script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
				script.handle("/mcp",
					transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
					transportOKResponse(),
					transportChallengeResponse(headerPRM, "invalid_token", "audit:refresh"),
					transportOKResponse(),
				)
				script.handle("/token", oauthScriptResponse{
					JSON: flowTestTokenSuccess("refreshed-tok-v2", "refreshed-ref-v2", "files:read"),
					Before: func(_ http.ResponseWriter, _ *http.Request) bool {
						writeLooseChallengeGenerationFile(t, store, endpoint)
						return false
					},
				})
				rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "warm-tok-v1", "warm-ref-v1")
				rec.SignInID = "signin-refresh-unsafe-gen"
				saveStoreTestToken(t, store, rec)
				return transportNewClient(t, store, oauthServer.Client, endpoint, cfg), endpoint
			},
			beforeGet: func(t *testing.T, client *http.Client, endpoint string) {
				warm, err := client.Get(endpoint)
				if err != nil || warm.StatusCode != http.StatusOK {
					t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
				}
				transportReadAllAndClose(t, warm)
			},
			wantKind:   ErrKindConfiguration,
			wantUnsafe: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, endpoint := tc.setup(t)
			if tc.beforeGet != nil {
				tc.beforeGet(t, client, endpoint)
			}
			resp, reqErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			requireAuthErrorKind(t, reqErr, tc.wantKind)
			if got := authErrorKind(reqErr); got != tc.wantKind {
				t.Fatalf("authErrorKind(%v) = %q, want %q", reqErr, got, tc.wantKind)
			}
			if tc.wantUnsafe && !isUnsafeStoreFileError(reqErr) {
				t.Fatalf("err = %v, want wrapped unsafeStoreFileError", reqErr)
			}
		})
	}
}
