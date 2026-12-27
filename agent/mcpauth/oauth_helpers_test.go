package mcpauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/internal/oauthservertest"
	"primeradiant.com/evener/internal/testwait"
)

// oauthScript exposes the shared scripted server's builder under the method
// names existing tests in this package use.
type oauthScript struct {
	*oauthservertest.Script
}

func newOAuthScript() *oauthScript {
	return &oauthScript{Script: oauthservertest.NewScript()}
}

func (s *oauthScript) handle(path string, responses ...oauthScriptResponse) *oauthScript {
	s.Handle(path, responses...)
	return s
}

func (s *oauthScript) handleJSON(path string, body any) *oauthScript {
	s.HandleJSON(path, body)
	return s
}

type oauthScriptResponse = oauthservertest.ScriptResponse
type oauthRecordedRequest = oauthservertest.RecordedRequest
type oauthRequestHold = oauthservertest.RequestHold

func newOAuthRequestHold(path string, at int) *oauthRequestHold {
	return oauthservertest.NewRequestHold(path, at)
}

// oauthTestServer wraps the shared scripted server with the fields existing
// tests in this package use to inspect or rewind scripted responses.
type oauthTestServer struct {
	*oauthservertest.Server
	script *oauthScript
	mu     sync.Locker
	served map[string]int
}

// startTLSOAuthTestServer starts a local TLS server that serves scripted PRM,
// AS metadata, token, registration, and document responses.
func startTLSOAuthTestServer(t *testing.T, script *oauthScript, holds ...*oauthRequestHold) *oauthTestServer {
	t.Helper()
	if script == nil {
		script = newOAuthScript()
	}
	server := oauthservertest.NewServer(t, script.Script, holds...)
	return &oauthTestServer{
		Server: server,
		script: script,
		mu:     server,
		served: server.Served(),
	}
}

func oauthAuthServerMetadata(issuer string) map[string]any {
	return oauthservertest.AuthServerMetadata(issuer)
}

func oauthAuthServerMetadataAt(base, issuer string) map[string]any {
	return oauthservertest.AuthServerMetadataAt(base, issuer)
}

func flowTestTokenSuccess(accessToken, refreshToken, scope string) map[string]any {
	return oauthservertest.TokenSuccess(accessToken, refreshToken, scope)
}

func newQuietTLSServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	return oauthservertest.QuietTLSServer(t, handler)
}

func newStoreTestRoot(t *testing.T) (*Store, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "mcp-oauth")
	store, err := OpenStore(root)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	return store, root
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, _ := newStoreTestRoot(t)
	return store
}

func saveStoreTestToken(t *testing.T, store *Store, record TokenRecord) {
	t.Helper()
	lock, err := store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock: %v", err)
	}
	defer lock.Unlock()
	if err := lock.Save(record); err != nil {
		t.Fatalf("TokenLock.Save: %v", err)
	}
}

func requireAuthErrorKind(t *testing.T, err error, want ...AuthErrorKind) *AuthError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected *AuthError (%v), got nil", want)
	}
	authErr, ok := errors.AsType[*AuthError](err)
	if !ok {
		t.Fatalf("error %v is not *AuthError", err)
	}
	if len(want) > 0 && !slices.Contains(want, authErr.Kind) {
		t.Fatalf("AuthError kind = %q, want %v (error: %v)", authErr.Kind, want, err)
	}
	return authErr
}

// oauthGate coordinates a scripted response with a test goroutine. Hold marks
// reached and blocks until Release; Wait blocks until reached or Release; Await
// blocks until the request context ends or Release.
type oauthGate struct {
	reached     chan struct{}
	released    chan struct{}
	reachOnce   sync.Once
	releaseOnce sync.Once
}

func newOAuthGate(t *testing.T) *oauthGate {
	t.Helper()
	gate := &oauthGate{
		reached:  make(chan struct{}),
		released: make(chan struct{}),
	}
	t.Cleanup(gate.Release)
	return gate
}

func (g *oauthGate) Reach() {
	g.reachOnce.Do(func() { close(g.reached) })
}

func (g *oauthGate) Reached() <-chan struct{} { return g.reached }

func (g *oauthGate) Release() {
	g.releaseOnce.Do(func() { close(g.released) })
}

func (g *oauthGate) Hold() {
	g.Reach()
	<-g.released
}

func (g *oauthGate) Wait() {
	select {
	case <-g.reached:
	case <-g.released:
	}
}

func (g *oauthGate) Await(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-g.released:
	}
}

type asyncGetResult struct {
	status int
	err    error
}

func startAsyncGet(client *http.Client, url string, done chan<- asyncGetResult) {
	go func() {
		resp, err := client.Get(url)
		status := 0
		if resp != nil {
			status = resp.StatusCode
			closeResponse(resp)
		}
		done <- asyncGetResult{status: status, err: err}
	}()
}

func getAsync(client *http.Client, url string) <-chan asyncGetResult {
	done := make(chan asyncGetResult, 1)
	startAsyncGet(client, url, done)
	return done
}

func TestScriptedOAuthServerHeldRequestKeepsReservedResponse(t *testing.T) {
	t.Parallel()

	script := newOAuthScript().handle("/held",
		oauthScriptResponse{JSON: map[string]int{"slot": 1}},
		oauthScriptResponse{JSON: map[string]int{"slot": 2}},
	)
	held := newOAuthRequestHold("/held", 1)
	server := startTLSOAuthTestServer(t, script, held)
	t.Cleanup(held.Release)

	type heldResponse struct {
		status int
		slot   int
		err    error
	}
	fetch := func() heldResponse {
		response, err := server.Client.Get(server.URL + "/held")
		if err != nil {
			return heldResponse{err: err}
		}
		defer response.Body.Close()
		var body struct {
			Slot int `json:"slot"`
		}
		err = json.NewDecoder(response.Body).Decode(&body)
		return heldResponse{status: response.StatusCode, slot: body.Slot, err: err}
	}

	firstResult := make(chan heldResponse, 1)
	go func() {
		firstResult <- fetch()
	}()
	testwait.Receive(t, "the first request to reach the held path", held.Held())
	second := fetch()
	held.Release()
	first := testwait.Receive(t, "the held request to return after release", firstResult)

	if first.err != nil || first.status != http.StatusOK {
		t.Fatalf("held request = %+v, want status %d", first, http.StatusOK)
	}
	if first.slot != 1 {
		t.Fatalf("held request slot = %d, want 1", first.slot)
	}
	if second.err != nil || second.status != http.StatusOK {
		t.Fatalf("concurrent request = %+v, want status %d", second, http.StatusOK)
	}
	if second.slot != 2 {
		t.Fatalf("concurrent request slot = %d, want 2", second.slot)
	}
}
