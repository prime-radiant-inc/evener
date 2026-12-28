package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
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

// TestWeb_SessionImage_ServesShaReferencedInputImage verifies that USER_INPUT
// image bytes can be fetched lazily via /s/<id>/images/<sha>.
func TestWeb_SessionImage_ServesShaReferencedInputImage(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "project-x-0123456789")
	if err := os.MkdirAll(filepath.Join(proj, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(proj, schema.SessionMeta{
		ID: "02wMz5TxvHIJQPOuIBJQct", UpdatedAt: time.Now(), OriginalPrompt: "image demo",
	}); err != nil {
		t.Fatal(err)
	}

	imgBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'p', 'a', 'y', 'l', 'o', 'a', 'd'}
	wantSha := imageSha(imgBytes)

	tpath := filepath.Join(proj, "sessions", "02wMz5TxvHIJQPOuIBJQct.transcript.jsonl")
	tw, err := transcript.NewWriter(tpath, transcript.Header{
		SessionID: "02wMz5TxvHIJQPOuIBJQct", ProfileID: "openai", Model: "gpt-5",
	})
	if err != nil {
		t.Fatal(err)
	}
	userMsg := llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "what color?"},
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: imgBytes, MediaType: "image/png"}},
	}}
	if _, err := tw.Record(schema.NewTurn(schema.TurnUserInput, userMsg), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{
		HubAddr: "127.0.0.1:9180",
		Roster:  hubcore.NewRoster(t.TempDir(), nil),
		Past:    idx,
	})

	imgReq := httptest.NewRequest(http.MethodGet, "/s/02wMz5TxvHIJQPOuIBJQct/images/"+wantSha, nil)
	imgReq.Host = "127.0.0.1:9180"
	imgRec := httptest.NewRecorder()
	web.Handler().ServeHTTP(imgRec, imgReq)
	if imgRec.Code != http.StatusOK {
		t.Fatalf("image status=%d, body=%q", imgRec.Code, imgRec.Body.String())
	}
	if !bytes.Equal(imgRec.Body.Bytes(), imgBytes) {
		t.Errorf("image bytes mismatch: got %d bytes, want %d", imgRec.Body.Len(), len(imgBytes))
	}
	if ct := imgRec.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("Content-Type=%q, want image/png", ct)
	}
}

func TestWeb_SessionImage_ServesShaReferencedToolResultImage(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "project-toolimg-0000000000")
	if err := os.MkdirAll(filepath.Join(proj, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(proj, schema.SessionMeta{
		ID: "02wMz5TxvIl3yzzcpdlu4x", UpdatedAt: time.Now(), OriginalPrompt: "tool image demo",
	}); err != nil {
		t.Fatal(err)
	}

	imgBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 't', 'o', 'o', 'l'}
	wantSha := imageSha(imgBytes)

	tpath := filepath.Join(proj, "sessions", "02wMz5TxvIl3yzzcpdlu4x.transcript.jsonl")
	tw, err := transcript.NewWriter(tpath, transcript.Header{
		SessionID: "02wMz5TxvIl3yzzcpdlu4x", ProfileID: "openai", Model: "gpt-5",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Record(schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Role: llm.RoleTool, ToolCallID: "call_img", Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID:     "call_img",
				Name:           "screenshot",
				Content:        "captured image",
				ImageData:      imgBytes,
				ImageMediaType: "image/png",
			},
		}}},
	}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	web := newTestWebServerWithConfig(t, hubcore.WebConfig{
		HubAddr: "127.0.0.1:9180",
		Roster:  hubcore.NewRoster(t.TempDir(), nil),
		Past:    idx,
	})

	imgReq := httptest.NewRequest(http.MethodGet, "/s/02wMz5TxvIl3yzzcpdlu4x/images/"+wantSha, nil)
	imgReq.Host = "127.0.0.1:9180"
	imgRec := httptest.NewRecorder()
	web.Handler().ServeHTTP(imgRec, imgReq)
	if imgRec.Code != http.StatusOK {
		t.Fatalf("image status=%d, body=%q", imgRec.Code, imgRec.Body.String())
	}
	if !bytes.Equal(imgRec.Body.Bytes(), imgBytes) {
		t.Errorf("image bytes mismatch: got %d bytes, want %d", imgRec.Body.Len(), len(imgBytes))
	}
	if ct := imgRec.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("Content-Type=%q, want image/png", ct)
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

