package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

// timeNowForTest is a fixed clock for tests that need deterministic timestamps
// without depending on wall-clock time.
func timeNowForTest() time.Time {
	return time.Unix(1_700_000_000, 0)
}

func remoteThreadSnapshotForTest(threads []appwire.Thread, complete bool) hubcore.RemoteThreadSnapshot {
	sources := make(map[string]hubcore.RemoteSourceSnapshot)
	for _, thread := range threads {
		sourceID := thread.Source
		if sourceID == "" {
			if ref, err := appwire.ParseRef(thread.Evener.Ref); err == nil {
				sourceID = ref.SourceID
			}
		}
		if sourceID == "" {
			continue
		}
		source := sources[sourceID]
		source.Threads = append(source.Threads, thread)
		source.Complete = complete
		sources[sourceID] = source
	}
	return hubcore.RemoteThreadSnapshot{Threads: threads, Complete: complete, Sources: sources}
}

func startAppwireTestDaemonWithProtocol(t *testing.T, dir, sessionID, protocolVersion string, register func(*appserver.Server)) *httptest.Server {
	t.Helper()
	app := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	if protocolVersion != appwire.ProtocolVersion {
		appserver.HandleTyped(app.Router(), appwire.MethodInitialize, func(_ context.Context, params appwire.InitializeParams) (appwire.InitializeResponse, error) {
			if params.ProtocolVersion != protocolVersion {
				return appwire.InitializeResponse{}, appwire.InvalidRequest(
					fmt.Sprintf("protocol version %q is incompatible; want %q", params.ProtocolVersion, protocolVersion),
				)
			}
			return appwire.InitializeResponse{ProtocolVersion: protocolVersion, SourceID: "local"}, nil
		})
	}
	appserver.HandleTyped(app.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		ref := params.Ref
		if ref == "" {
			ref = "local:" + sessionID
		}
		return appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID: sessionID, SessionID: sessionID, Source: "local",
			Status:        appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			ModelProvider: "gpt-5", CWD: "/tmp",
			Evener: appwire.EvenerThread{
				Ref: ref,
				Capabilities: appwire.ThreadCapabilities{
					Send: true, Steer: true, Interrupt: true, Compact: true,
					Clear: true, Shutdown: true, ChangeModel: true,
				},
			},
		}}, nil
	})
	if register != nil {
		register(app)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rpc" {
			http.NotFound(w, r)
			return
		}
		app.ServeWebSocket(w, r)
	}))
	writeRendezvous(t, dir, rendezvous.Entry{
		PID: 200, Address: strings.TrimPrefix(srv.URL, "http://"), Protocol: protocolVersion,
		Endpoint: "ws" + srv.URL[len("http"):] + "/rpc", SourceID: "local",
		ThreadID: sessionID, SessionID: sessionID, WorkingDir: "/tmp", Model: "gpt-5",
	})
	return srv
}

// perAddrProber returns a different (sessionID, status) per address. Used
// to stage a project with multiple live children in distinct states.
type perAddrProber struct {
	byAddr map[string]struct{ SessionID, Status string }
}

func (p perAddrProber) Probe(entry rendezvous.Entry) hubcore.ProbeResult {
	v, present := p.byAddr[entry.Address]
	if !present {
		return hubcore.ProbeResult{}
	}
	return hubcore.ProbeResult{SessionID: v.SessionID, Status: v.Status, OK: true}
}

// TestAssetsInvalidPathIs404 pins that the static asset handler maps an
// unreadable path — an invalid-UTF-8 byte that fs.ValidPath rejects — to a 404
// rather than the 500 a bare http.FileServer returns for fs.ErrInvalid. A
// merely-missing asset must also be 404. (Surfaced by FuzzWebHandler.)
func TestAssetsInvalidPathIs404(t *testing.T) {
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{HubAddr: "127.0.0.1:9180"})
	handler := web.Handler()
	for _, p := range []string{"/assets/%99", "/assets/%ff%fe", "/assets/missing.css"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: status=%d, want 404", p, rec.Code)
		}
	}
}

func TestLocalRouteID_CleanBreakAndExternalRefs(t *testing.T) {
	if !isLocalRouteID("02wMz5TxvEMoJEDTDGOTil") {
		t.Fatal("valid new session ID should be local")
	}
	for _, legacy := range []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV", "local:01ARZ3NDEKTSV4RRFFQ69G5FAV"} {
		if isLocalRouteID(legacy) {
			t.Fatalf("legacy local ref %q should not be local", legacy)
		}
	}
	if isLocalRouteID("codex:thread_abc") {
		t.Fatal("external source-qualified ref should not be classified as local")
	}
	if got := appRefFromRouteID("codex:thread_abc"); got != "codex:thread_abc" {
		t.Fatalf("external ref was rewritten: %q", got)
	}

}

// injectMetasForTest replaces the past index with one holding the given metas.
func (s *WebServer) injectMetasForTest(metas []schema.SessionMeta) {
	idx := hubcore.NewPastIndex("")
	idx.SeedForTest(metas)
	s.cfg.Past = idx
}

