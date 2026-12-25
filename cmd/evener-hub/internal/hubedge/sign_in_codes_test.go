package hubedge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// openCodeLink requests a single-use link through the guard, the way a browser
// that may already hold cookies does.
func openCodeLink(sessions *BrowserSessions, method, link string, cookies ...*http.Cookie) *http.Response {
	req := httptest.NewRequest(method, link, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	AuthGuard(sessions)(HandleSignInCode(sessions)).ServeHTTP(rec, req)
	return rec.Result()
}

func newCodeLink(sessions *BrowserSessions) string {
	path, _ := sessions.CreateSignInCode(context.Background())
	return path
}

func TestSignInCode_OpeningTheLinkDoesNotUseIt(t *testing.T) {
	sessions := newTestBrowserSessions("secret")
	link := newCodeLink(sessions)
	if strings.Contains(link, "secret") {
		t.Fatal("the link carries the hub token")
	}
	// Previewers and prefetching browsers fetch a link, some of them repeatedly.
	for _, method := range []string{http.MethodHead, http.MethodGet, http.MethodGet} {
		resp := openCodeLink(sessions, method, link)
		if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 0 {
			t.Fatalf("%s: status %d with %d cookies, want 200 with none", method, resp.StatusCode, len(resp.Cookies()))
		}
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: the sign-in page may be cached", method)
		}
	}

	resp := openCodeLink(sessions, http.MethodPost, link)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" || len(resp.Cookies()) != 1 {
		t.Fatalf("sign-in: status %d to %q with %d cookies, want 303 to / with 1", resp.StatusCode, resp.Header.Get("Location"), len(resp.Cookies()))
	}
	cookie := resp.Cookies()[0]
	if cookie.Value == "secret" {
		t.Fatal("the browser cookie holds the hub token")
	}
	if code, _ := requestWithCookie(sessions, "secret", cookie.Value, "192.0.2.1:1", "Browser/1"); code != http.StatusOK {
		t.Fatalf("signed-in browser: status %d, want 200", code)
	}
}

func TestSignInCode_WorksOnce(t *testing.T) {
	sessions := newTestBrowserSessions("secret")
	link := newCodeLink(sessions)
	first := openCodeLink(sessions, http.MethodPost, link).Cookies()
	if len(first) != 1 {
		t.Fatal("the first browser was not signed in")
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		resp := openCodeLink(sessions, method, link)
		if resp.StatusCode != http.StatusUnauthorized || len(resp.Cookies()) != 0 {
			t.Errorf("%s of a used link: status %d with %d cookies, want 401 with none", method, resp.StatusCode, len(resp.Cookies()))
		}
	}
	// The browser it signed in can still reopen it, say from its history.
	resp := openCodeLink(sessions, http.MethodGet, link, first...)
	if resp.StatusCode != http.StatusSeeOther || len(resp.Cookies()) != 1 || resp.Cookies()[0].Value != first[0].Value {
		t.Errorf("reopened by the browser it signed in: status %d, want 303 with the same session", resp.StatusCode)
	}
}

func TestSignInCode_SignedInBrowserLeavesTheCodeUnused(t *testing.T) {
	sessions := newTestBrowserSessions("secret")
	cookie := signInForTest(t, sessions, "secret", "Browser/1")
	link := newCodeLink(sessions)
	if resp := openCodeLink(sessions, http.MethodGet, link, cookie); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("signed-in browser: status %d, want 303", resp.StatusCode)
	}
	if resp := openCodeLink(sessions, http.MethodPost, link); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the browser the link was meant for: status %d, want 303", resp.StatusCode)
	}
}

func TestSignInCode_LastsLongEnoughToMoveToAnotherDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sessions := newTestBrowserSessions("secret")
		inTime := newCodeLink(sessions)
		time.Sleep(9 * time.Minute)
		if resp := openCodeLink(sessions, http.MethodPost, inTime); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("after nine minutes: status %d, want 303", resp.StatusCode)
		}
		late, expires := sessions.CreateSignInCode(t.Context())
		time.Sleep(time.Until(expires))
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			if resp := openCodeLink(sessions, method, late); resp.StatusCode != http.StatusUnauthorized || len(resp.Cookies()) != 0 {
				t.Errorf("%s after expiry: status %d, want 401 without a cookie", method, resp.StatusCode)
			}
		}
	})
}

