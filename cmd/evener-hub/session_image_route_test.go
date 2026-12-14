package hub

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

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