// seedSessionImageWebServer seeds one saved session whose transcript records
// turns and returns a test web server configured over the rebuilt past index.
func seedSessionImageWebServer(t *testing.T, projectSlug, sessionID, originalPrompt string, turns ...schema.Turn) *WebServer {
	t.Helper()
	root := t.TempDir()
	proj := filepath.Join(root, "projects", projectSlug)
	if err := os.MkdirAll(filepath.Join(proj, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(proj, schema.SessionMeta{
		ID: sessionID, UpdatedAt: time.Now(), OriginalPrompt: originalPrompt,
	}); err != nil {
		t.Fatal(err)
	}
	tpath := filepath.Join(proj, "sessions", sessionID+".transcript.jsonl")
	tw, err := transcript.NewWriter(tpath, transcript.Header{
		SessionID: sessionID, ProfileID: "openai", Model: "gpt-5",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range turns {
		if _, err := tw.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	return newTestWebServerWithConfig(t, hubcore.WebConfig{
		HubAddr: "127.0.0.1:9180",
		Roster:  hubcore.NewRoster(t.TempDir(), nil),
		Past:    idx,
	})
}

// getSessionImage sends a GET for /s/<sessionID>/images/<imagePath> through
// web and returns the recorded response.
func getSessionImage(t *testing.T, web *WebServer, sessionID, imagePath string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/s/"+sessionID+"/images/"+imagePath, nil)
	req.Host = "127.0.0.1:9180"
	rec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec, req)
	return rec
}

func TestWeb_SessionImage_ServesShaReferencedImagesFromTurns(t *testing.T) {
	inputImage := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'p', 'a', 'y', 'l', 'o', 'a', 'd'}
	toolResultImage := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 't', 'o', 'o', 'l'}
	tests := []struct {
		name           string
		projectSlug    string
		sessionID      string
		originalPrompt string
		image          []byte
		turn           schema.Turn
	}{
		{
			// TestWeb_SessionImage_ServesShaReferencedInputImage verifies that USER_INPUT
			// image bytes can be fetched lazily via /s/<id>/images/<sha>.
			name:           "USER_INPUT image",
			projectSlug:    "project-x-0123456789",
			sessionID:      "02wMz5TxvHIJQPOuIBJQct",
			originalPrompt: "image demo",
			image:          inputImage,
			turn: schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "what color?"},
				{Kind: llm.ContentImage, Image: &llm.ImageData{Data: inputImage, MediaType: "image/png"}},
			}}),
		},
		{
			name:           "tool-result image",
			projectSlug:    "project-toolimg-0000000000",
			sessionID:      "02wMz5TxvIl3yzzcpdlu4x",
			originalPrompt: "tool image demo",
			image:          toolResultImage,
			turn: schema.Turn{
				Kind: schema.TurnToolResults,
				Message: llm.Message{Role: llm.RoleTool, ToolCallID: "call_img", Content: []llm.ContentPart{{
					Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{
						ToolCallID:     "call_img",
						Name:           "screenshot",
						Content:        "captured image",
						ImageData:      toolResultImage,
						ImageMediaType: "image/png",
					},
				}}},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			web := seedSessionImageWebServer(t, tc.projectSlug, tc.sessionID, tc.originalPrompt, tc.turn)
			wantSha := imageSha(tc.image)
			rec := getSessionImage(t, web, tc.sessionID, wantSha)
			if rec.Code != http.StatusOK {
				t.Fatalf("image status=%d, body=%q", rec.Code, rec.Body.String())
			}
			if !bytes.Equal(rec.Body.Bytes(), tc.image) {
				t.Errorf("image bytes mismatch: got %d bytes, want %d", rec.Body.Len(), len(tc.image))
			}
			if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
				t.Errorf("Content-Type=%q, want image/png", ct)
			}
		})
	}
}

// TestWeb_SessionImage_BadSha verifies that non-hex sha paths get 400.
func TestWeb_SessionImage_BadSha(t *testing.T) {
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{
		HubAddr: "127.0.0.1:9180",
		Roster:  hubcore.NewRoster(t.TempDir(), nil),
		Past:    hubcore.NewPastIndex(""),
	})
	rec := getSessionImage(t, web, "01ABC", "not-hex")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status=%d, want 400 (body=%q)", rec.Code, rec.Body.String())
	}
}

// TestWeb_SessionImage_UnknownSha verifies 404 when the sha isn't in any
// USER_INPUT turn for the session.
func TestWeb_SessionImage_UnknownSha(t *testing.T) {
	web := seedSessionImageWebServer(t, "project-y-0123456789", "02wMz5TxvKDoXaaLN6ENX1", "", schema.NewTurn(schema.TurnUserInput, llm.User("text only")))

	allZeros := strings.Repeat("0", 64)
	rec := getSessionImage(t, web, "02wMz5TxvKDoXaaLN6ENX1", allZeros)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status=%d, want 404 (body=%q)", rec.Code, rec.Body.String())
	}
}

func testRawJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestWeb_ThreadDocument_SecurityHeaders(t *testing.T) {
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{
		HubAddr: "127.0.0.1:9180",
		Roster:  hubcore.NewRoster(t.TempDir(), nil),
		Past:    hubcore.NewPastIndex(""),
	})

	req := httptest.NewRequest(http.MethodGet, "/thread/anysession", nil)
	req.Host = "127.0.0.1:9180"
	rec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec, req)

	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'self'") {
		t.Fatalf("thread document should preserve same-origin frame policy, CSP=%q", csp)
	}
}

func TestWeb_APIHealth(t *testing.T) {
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{
		HubAddr: "127.0.0.1:9180",
		RunDir:  "/tmp/evener-run",
		Past:    closeOnCleanup(t, hubcore.NewPastIndex("/tmp/state/projects/*")),
	})
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.Host = "127.0.0.1:9180"
	rec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"mobile_api_version":1`) {
		t.Fatalf("health JSON missing mobile API version: %s", rec.Body.String())
	}
	var got hubapi.HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Version == "" || got.HubAddr != "127.0.0.1:9180" {
		t.Fatalf("unexpected health: %+v", got)
	}
	// Anyone can read this reply, so it names no path on the hub's machine.
	for _, path := range []string{"/tmp/evener-run", "/tmp/state"} {
		if strings.Contains(rec.Body.String(), path) {
			t.Fatalf("health body %q names the hub path %s", rec.Body.String(), path)
		}
	}
	if !got.Capabilities.TranscriptFollow {
		t.Fatalf("missing capabilities: %+v", got.Capabilities)
	}
	// The self-update restart poll reads this endpoint to spot the new hub.
	if cache := rec.Header().Get("Cache-Control"); cache != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cache)
	}
}

func TestWeb_APIHealthReportsWebAppBuilt(t *testing.T) {
	cases := []struct {
		name      string
		dist      fs.FS
		built     bool
		pageRoute int
	}{
		{"built", spaDist(), true, http.StatusOK},
		{"unbuilt", unbuiltDist(), false, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			web := newTestWebServerWithDist(t, tc.dist)

			health := authedGet(t, web, "/api/health")
			if health.Code != http.StatusOK {
				t.Fatalf("health status=%d body=%q", health.Code, health.Body.String())
			}
			var got hubapi.HealthResponse
			if err := json.Unmarshal(health.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode health: %v", err)
			}
			if got.WebAppBuilt != tc.built {
				t.Fatalf("web_app_built = %t, want %t (body=%s)", got.WebAppBuilt, tc.built, health.Body.String())
			}
			// The JSON key is the wire contract, so pin it in its raw form.
			if want := fmt.Sprintf(`"web_app_built":%t`, tc.built); !strings.Contains(health.Body.String(), want) {
				t.Fatalf("health body %q lacks %s", health.Body.String(), want)
			}

			if page := authedGet(t, web, "/"); page.Code != tc.pageRoute {
				t.Fatalf("GET / status=%d, want %d", page.Code, tc.pageRoute)
			}
		})
	}
}

func TestWeb_APIHealthExposesBuildIdentity(t *testing.T) {
	// Verify /api/health includes the backend git SHA.
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{
		HubAddr: "127.0.0.1:9180",
	})
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.Host = "127.0.0.1:9180"
	rec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	var got hubapi.HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// BackendGitSha must mirror buildinfo.GitSHA exactly: empty under this
	// unstamped test binary (dev build), and precisely the stamped value when
	// the build has one. The handler reads the var at request time
	// (web_api.go handleAPIHealth), so stamping it in-process proves the wiring
	// end to end - the save/set/restore pattern buildinfo's own tests use.
	if got.BackendGitSha != buildinfo.GitSHA {
		t.Fatalf("BackendGitSha = %q, want buildinfo.GitSHA %q (unstamped test build)", got.BackendGitSha, buildinfo.GitSHA)
	}
	savedSHA := buildinfo.GitSHA
	buildinfo.GitSHA = "0123456789abcdef"
	t.Cleanup(func() { buildinfo.GitSHA = savedSHA })
	rec2 := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("stamped: status=%d body=%q", rec2.Code, rec2.Body.String())
	}
	var stamped hubapi.HealthResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &stamped); err != nil {
		t.Fatalf("stamped: decode: %v", err)
	}
	if stamped.BackendGitSha != "0123456789abcdef" {
		t.Fatalf("stamped: BackendGitSha = %q, want %q", stamped.BackendGitSha, "0123456789abcdef")
	}
	// Pin the raw wire key too: decoding through hubapi.HealthResponse alone
	// would round-trip a renamed json tag invisibly (both reviewers of kata
	// k22d flagged the unpinned key).
	if !strings.Contains(rec2.Body.String(), `"backend_git_sha":"0123456789abcdef"`) {
		t.Fatalf("stamped: body %q lacks the backend_git_sha wire key with the stamped value", rec2.Body.String())
	}
}

// A server built with a resume-lock registry serializes resumes through that
// registry, so the RPC auto-resume path and the web path exclude each other.
func TestLockForSessionUsesTheConfiguredResumeLocks(t *testing.T) {
	registry := hubcore.NewResumeLocks()
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", ResumeLocks: registry})
	lock := web.lockForSession("s1")
	if web.cfg.ResumeLocks != registry {
		t.Fatal("NewWebServer replaced the configured resume-lock registry")
	}
	if want := registry.For("s1"); lock != want {
		t.Fatalf("lockForSession = %p, configured registry lock = %p", lock, want)
	}
}

func webCoreRequest(t *testing.T, web *WebServer, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec, req)
	return rec
}

func TestWebCoreAPIHelpersAndRoutes(t *testing.T) {
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{})
	firstLock := web.lockForSession("a")
	if firstLock != web.lockForSession("a") {
		t.Fatal("session lock was not stable")
	}
	if firstLock == web.lockForSession("b") {
		t.Fatal("different sessions share one lock")
	}

	// An asset path fs.ValidPath rejects is not found; a valid one reaches the
	// file server.
	for _, tc := range []struct {
		target string
		want   int
	}{
		{"/ok", http.StatusNoContent},
		{"/%ff", http.StatusNotFound},
	} {
		rec := httptest.NewRecorder()
		validAssetPath(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })).
			ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.target, nil))
		if rec.Code != tc.want {
			t.Fatalf("validAssetPath %s = %d, want %d", tc.target, rec.Code, tc.want)
		}
	}

	for _, tc := range []struct{ id, wantRef, wantCanonical string }{
		{id: "bare", wantRef: "local:bare", wantCanonical: "bare"},
		{id: "local:thread", wantRef: "local:thread", wantCanonical: "thread"},
		{id: "remote:thread", wantRef: "remote:thread", wantCanonical: "remote:thread"},
	} {
		if got := appRefFromRouteID(tc.id); got != tc.wantRef {
			t.Fatalf("appRefFromRouteID(%q) = %q, want %q", tc.id, got, tc.wantRef)
		}
		if got := canonicalRouteID(tc.id); got != tc.wantCanonical {
			t.Fatalf("canonicalRouteID(%q) = %q, want %q", tc.id, got, tc.wantCanonical)
		}
	}

	// Pure wire/diagnostic helpers.
	for _, tc := range []struct {
		code int
		want int
	}{
		{appwire.CodeInvalidParams, 400}, {appwire.CodeInvalidRequest, 400},
		{appwire.CodeMethodNotFound, 404}, {appwire.CodeConflict, 409},
		{appwire.CodeUnavailable, 503}, {appwire.CodeInternalError, 500},
		{12345, 418},
	} {
		if got := statusForWireError(appwire.WireError{Code: tc.code}, 418); got != tc.want {
			t.Fatalf("statusForWireError(%d)=%d, want %d", tc.code, got, tc.want)
		}
	}
	if got := evenerErrorInfoFromData(map[string]any{"evenerErrorInfo": "map"}); got != "map" {
		t.Fatal(got)
	}
	if got := evenerErrorInfoFromData(map[string]any{"evenerErrorInfo": 2}); got != "" {
		t.Fatal(got)
	}
	if got := evenerErrorInfoFromData(nil); got != "" {
		t.Fatal(got)
	}
	if got := evenerErrorInfoFromData(appwire.ErrorData{EvenerErrorInfo: appwire.ErrorInfo("typed")}); got != "typed" {
		t.Fatal(got)
	}

	// Every page route not claimed by a specific handler, whatever its method,
	// answers with the SPA shell that "/" answers with: client routing owns the
	// path. Whether that shell is built is the one thing that varies by build.
	shell := webCoreRequest(t, web, http.MethodGet, "/", "")
	if shell.Code != http.StatusOK && shell.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET / = %d, want the app shell or its not-built answer", shell.Code)
	}
	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, "/new?dir=%20/tmp/x%20&prompt=hello"},
		{http.MethodGet, "/missing"},
		{http.MethodPost, "/_partials/workspace/empty"},
		{http.MethodGet, "/_partials/unknown"},
		{http.MethodGet, "/_partials/s/"},
		{http.MethodGet, "/_partials/s/id/unknown"},
	} {
		rec := webCoreRequest(t, web, tc.method, tc.target, "")
		if rec.Code != shell.Code || rec.Body.String() != shell.Body.String() {
			t.Fatalf("%s %s = %d, want the shell's %d", tc.method, tc.target, rec.Code, shell.Code)
		}
	}

	for _, tc := range []struct {
		method, target string
		want           int
	}{
		{http.MethodGet, "/manifest.webmanifest", http.StatusOK},
		{http.MethodGet, "/api/health", http.StatusOK},
		{http.MethodPost, "/api/health", http.StatusMethodNotAllowed},
	} {
		if rec := webCoreRequest(t, web, tc.method, tc.target, ""); rec.Code != tc.want {
			t.Fatalf("%s %s = %d, want %d", tc.method, tc.target, rec.Code, tc.want)
		}
	}
}

// A session page is the SPA shell, its image route is the only sub-route, and
// everything else under /s/{id}, including the retired form actions, is not
// found, whatever the method.
func TestSessionRoutesServeOnlyTheShellAndImages(t *testing.T) {
	handler := newSandbox(t).Web.Handler()
	do := func(method, target string) int {
		req := httptest.NewRequest(method, target, nil)
		req.Host = "127.0.0.1:9180"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	for _, target := range []string{"/s/", "/s/" + sandboxSessionID + "/steer", "/s/" + sandboxSessionID + "/queue", "/s/" + sandboxSessionID + "/drain-as-steer", "/s/" + sandboxSessionID + "/promote-queued"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			if got := do(method, target); got != http.StatusNotFound {
				t.Errorf("%s %s = %d, want 404", method, target, got)
			}
		}
	}
	if got := do(http.MethodGet, "/s/"+sandboxSessionID); got == http.StatusNotFound {
		t.Errorf("GET session page = 404, want the SPA shell")
	}
}

func TestWebDebugSubscriptionsRequiresAuthentication(t *testing.T) {
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{AuthToken: "debug-secret"})
	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	rec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d, want 401", rec.Code)
	}
}

func TestWebDebugSubscriptionsReturnsLiveRegistrySnapshot(t *testing.T) {
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{AuthToken: "debug-secret"})
	seedSubscription(t, web.appRPC, "local:thread-http")

	req := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	req.Header.Set("Authorization", "Bearer debug-secret")
	rec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %q, want 200", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	var got appserver.SubscriptionDebugSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode snapshot: %v (body %q)", err, rec.Body.String())
	}
	if len(got.Subscriptions) != 1 || got.Subscriptions[0].ConnectionID == "" || got.Subscriptions[0].ThreadID != "local:thread-http" || got.Subscriptions[0].Buffering {
		t.Fatalf("subscriptions = %+v", got.Subscriptions)
	}
}

// fetchManifest reads the manifest with the given headers and returns the id
// and start_url an installed app would keep.
func fetchManifest(t *testing.T, hub http.Handler, headers http.Header) (id, startURL string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil)
	req.Header = headers
	rec := httptest.NewRecorder()
	hub.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest status: %d, body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/manifest+json") {
		t.Errorf("manifest content-type: %q, want application/manifest+json", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("manifest Cache-Control = %q, want no-store", cc)
	}
	var m struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		StartURL string `json:"start_url"`
		Scope    string `json:"scope"`
		Display  string `json:"display"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("manifest is not valid JSON: %v\nbody=%q", err, rec.Body.String())
	}
	if m.Name == "" || m.Scope != "/" || m.Display != "standalone" {
		t.Errorf("manifest lost its base fields: %+v", m)
	}
	return m.ID, m.StartURL
}

