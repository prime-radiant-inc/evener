package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// controllerOverHost serves a controller hub with config cfg and one attached
// host "h1" whose channel is client.
func controllerOverHost(t *testing.T, cfg hubcore.WebConfig, client *appwire.Client) *httptest.Server {
	t.Helper()
	source := appsource.NewRemoteHubSource("h1", nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	source.SetHostClientIfAttached(func(host string) (*appwire.Client, bool) {
		return client, host == "h1"
	})
	return controllerOverSource(t, cfg, source)
}

// controllerOverDetachedHost serves a controller hub whose host "h1" is not
// attached. The returned count is how many times its connector dialed, which
// the attached-only proxy routes must leave at zero.
func controllerOverDetachedHost(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	var dials int
	source := appsource.NewRemoteHubSource("h1", nil, func(context.Context, string) (*appwire.Client, error) {
		dials++
		return nil, appwire.SessionUnavailable("the attached-only path must never dial")
	})
	source.SetHostClientIfAttached(func(string) (*appwire.Client, bool) { return nil, false })
	return controllerOverSource(t, hubcore.WebConfig{}, source), &dials
}

func controllerOverSource(t *testing.T, cfg hubcore.WebConfig, source *appsource.RemoteHubSource) *httptest.Server {
	t.Helper()
	srv, web := newHubRPCTestServerWithWeb(t, cfg)
	t.Cleanup(srv.Close)
	web.sources.Add(source)
	return srv
}

// controllerOverScriptedHost serves a controller whose host answers every
// evener/session/document with reply: a response, or an appwire.WireError.
func controllerOverScriptedHost(t *testing.T, reply any) (*httptest.Server, func() []appwire.SessionDocumentParams) {
	t.Helper()
	client, calls := newScriptedRemoteHub(t, scriptedRemoteHubReplying(appwire.MethodEvenerSessionDocument, reply))
	seen := func() []appwire.SessionDocumentParams {
		return scriptedRemoteHubParams[appwire.SessionDocumentParams](t, calls(), appwire.MethodEvenerSessionDocument)
	}
	return controllerOverHost(t, hubcore.WebConfig{}, client), seen
}

func getRemoteDoc(t *testing.T, srv *httptest.Server, path string, header http.Header) (*http.Response, []byte) {
	t.Helper()
	resp, body, err := getRemoteFile(t, srv, http.MethodGet, "raw", path, header)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return resp, body
}

// getRemoteFile issues one /doc/file request for the host-qualified session on
// the scripted host h1 and returns a body read error rather than failing, so a
// test can assert an incomplete transfer instead of only a complete one.
func getRemoteFile(t *testing.T, srv *httptest.Server, method, format, path string, header http.Header) (*http.Response, []byte, error) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+"/doc/file?format="+format+"&session=h1%3A"+sessionImageTestSession+"&path="+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	maps.Copy(req.Header, header)
	resp, err := srv.Client().Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(resp.Body)
	return resp, body, readErr
}

// A session on another host reads through the controller's /doc/file exactly as
// a local one does: the real host hub reads its own session folder, and the
// controller answers with the local route's body and headers, revision and
// modification time included, and revalidates with 304.
func TestDocFileRouteReadsARemoteSessionThroughItsHost(t *testing.T) {
	cwd := docTestRoot(t)
	content := []byte("# Plan\n\nStep one.\n")
	modified := time.UnixMilli(1_790_000_000_123)
	writeDocAt(t, filepath.Join(cwd, "plans", "plan.md"), content, modified)
	outside := t.TempDir()
	writeDocAt(t, filepath.Join(outside, "secret.txt"), []byte("secret"), modified)
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(cwd, "link.txt")); err != nil {
		t.Fatal(err)
	}
	host := sessionDocumentServer(t, cwd)
	client := dialHubRPCInitialized(t, host)
	controller := controllerOverHost(t, hubcore.WebConfig{}, client)

	resp, body := getRemoteDoc(t, controller, "plans%2Fplan.md", nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("status=%d body=%q, want 200 and the host's file", resp.StatusCode, body)
	}
	etag := `"` + docRevisionOf(content) + `"`
	if resp.Header.Get("ETag") != etag || resp.Header.Get("X-Doc-Modified-At") != strconv.FormatInt(modified.UnixMilli(), 10) {
		t.Fatalf("ETag=%q X-Doc-Modified-At=%q, want %s and %d", resp.Header.Get("ETag"), resp.Header.Get("X-Doc-Modified-At"), etag, modified.UnixMilli())
	}
	if resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" || resp.Header.Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("Content-Type=%q Cache-Control=%q, want the local route's", resp.Header.Get("Content-Type"), resp.Header.Get("Cache-Control"))
	}

	revalidated, body := getRemoteDoc(t, controller, "plans%2Fplan.md", http.Header{"If-None-Match": {etag}})
	if revalidated.StatusCode != http.StatusNotModified || len(body) != 0 {
		t.Fatalf("revalidation status=%d body=%q, want 304 and empty", revalidated.StatusCode, body)
	}

	// The host confines the read to the session's folder: a symlink leading
	// out and a path climbing out are 403, as on the local route.
	for _, path := range []string{"link.txt", "..%2F" + filepath.Base(outside) + "%2Fsecret.txt"} {
		if refused, body := getRemoteDoc(t, controller, path, nil); refused.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: status=%d body=%q, want 403", path, refused.StatusCode, body)
		}
	}
}

// The request names the session in the host's own namespace, and the path is
// forwarded as it came, for the host to resolve.
func TestDocFileRouteForwardsTheHostsOwnSessionID(t *testing.T) {
	srv, seen := controllerOverScriptedHost(t, appwire.SessionDocumentResponse{Data: []byte("hi"), TotalSize: 2, Revision: docRevisionOf([]byte("hi"))})
	if resp, _ := getRemoteDoc(t, srv, "dir%2Fnotes.txt", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d, want 200", resp.StatusCode)
	}
	calls := seen()
	if len(calls) != 1 || calls[0].SessionID != sessionImageTestSession || calls[0].Path != "dir/notes.txt" {
		t.Fatalf("host calls = %+v, want one read of dir/notes.txt in session %s", calls, sessionImageTestSession)
	}
}

