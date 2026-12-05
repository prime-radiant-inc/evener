package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

func TestHTMLDebugRemoteOwnerExchange(t *testing.T) {
	t.Setenv("EVENER_HTML_INTERACTIVE", "1")
	cfg := testWebConfig(t, hubcore.WebConfig{StateDir: t.TempDir(), HubID: "owner", AuthToken: "fixture"})
	srv, owner := newHubRPCTestServerWithWeb(t, cfg)
	defer srv.Close()
	header := http.Header{"Authorization": {"Bearer fixture"}, bridgeOriginHeader: {"1"}}
	client := dialHubRPCWithHeaders(t, srv, header)
	defer client.Close()
	mustInitializeHubClient(t, client)
	session := identifier.MustNewSessionID()
	var wire appwire.HTMLDebugBrowserResponse
	params := appwire.HTMLDebugBrowserParams{SessionID: session, Action: "result", Payload: json.RawMessage(`{}`)}
	assertWireCode(t, client.Request(t.Context(), appwire.MethodEvenerHTMLDebugBrowser, params, &wire), appwire.CodeInvalidRequest)
	if _, err := client.IdentifySessionToolsPeer(t.Context(), appwire.SessionToolsPeerParams{HubID: "controller"}); err != nil {
		t.Fatal(err)
	}
	controller := newTestWebServerWithConfig(t, hubcore.WebConfig{AuthToken: "fixture"})
	controller.sources.Add(appsource.NewRemoteHubSource("owner", nil, func(context.Context, string) (*appwire.Client, error) { return client, nil }))
	post := func(ref, action, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/html-debug/"+ref+"/"+action, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		controller.Handler().ServeHTTP(w, r)
		return w
	}
	const browserID = "browser-0123456789"
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() { response <- post("owner:"+session, "claim", `{"clientId":"`+browserID+`"}`) }()
	// Wait for the remote HTTP→AppWire poll to arrive before scheduling a tool.
	// The broker intentionally does not queue a tool for an absent browser.
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	for {
		owner.htmlDebug.mu.Lock()
		ready := len(owner.htmlDebug.waiters) > 0
		owner.htmlDebug.mu.Unlock()
		if ready {
			break
		}
		select {
		case w := <-response:
			t.Fatalf("early claim status %d", w.Code)
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	task := appwire.HTMLDebugRequest{CallID: "call", SnapshotRef: "html:" + strings.Repeat("a", 64), Javascript: "return 4", Viewport: appwire.HTMLDebugViewport{Width: 320, Height: 480}, DeadlineMS: time.Now().Add(4 * time.Second).UnixMilli()}
	if result := controller.htmlDebug.run(ctx, session, "instance", task); result.Reason != "browser_unavailable" {
		t.Fatal("local broker acquired remote poll")
	}
	settled := make(chan appwire.HTMLDebugResult, 1)
	go func() { settled <- owner.htmlDebug.run(ctx, session, "instance", task) }()
	w := <-response
	var claim appwire.HTMLDebugBrowserClaim
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &claim) != nil || !claim.Valid() || claim.Javascript != task.Javascript || claim.SnapshotRef != task.SnapshotRef {
		t.Fatalf("invalid remote claim status %d", w.Code)
	}
	report, _ := json.Marshal(map[string]any{"clientId": browserID, "runId": claim.RunID, "claimToken": claim.ClaimToken, "ok": true, "value": 4})
	for _, ref := range []string{session, "owner:" + identifier.MustNewSessionID()} {
		if got := post(ref, "result", string(report)).Code; got != 409 {
			t.Fatal(got)
		}
	}
	if got := post("owner:"+session, "result", string(report)).Code; got != 204 {
		t.Fatal(got)
	}
	if got := <-settled; !got.OK || string(got.Value) != "4" || got.SnapshotRef != task.SnapshotRef {
		t.Fatal("owner not settled")
	}
	if got := post("owner:"+session, "result", string(report)).Code; got != 409 {
		t.Fatal(got)
	}
	params.SessionID = "other:" + session
	if err := client.Request(ctx, appwire.MethodEvenerHTMLDebugBrowser, params, &wire); err != nil || wire.Status != 400 {
		t.Fatal("nested route admitted", err)
	}
	params.SessionID = session
	params.Payload = json.RawMessage(`"` + strings.Repeat("a", maxHTMLDebugBrowserPayload) + `"`)
	if err := client.Request(ctx, appwire.MethodEvenerHTMLDebugBrowser, params, &wire); err != nil || wire.Status != 400 {
		t.Fatal("oversize admitted", err)
	}
}

func TestHTMLDebugDisabledRemoteOwner(t *testing.T) {
	t.Setenv("EVENER_HTML_INTERACTIVE", "")
	srv := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{StateDir: t.TempDir(), HubID: "owner", AuthToken: "fixture"}))
	defer srv.Close()
	c := dialHubRPCWithHeaders(t, srv, http.Header{"Authorization": {"Bearer fixture"}, bridgeOriginHeader: {"1"}})
	defer c.Close()
	mustInitializeHubClient(t, c)
	if _, err := c.IdentifySessionToolsPeer(t.Context(), appwire.SessionToolsPeerParams{HubID: "controller"}); err != nil {
		t.Fatal(err)
	}
	err := c.Request(t.Context(), appwire.MethodEvenerHTMLDebugBrowser, appwire.HTMLDebugBrowserParams{SessionID: identifier.MustNewSessionID(), Action: "result", Payload: json.RawMessage(`{}`)}, &appwire.HTMLDebugBrowserResponse{})
	assertWireCode(t, err, appwire.CodeInvalidParams)
}
