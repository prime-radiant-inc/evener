package hubedge

import (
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
		time.Sleep(9 * time.Minute)
		if code, cookies := requestWithBearer(sessions, used, "Phone/1"); code != http.StatusOK || len(cookies) != 0 {
			t.Fatalf("after nine minutes: status %d with %d cookies, want 200 with none", code, len(cookies))
		}
		if entries := listThroughGuard(t, sessions, nil); len(entries) != 1 || entries[0].UserAgent != "Phone/1" {
			t.Fatalf("entries = %+v, want only the phone that paired", entries)
		}
		time.Sleep(time.Minute)
		if code, _ := requestWithBearer(sessions, unused, "Phone/2"); code != http.StatusUnauthorized {
			t.Fatalf("unused secret after ten minutes: status %d, want 401", code)
		}
		time.Sleep(90 * 24 * time.Hour)
		for name, hub := range map[string]*BrowserSessions{"running hub": sessions, "restarted hub": loadTestBrowserSessions(root, "secret")} {
			if code, _ := requestWithBearer(hub, used, "Phone/1"); code != http.StatusOK {
				t.Errorf("%s: phone after three months: status %d, want 200", name, code)
			}
		}
		data, err := os.ReadFile(filepath.Join(root, browserSessionsFileName))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), used) {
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

func TestDeviceSecret_UnusedEndsWithTheSignInThatMadeIt(t *testing.T) {
	sessions := newTestBrowserSessions("secret")
	browser := signInForTest(t, sessions, "secret", "Browser/1")
	var used, unused string
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(browser)
	AuthGuard(sessions)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		used, unused = sessions.CreateDeviceSecret(r.Context()), sessions.CreateDeviceSecret(r.Context())
	})).ServeHTTP(httptest.NewRecorder(), req)
	if code, _ := requestWithBearer(sessions, used, "Phone/1"); code != http.StatusOK {
		t.Fatalf("phone: status %d, want 200", code)
	}
	if err := sessions.Revoke(listThroughGuard(t, sessions, browser)[0].ID); err != nil {
		t.Fatal(err)
	}
	if code, _ := requestWithBearer(sessions, unused, "Phone/2"); code != http.StatusUnauthorized {
		t.Errorf("secret left unused: status %d, want 401", code)
	}
	if code, _ := requestWithBearer(sessions, used, "Phone/1"); code != http.StatusOK {
		t.Errorf("phone already paired: status %d, want 200", code)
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