// A truncated read keeps the local route's truncation headers, and binary
// content is classified by the controller from the bytes themselves.
func TestDocFileRouteKeepsTruncationAndClassification(t *testing.T) {
	head := bytes.Repeat([]byte("a"), docFileMaxBytes)
	srv, _ := controllerOverScriptedHost(t, appwire.SessionDocumentResponse{Data: head, TotalSize: docFileMaxBytes + 100, Revision: docRevisionOf([]byte("the whole file"))})
	resp, body := getRemoteDoc(t, srv, "big.log", nil)
	if resp.StatusCode != http.StatusOK || len(body) != docFileMaxBytes {
		t.Fatalf("status=%d len=%d, want 200 and the head", resp.StatusCode, len(body))
	}
	if resp.Header.Get("X-Doc-Truncated") != "true" || resp.Header.Get("X-Doc-Total-Size") != strconv.Itoa(docFileMaxBytes+100) {
		t.Fatalf("truncation headers %q/%q", resp.Header.Get("X-Doc-Truncated"), resp.Header.Get("X-Doc-Total-Size"))
	}

	blob := []byte{0x00, 0x01, 0x02}
	srv, _ = controllerOverScriptedHost(t, appwire.SessionDocumentResponse{Data: blob, TotalSize: 3, Revision: docRevisionOf(blob)})
	if resp, _ := getRemoteDoc(t, srv, "blob.bin", nil); resp.Header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("Content-Type=%q, want application/octet-stream", resp.Header.Get("Content-Type"))
	}
}

// The host's refusals keep their meaning at the browser, and nothing falls
// back to a local read. A host built before S7 has no such method: 501, the
// phone's cue to keep its "Open it on the host" notice.
func TestDocFileRouteMapsHostRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply appwire.WireError
		want  int
	}{
		{"outside the session", appwire.PathOutsideSession("path must resolve inside the session's working directory"), http.StatusForbidden},
		{"not found", appwire.ResourceNotFound("document not found"), http.StatusNotFound},
		{"invalid params", appwire.InvalidParams("sessionId and path are required"), http.StatusBadRequest},
		{"host predates S7", appwire.WireError{Code: appwire.CodeMethodNotFound, Message: "method not found"}, http.StatusNotImplemented},
		{"host unavailable", appwire.SessionUnavailable("host detached"), http.StatusServiceUnavailable},
		{"host internal error", appwire.WireError{Code: appwire.CodeInternalError, Message: "boom"}, http.StatusServiceUnavailable},
		{"host conflict", appwire.WireError{Code: appwire.CodeConflict, Message: "busy"}, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := controllerOverScriptedHost(t, tc.reply)
			if resp, body := getRemoteDoc(t, srv, "notes.txt", nil); resp.StatusCode != tc.want {
				t.Fatalf("status=%d body=%q, want %d", resp.StatusCode, body, tc.want)
			}
		})
	}
}

// A host is bound to answer with at most the cap, a size that covers the bytes,
// a whole head when it truncates, a revision the bytes carry when they are the
// whole file, and a revision exactly when the file is small enough to hash. Anything else is refused as a bad gateway, not served.
func TestDocFileRouteRefusesAMalformedHostAnswer(t *testing.T) {
	hi := []byte("hi")
	for _, tc := range []struct {
		name  string
		reply appwire.SessionDocumentResponse
	}{
		{"over the cap", appwire.SessionDocumentResponse{Data: bytes.Repeat([]byte("a"), docFileMaxBytes+1), TotalSize: docFileMaxBytes + 1}},
		{"size smaller than the bytes", appwire.SessionDocumentResponse{Data: hi, TotalSize: 1}},
		{"a short head on a truncated read", appwire.SessionDocumentResponse{Data: hi, TotalSize: 10}},
		{"a revision that is not a sha256", appwire.SessionDocumentResponse{Data: hi, TotalSize: 2, Revision: "abc"}},
		{"a revision the whole file does not carry", appwire.SessionDocumentResponse{Data: hi, TotalSize: 2, Revision: docRevisionOf([]byte("ho"))}},
		{"no revision on a file small enough to hash", appwire.SessionDocumentResponse{Data: hi, TotalSize: 2}},
		{"a revision on a file too large to hash", appwire.SessionDocumentResponse{Data: bytes.Repeat([]byte("a"), docFileMaxBytes), TotalSize: docRevisionMaxBytes + 1, Revision: docRevisionOf(hi)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := controllerOverScriptedHost(t, tc.reply)
			if resp, body := getRemoteDoc(t, srv, "notes.txt", nil); resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status=%d (%d-byte body), want 502", resp.StatusCode, len(body))
			}
		})
	}
}

// A host-qualified request still needs format=raw, checked before the host is
// asked, and a host that is not attached is refused without a dial.
func TestDocFileRouteRefusesBeforeAskingTheHost(t *testing.T) {
	srv, seen := controllerOverScriptedHost(t, appwire.SessionDocumentResponse{})
	resp, err := srv.Client().Get(srv.URL + "/doc/file?session=h1%3At1&path=notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || len(seen()) != 0 {
		t.Fatalf("no format: status=%d host calls=%d, want 400 and none", resp.StatusCode, len(seen()))
	}

	detached, dials := controllerOverDetachedHost(t)
	if resp, _ := getRemoteDoc(t, detached, "notes.txt", nil); resp.StatusCode != http.StatusServiceUnavailable || *dials != 0 {
		t.Fatalf("detached host: status=%d dials=%d, want 503 and no dial", resp.StatusCode, *dials)
	}
}

