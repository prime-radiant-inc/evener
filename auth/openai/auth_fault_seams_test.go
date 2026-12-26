package openai

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var (
	errAuthFaultRandom      = errors.New("random")
	errAuthFaultMarshal     = errors.New("marshal")
	errAuthFaultRefreshSave = errors.New("refresh save")
	errAuthFaultAccept      = errors.New("accept")
	errAuthFaultMkdir       = errors.New("mkdir")
)

type faultBadListener struct{ addr net.Addr }

func (l faultBadListener) Accept() (net.Conn, error) { return nil, errAuthFaultAccept }
func (l faultBadListener) Close() error              { return nil }
func (l faultBadListener) Addr() net.Addr            { return l.addr }

type faultErrContext struct{ context.Context }

func (faultErrContext) Done() <-chan struct{} { return nil }
func (faultErrContext) Err() error            { return context.Canceled }

func TestAuthOpenAIFaultSeams(t *testing.T) {
	tests := []struct {
		name     string
		selector byte
	}{
		{"pkce and state randomness failure", 0},
		{"pkce failure after state generation", 1},
		{"request device code marshal failure", 2},
		{"poll device auth once marshal failure", 3},
		{"callback listener rejects non-tcp address", 4},
		{"callback listener accept failure surfaces", 5},
		{"callback server close normalizes server closed error", 6},
		{"browser command selects platform opener and opener failure surfaces", 7},
		{"wait for login completion channel and context outcomes", 8},
		{"exchange code build failure and refresh save failure", 9},
		{"save auth marshal failure", 10},
		{"refresh rejection marshal failure", 11},
		{"refresh rejection directory creation failure", 12},
		{"refresh rejected ignores unreadable note", 13},
		{"clear refresh rejection surfaces removal failure", 14},
		{"corrupt record under refresh lock surfaces corruption", 15},
		{"save auth directory creation failure", 16},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runAuthFaultSeamCase(t, tt.selector)
		})
	}
}

