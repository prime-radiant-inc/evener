package hub

import (
	"bytes"
	"io"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

// signInBrowser opens the hub's sign-in link and returns the cookie it set.
func signInBrowser(t *testing.T, client *http.Client, hubURL string) *http.Cookie {
	t.Helper()
	resp, err := client.Get(hubURL + "/auth/" + publicationToken)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	cookies := resp.Cookies()
	if resp.StatusCode != http.StatusFound || len(cookies) != 1 {
		t.Fatalf("sign-in: status %d with %d cookies, want 302 with 1", resp.StatusCode, len(cookies))
	}
	return cookies[0]
}

// browserGet requests a protected route the way a page does and returns the
// status with any cookie the hub set.
func browserGet(t *testing.T, client *http.Client, target string, cookie *http.Cookie) (int, *http.Cookie) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Error(err)
		return 0, nil
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	for _, set := range resp.Cookies() {
		return resp.StatusCode, set
	}
	return resp.StatusCode, nil
}

// openBrowserSocket opens /rpc with only the cookie, from the hub's own
// origin, and returns any cookie set on the upgrade response.
func openBrowserSocket(t *testing.T, hubURL string, cookie *http.Cookie) *http.Cookie {
	t.Helper()
	conn, resp, err := websocket.Dial(t.Context(), strings.Replace(hubURL, "http://", "ws://", 1)+"/rpc", &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": {cookie.Name + "=" + cookie.Value}, "Origin": {hubURL}},
	})
	if err != nil {
		t.Fatalf("open /rpc with the browser cookie: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()
	for _, set := range resp.Cookies() {
		return set
	}
	return nil
}

// pressSignIn presses the button on a single-use link's page and returns the
// cookie the hub set, or nil when the link no longer works.
func pressSignIn(t *testing.T, client *http.Client, link string) *http.Cookie {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, link, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, set := range resp.Cookies() {
		return set
	}
	return nil
}

// dialBrowserRPC connects an AppWire client the way a signed-in tab does.
func dialBrowserRPC(t *testing.T, hubURL string, cookie *http.Cookie) *appwire.Client {
	t.Helper()
	ws, err := appwire.DialWebSocketWithHeaders(t.Context(), strings.Replace(hubURL, "http://", "ws://", 1)+"/rpc", nil,
		http.Header{"Cookie": {cookie.Name + "=" + cookie.Value}, "Origin": {hubURL}})
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(ws)
	t.Cleanup(func() { _ = client.Close() })
	client.Start(t.Context())
	if _, err := client.Initialize(t.Context(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	return client
}

// requireRevoked signs out id as operator and waits for that sign-in's socket to
// close.
func requireRevoked(t *testing.T, operator, revoked *appwire.Client, id string) {
	t.Helper()
	if err := operator.Request(t.Context(), appwire.MethodEvenerSignInRevoke, appwire.SignInRevokeParams{ID: id}, &appwire.EmptyResponse{}); err != nil {
		t.Fatal(err)
	}
	budget := time.After(testwait.Budget(t))
	for open := true; open; {
		select {
		case _, open = <-revoked.Notifications():
		case <-budget:
			t.Fatal("the revoked sign-in's socket stayed open")
		}
	}
}

func listSignIns(t *testing.T, client *appwire.Client) []appwire.SignInEntry {
	t.Helper()
	var resp appwire.SignInListResponse
	if err := client.Request(t.Context(), appwire.MethodEvenerSignInList, appwire.EmptyParams{}, &resp); err != nil {
		t.Fatal(err)
	}
	return resp.SignIns
}

func TestRevokingABrowserClosesItsOpenConnection(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	report, stop := startPublicationHub(t, path, state, io.Discard)
	defer stop()
	hubURL := report.Running.LocalURL
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: noRedirect}
	operatorCookie := signInBrowser(t, client, hubURL)
	operator := dialBrowserRPC(t, hubURL, operatorCookie)

	var link appwire.SignInCreateLinkResponse
	if err := operator.Request(t.Context(), appwire.MethodEvenerSignInCreateLink, appwire.EmptyParams{}, &link); err != nil {
		t.Fatal(err)
	}
	lostCookie := pressSignIn(t, client, hubURL+link.Path)
	if lostCookie == nil {
		t.Fatal("the link from Settings did not sign a browser in")
	}
	lost := dialBrowserRPC(t, hubURL, lostCookie)

	entries := listSignIns(t, operator)
	if len(entries) != 2 || !entries[0].Current || entries[1].Current {
		t.Fatalf("sign-ins = %+v, want the operator's browser marked and one other", entries)
	}
	requireRevoked(t, operator, lost, entries[1].ID)
	if status, _ := browserGet(t, client, hubURL+"/api/debug/subscriptions", lostCookie); status != http.StatusUnauthorized {
		t.Fatalf("revoked browser: status %d, want 401", status)
	}
	if remaining := listSignIns(t, operator); len(remaining) != 1 || !remaining[0].Current {
		t.Fatalf("sign-ins after the revocation = %+v, want only the operator's", remaining)
	}
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func TestBrowserSignInSurvivesHubRestart(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: noRedirect}

	report, stop := startPublicationHub(t, path, state, io.Discard)
	cookie := signInBrowser(t, client, report.Running.LocalURL)
	if cookie.Value == publicationToken || cookie.Value == "" {
		t.Fatal("the browser cookie must hold its own secret, not the hub token")
	}
	if !cookie.HttpOnly || cookie.Secure || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie attributes over plain http: HttpOnly=%v Secure=%v SameSite=%v", cookie.HttpOnly, cookie.Secure, cookie.SameSite)
	}
	if status, _ := browserGet(t, client, report.Running.LocalURL+"/api/debug/subscriptions", nil); status != http.StatusOK {
		t.Fatalf("signed-in browser: status %d, want 200", status)
	}
	openBrowserSocket(t, report.Running.LocalURL, cookie)
	stop()

	report, stop = startPublicationHub(t, path, state, io.Discard)
	if status, _ := browserGet(t, client, report.Running.LocalURL+"/api/debug/subscriptions", nil); status != http.StatusOK {
		t.Fatalf("signed-in browser after a hub restart: status %d, want 200", status)
	}
	openBrowserSocket(t, report.Running.LocalURL, cookie)

	// The secret authorizes a browser. Nothing under the state root may hold it.
	checkFile := func(name string) error {
		data, err := os.ReadFile(name)
		if err == nil && bytes.Contains(data, []byte(cookie.Value)) {
			t.Errorf("%s holds the browser's secret", name)
		}
		return err
	}
	// The hub withdraws its endpoint record when it stops.
	if err := checkFile(filepath.Join(state, "hub-endpoint.json")); err != nil {
		t.Fatal(err)
	}
	// SQLite moves a write-ahead log into its database and removes the log, so
	// only a stopped hub's files hold still and hold everything it kept.
	stop()
	err = filepath.WalkDir(state, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		return checkFile(name)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestBrowserHoldingTheHubTokenIsUpgradedInPlace(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: noRedirect}
	report, stop := startPublicationHub(t, path, state, io.Discard)
	name := signInBrowser(t, client, report.Running.LocalURL).Name
	legacy := &http.Cookie{Name: name, Value: publicationToken}

	// Several restored tabs present the old cookie at once.
	const tabs = 8
	upgraded := make([]*http.Cookie, tabs)
	var wg sync.WaitGroup
	for i := range tabs {
		wg.Go(func() {
			status, set := browserGet(t, client, report.Running.LocalURL+"/api/debug/subscriptions", legacy)
			if status != http.StatusOK || set == nil {
				t.Errorf("tab %d: status %d, cookie set %v", i, status, set != nil)
				return
			}
			upgraded[i] = set
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	for i, set := range upgraded {
		if set.Name != name || set.Value == publicationToken || set.Value != upgraded[0].Value {
			t.Fatalf("tab %d was not moved to the browser's one secret", i)
		}
	}
	if set := openBrowserSocket(t, report.Running.LocalURL, legacy); set == nil || set.Value == publicationToken {
		t.Fatal("a tab that only reconnects its socket was not upgraded")
	}
	stop()

	report, stop = startPublicationHub(t, path, state, io.Discard)
	defer stop()
	if status, _ := browserGet(t, client, report.Running.LocalURL+"/api/debug/subscriptions", upgraded[0]); status != http.StatusOK {
		t.Fatalf("upgraded browser after a hub restart: status %d, want 200", status)
	}
}