// controllerOverScriptedChunkHost serves a controller whose host h1 answers
// evener/session/documentDownloadChunk with reply, computed from the request.
func controllerOverScriptedChunkHost(t *testing.T, reply func(appwire.SessionDocumentChunkParams) any) (*httptest.Server, func() []appwire.SessionDocumentChunkParams) {
	t.Helper()
	client, calls := newScriptedRemoteHub(t, func(method string, params json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		case appwire.MethodEvenerSessionDocumentChunk:
			var request appwire.SessionDocumentChunkParams
			if err := json.Unmarshal(params, &request); err != nil {
				return appwire.InvalidParams(err.Error())
			}
			return reply(request)
		default:
			return appwire.EmptyResponse{}
		}
	})
	seen := func() []appwire.SessionDocumentChunkParams {
		return scriptedRemoteHubParams[appwire.SessionDocumentChunkParams](t, calls(), appwire.MethodEvenerSessionDocumentChunk)
	}
	return controllerOverHost(t, hubcore.WebConfig{}, client), seen
}

// A real host serves a remote session's whole file through the controller,
// past two owner windows, while the preview of the same file still stops at
// the pane cap. The tail is checked on its own so a body that only matched
// its opening bytes cannot pass.
func TestDocDownloadRouteReadsAWholeRemoteFile(t *testing.T) {
	cwd := docTestRoot(t)
	size := int64(2*appwire.DocumentDownloadChunkMax + 12345)
	content := make([]byte, size)
	window := int64(appwire.DocumentDownloadChunkMax)
	for i := range content {
		// Fold the window number into every byte so no two windows are
		// identical: replaying the first window cannot pass as the second.
		content[i] = byte(i*31+7) ^ byte(int64(i)/window)
	}
	for i := size - 16; i < size; i++ {
		content[i] = 0xA5
	}
	modified := time.UnixMilli(1_790_000_000_123)
	writeDocAt(t, filepath.Join(cwd, "onboarding.mp4"), content, modified)
	host := sessionDocumentServer(t, cwd)
	client := dialHubRPCInitialized(t, host)
	controller := controllerOverHost(t, hubcore.WebConfig{}, client)

	preview, head := getRemoteDoc(t, controller, "onboarding.mp4", nil)
	if preview.StatusCode != http.StatusOK || len(head) != docFileMaxBytes {
		t.Fatalf("preview status=%d len=%d, want 200 and the %d-byte pane cap", preview.StatusCode, len(head), docFileMaxBytes)
	}

	resp, body, err := getRemoteFile(t, controller, http.MethodGet, "download", "onboarding.mp4", nil)
	if err != nil {
		t.Fatalf("read download: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("status=%d body=%d bytes, want 200 and the host's whole %d-byte file", resp.StatusCode, len(body), size)
	}
	if resp.ContentLength != size {
		t.Fatalf("Content-Length = %d, want %d", resp.ContentLength, size)
	}
	tailStart := size - int64(appwire.DocumentDownloadChunkMax)
	if got, want := docRevisionOf(body[tailStart:]), docRevisionOf(content[tailStart:]); got != want {
		t.Fatalf("tail digest = %s, want %s", got, want)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "video/mp4" {
		t.Fatalf("Content-Type = %q, want video/mp4", ct)
	}
	disposition, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
	if err != nil || disposition != "attachment" || params["filename"] != "onboarding.mp4" {
		t.Fatalf("Content-Disposition = %q, want an attachment named onboarding.mp4", resp.Header.Get("Content-Disposition"))
	}
}

// A staged upload keeps its display name on the controller's download too: the
// path still selects the owner's bytes, while the name is what the pane showed.
func TestDocDownloadRouteSuggestsTheDisplayName(t *testing.T) {
	cwd := docTestRoot(t)
	content := []byte("gamma,3\n")
	writeDocAt(t, filepath.Join(cwd, "report-cfb8a6b9.csv"), content, time.UnixMilli(1_790_000_000_123))
	host := sessionDocumentServer(t, cwd)
	client := dialHubRPCInitialized(t, host)
	controller := controllerOverHost(t, hubcore.WebConfig{}, client)

	u := controller.URL + "/doc/file?format=download&session=h1%3A" + sessionImageTestSession +
		"&path=report-cfb8a6b9.csv&name=report.csv"
	resp, err := controller.Client().Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("status=%d body=%q, want 200 and the owner's staged bytes", resp.StatusCode, body)
	}
	_, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
	if err != nil || params["filename"] != "report.csv" {
		t.Fatalf("Content-Disposition = %q, want an attachment named report.csv", resp.Header.Get("Content-Disposition"))
	}
}

// HEAD answers the host file's metadata with no body, and an empty remote file
// downloads as an empty attachment instead of a refusal or a short body.
func TestDocDownloadRouteRemoteHeadAndEmptyFile(t *testing.T) {
	cwd := docTestRoot(t)
	content := bytes.Repeat([]byte("abcd"), 1000)
	writeDocAt(t, filepath.Join(cwd, "clip.mp4"), content, time.UnixMilli(1_790_000_000_123))
	writeDocAt(t, filepath.Join(cwd, "empty.mp4"), nil, time.UnixMilli(1_790_000_000_123))
	host := sessionDocumentServer(t, cwd)
	client := dialHubRPCInitialized(t, host)
	controller := controllerOverHost(t, hubcore.WebConfig{}, client)

	headResp, headBody, err := getRemoteFile(t, controller, http.MethodHead, "download", "clip.mp4", nil)
	if err != nil {
		t.Fatalf("HEAD download: %v", err)
	}
	if !imageShaRegexp.MatchString(headResp.Header.Get("X-Doc-Version")) {
		t.Fatal("remote HEAD omitted the opaque file version")
	}
	if headResp.StatusCode != http.StatusOK || headResp.ContentLength != int64(len(content)) || len(headBody) != 0 {
		t.Fatalf("HEAD status=%d Content-Length=%d body=%d, want 200, %d and no bytes", headResp.StatusCode, headResp.ContentLength, len(headBody), len(content))
	}

	emptyResp, emptyBody, err := getRemoteFile(t, controller, http.MethodGet, "download", "empty.mp4", nil)
	if err != nil {
		t.Fatalf("download empty file: %v", err)
	}
	if emptyResp.StatusCode != http.StatusOK || emptyResp.ContentLength != 0 || len(emptyBody) != 0 {
		t.Fatalf("empty file status=%d Content-Length=%d body=%d, want 200 and no bytes", emptyResp.StatusCode, emptyResp.ContentLength, len(emptyBody))
	}
}

// A range inside a later owner window is served from that window: the
// controller asks the host only for the bytes the browser requested, plus the
// metadata read.
func TestDocDownloadRouteServesARemoteRangeOnDemand(t *testing.T) {
	content := make([]byte, 5000)
	for i := range content {
		content[i] = byte(i*13 + 1)
	}
	const version = "5000:1790000000000"
	srv, seen := controllerOverScriptedChunkHost(t, func(request appwire.SessionDocumentChunkParams) any {
		if request.Length == 0 {
			return appwire.SessionDocumentChunkResponse{TotalSize: int64(len(content)), Version: version}
		}
		end := min(request.Offset+request.Length, int64(len(content)))
		return appwire.SessionDocumentChunkResponse{Offset: request.Offset, TotalSize: int64(len(content)), Version: version, Data: content[request.Offset:end]}
	})
	resp, body, err := getRemoteFile(t, srv, http.MethodGet, "download", "clip.mp4", http.Header{"Range": {"bytes=3100-3199"}})
	if err != nil {
		t.Fatalf("range download: %v", err)
	}
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, content[3100:3200]) {
		t.Fatalf("status=%d body=%q, want 206 and the requested ten bytes", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Range"); got != "bytes 3100-3199/5000" {
		t.Fatalf("Content-Range = %q", got)
	}
	for _, call := range seen() {
		if call.Length > 0 && call.Offset < 3100 {
			t.Fatalf("controller asked for offset %d before the requested range", call.Offset)
		}
	}
}

// The chunk request names the session in the host's own namespace, with the
// path as it came, never the controller's host-qualified ref.
func TestDocDownloadRouteForwardsTheHostsOwnSessionID(t *testing.T) {
	payload := []byte("hello world")
	const version = "11:0"
	srv, seen := controllerOverScriptedChunkHost(t, func(request appwire.SessionDocumentChunkParams) any {
		if request.Length == 0 {
			return appwire.SessionDocumentChunkResponse{TotalSize: int64(len(payload)), Version: version}
		}
		end := min(request.Offset+request.Length, int64(len(payload)))
		return appwire.SessionDocumentChunkResponse{Offset: request.Offset, TotalSize: int64(len(payload)), Version: version, Data: payload[request.Offset:end]}
	})
	resp, body, err := getRemoteFile(t, srv, http.MethodGet, "download", "dir%2Fnotes.bin", nil)
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(body, payload) {
		t.Fatalf("status=%d body=%q err=%v, want 200 and the host's file", resp.StatusCode, body, err)
	}
	calls := seen()
	if len(calls) < 2 {
		t.Fatalf("host calls = %d, want a metadata read and a data window", len(calls))
	}
	for _, call := range calls {
		if call.SessionID != sessionImageTestSession || call.Path != "dir/notes.bin" {
			t.Fatalf("host call = %+v, want session %s and path dir/notes.bin", call, sessionImageTestSession)
		}
	}
}

// A whole download asks for bounded windows, not one round trip per 32 KiB
// HTTP write: two 512 KiB windows are two data requests and one metadata read.
func TestDocDownloadRouteFetchesBoundedWindows(t *testing.T) {
	content := make([]byte, 2*appwire.DocumentDownloadChunkMax)
	for i := range content {
		content[i] = byte(i*19 + 3)
	}
	const version = "1048576:1790000000000"
	srv, seen := controllerOverScriptedChunkHost(t, func(request appwire.SessionDocumentChunkParams) any {
		if request.Length == 0 {
			return appwire.SessionDocumentChunkResponse{TotalSize: int64(len(content)), Version: version}
		}
		end := min(request.Offset+request.Length, int64(len(content)))
		return appwire.SessionDocumentChunkResponse{Offset: request.Offset, TotalSize: int64(len(content)), Version: version, Data: content[request.Offset:end]}
	})
	resp, body, err := getRemoteFile(t, srv, http.MethodGet, "download", "big.bin", nil)
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("status=%d body=%d err=%v, want 200 and the whole file", resp.StatusCode, len(body), err)
	}
	var metadata, windows int
	for _, call := range seen() {
		if call.Length == 0 {
			metadata++
			continue
		}
		windows++
		if call.Length > appwire.DocumentDownloadChunkMax {
			t.Fatalf("window length = %d, want at most %d", call.Length, appwire.DocumentDownloadChunkMax)
		}
	}
	if metadata != 1 || windows != 2 {
		t.Fatalf("host calls = %d metadata and %d windows, want 1 and 2", metadata, windows)
	}
}