// The code answers only at its own path: neither the reusable link's handler
// nor the bearer check accepts it.
func TestSignInCode_IsNotAHubCredential(t *testing.T) {
	sessions := newTestBrowserSessions("secret")
	link := newCodeLink(sessions)
	code := link[strings.LastIndex(link, "/")+1:]
	rec := httptest.NewRecorder()
	HandleAuth(sessions)(rec, httptest.NewRequest(http.MethodGet, "/auth/"+code, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("as a reusable link: status %d, want 401", rec.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+code)
	rec = httptest.NewRecorder()
	AuthGuard(sessions)(okHandler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("as a bearer: status %d, want 401", rec.Code)
	}
	if resp := openCodeLink(sessions, http.MethodDelete, link); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE: status %d, want 405", resp.StatusCode)
	}
}

// A browser that is signed out may still show a link it made, and may have a
// request for another under way.
func TestSignInCode_StopsWorkingWhenTheBrowserThatMadeItIsSignedOut(t *testing.T) {
	sessions := newTestBrowserSessions("secret")
	lost := signInForTest(t, sessions, "secret", "Lost/1")
	kept := signInForTest(t, sessions, "secret", "Kept/1")
	linkFrom := func(cookie *http.Cookie, revokeFirst bool) (link string) {
		req := httptest.NewRequest(http.MethodGet, "/rpc", nil)
		req.AddCookie(cookie)
		AuthGuard(sessions)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if revokeFirst {
				entries, err := sessions.List(r.Context())
				if err != nil {
					t.Fatal(err)
				}
				if err := sessions.Revoke(entries[0].ID); err != nil {
					t.Fatal(err)
				}
			}
			link, _ = sessions.CreateSignInCode(r.Context())
		})).ServeHTTP(httptest.NewRecorder(), req)
		return link
	}
	fromKept, fromTerminal := linkFrom(kept, false), newCodeLink(sessions)
	before, during := linkFrom(lost, false), linkFrom(lost, true)

	for name, tc := range map[string]struct {
		link string
		want int
	}{
		"made before the sign-out": {before, http.StatusUnauthorized},
		"made during the sign-out": {during, http.StatusUnauthorized},
		"made by another browser":  {fromKept, http.StatusSeeOther},
		"made by the terminal":     {fromTerminal, http.StatusSeeOther},
	} {
		if resp := openCodeLink(sessions, http.MethodPost, tc.link, lost); resp.StatusCode != tc.want {
			t.Errorf("%s: status %d, want %d", name, resp.StatusCode, tc.want)
		}
	}
}

// A page left open keeps one socket for days without another request.
func TestSignIns_ListCountsAnOpenConnectionAsUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sessions := newTestBrowserSessions("secret")
		req := httptest.NewRequest(http.MethodGet, "/rpc", nil)
		req.AddCookie(signInForTest(t, sessions, "secret", "Browser/1"))
		AuthGuard(sessions)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			time.Sleep(10 * browserUseInterval)
			entries, err := sessions.List(r.Context())
			if err != nil || len(entries) != 1 {
				t.Fatalf("entries = %+v, %v", entries, err)
			}
			if entries[0].LastUsedAt != time.Now().UnixMilli() {
				t.Errorf("last used %v ago, want now", time.Since(time.UnixMilli(entries[0].LastUsedAt)))
			}
		})).ServeHTTP(httptest.NewRecorder(), req)
	})
}

func TestSignIns_ListRemembersWhenAConnectionClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		sessions := loadTestBrowserSessions(root, "secret")
		req := httptest.NewRequest(http.MethodGet, "/rpc", nil)
		req.AddCookie(signInForTest(t, sessions, "secret", "Browser/1"))
		AuthGuard(sessions)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			time.Sleep(10 * browserUseInterval)
		})).ServeHTTP(httptest.NewRecorder(), req)
		closed := time.Now().UnixMilli()

		time.Sleep(time.Hour)
		for name, reader := range map[string]*BrowserSessions{"running hub": sessions, "restarted hub": loadTestBrowserSessions(root, "secret")} {
			entries := listThroughGuard(t, reader, nil)
			if len(entries) != 1 || entries[0].LastUsedAt != closed {
				t.Errorf("%s: entries = %+v, want one last used at %d", name, entries, closed)
			}
		}
	})
}

func TestSignIns_ListDescribesBrowsersAndMarksTheRequester(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sessions := loadTestBrowserSessions(t.TempDir(), "secret")
		older := signInForTest(t, sessions, "secret", "Browser/1")
		time.Sleep(time.Hour)
		newer := signInForTest(t, sessions, "secret", "Browser/2")

		for _, tc := range []struct {
			cookie *http.Cookie
			want   []string
		}{{older, []string{"Browser/1", "Browser/2"}}, {newer, []string{"Browser/2", "Browser/1"}}, {nil, []string{"Browser/2", "Browser/1"}}} {
			entries := listThroughGuard(t, sessions, tc.cookie)
			if len(entries) != 2 || entries[0].UserAgent != tc.want[0] || entries[1].UserAgent != tc.want[1] {
				t.Fatalf("entries = %+v, want %v", entries, tc.want)
			}
			if entries[0].Current != (tc.cookie != nil) || entries[1].Current {
				t.Errorf("only the requesting browser is current: %+v", entries)
			}
			for _, entry := range entries {
				if entry.ID == older.Value || entry.ID == newer.Value || entry.CreatedAt == 0 || entry.LastUsedAt < entry.CreatedAt {
					t.Errorf("entry = %+v", entry)
				}
			}
		}

		time.Sleep(browserSessionLifetime)
		if entries := listThroughGuard(t, sessions, nil); len(entries) != 0 {
			t.Errorf("expired sign-ins are listed: %+v", entries)
		}
	})
}