// openSignInLink opens a sign-in link in a browser holding the given cookies
// and returns the one cookie the hub sets.
func openSignInLink(t *testing.T, hub http.Handler, link string, cookies ...*http.Cookie) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, link, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	hub.ServeHTTP(rec, req)
	set := rec.Result().Cookies()
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/" || len(set) != 1 {
		t.Fatalf("sign-in link: status %d to %q with %d cookies, want 302 to / with 1", rec.Code, rec.Header().Get("Location"), len(set))
	}
	return set[0]
}

// A home-screen launch on iOS has its own cookie jar, separate from the
// browser that installed the app, so start_url must sign it in by itself. It
// does so with the installing browser's own secret, never the hub token.
func TestWeb_Manifest_StartURLJoinsTheRequestingBrowsersSession(t *testing.T) {
	const token = "test-token-abc123"
	hub := newTestWebServerWithConfig(t, hubcore.WebConfig{AuthToken: token, Past: hubcore.NewPastIndex("")}).Handler()

	anon := httptest.NewRecorder()
	hub.ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil))
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous manifest fetch: status %d, want 401", anon.Code)
	}

	signedIn := openSignInLink(t, hub, "/auth/"+token)
	holdingToken := &http.Cookie{Name: signedIn.Name, Value: token}
	for name, cookie := range map[string]*http.Cookie{"own secret": signedIn, "cookie still holding the hub token": holdingToken} {
		t.Run(name, func(t *testing.T) {
			_, startURL := fetchManifest(t, hub, http.Header{"Cookie": {cookie.String()}})
			if strings.Contains(startURL, token) {
				t.Fatal("start_url hands a browser the hub token")
			}
			app := openSignInLink(t, hub, startURL)
			if app.Value == token || (cookie == signedIn && app.Value != signedIn.Value) {
				t.Fatal("the installed app did not join the browser's session")
			}
			if again := openSignInLink(t, hub, startURL, app); again.Value != app.Value {
				t.Error("a relaunch changed the installed app's session")
			}
			if _, got := fetchManifest(t, hub, http.Header{"Cookie": {app.String()}}); got != startURL {
				t.Error("the installed app is offered a different link than it was installed with")
			}
		})
	}
}

