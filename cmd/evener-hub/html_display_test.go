package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestHTMLDisplayRequiresRecordedOwnerSuccess(t *testing.T) {
	web, cwd, session := docServeTestServer(t)
	root := sessionStateDir(t.Context(), web.cfg, session)
	const path = "counter.html"
	const source = "<button>+</button>"
	if err := os.WriteFile(filepath.Join(cwd, path), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	d, err := htmlapps.Publish(t.Context(), root, session, "call-1", path, func(p string) (*os.File, error) { return os.Open(filepath.Join(cwd, p)) })
	if err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(schema.SessionTranscriptPath(root, session), transcript.Header{SessionID: session})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cfg := web.cfg
	cfg.AuthToken = "viewer-test-token"
	web = NewWebServer(cfg)
	handler := web.Handler()
	read := func(session string, authenticated bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/html-displays/"+session+"/"+d.DisplayID, nil)
		req.Host = "127.0.0.1:9180"
		if authenticated {
			req.Header.Set("Authorization", "Bearer "+web.cfg.AuthToken)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	raw, _ := json.Marshal(d)
	record := func(name string, state json.RawMessage, failed bool) {
		t.Helper()
		r := llm.ToolResultData{Name: name, ToolCallID: "call-1", Content: string(raw), ToolState: state, IsError: failed}
		if _, err := w.Record(schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &r}}}}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if got := read(session, true).Code; got != 404 {
		t.Fatalf("orphan pin: %d", got)
	}
	record("display_html", nil, false)
	record("read_file", raw, false)
	record("display_html", raw, true)
	mismatch := d
	mismatch.Path = "different.html"
	mismatchJSON, _ := json.Marshal(mismatch)
	record("display_html", mismatchJSON, false)
	if got := read(session, true).Code; got != 404 {
		t.Fatalf("unrelated, failed or mismatched state granted read: %d", got)
	}
	srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: web.cfg.Past})
	defer srv.Close()
	params := appwire.HTMLDisplayReadParams{SessionID: session, DisplayID: d.DisplayID}
	fetch := func() (appwire.HTMLDisplayReadResponse, error) {
		return requestHubMethod[appwire.HTMLDisplayReadResponse](t, srv, appwire.MethodEvenerHTMLDisplayRead, params)
	}
	if _, err := fetch(); err == nil || sessionImageErrorInfo(t, err) != string(appwire.ErrorResourceNotFound) {
		t.Fatalf("unrecorded owner RPC read: %v", err)
	}
	record("display_html", raw, false)
	if out, err := fetch(); err != nil || out.DisplayID != d.DisplayID || string(out.Data) != source {
		t.Fatalf("recorded owner RPC read: id=%q bytes=%d err=%v", out.DisplayID, len(out.Data), err)
	}
	if got := read(session, false); got.Code != 401 {
		t.Fatalf("unauthenticated: %d", got.Code)
	}
	if got := read("local:"+session, true); got.Code != 200 || got.Body.String() != source || got.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("recorded local read: %d %q", got.Code, got.Body.String())
	}
	if got := read("unattached:"+session, true); got.Code != 503 {
		t.Fatalf("unattached remote matched local: %d", got.Code)
	}
	if got := read(identifier.MustNewSessionID(), true); got.Code != 404 {
		t.Fatalf("wrong session: %d", got.Code)
	}
}

type htmlDisplayOwner struct {
	appsource.Source
	params   appwire.HTMLDisplayReadParams
	response appwire.HTMLDisplayReadResponse
}

func (*htmlDisplayOwner) ID() string { return "owner" }
func (s *htmlDisplayOwner) FetchHTMLDisplay(_ context.Context, p appwire.HTMLDisplayReadParams) (appwire.HTMLDisplayReadResponse, error) {
	s.params = p
	return s.response, nil
}
func TestHTMLDisplayRemoteOwner(t *testing.T) {
	web, _, session := docServeTestServer(t)
	id := strings.Repeat("0", 64)
	owner := &htmlDisplayOwner{response: appwire.HTMLDisplayReadResponse{DisplayID: id, Data: []byte("<title>example</title>")}}
	web.sources = appsource.NewRegistry()
	web.sources.Add(owner)
	read := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/html-displays/owner:"+session+"/"+id, nil)
		r.Host = "127.0.0.1:9180"
		w := httptest.NewRecorder()
		web.Handler().ServeHTTP(w, r)
		return w
	}
	got := read()
	if got.Code != 200 || got.Body.String() != string(owner.response.Data) || owner.params != (appwire.HTMLDisplayReadParams{SessionID: session, DisplayID: id}) {
		t.Fatalf("remote read: status %d params %+v", got.Code, owner.params)
	}
	owner.response.DisplayID = "wrong"
	if got := read().Code; got != 502 {
		t.Fatalf("mismatched remote response: %d", got)
	}
	detached := appsource.NewRemoteHubSource("owner", nil, nil)
	detached.SetHostClientIfAttached(func(string) (*appwire.Client, bool) { return nil, false })
	web.sources.Add(detached)
	if got := read().Code; got != http.StatusServiceUnavailable {
		t.Fatalf("detached owner: %d", got)
	}
}

func TestHTMLDisplayVersionsSurviveOwnerRebuild(t *testing.T) {
	web, cwd, session := docServeTestServer(t)
	root := sessionStateDir(t.Context(), web.cfg, session)
	w, err := transcript.NewWriter(schema.SessionTranscriptPath(root, session), transcript.Header{SessionID: session})
	if err != nil {
		t.Fatal(err)
	}
	const path = "chart.html"
	sources := []string{"<style>svg{fill:blue}</style><svg></svg>", "<style>svg{fill:pink}</style><svg></svg>"}
	var ids []string
	for i, source := range sources {
		if err := os.WriteFile(filepath.Join(cwd, path), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
		call := []string{"first", "second"}[i]
		d, err := htmlapps.Publish(t.Context(), root, session, call, path, func(name string) (*os.File, error) { return os.Open(filepath.Join(cwd, name)) })
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		result := llm.ToolResultData{Name: "display_html", ToolCallID: call, ToolState: raw}
		turn := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &result}}})
		if _, err = w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.DisplayID)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(cwd, path)); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(cwd); err != nil {
		t.Fatal(err)
	}
	cfg := web.cfg
	cfg.Past = newRebuiltPastIndex(t, filepath.Join(filepath.Dir(root), "*"))
	cfg.AuthToken = "snapshot-rebuild-test"
	handler := NewWebServer(cfg).Handler()
	for i, id := range ids {
		req := httptest.NewRequest(http.MethodGet, "/api/html-displays/local:"+session+"/"+id, nil)
		req.Host = cfg.HubAddr
		req.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != http.StatusOK || out.Body.String() != sources[i] {
			t.Fatalf("revision %d: status=%d body=%q", i, out.Code, out.Body.String())
		}
	}
}