// A short, misaligned or differently versioned window cannot finish a
// download: the transfer stops and the client sees less than the declared
// length rather than a complete attachment.
func TestDocDownloadRouteStopsOnAShortOrMalformedChunk(t *testing.T) {
	content := bytes.Repeat([]byte("x"), 2*appwire.DocumentDownloadChunkMax)
	const version = "1048576:1790000000000"
	total := int64(len(content))
	validPrefix := content[:appwire.DocumentDownloadChunkMax]
	for _, tc := range []struct {
		name   string
		mutate func(*appwire.SessionDocumentChunkResponse)
	}{
		{"short", func(resp *appwire.SessionDocumentChunkResponse) { resp.Data = resp.Data[:100] }},
		{"misaligned", func(resp *appwire.SessionDocumentChunkResponse) { resp.Offset++ }},
		{"changed", func(resp *appwire.SessionDocumentChunkResponse) { resp.Version = "1048576:1790000000001" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var served int
			srv, _ := controllerOverScriptedChunkHost(t, func(request appwire.SessionDocumentChunkParams) any {
				if request.Length == 0 {
					return appwire.SessionDocumentChunkResponse{TotalSize: total, Version: version}
				}
				end := min(request.Offset+request.Length, total)
				resp := appwire.SessionDocumentChunkResponse{Offset: request.Offset, TotalSize: total, Version: version, Data: content[request.Offset:end]}
				served++
				if served > 1 {
					tc.mutate(&resp)
				}
				return resp
			})
			resp, body, err := getRemoteFile(t, srv, http.MethodGet, "download", "big.bin", nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d, want the headers the transfer began with", resp.StatusCode)
			}
			if err == nil {
				t.Fatalf("a %s chunk completed the transfer without a client read error", tc.name)
			}
			if resp.ContentLength != total {
				t.Fatalf("Content-Length = %d, want the original %d", resp.ContentLength, total)
			}
			if !bytes.Equal(body, validPrefix) {
				t.Fatalf("body = %d bytes, want only the %d-byte valid prefix before the %s chunk", len(body), len(validPrefix), tc.name)
			}
		})
	}
}