// Browsers identify an installed app by the manifest's id, or by start_url when
// there is none. start_url differs per browser session, so the id must not.
func TestWeb_Manifest_AppIdentityIsTheSameForEverySession(t *testing.T) {
	const token = "test-token-abc123"
	guarded := newTestWebServerWithConfig(t, hubcore.WebConfig{AuthToken: token, Past: hubcore.NewPastIndex("")}).Handler()
	open := newTestWebServerWithConfig(t, hubcore.WebConfig{Past: hubcore.NewPastIndex("")}).Handler()
	first := openSignInLink(t, guarded, "/auth/"+token)
	second := openSignInLink(t, guarded, "/auth/"+token)
	if first.Value == second.Value {
		t.Fatal("two sign-ins shared one session")
	}
	for name, tc := range map[string]struct {
		hub     http.Handler
		headers http.Header
	}{
		"first session":  {guarded, http.Header{"Cookie": {first.String()}}},
		"second session": {guarded, http.Header{"Cookie": {second.String()}}},
		"bearer client":  {guarded, http.Header{"Authorization": {"Bearer " + token}}},
		"guard disabled": {open, http.Header{}},
	} {
		t.Run(name, func(t *testing.T) {
			if id, _ := fetchManifest(t, tc.hub, tc.headers); id != "/" {
				t.Fatal("the installed app's identity is not the hub's root")
			}
		})
	}
}

