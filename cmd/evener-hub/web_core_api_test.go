package hub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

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
