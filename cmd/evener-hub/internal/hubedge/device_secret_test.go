package hubedge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// requestWithBearer sends a guarded request from a native client and returns the
// status with the cookies the guard set.
func requestWithBearer(sessions *BrowserSessions, secret, userAgent string) (int, []*http.Cookie) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Authorization", "Bearer "+secret)
	rec := httptest.NewRecorder()
	AuthGuard(sessions)(okHandler()).ServeHTTP(rec, req)
	return rec.Code, rec.Result().Cookies()
}

func TestDeviceSecret_FirstUseMakesItPermanent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		sessions := loadTestBrowserSessions(root, "secret")
		used, unused := sessions.CreateDeviceSecret(t.Context()), sessions.CreateDeviceSecret(t.Context())
		if entries := listThroughGuard(t, sessions, nil); len(entries) != 0 {
			t.Fatalf("links nobody used are listed: %+v", entries)
		}

		// A phone may save the link and first reach the hub weeks later, after the
		// hub has restarted.
		time.Sleep(29 * 24 * time.Hour)
		sessions = loadTestBrowserSessions(root, "secret")
		if code, cookies := requestWithBearer(sessions, used, "Phone/1"); code != http.StatusOK || len(cookies) != 0 {
			t.Fatalf("after 29 days: status %d with %d cookies, want 200 with none", code, len(cookies))
		}
		entries := listThroughGuard(t, sessions, nil)
		if len(entries) != 1 || entries[0].UserAgent != "Phone/1" || entries[0].CreatedAt != time.Now().UnixMilli() {
			t.Fatalf("entries = %+v, want only the phone that paired, signed in now", entries)
		}

		time.Sleep(24 * time.Hour)
		if code, _ := requestWithBearer(sessions, unused, "Phone/2"); code != http.StatusUnauthorized {
			t.Fatalf("unused secret after 30 days: status %d, want 401", code)
		}
		time.Sleep(90 * 24 * time.Hour)
		for name, hub := range map[string]*BrowserSessions{"running hub": sessions, "restarted hub": loadTestBrowserSessions(root, "secret")} {
			if code, _ := requestWithBearer(hub, used, "Phone/1"); code != http.StatusOK {
				t.Errorf("%s: phone after three more months: status %d, want 200", name, code)
			}
		}
		data, err := os.ReadFile(filepath.Join(root, browserSessionsFileName))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), used) || strings.Contains(string(data), unused) {
			t.Error("the store holds a device's secret")
		}
	})
}

// People open the same link in a browser, which then shares the sign-in.
func TestDeviceSecret_LinkSignsInABrowser(t *testing.T) {
	sessions := newTestBrowserSessions("secret")
	secret := sessions.CreateDeviceSecret(t.Context())
	cookie := signInForTest(t, sessions, secret, "Browser/1")
	if code, _ := requestWithCookie(sessions, "secret", cookie.Value, "192.0.2.1:1", "Browser/1"); code != http.StatusOK {
		t.Fatalf("browser: status %d, want 200", code)
	}
	if code, _ := requestWithBearer(sessions, secret, "Phone/1"); code != http.StatusOK {
		t.Fatalf("phone: status %d, want 200", code)
	}
	if entries := listThroughGuard(t, sessions, nil); len(entries) != 1 {
		t.Fatalf("entries = %+v, want one shared sign-in", entries)
	}
}

// createThroughGuard runs create in a request from the browser holding cookie.
func createThroughGuard(sessions *BrowserSessions, cookie *http.Cookie, create func(context.Context)) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	AuthGuard(sessions)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		create(r.Context())
	})).ServeHTTP(httptest.NewRecorder(), req)
}