// A bearer client already holds the hub token, and the native app builds its
// direct sign-in link from this manifest. It gets back what it presented.
func TestWeb_Manifest_BearerClientGetsAWorkingLink(t *testing.T) {
	const token = "test-token-abc123"
	hub := newTestWebServerWithConfig(t, hubcore.WebConfig{AuthToken: token, Past: hubcore.NewPastIndex("")}).Handler()
	_, startURL := fetchManifest(t, hub, http.Header{"Authorization": {"Bearer " + token}})
	if startURL != "/auth/"+token+"?next=%2F" {
		t.Fatal("a bearer client's link does not carry the credential it presented")
	}
	if cookie := openSignInLink(t, hub, startURL); cookie.Value == token {
		t.Fatal("the browser cookie holds the hub token")
	}
}

// With the guard disabled (empty token, e.g. tests / loopback dev), the
// manifest still serves and just points start_url at the app root.
func TestWeb_Manifest_NoTokenServesPlainStartURL(t *testing.T) {
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{Past: hubcore.NewPastIndex("")})
	req := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil)
	req.Header.Set("Authorization", "Bearer unchecked") // /auth would refuse it
	rec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("manifest status: %d", rec.Code)
	}
	var m struct {
		StartURL string `json:"start_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("manifest is not valid JSON: %v", err)
	}
	if m.StartURL != "/" {
		t.Errorf("start_url without a token should be \"/\", got %q", m.StartURL)
	}
}

// Tests for POST /s/<id>/promote-queued (issue #22): the hub REST fallback
// for the queue-preview row's promote action. The hub relays the index to
// the daemon's turn/promoteQueuedAsSteer; failures surface honestly (400 on
// a malformed body, 404 when the session isn't live, the daemon's Conflict
// when the turn already ended or the index no longer resolves).

// Tests for POST /s/<id>/cancel-queued (issue #23): the hub REST fallback
// for the queue-preview row's cancel action (and the removal half of the
// row's edit action). The hub relays the index to the daemon's
// turn/cancelQueued and passes the removed-text echo back to the client;
// failures surface honestly (400 on a malformed body, 404 when the session
// isn't live, the daemon's Conflict when the index no longer resolves or
// the queue shifted under the client's snapshot, review F1).

// queuedRowRecordingSource is a scripted remote source that records the
// queued-row params (promote or cancel) it was asked to relay.
type queuedRowRecordingSource struct {
	*scriptedAppSource
	gotIndex      int
	gotExpectedID string
	calls         int
	removedText   string
}

func (s *queuedRowRecordingSource) PromoteQueuedAsSteer(_ context.Context, params appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	s.calls++
	s.gotIndex = params.Index
	s.gotExpectedID = params.ExpectedEntryID
	return appwire.TurnPromoteQueuedAsSteerResponse{}, nil
}

func (s *queuedRowRecordingSource) CancelQueued(_ context.Context, params appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
	s.calls++
	s.gotIndex = params.Index
	s.gotExpectedID = params.ExpectedEntryID
	return appwire.TurnCancelQueuedResponse{RemovedText: s.removedText}, nil
}

func newPromoteThread() appwire.Thread {
	return appwire.Thread{
		ID: "thread-1", SessionID: "thread-1", Source: "remote", Name: "promote test",
		CWD: "/work/project", ModelProvider: "provider/model",
		Status: appwire.ThreadStatus{Type: "active"},
		Turns:  []appwire.Turn{{ID: "turn-1", Status: appwire.TurnStatusCompleted}},
		Evener: appwire.EvenerThread{Ref: "remote:thread-1", ActiveTurnID: "turn-2",
			Capabilities: appwire.ThreadCapabilities{Steer: true, Queue: true}},
	}
}

// newCancelThread uses the REALISTIC mid-turn capability set (review C1):
// Send is false while a turn is in flight — exactly when the queue preview
// and its cancel/edit buttons exist. An earlier draft of this test stubbed
// the impossible combination {Send:true, Steer:true, Queue:true}, which
// masked that gating cancel on the Send capability 503'd every real
// mid-turn cancel/edit.
func newCancelThread() appwire.Thread {
	return appwire.Thread{
		ID: "thread-1", SessionID: "thread-1", Source: "remote", Name: "cancel test",
		CWD: "/work/project", ModelProvider: "provider/model",
		Status: appwire.ThreadStatus{Type: "active"},
		Turns:  []appwire.Turn{{ID: "turn-1", Status: appwire.TurnStatusCompleted}},
		Evener: appwire.EvenerThread{Ref: "remote:thread-1", ActiveTurnID: "turn-2",
			Capabilities: appwire.ThreadCapabilities{Send: false, Steer: true, Queue: true}},
	}
}

// newQueuedRowRelayServer registers source and returns the hub app server the
// queued-row relay tests dispatch through.
func newQueuedRowRelayServer(source *queuedRowRecordingSource) *appserver.Server {
	registry := appsource.NewRegistry()
	registry.Add(source)
	return newHubAppServer(hubcore.WebConfig{Past: hubcore.NewPastIndex("")}, registry)
}

// TestHubRPCPromoteQueuedAsSteerRelays drives the appwire RPC path: the hub
// app server must route turn/promoteQueuedAsSteer to the source owning the
// ref, forwarding the index, and reject a negative index client-side.
func TestHubRPCPromoteQueuedAsSteerRelays(t *testing.T) {
	source := &queuedRowRecordingSource{
		scriptedAppSource: &scriptedAppSource{id: "remote", thread: newPromoteThread()},
		gotIndex:          -1,
	}
	server := newQueuedRowRelayServer(source)
	dispatch := func(params appwire.TurnPromoteQueuedAsSteerParams) error {
		_, err := dispatchAppwire[any](context.Background(), t, server.Router(), appwire.MethodTurnPromoteQueuedAsSteer, params)
		return err
	}

	if err := dispatch(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "thread-1", Ref: "remote:thread-1", Index: 2, ExpectedEntryID: "q_9_def"}); err != nil {
		t.Fatalf("dispatch promote: %v", err)
	}
	if source.calls != 1 || source.gotIndex != 2 {
		t.Fatalf("promote relay calls=%d index=%d, want 1/2", source.calls, source.gotIndex)
	}
	if source.gotExpectedID != "q_9_def" {
		t.Fatalf("promote relay expectedEntryId=%q, want q_9_def", source.gotExpectedID)
	}

	err := dispatch(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "thread-1", ExpectedEntryID: "test-entry", Ref: "remote:thread-1", Index: -1})
	if err == nil {
		t.Fatal("expected error for negative index")
	}
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("err=%v, want InvalidParams wire error", err)
	}
	if source.calls != 1 {
		t.Fatalf("source called %d times after negative index, want 1", source.calls)
	}
}

// TestHubRPCCancelQueuedRelays drives the appwire RPC path: the hub app
// server must route turn/cancelQueued to the source owning the ref,
// forwarding the index and echoing the removal, and reject a negative index
// client-side. The scripted thread carries the realistic mid-turn caps
// {Send:false, Steer:true, Queue:true} (review C1), so this also pins that
// the relay gates on Queue — a Send-gated relay would 503 here.
func TestHubRPCCancelQueuedRelays(t *testing.T) {
	source := &queuedRowRecordingSource{
		scriptedAppSource: &scriptedAppSource{id: "remote", thread: newCancelThread()},
		gotIndex:          -1,
	}
	source.removedText = "echo me"
	server := newQueuedRowRelayServer(source)
	dispatch := func(params appwire.TurnCancelQueuedParams) (any, error) {
		return dispatchAppwire[any](context.Background(), t, server.Router(), appwire.MethodTurnCancelQueued, params)
	}

	result, err := dispatch(appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "thread-1", Ref: "remote:thread-1", Index: 2, ExpectedEntryID: "q_9_def"})
	if err != nil {
		t.Fatalf("dispatch cancel: %v", err)
	}
	if source.calls != 1 || source.gotIndex != 2 {
		t.Fatalf("cancel relay calls=%d index=%d, want 1/2", source.calls, source.gotIndex)
	}
	if source.gotExpectedID != "q_9_def" {
		t.Fatalf("cancel relay expectedEntryId=%q, want q_9_def", source.gotExpectedID)
	}
	resp, ok := result.(appwire.TurnCancelQueuedResponse)
	if !ok {
		t.Fatalf("result type=%T, want TurnCancelQueuedResponse", result)
	}
	if resp.RemovedText != "echo me" {
		t.Fatalf("removedText=%q, want echo me", resp.RemovedText)
	}

	_, err = dispatch(appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "thread-1", ExpectedEntryID: "test-entry", Ref: "remote:thread-1", Index: -1})
	if err == nil {
		t.Fatal("expected error for negative index")
	}
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("err=%v, want InvalidParams wire error", err)
	}
	if source.calls != 1 {
		t.Fatalf("source called %d times after negative index, want 1", source.calls)
	}
}

// writeMCPFixture writes a minimal .mcp.json file with one stdio server and
// one http server, matching mcpprobe's own test fixtures for a
// deterministic available/unreachable pair.
func writeMCPFixture(t *testing.T, dir, stdioCommand, httpURL string) string {
	t.Helper()
	path := filepath.Join(dir, "mcp.json")
	data := `{"mcpServers": {
		"local-tool": {"command": "` + stdioCommand + `"},
		"remote-api": {"type": "http", "url": "` + httpURL + `"}
	}}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("writing mcp.json fixture: %v", err)
	}
	return path
}