// A host answer that is not a metadata read at all is a bad gateway, never a
// download that starts from a window or reports a negative size.
func TestDocDownloadRouteRefusesMalformedChunkMetadata(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply appwire.SessionDocumentChunkResponse
	}{
		{"an offset", appwire.SessionDocumentChunkResponse{Offset: 1, TotalSize: 10, Version: "10:0"}},
		{"a negative size", appwire.SessionDocumentChunkResponse{TotalSize: -1, Version: "10:0"}},
		{"no version", appwire.SessionDocumentChunkResponse{TotalSize: 10}},
		{"bytes on a metadata read", appwire.SessionDocumentChunkResponse{TotalSize: 10, Version: "10:0", Data: []byte("x")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := controllerOverScriptedChunkHost(t, func(appwire.SessionDocumentChunkParams) any { return tc.reply })
			resp, body, err := getRemoteFile(t, srv, http.MethodGet, "download", "notes.bin", nil)
			if err != nil {
				t.Fatalf("read refusal: %v", err)
			}
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status=%d body=%q, want 502", resp.StatusCode, body)
			}
		})
	}
}

// A host built before the chunk method still answers a complete tiny preview
// through the document method, but it cannot serve a whole file: the
// controller's download route reports method-not-found rather than turning
// that preview into the file.
func TestDocDownloadRouteRefusesAnOwnerWithoutTheMethod(t *testing.T) {
	content := []byte("tiny preview")
	respond := scriptedRemoteHubReplying(appwire.MethodEvenerSessionDocument, appwire.SessionDocumentResponse{
		Data: content, TotalSize: int64(len(content)), Revision: imageSha(content),
	})
	client, calls := newScriptedRemoteHub(t, func(method string, params json.RawMessage) any {
		if method == appwire.MethodEvenerSessionDocumentChunk {
			return appwire.WireError{Code: appwire.CodeMethodNotFound, Message: "method not found"}
		}
		return respond(method, params)
	})
	srv := controllerOverHost(t, hubcore.WebConfig{}, client)

	preview := func(stage string) {
		resp, body := getRemoteDoc(t, srv, "tiny.txt", nil)
		if resp.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
			t.Fatalf("%s preview: status=%d body=%q, want 200 and the whole tiny file", stage, resp.StatusCode, body)
		}
	}
	preview("before")
	resp, body, err := getRemoteFile(t, srv, http.MethodGet, "download", "tiny.txt", nil)
	if err != nil {
		t.Fatalf("read refusal: %v", err)
	}
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status=%d body=%q, want 501", resp.StatusCode, body)
	}
	if disposition := resp.Header.Get("Content-Disposition"); disposition != "" {
		t.Fatalf("the refusal was shaped as a file download (%q)", disposition)
	}
	preview("after")

	if previews := scriptedRemoteHubParams[appwire.SessionDocumentParams](t, calls(), appwire.MethodEvenerSessionDocument); len(previews) != 2 {
		t.Fatalf("preview reads = %d, want only the two explicit reads", len(previews))
	}
	if chunks := scriptedRemoteHubParams[appwire.SessionDocumentChunkParams](t, calls(), appwire.MethodEvenerSessionDocumentChunk); len(chunks) != 1 {
		t.Fatalf("download attempts = %d, want one refused chunk request and no preview fallback", len(chunks))
	}
}

