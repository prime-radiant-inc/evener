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
	client := dialHubRPC(t, host)
	t.Cleanup(func() { _ = client.Close() })
	mustInitializeHubClient(t, client)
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
	client := dialHubRPC(t, host)
	t.Cleanup(func() { _ = client.Close() })
	mustInitializeHubClient(t, client)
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
	client := dialHubRPC(t, host)
	t.Cleanup(func() { _ = client.Close() })
	mustInitializeHubClient(t, client)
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
	client := dialHubRPC(t, host)
	t.Cleanup(func() { _ = client.Close() })
	mustInitializeHubClient(t, client)
	controller := controllerOverHost(t, hubcore.WebConfig{}, client)

	headResp, headBody, err := getRemoteFile(t, controller, http.MethodHead, "download", "clip.mp4", nil)
	if err != nil {
		t.Fatalf("HEAD download: %v", err)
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