// refusedURL returns an http:// URL nobody is listening on: bind a loopback
// listener, then close it immediately, mirroring mcpprobe's own
// TestProbe_ConnectionRefused_Unreachable fixture.
//
// The port is picked on 127.0.0.2 because the kernel can hand a port freed on
// 127.0.0.1 to a parallel httptest server before the probe dials it, which
// turns a refused-connection probe into a success. A socket bound to 127.0.0.1
// does not answer connections addressed to 127.0.0.2, so no such server can
// answer this one. A dial to the closed 127.0.0.2 port is refused immediately
// rather than dropped, so the probe still reports the connection failure its
// callers assert. A host that cannot bind the alias skips rather than fails.
func refusedURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.2:0")
	if errors.Is(err, syscall.EADDRNOTAVAIL) {
		t.Skipf("host cannot bind loopback alias: %v", err)
	}
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("closing listener: %v", err)
	}
	return "http://" + addr
}

func TestTildeHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{name: "under home", path: filepath.Join(home, "projects", "evener"), want: "~/projects/evener"},
		{name: "home itself", path: home, want: "~"},
		{name: "outside home", path: "/etc/passwd", want: "/etc/passwd"},
		{name: "sibling sharing the home prefix", path: home + "b", want: home + "b"},
		{name: "below a sibling sharing the home prefix", path: filepath.Join(home+"b", "x"), want: filepath.Join(home+"b", "x")},
	} {
		if got := tildeHome(tc.path); got != tc.want {
			t.Errorf("%s: tildeHome(%q) = %q, want %q", tc.name, tc.path, got, tc.want)
		}
	}
}

