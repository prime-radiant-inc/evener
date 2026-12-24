package hubedge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"primeradiant.com/evener/appwire"
)

// listThroughGuard lists the sign-ins from a request the guard admitted: a
// browser's when cookie is set, a bearer client's otherwise.
func listThroughGuard(t *testing.T, sessions *BrowserSessions, cookie *http.Cookie) []appwire.SignInEntry {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if cookie != nil {
		req.AddCookie(cookie)
	} else {
		req.Header.Set("Authorization", "Bearer "+sessions.token)
	}
	var entries []appwire.SignInEntry
	var err error
	AuthGuard(sessions)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		entries, err = sessions.List(r.Context())
	})).ServeHTTP(httptest.NewRecorder(), req)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestRevoke_SignsOutOneBrowserForGood(t *testing.T) {
	root := t.TempDir()
	sessions := loadTestBrowserSessions(root, "secret")
	lost := signInForTest(t, sessions, "secret", "Lost/1")
	kept := signInForTest(t, sessions, "secret", "Kept/1")
	id := listThroughGuard(t, sessions, lost)[0].ID
	for range 2 { // a repeated request finds nothing left to do
		if err := sessions.Revoke(id); err != nil {
			t.Fatal(err)
		}
	}
	for name, reader := range map[string]*BrowserSessions{"running hub": sessions, "restarted hub": loadTestBrowserSessions(root, "secret")} {
		if code, _ := requestWithCookie(reader, "secret", lost.Value, "192.0.2.1:1", "Lost/1"); code != http.StatusUnauthorized {
			t.Errorf("%s: revoked browser: status %d, want 401", name, code)
		}
		rec := httptest.NewRecorder()
		HandleAuth(reader)(rec, httptest.NewRequest(http.MethodGet, "/auth/"+lost.Value, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: app installed from the revoked browser: status %d, want 401", name, rec.Code)
		}
		if code, _ := requestWithCookie(reader, "secret", kept.Value, "192.0.2.1:1", "Kept/1"); code != http.StatusOK {
			t.Errorf("%s: other browser: status %d, want 200", name, code)
		}
	}
}

func TestRevoke_EndsRequestsInProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sessions := newTestBrowserSessions("secret")
		open := func(cookie *http.Cookie) context.Context {
			started := make(chan context.Context, 1)
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			req := httptest.NewRequest(http.MethodGet, "/rpc", nil).WithContext(ctx)
			req.AddCookie(cookie)
			go AuthGuard(sessions)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				started <- r.Context()
				<-r.Context().Done()
			})).ServeHTTP(httptest.NewRecorder(), req)
			return <-started
		}
		lost := signInForTest(t, sessions, "secret", "Lost/1")
		kept := signInForTest(t, sessions, "secret", "Kept/1")
		first, second, other := open(lost), open(lost), open(kept)

		if err := sessions.Revoke(listThroughGuard(t, sessions, lost)[0].ID); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if first.Err() == nil || second.Err() == nil {
			t.Error("a revoked browser's request is still running")
		}
		if other.Err() != nil {
			t.Error("another browser's request was ended")
		}
	})
}

// A revocation that cannot be saved would undo itself at the next restart, so
// it fails, and the browser stays listed for another try.
func TestRevoke_FailsWhenItCannotBeSaved(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	sessions := loadTestBrowserSessions(root, "secret")
	cookie := signInForTest(t, sessions, "secret", "Browser/1")
	id := listThroughGuard(t, sessions, cookie)[0].ID
	aside := root + ".aside"
	if err := os.Rename(root, aside); err != nil {
		t.Fatal(err)
	}
	if err := sessions.Revoke(id); err == nil {
		t.Fatal("a revocation that was not saved reported success")
	}
	if entries := listThroughGuard(t, sessions, cookie); len(entries) != 1 {
		t.Fatalf("entries after the failure = %+v, want the browser still listed", entries)
	}
	if err := os.Rename(aside, root); err != nil {
		t.Fatal(err)
	}
	if err := sessions.Revoke(id); err != nil {
		t.Fatal(err)
	}
	if code, _ := requestWithCookie(loadTestBrowserSessions(root, "secret"), "secret", cookie.Value, "192.0.2.1:1", "Browser/1"); code != http.StatusUnauthorized {
		t.Fatalf("after the retry: status %d, want 401", code)
	}
}
