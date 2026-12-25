package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSessionRefMatchesIDExact(t *testing.T) {
	if !sessionRefMatchesID("local:s1", "local:s1") {
		t.Fatal("exact match should return true")
	}
}

func TestSessionRefMatchesIDByRef(t *testing.T) {
	// requested parses as a Ref that equals hubRefFromTreeNodeID(actual)
	actual := "local:abc123"
	// hubRefFromTreeNodeID("local:abc123") parses to {SourceID:"local", ThreadID:"abc123"}
	// so requesting "local:abc123" should match
	if !sessionRefMatchesID("local:abc123", actual) {
		t.Fatal("ref match should return true")
	}
}

func TestSessionRefMatchesIDLocalShortForm(t *testing.T) {
	// When actual's ref HostID is "local" and requested equals the SessionID
	actual := "local:session-xyz"
	if !sessionRefMatchesID("session-xyz", actual) {
		t.Fatal("local short-form match should return true")
	}
}

func TestSessionRefMatchesIDNoMatch(t *testing.T) {
	if sessionRefMatchesID("local:s1", "local:s2") {
		t.Fatal("different sessions should not match")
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