func TestFileSizeHuman(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, tc := range []struct {
		size int64
		want string
	}{
		{0, "0 B"},
		{1<<10 - 1, "1023 B"},
		{1 << 10, "1 KB"},
		{2 << 10, "2 KB"},
		{1<<20 - 1, "1023 KB"},
		{1 << 20, "1 MB"},
		{2 << 20, "2 MB"},
		{1<<30 - 1, "1023 MB"},
		{1 << 30, "1 GB"},
	} {
		path := filepath.Join(dir, fmt.Sprintf("size-%d", tc.size))
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		// A sparse file reaches the gigabyte boundary without writing the bytes.
		if err := os.Truncate(path, tc.size); err != nil {
			t.Fatal(err)
		}
		if got := fileSizeHuman(path); got != tc.want {
			t.Errorf("fileSizeHuman(%d bytes) = %q, want %q", tc.size, got, tc.want)
		}
	}
	if got := fileSizeHuman(filepath.Join(dir, "missing")); got != "" {
		t.Errorf("fileSizeHuman(missing) = %q, want empty", got)
	}
}

// Files younger than two minutes read alike. Older ones count minutes for two
// hours, then hours for two days, then days, so ages one unit apart read
// differently up to each boundary.
func TestFileAgeHuman(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	aged := func(age time.Duration) string {
		t.Helper()
		path := filepath.Join(dir, fmt.Sprintf("aged-%d", age))
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		return fileAgeHuman(path)
	}
	recent := aged(0)
	if recent == "" {
		t.Fatal("fileAgeHuman(just written) is empty, want an age")
	}
	if got := aged(time.Minute); got != recent {
		t.Errorf("fileAgeHuman(1m) = %q, want the %q of a file just written", got, recent)
	}
	seen := map[string]time.Duration{recent: 0}
	for _, age := range []time.Duration{
		5 * time.Minute, 6 * time.Minute, 90 * time.Minute, 91 * time.Minute,
		3 * time.Hour, 46 * time.Hour, 47 * time.Hour,
		72 * time.Hour, 120 * time.Hour,
	} {
		got := aged(age)
		if previous, dup := seen[got]; dup {
			t.Errorf("fileAgeHuman(%v) = %q, the same as for %v", age, got, previous)
		}
		seen[got] = age
	}
	if got := fileAgeHuman(filepath.Join(dir, "missing")); got != "" {
		t.Errorf("fileAgeHuman(missing) = %q, want empty", got)
	}
}