// A download of a session whose host is detached is refused without dialing
// the host.
func TestDocDownloadRouteRefusesADetachedHostWithoutDialing(t *testing.T) {
	detached, dials := controllerOverDetachedHost(t)
	resp, _, err := getRemoteFile(t, detached, http.MethodGet, "download", "notes.txt", nil)
	if err != nil {
		t.Fatalf("read refusal: %v", err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || *dials != 0 {
		t.Fatalf("detached host: status=%d dials=%d, want 503 and no dial", resp.StatusCode, *dials)
	}
}

// The reader fetches each window under the request's context, so a canceled
// request stops the transfer instead of continuing to ask the host.
func TestRemoteDocumentReaderStopsOnRequestCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	reader := &remoteDocumentReader{
		ctx: ctx,
		fetch: func(ctx context.Context, _ appwire.SessionDocumentChunkParams) (appwire.SessionDocumentChunkResponse, error) {
			<-ctx.Done()
			return appwire.SessionDocumentChunkResponse{}, ctx.Err()
		},
		params:  appwire.SessionDocumentChunkParams{SessionID: "session", Path: "file"},
		total:   1024,
		version: "version",
	}
	cancel()
	if _, err := reader.Read(make([]byte, 32)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read err = %v, want context.Canceled", err)
	}
}

const sessionImageRouteSha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// newRemoteSessionImageServer serves a hub with one attached host source whose
// client answers every evener/session/image with reply: a response, or an
// appwire.WireError it sends back as an error.
func newRemoteSessionImageServer(
	t *testing.T,
	cfg hubcore.WebConfig,
	reply any,
) (*httptest.Server, func() []appwire.SessionImageParams) {
	t.Helper()
	client, calls := newScriptedRemoteHub(t, scriptedRemoteHubReplying(appwire.MethodEvenerSessionImage, reply))
	seen := func() []appwire.SessionImageParams {
		return scriptedRemoteHubParams[appwire.SessionImageParams](t, calls(), appwire.MethodEvenerSessionImage)
	}
	return controllerOverHost(t, cfg, client), seen
}

func getSessionImageRoute(t *testing.T, srv *httptest.Server, path string) *http.Response {
	t.Helper()
	resp, err := srv.Client().Get(srv.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return resp
}

// A session that lives on another host renders through the same image routes as
// a local one, but the controller cannot read another machine's filesystem. The
// host-qualified route id must therefore serve the bytes from the owning host's
// client — one evener/session/image call — with the same cache headers the
// local routes answer with, and the local path must stay untouched.
func TestSessionImageRouteProxiesRemoteSessionImageThroughHostClient(t *testing.T) {
	png := sessionImageTestPNG
	sha := imageSha(png)
	srv, seen := newRemoteSessionImageServer(t, hubcore.WebConfig{}, appwire.SessionImageResponse{
		MediaType: "image/png",
		Size:      int64(len(png)),
		SHA:       sha,
		Data:      png,
	})

	resp := getSessionImageRoute(t, srv, "/s/h1:t1/images/"+sha)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("remote sha route = status %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, png) {
		t.Fatalf("remote sha route body = %q, want the host's bytes", body)
	}
	if got := resp.Header.Get("Content-Type"); got != "image/png" {
		t.Fatalf("Content-Type = %q, want image/png", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "public, max-age=86400, immutable" {
		t.Fatalf("Cache-Control = %q, want the sha-addressed immutable policy", got)
	}
	if got := resp.Header.Get("ETag"); got != `"`+sha+`"` {
		t.Fatalf("ETag = %q, want the requested sha", got)
	}
	calls := seen()
	if len(calls) != 1 {
		t.Fatalf("host calls = %+v, want exactly one evener/session/image", calls)
	}
	if calls[0].SessionID != "t1" || calls[0].SHA != sha || calls[0].Path != "" {
		t.Fatalf("host params = %+v, want the remote session id with the sha selector", calls[0])
	}
}

// A host-qualified transcript image is proxied only after the host's media
// type is validated against its bytes; the response carries the same
// attachment and nosniff headers as the local route.
func TestSessionImageRouteProxiedTranscriptImageIsAttachment(t *testing.T) {
	png := sessionImageTestPNG
	sha := imageSha(png)
	srv, _ := newRemoteSessionImageServer(t, hubcore.WebConfig{}, appwire.SessionImageResponse{
		MediaType: "image/png",
		Size:      int64(len(png)),
		SHA:       sha,
		Data:      png,
	})
	defer srv.Close()

	resp := getSessionImageRoute(t, srv, "/s/h1:t1/images/"+sha)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("remote sha route = status %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Disposition"); got != "attachment" {
		t.Fatalf("Content-Disposition = %q, want attachment", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
}

// The file-backed /doc/image form travels the same way: the session-relative
// path is forwarded verbatim, and the response's own sha becomes the ETag.
func TestSessionImageRouteProxiesRemoteDocImageThroughHostClient(t *testing.T) {
	png := sessionImageTestPNG
	sha := imageSha(png)
	srv, seen := newRemoteSessionImageServer(t, hubcore.WebConfig{}, appwire.SessionImageResponse{
		MediaType: "image/png",
		Size:      int64(len(png)),
		SHA:       sha,
		Data:      png,
	})

	resp := getSessionImageRoute(t, srv, "/doc/image?session=h1%3At1&path=shot.png")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("remote doc route = status %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, png) {
		t.Fatalf("remote doc route body = %q, want the host's bytes", body)
	}
	if got := resp.Header.Get("Cache-Control"); got != "private, max-age=60" {
		t.Fatalf("Cache-Control = %q, want the file-backed private policy", got)
	}
	if got := resp.Header.Get("ETag"); got != `"`+sha+`"` {
		t.Fatalf("ETag = %q, want the response's own sha", got)
	}
	calls := seen()
	if len(calls) != 1 {
		t.Fatalf("host calls = %+v, want exactly one evener/session/image", calls)
	}
	if calls[0].SessionID != "t1" || calls[0].Path != "shot.png" || calls[0].SHA != "" {
		t.Fatalf("host params = %+v, want the remote session id with the path selector", calls[0])
	}
}

// The local route is byte-for-byte unchanged: a local session resolves against
// this hub's own past index and never consults a host client.
func TestSessionImageRouteKeepsLocalSessionsLocal(t *testing.T) {
	past := seedSessionImageSession(t, "", sessionImageTestPNG, "image/png")
	srv, seen := newRemoteSessionImageServer(t, hubcore.WebConfig{Past: past},
		appwire.WireError{Code: appwire.CodeInternalError, Message: "the host must not be called for a local session"})

	resp := getSessionImageRoute(t, srv, "/s/"+sessionImageTestSession+"/images/"+imageSha(sessionImageTestPNG))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("local sha route = status %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, sessionImageTestPNG) {
		t.Fatalf("local sha route body = %q, want the local transcript's bytes", body)
	}
	if calls := seen(); len(calls) != 0 {
		t.Fatalf("host calls = %+v, want none for a local session", calls)
	}
}

// The local sha-addressed route must not replay the media type the transcript
// stored: it serves only the raster image type the bytes themselves carry, as
// an attachment the browser will not sniff into a document.
func TestSessionImageRouteServesOnlyByteDerivedInlineImageTypes(t *testing.T) {
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="1" height="1"/></svg>`)
	for _, tt := range []struct {
		name       string
		image      []byte
		storedType string
		wantStatus int
		wantType   string
	}{
		{
			name:       "declared svg with png bytes serves the bytes' own type",
			image:      sessionImageTestPNG,
			storedType: "image/svg+xml",
			wantStatus: http.StatusOK,
			wantType:   "image/png",
		},
		{
			name:       "svg bytes are refused",
			image:      svg,
			storedType: "image/svg+xml",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "non-image bytes are refused",
			image:      []byte("ordinary session text"),
			storedType: "image/svg+xml",
			wantStatus: http.StatusNotFound,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			past := seedSessionImageSession(t, "", tt.image, tt.storedType)
			srv, _ := newRemoteSessionImageServer(t, hubcore.WebConfig{Past: past},
				appwire.WireError{Code: appwire.CodeInternalError, Message: "the host must not be called for a local session"})
			defer srv.Close()

			resp := getSessionImageRoute(t, srv, "/s/"+sessionImageTestSession+"/images/"+imageSha(tt.image))
			defer resp.Body.Close()
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("local sha route = status %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if tt.wantStatus != http.StatusOK {
				return
			}
			if got := resp.Header.Get("Content-Type"); got != tt.wantType {
				t.Fatalf("Content-Type = %q, want %q", got, tt.wantType)
			}
			if got := resp.Header.Get("Content-Disposition"); got != "attachment" {
				t.Fatalf("Content-Disposition = %q, want attachment", got)
			}
			if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
			}
		})
	}
}

// A remote route is refused typed when the host is not attached, and it never
// falls back to a local read — the session id names a different machine.
func TestSessionImageRouteRefusesUnattachedHost(t *testing.T) {
	srv, dials := controllerOverDetachedHost(t)

	resp := getSessionImageRoute(t, srv, "/s/h1:t1/images/"+sessionImageRouteSha)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unattached host = status %d, want 503", resp.StatusCode)
	}
	if *dials != 0 {
		t.Fatalf("the dialing connector ran %d times, want 0", *dials)
	}
}

// The host's own refusals keep their meaning at the browser: a malformed or
// escaping request is a 400 and an unresolvable one is a 404; neither ever
// falls back to a local read.
func TestSessionImageRouteMapsHostRefusals(t *testing.T) {
	t.Run("invalid params", func(t *testing.T) {
		srv, _ := newRemoteSessionImageServer(t, hubcore.WebConfig{}, appwire.InvalidParams("path escapes the session root"))
		resp := getSessionImageRoute(t, srv, "/doc/image?session=h1%3At1&path=../etc/passwd")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("host invalid params = status %d, want 400", resp.StatusCode)
		}
	})

	t.Run("resource not found", func(t *testing.T) {
		srv, _ := newRemoteSessionImageServer(t, hubcore.WebConfig{}, appwire.ResourceNotFound("no such image"))
		resp := getSessionImageRoute(t, srv, "/s/h1:t1/images/"+sessionImageRouteSha)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("host resource not found = status %d, want 404", resp.StatusCode)
		}
	})

	t.Run("unknown source", func(t *testing.T) {
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{})
		t.Cleanup(srv.Close)
		resp := getSessionImageRoute(t, srv, "/s/nope:t1/images/"+sessionImageRouteSha)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("unknown source = status %d, want 503", resp.StatusCode)
		}
	})

	t.Run("malformed sha stays 400", func(t *testing.T) {
		srv, _ := newRemoteSessionImageServer(t, hubcore.WebConfig{}, appwire.SessionImageResponse{})
		resp := getSessionImageRoute(t, srv, "/s/h1:t1/images/nothex")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("malformed sha = status %d, want 400", resp.StatusCode)
		}
	})

	t.Run("missing doc path stays 404", func(t *testing.T) {
		srv, _ := newRemoteSessionImageServer(t, hubcore.WebConfig{}, appwire.SessionImageResponse{})
		resp := getSessionImageRoute(t, srv, "/doc/image?session=h1%3At1")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("missing doc path = status %d, want 404", resp.StatusCode)
		}
	})

	t.Run("non-GET is 405", func(t *testing.T) {
		srv, _ := newRemoteSessionImageServer(t, hubcore.WebConfig{}, appwire.SessionImageResponse{})
		for _, path := range []string{"/s/h1:t1/images/" + sessionImageRouteSha, "/doc/image?session=h1%3At1&path=shot.png"} {
			req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(""))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("POST %s: %v", path, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Fatalf("POST %s = status %d, want 405", path, resp.StatusCode)
			}
		}
	})

	// A host is contract-bound to serve image bytes under the 8 MiB bound, with
	// the size and sha those bytes carry and the media type they themselves
	// have. A violation must be refused, not streamed: the proxy must not serve
	// a size or a content type the local routes never do, nor bytes under a
	// content-addressed URL or ETag they do not answer for. Each case below
	// keeps every other field honest so it reaches the check it names.
	overBound := bytes.Repeat([]byte{'x'}, outputImageMaxBytes+1)
	notAnImage := []byte("not an image")
	html := []byte("<html></html>")
	for _, tt := range []struct {
		name string
		resp appwire.SessionImageResponse
	}{
		{
			name: "over-bound bytes",
			resp: appwire.SessionImageResponse{
				MediaType: "image/png",
				Size:      int64(len(overBound)),
				SHA:       imageSha(overBound),
				Data:      overBound,
			},
		},
		{
			name: "media type the bytes do not carry",
			resp: appwire.SessionImageResponse{
				MediaType: "image/png",
				Size:      int64(len(notAnImage)),
				SHA:       imageSha(notAnImage),
				Data:      notAnImage,
			},
		},
		{
			name: "content type the local routes never serve",
			resp: appwire.SessionImageResponse{
				MediaType: "text/html",
				Size:      int64(len(html)),
				SHA:       imageSha(html),
				Data:      html,
			},
		},
		{
			name: "size the bytes do not have",
			resp: appwire.SessionImageResponse{
				MediaType: "image/png",
				Size:      int64(len(sessionImageTestPNG)) + 1,
				SHA:       imageSha(sessionImageTestPNG),
				Data:      sessionImageTestPNG,
			},
		},
		{
			name: "sha the bytes do not hash to",
			resp: appwire.SessionImageResponse{
				MediaType: "image/png",
				Size:      int64(len(sessionImageTestPNG)),
				SHA:       strings.Repeat("b", 64),
				Data:      sessionImageTestPNG,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := newRemoteSessionImageServer(t, hubcore.WebConfig{}, tt.resp)
			resp := getSessionImageRoute(t, srv, "/doc/image?session=h1%3At1&path=shot.png")
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("unservable host answer = status %d, want 404", resp.StatusCode)
			}
		})
	}

	// The sha-addressed route is content-addressed by the URL's own sha: bytes
	// the host returns under a different one must not be served (the browser
	// would cache them under that URL's ETag).
	t.Run("sha route refuses bytes that are not the requested sha", func(t *testing.T) {
		other := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 'o', 't', 'h', 'e', 'r'}
		srv, _ := newRemoteSessionImageServer(t, hubcore.WebConfig{}, appwire.SessionImageResponse{
			MediaType: "image/png",
			Size:      int64(len(other)),
			SHA:       imageSha(other),
			Data:      other,
		})
		resp := getSessionImageRoute(t, srv, "/s/h1:t1/images/"+sessionImageRouteSha)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("sha mismatch = status %d, want 404", resp.StatusCode)
		}
	})
}

type sessionFileOutcome string

const (
	sessionFileServed   sessionFileOutcome = "served"
	sessionFileEscape   sessionFileOutcome = "escape"
	sessionFileNotFound sessionFileOutcome = "not found"
)

func outcomeOfStatus(t *testing.T, code int) sessionFileOutcome {
	t.Helper()
	switch code {
	case http.StatusOK:
		return sessionFileServed
	case http.StatusForbidden:
		return sessionFileEscape
	case http.StatusNotFound:
		return sessionFileNotFound
	}
	t.Fatalf("unexpected status %d", code)
	return ""
}

func outcomeOfWire(t *testing.T, served bool, err error) sessionFileOutcome {
	t.Helper()
	if err == nil {
		if !served {
			t.Fatal("no data and no error")
		}
		return sessionFileServed
	}
	switch got := sessionImageErrorInfo(t, err); got {
	case string(appwire.ErrorPathOutsideSession), string(appwire.ErrorInvalidParams):
		return sessionFileEscape
	case string(appwire.ErrorResourceNotFound):
		return sessionFileNotFound
	default:
		t.Fatalf("unexpected wire refusal %q", got)
	}
	return ""
}

// The doc and image routes, local and remote, resolve a request path by one
// rule: the session's cwd first, then (for an absolute path only) the retained
// artifacts root, with a miss inside the artifacts root answering not-found
// rather than the cwd's escape refusal.
func TestSessionFileRoutesResolveByOneRule(t *testing.T) {
	web, cwd, session := docServeTestServer(t)
	artifacts := artifactsDirOf(t, web, session)
	if err := os.MkdirAll(artifacts, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	for _, p := range []string{
		filepath.Join(cwd, "in-cwd.png"),
		filepath.Join(artifacts, "in-artifacts.png"),
		filepath.Join(outside, "outside.png"),
	} {
		if err := os.WriteFile(p, sessionImageTestPNG, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: web.cfg.Past})
	t.Cleanup(srv.Close)

	routes := map[string]func(path string) sessionFileOutcome{
		"local doc file": func(path string) sessionFileOutcome {
			return outcomeOfStatus(t, docRawRequest(t, web, session, path).Code)
		},
		"local doc image": func(path string) sessionFileOutcome {
			return outcomeOfStatus(t, docImageRequest(t, web, session, path).Code)
		},
		"remote document": func(path string) sessionFileOutcome {
			resp, err := requestSessionDocument(t, srv, appwire.SessionDocumentParams{SessionID: session, Path: path})
			return outcomeOfWire(t, len(resp.Data) > 0, err)
		},
		"remote image": func(path string) sessionFileOutcome {
			resp, err := requestSessionImage(t, srv, appwire.SessionImageParams{SessionID: session, Path: path})
			return outcomeOfWire(t, len(resp.Data) > 0, err)
		},
	}
	cases := []struct {
		name string
		path string
		want sessionFileOutcome
	}{
		{"relative cwd hit", "in-cwd.png", sessionFileServed},
		{"absolute cwd hit", filepath.Join(cwd, "in-cwd.png"), sessionFileServed},
		{"absolute artifacts hit", filepath.Join(artifacts, "in-artifacts.png"), sessionFileServed},
		{"relative path never reaches artifacts", "in-artifacts.png", sessionFileNotFound},
		{"absolute artifacts contained miss", filepath.Join(artifacts, "gone.png"), sessionFileNotFound},
		{"absolute cwd miss", filepath.Join(cwd, "gone.png"), sessionFileNotFound},
		{"absolute outside both roots", filepath.Join(outside, "outside.png"), sessionFileEscape},
		{"relative escape", "../" + filepath.Base(outside) + "/outside.png", sessionFileEscape},
	}
	for route, run := range routes {
		for _, tc := range cases {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				if got := run(tc.path); got != tc.want {
					t.Fatalf("outcome = %q, want %q", got, tc.want)
				}
			})
		}
	}
}