func TestAuthStorageIOErrorsSurface(t *testing.T) {
	type ioErrResult struct {
		deleted bool
		err     error
	}
	tests := []struct {
		name  string
		path  func(stateDir string) string
		run   func(stateDir string) ioErrResult
		check func(t *testing.T, result ioErrResult)
	}{
		{
			name: "load auth unexpected read error",
			path: func(stateDir string) string { return AuthFilePath(stateDir, "openai") },
			run: func(stateDir string) ioErrResult {
				_, err := LoadAuth(stateDir, "openai")
				return ioErrResult{err: err}
			},
			check: func(t *testing.T, result ioErrResult) {
				if result.err == nil {
					t.Fatal("LoadAuth() error = nil, want read error")
				}
				if errors.Is(result.err, ErrAuthNotFound) || errors.Is(result.err, ErrAuthCorrupt) {
					t.Fatalf("LoadAuth() error = %v, want unexpected read error", result.err)
				}
			},
		},
		{
			name: "save auth write error",
			path: func(stateDir string) string { return AuthFilePath(stateDir, "openai") },
			run: func(stateDir string) ioErrResult {
				return ioErrResult{err: SaveAuth(stateDir, "openai", sampleAuthRecord())}
			},
			check: func(t *testing.T, result ioErrResult) {
				if result.err == nil {
					t.Fatal("SaveAuth() error = nil, want write error")
				}
			},
		},
		{
			name: "refresh rejection write error",
			path: func(stateDir string) string { return RefreshRejectionPath(stateDir, "openai") },
			run: func(stateDir string) ioErrResult {
				record := sampleAuthRecord()
				return ioErrResult{err: RecordRefreshRejection(stateDir, "openai", record, time.Now())}
			},
			check: func(t *testing.T, result ioErrResult) {
				if result.err == nil {
					t.Fatal("RecordRefreshRejection() error = nil, want write error")
				}
			},
		},
		{
			name: "delete auth remove error",
			path: func(stateDir string) string { return AuthFilePath(stateDir, "openai") },
			run: func(stateDir string) ioErrResult {
				deleted, err := DeleteAuth(stateDir, "openai")
				return ioErrResult{deleted: deleted, err: err}
			},
			check: func(t *testing.T, result ioErrResult) {
				if result.err == nil {
					t.Fatal("DeleteAuth() error = nil, want remove error")
				}
				if result.deleted {
					t.Fatal("DeleteAuth() deleted = true, want false")
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateDir := t.TempDir()
			path := tt.path(stateDir)
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatalf("MkdirAll(%q) error = %v", path, err)
			}
			if err := os.WriteFile(filepath.Join(path, "keep"), []byte("x"), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			tt.check(t, tt.run(stateDir))
		})
	}
}

func runAuthFaultSeamCase(t *testing.T, selector byte) {
	t.Helper()
	switch selector % 17 {
	case 0:
		old := randomRead
		randomRead = func([]byte) (int, error) { return 0, errAuthFaultRandom }
		t.Cleanup(func() { randomRead = old })
		if _, _, err := GeneratePKCE(); !errors.Is(err, errAuthFaultRandom) {
			t.Fatalf("GeneratePKCE() error = %v, want %v", err, errAuthFaultRandom)
		}
		if _, err := GenerateState(); !errors.Is(err, errAuthFaultRandom) {
			t.Fatalf("GenerateState() error = %v, want %v", err, errAuthFaultRandom)
		}
		if _, err := NewService(Config{}, nil).Login(context.Background(), t.TempDir(), "openai"); !errors.Is(err, errAuthFaultRandom) {
			t.Fatalf("Login() error = %v, want %v", err, errAuthFaultRandom)
		}
	case 1:
		old := randomRead
		calls := 0
		randomRead = func(p []byte) (int, error) {
			calls++
			if calls == 2 {
				return 0, errAuthFaultRandom
			}
			for i := range p {
				p[i] = byte(i)
			}
			return len(p), nil
		}
		t.Cleanup(func() { randomRead = old })
		if _, err := NewService(Config{}, nil).Login(context.Background(), t.TempDir(), "openai"); !errors.Is(err, errAuthFaultRandom) {
			t.Fatalf("Login() error = %v, want %v", err, errAuthFaultRandom)
		}
	case 2, 3:
		old := marshalDeviceRequest
		marshalDeviceRequest = func(any) ([]byte, error) { return nil, errAuthFaultMarshal }
		t.Cleanup(func() { marshalDeviceRequest = old })
		if selector%17 == 2 {
			if _, err := RequestDeviceCode(context.Background(), nil, Config{}); !errors.Is(err, errAuthFaultMarshal) {
				t.Fatalf("RequestDeviceCode() error = %v, want %v", err, errAuthFaultMarshal)
			}
		} else {
			if _, _, err := PollDeviceAuthOnce(context.Background(), nil, Config{}, DeviceCode{}); !errors.Is(err, errAuthFaultMarshal) {
				t.Fatalf("PollDeviceAuthOnce() error = %v, want %v", err, errAuthFaultMarshal)
			}
		}
	case 4:
		old := callbackListen
		callbackListen = func(context.Context, int) (net.Listener, error) {
			return faultBadListener{addr: cov_nonTCPAddr{}}, nil
		}
		t.Cleanup(func() { callbackListen = old })
		s, err := StartCallbackServer(context.Background(), Config{}, 0, "state")
		if err == nil {
			t.Fatal("StartCallbackServer() error = nil, want non-TCP listener failure")
		}
		if s != nil {
			t.Fatalf("StartCallbackServer() server = %v, want nil", s)
		}
	case 5:
		old := callbackListen
		callbackListen = func(context.Context, int) (net.Listener, error) {
			return faultBadListener{addr: &net.TCPAddr{}}, nil
		}
		t.Cleanup(func() { callbackListen = old })
		s, err := StartCallbackServer(context.Background(), Config{}, 0, "state")
		if err != nil {
			t.Fatal(err)
		}
		result, waitErr := s.Wait(context.Background())
		if !errors.Is(waitErr, errAuthFaultAccept) {
			t.Fatalf("Wait() error = %v, want %v", waitErr, errAuthFaultAccept)
		}
		if result.Code != "" || result.State != "" {
			t.Fatalf("Wait() result = %+v, want zero CallbackResult", result)
		}
	case 6:
		s := &CallbackServer{server: &http.Server{}}
		if err := s.Close(); err != nil {
			t.Fatalf("Close() error = %v, want nil", err)
		}
		if err := normalizeServerCloseError(http.ErrServerClosed); err != nil {
			t.Fatalf("normalizeServerCloseError(http.ErrServerClosed) = %v, want nil", err)
		}
	case 7:
		wantCommands := map[string][]string{
			"darwin":  {"open", "https://example.invalid"},
			"windows": {"rundll32", "url.dll,FileProtocolHandler", "https://example.invalid"},
			"linux":   {"xdg-open", "https://example.invalid"},
		}
		for _, goos := range []string{"darwin", "windows", "linux"} {
			cmd := browserCommand(goos, "https://example.invalid")
			if cmd == nil {
				t.Fatalf("browserCommand(%s) = nil", goos)
			}
			want := wantCommands[goos]
			if len(cmd.Args) != len(want) {
				t.Fatalf("browserCommand(%s) args = %v, want %v", goos, cmd.Args, want)
			}
			for i := range want {
				if cmd.Args[i] != want[i] {
					t.Fatalf("browserCommand(%s) args = %v, want %v", goos, cmd.Args, want)
				}
			}
		}
		t.Setenv("PATH", t.TempDir())
		if err := defaultBrowserOpener("https://example.invalid"); err == nil {
			t.Fatal("defaultBrowserOpener() error = nil, want missing opener error")
		}
	case 8:
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := waitForLoginCompletion(ctx, nil, make(chan callbackResult)); !errors.Is(err, context.Canceled) {
			t.Fatalf("waitForLoginCompletion(canceled ctx) error = %v, want context.Canceled", err)
		}
		ch := make(chan callbackResult, 1)
		ch <- callbackResult{err: context.Canceled}
		if _, err := waitForLoginCompletion(context.Background(), nil, ch); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waitForLoginCompletion(retired manual) error = %v, want context.DeadlineExceeded", err)
		}
		callback, manual := make(chan callbackResult, 1), make(chan callbackResult, 1)
		callback <- callbackResult{err: context.Canceled}
		manual <- callbackResult{err: context.Canceled}
		if _, err := waitForLoginCompletion(faultErrContext{Context: context.Background()}, callback, manual); !errors.Is(err, context.Canceled) {
			t.Fatalf("waitForLoginCompletion(retired channels) error = %v, want context.Canceled", err)
		}
	case 9:
		cfg := DefaultConfig()
		cfg.IssuerBaseURL = ":"
		if _, err := ExchangeCode(context.Background(), nil, cfg, TokenExchangeRequest{}); err == nil {
			t.Fatal("ExchangeCode() error = nil, want request-build failure")
		}
		state := t.TempDir()
		rec := sampleAuthRecord()
		rec.Expiry = time.Unix(0, 0)
		if err := SaveAuth(state, "openai", rec); err != nil {
			t.Fatal(err)
		}
		old := authMarshal
		authMarshal = func(any, string, string) ([]byte, error) { return nil, errAuthFaultRefreshSave }
		t.Cleanup(func() { authMarshal = old })
		s := newTestService(time.Now())
		s.refreshToken = func(context.Context, *http.Client, Config, RefreshTokenRequest) (TokenSet, error) {
			return TokenSet{AccessToken: "new"}, nil
		}
		if _, err := s.ResolveRuntimeCredentials(context.Background(), state, "openai"); !errors.Is(err, errAuthFaultRefreshSave) {
			t.Fatalf("ResolveRuntimeCredentials() error = %v, want %v", err, errAuthFaultRefreshSave)
		}
	case 10:
		old := authMarshal
		authMarshal = func(any, string, string) ([]byte, error) { return nil, errAuthFaultMarshal }
		t.Cleanup(func() { authMarshal = old })
		if err := SaveAuth(t.TempDir(), "openai", sampleAuthRecord()); !errors.Is(err, errAuthFaultMarshal) {
			t.Fatalf("SaveAuth() error = %v, want %v", err, errAuthFaultMarshal)
		}
	case 11:
		// A rejection whose timestamps cannot marshal to RFC 3339 (a
		// year outside [0,9999]) fails to become a note.
		at := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := RecordRefreshRejection(t.TempDir(), "openai", sampleAuthRecord(), at); err == nil {
			t.Fatal("RecordRefreshRejection with an out-of-range rejected-at unexpectedly succeeded")
		}
	case 12:
		old := authMkdirAll
		authMkdirAll = func(string, os.FileMode) error { return errAuthFaultMkdir }
		t.Cleanup(func() { authMkdirAll = old })
		if err := RecordRefreshRejection(t.TempDir(), "openai", sampleAuthRecord(), time.Now()); !errors.Is(err, errAuthFaultMkdir) {
			t.Fatalf("RecordRefreshRejection() error = %v, want %v", err, errAuthFaultMkdir)
		}
	case 13:
		// An unreadable note is not a refusal: RefreshRejected reports
		// false rather than trusting a note it cannot parse.
		state := t.TempDir()
		path := RefreshRejectionPath(state, "openai")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if RefreshRejected(state, "openai", sampleAuthRecord()) {
			t.Fatal("RefreshRejected reported a refusal from an unreadable note")
		}
	case 14:
		// clearRefreshRejection surfaces a removal failure that is not
		// the note's absence; its callers only treat it as best effort.
		state := t.TempDir()
		if err := os.MkdirAll(filepath.Join(RefreshRejectionPath(state, "openai"), "occupied"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := clearRefreshRejection(state, "openai"); err == nil {
			t.Fatal("clearRefreshRejection on a non-empty directory at the note path unexpectedly succeeded")
		}
	case 15:
		// A record corrupted between the pre-lock load and the
		// under-lock re-read fails the re-read. s.now is the last
		// collaborator invoked before the refresh lock is taken, so
		// corrupting there stands in single-goroutine for a concurrent
		// writer that breaks the record inside the refresh window.
		state := t.TempDir()
		rec := sampleAuthRecord()
		rec.Expiry = time.Unix(0, 0)
		if err := SaveAuth(state, "openai", rec); err != nil {
			t.Fatal(err)
		}
		stale := time.Now().Add(-time.Hour)
		s := newTestService(stale)
		corrupted := false
		s.now = func() time.Time {
			if !corrupted {
				corrupted = true
				if err := os.WriteFile(AuthFilePath(state, "openai"), []byte("corrupt"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			return stale
		}
		_, err := s.ResolveRuntimeCredentials(context.Background(), state, "openai")
		if !errors.Is(err, ErrAuthCorrupt) {
			t.Fatalf("ResolveRuntimeCredentials with a record corrupted under the refresh lock = %v, want ErrAuthCorrupt", err)
		}
	case 16:
		old := authMkdirAll
		authMkdirAll = func(string, os.FileMode) error { return errAuthFaultMkdir }
		t.Cleanup(func() { authMkdirAll = old })
		if err := SaveAuth(t.TempDir(), "openai", sampleAuthRecord()); !errors.Is(err, errAuthFaultMkdir) {
			t.Fatalf("SaveAuth() error = %v, want %v", err, errAuthFaultMkdir)
		}
	}
}