type scriptedAppSource struct {
	id            string
	thread        appwire.Thread
	notifications []appwire.Notification
	startTurn     func(context.Context, appwire.TurnStartParams) (appwire.TurnStartResponse, error)
	// readParams records every ReadThread call this source has served, so a
	// test can assert on which IncludeTurns value a caller actually
	// requested (e.g. a lean status fetch vs. a full-transcript fetch).
	readParams []appwire.ThreadReadParams
}

func (s *scriptedAppSource) ID() string { return s.id }

func (s *scriptedAppSource) ListThreads(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	return appwire.ThreadListResponse{Data: []appwire.Thread{s.thread}}, nil
}

func (s *scriptedAppSource) ListTurns(context.Context, appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	return appwire.ThreadTurnsListResponse{}, nil
}

// ReadThread mimics a real source's handling of IncludeTurns: when a caller
// asks for the lean view (IncludeTurns: false) the returned thread's Turns
// are cleared, matching what a real daemon would omit. Every prior caller in
// this test suite requests IncludeTurns: true, so this is additive — it only
// changes behavior for a caller that explicitly asks for the lean view.
func (s *scriptedAppSource) ReadThread(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	s.readParams = append(s.readParams, params)
	thread := s.thread
	if !params.IncludeTurns {
		thread.Turns = nil
	}
	return appwire.ThreadReadResponse{Thread: thread}, nil
}

func (s *scriptedAppSource) StartThread(context.Context, appwire.ThreadStartParams) (appwire.ThreadStartResponse, error) {
	return appwire.ThreadStartResponse{}, appwire.Unavailable("scripted source does not start threads")
}

func (s *scriptedAppSource) ResumeThread(context.Context, appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
	return appwire.ThreadResumeResponse{}, appwire.Unavailable("scripted source does not resume threads")
}

func (s *scriptedAppSource) ForkThread(context.Context, appwire.ThreadForkParams) (appwire.ThreadForkResponse, error) {
	return appwire.ThreadForkResponse{}, appwire.Unavailable("scripted source does not fork threads")
}

func (s *scriptedAppSource) StartTurn(ctx context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	if s.startTurn != nil {
		return s.startTurn(ctx, params)
	}
	return appwire.TurnStartResponse{}, appwire.Unavailable("scripted source does not start turns")
}

func (s *scriptedAppSource) SteerTurn(context.Context, appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
	return appwire.TurnSteerResponse{}, appwire.Unavailable("scripted source does not steer turns")
}

func (s *scriptedAppSource) ResolveSandboxEscalation(context.Context, appwire.SandboxEscalationResolveParams) error {
	return appwire.Unavailable("scripted source does not resolve escalations")
}

func (s *scriptedAppSource) InterruptTurn(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
	return appwire.TurnInterruptResponse{}, appwire.Unavailable("scripted source does not interrupt turns")
}

func (s *scriptedAppSource) QueueTurn(context.Context, appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
	return appwire.TurnQueueResponse{}, appwire.Unavailable("scripted source does not queue turns")
}

func (s *scriptedAppSource) DrainAsSteer(context.Context, appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
	return appwire.TurnDrainAsSteerResponse{}, appwire.Unavailable("scripted source does not drain as steer")
}

func (s *scriptedAppSource) PromoteQueuedAsSteer(context.Context, appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	return appwire.TurnPromoteQueuedAsSteerResponse{}, appwire.Unavailable("scripted source does not promote queued messages")
}

func (s *scriptedAppSource) CancelQueued(context.Context, appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
	return appwire.TurnCancelQueuedResponse{}, appwire.Unavailable("scripted source does not cancel queued messages")
}

func (s *scriptedAppSource) CompactThread(context.Context, appwire.ThreadCompactStartParams) error {
	return appwire.Unavailable("scripted source does not compact threads")
}

func (s *scriptedAppSource) ShutdownThread(context.Context, appwire.ThreadShutdownParams) error {
	return appwire.Unavailable("scripted source does not shut down threads")
}