func TestDeviceSecret_UnusedEndsWithTheSignInThatMadeIt(t *testing.T) {
	root := t.TempDir()
	sessions := loadTestBrowserSessions(root, "secret")
	browser := signInForTest(t, sessions, "secret", "Browser/1")
	var used, unused string
	createThroughGuard(sessions, browser, func(ctx context.Context) {
		used, unused = sessions.CreateDeviceSecret(ctx), sessions.CreateDeviceSecret(ctx)
	})
	if code, _ := requestWithBearer(sessions, used, "Phone/1"); code != http.StatusOK {
		t.Fatalf("phone: status %d, want 200", code)
	}
	sessions = loadTestBrowserSessions(root, "secret")
	if err := sessions.Revoke(listThroughGuard(t, sessions, browser)[0].ID); err != nil {
		t.Fatal(err)
	}
	for name, hub := range map[string]*BrowserSessions{"running hub": sessions, "restarted hub": loadTestBrowserSessions(root, "secret")} {
		if code, _ := requestWithBearer(hub, unused, "Phone/2"); code != http.StatusUnauthorized {
			t.Errorf("%s: secret left unused: status %d, want 401", name, code)
		}
		if code, _ := requestWithBearer(hub, used, "Phone/1"); code != http.StatusOK {
			t.Errorf("%s: phone already paired: status %d, want 200", name, code)
		}
	}
}

// A browser may be signed out while its request for a link is under way.
func TestDeviceSecret_NeverWorksWhenItsMakerIsAlreadySignedOut(t *testing.T) {
	sessions := newTestBrowserSessions("secret")
	browser := signInForTest(t, sessions, "secret", "Browser/1")
	var late string
	createThroughGuard(sessions, browser, func(ctx context.Context) {
		if err := sessions.Revoke(SignInID(ctx)); err != nil {
			t.Error(err)
		}
		late = sessions.CreateDeviceSecret(ctx)
	})
	if code, _ := requestWithBearer(sessions, late, "Phone/1"); code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", code)
	}
}

// A phone that installs or shares the hub hands on its own sign-in.
func TestDeviceSecret_SignInPathCarriesTheDevicesOwnSecret(t *testing.T) {
	sessions := newTestBrowserSessions("secret")
	secret := sessions.CreateDeviceSecret(t.Context())
	req := httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	if path := sessions.SignInPath(req); path != "/auth/"+secret {
		t.Fatal("the link does not carry the device's own secret")
	}
}

func TestPairDevice_FailsWhenItCannotBeStored(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	sessions := loadTestBrowserSessions(root, "secret")
	if secret, err := sessions.PairDevice("Handheld"); err == nil || secret != "" {
		t.Fatal("a device was given a secret that would not outlive the hub")
	}
	if entries := listThroughGuard(t, sessions, nil); len(entries) != 0 {
		t.Fatalf("entries = %+v, want none", entries)
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	secret, err := sessions.PairDevice("Handheld")
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := requestWithBearer(loadTestBrowserSessions(root, "secret"), secret, "Other/1"); code != http.StatusOK {
		t.Fatalf("approved device: status %d, want 200", code)
	}
}

func TestPairDevice_KeepsItsApprovedNameAndEndsWhenItNeverConnects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		sessions := loadTestBrowserSessions(root, "secret")
		connects, err := sessions.PairDevice("Kitchen iPhone")
		if err != nil {
			t.Fatal(err)
		}
		never, err := sessions.PairDevice("Spare iPhone")
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range listThroughGuard(t, sessions, nil) {
			if entry.Name == "" || entry.LastUsedAt != entry.CreatedAt {
				t.Errorf("approved device that has not connected: %+v, want its name and no later use", entry)
			}
		}
		time.Sleep(29 * 24 * time.Hour)
		if code, _ := requestWithBearer(sessions, connects, "Phone/1"); code != http.StatusOK {
			t.Fatalf("approved device after 29 days: status %d, want 200", code)
		}
		time.Sleep(24 * time.Hour)
		sessions = loadTestBrowserSessions(root, "secret")
		if code, _ := requestWithBearer(sessions, never, "Phone/2"); code != http.StatusUnauthorized {
			t.Fatalf("approved device that never connected, after 30 days: status %d, want 401", code)
		}
		entries := listThroughGuard(t, sessions, nil)
		if len(entries) != 1 || entries[0].Name != "Kitchen iPhone" || entries[0].UserAgent != "Phone/1" {
			t.Fatalf("entries = %+v, want only the device that connected, under its approved name", entries)
		}
	})
}