func (s *scriptedAppSource) SetThreadModel(context.Context, appwire.ThreadModelSetParams) error {
	return appwire.Unavailable("scripted source does not set models")
}

func (s *scriptedAppSource) SetThreadVisionModel(context.Context, appwire.ThreadVisionModelSetParams) error {
	return appwire.Unavailable("scripted source does not set vision models")
}

func (s *scriptedAppSource) SetThreadName(context.Context, appwire.ThreadNameSetParams) error {
	return appwire.Unavailable("scripted source does not set names")
}

func (s *scriptedAppSource) SetThreadReasoningEffort(context.Context, appwire.ThreadReasoningEffortSetParams) error {
	return appwire.Unavailable("scripted source does not set reasoning effort")
}

func (s *scriptedAppSource) GoalSet(context.Context, appwire.GoalSetParams) (appwire.GoalSetResponse, error) {
	return appwire.GoalSetResponse{}, appwire.Unavailable("scripted source does not set goals")
}

func (s *scriptedAppSource) NotesHumanSet(context.Context, appwire.NotesHumanSetParams) (appwire.NotesHumanSetResponse, error) {
	return appwire.NotesHumanSetResponse{}, appwire.Unavailable("scripted source does not set notes")
}

func (s *scriptedAppSource) UrlsRemove(context.Context, appwire.UrlsRemoveParams) (appwire.UrlsRemoveResponse, error) {
	return appwire.UrlsRemoveResponse{}, appwire.Unavailable("scripted source does not remove urls")
}

func (s *scriptedAppSource) ClearThread(context.Context, appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
	return appwire.ThreadClearResponse{}, appwire.Unavailable("scripted source does not clear threads")
}

func (s *scriptedAppSource) ListModels(context.Context, appwire.ModelListParams) (appwire.ModelListResponse, error) {
	return appwire.ModelListResponse{}, appwire.Unavailable("scripted source does not list models")
}

func (s *scriptedAppSource) ListTasks(context.Context, appwire.TaskListParams) (appwire.TaskListResponse, error) {
	return appwire.TaskListResponse{}, appwire.Unavailable("scripted source does not list tasks")
}

func (s *scriptedAppSource) ListJobs(context.Context, appwire.JobsListParams) (appwire.JobsListResponse, error) {
	return appwire.JobsListResponse{}, appwire.Unavailable("scripted source does not list jobs")
}

func (s *scriptedAppSource) JobOutput(context.Context, appwire.JobsOutputParams) (appwire.JobsOutputResponse, error) {
	return appwire.JobsOutputResponse{}, appwire.Unavailable("scripted source does not read job output")
}

func (s *scriptedAppSource) JobGet(context.Context, appwire.JobsGetParams) (appwire.JobsGetResponse, error) {
	return appwire.JobsGetResponse{}, appwire.Unavailable("scripted source does not get jobs")
}

func (s *scriptedAppSource) SubscribeThread(context.Context, appwire.ThreadReadParams) (<-chan appwire.Notification, error) {
	out := make(chan appwire.Notification, len(s.notifications))
	for _, notification := range s.notifications {
		out <- notification
	}
	close(out)
	return out, nil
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

func (s *scriptedAppSource) ThreadActivityRead(context.Context, appwire.SessionActivityReadParams) (appwire.SessionActivitySummary, error) {
	return appwire.SessionActivitySummary{}, appwire.Unavailable("test source does not read session activity")
}

func (s *scriptedAppSource) ThreadDelegatesList(context.Context, appwire.SessionActivityListParams) (appwire.SessionDelegatesResponse, error) {
	return appwire.SessionDelegatesResponse{}, appwire.Unavailable("test source does not read session activity")
}

func (s *scriptedAppSource) ThreadJobsList(context.Context, appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
	return appwire.SessionJobsResponse{}, appwire.Unavailable("test source does not read session activity")
}

func (s *scriptedAppSource) ThreadWatchesList(context.Context, appwire.SessionActivityListParams) (appwire.SessionWatchesResponse, error) {
	return appwire.SessionWatchesResponse{}, appwire.Unavailable("test source does not read session activity")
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
