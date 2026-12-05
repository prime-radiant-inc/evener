package hub

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
)

func TestHTMLDebugDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &WebServer{htmlDebug: newHTMLDebugBroker()}
		session := identifier.MustNewSessionID()
		client := "0123456789abcdef"
		post := func(session, action, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest("POST", "/", strings.NewReader(body))
			r.SetPathValue("session", session)
			r.SetPathValue("action", action)
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.handleHTMLDebug(w, r)
			return w
		}
		req := appwire.HTMLDebugRequest{CallID: "call", Javascript: "return 1", SnapshotRef: "html:" + strings.Repeat("a", 64), Viewport: appwire.HTMLDebugViewport{Width: 390, Height: 844}, DeadlineMS: time.Now().Add(time.Second).UnixMilli()}
		if got := s.htmlDebug.run(t.Context(), session, "instance", req); got.Reason != "browser_unavailable" {
			t.Fatal(got)
		}
		attached := make(chan *httptest.ResponseRecorder, 1)
		go func() { attached <- post("local:"+session, "claim", `{"clientId":"`+client+`"}`) }()
		synctest.Wait()
		result := make(chan appwire.HTMLDebugResult, 1)
		entry := rendezvous.Entry{SourceID: "local", SessionID: session, ThreadID: session, InstanceID: "instance", WorkspaceRef: "local:" + session}
		local := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
			return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: session}}
		}, nil)
		bound := boundSessionOperations{owner: &sessionOperations{htmlDebug: s.htmlDebug}, local: local, binding: appwire.SessionBinding{Ref: "local:" + session, InstanceID: "retired"}}
		if _, err := bound.Invoke(t.Context(), appwire.SessionOperationRequest{HTMLDebug: &req}); err == nil {
			t.Fatal("accepted retired binding")
		}
		bound.binding.InstanceID = "instance"
		go func() {
			r, err := bound.Invoke(t.Context(), appwire.SessionOperationRequest{HTMLDebug: &req})
			if err != nil || r.HTMLDebug == nil {
				t.Errorf("bound dispatch: %v", err)
				result <- appwire.HTMLDebugResult{}
				return
			}
			result <- *r.HTMLDebug
		}()
		w := <-attached
		var claim htmlDebugClaim
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &claim) != nil || claim.Javascript != req.Javascript || claim.SnapshotRef != req.SnapshotRef || claim.Viewport != req.Viewport || claim.DeadlineMS != req.DeadlineMS || claim.RunID == "" || claim.ClaimToken == "" {
			t.Fatal(w.Code, claim)
		}
		done := func(session, client, token string) int {
			body, _ := json.Marshal(map[string]any{"runId": claim.RunID, "clientId": client, "claimToken": token, "ok": true, "value": map[string]int{"before": 0, "after": 1}})
			return post(session, "result", string(body)).Code
		}
		if done(identifier.MustNewSessionID(), client, claim.ClaimToken) != 409 || done(session, "another-client", claim.ClaimToken) != 409 || done(session, client, "wrong") != 409 {
			t.Fatal("accepted mismatched claim")
		}
		if done(session, client, claim.ClaimToken) != 204 || done(session, client, claim.ClaimToken) != 409 {
			t.Fatal("claim not settled exactly once")
		}
		got := <-result
		if !got.OK || got.SnapshotRef != req.SnapshotRef || string(got.Value) != `{"after":1,"before":0}` {
			t.Fatal(got)
		}
		if again := s.htmlDebug.run(t.Context(), session, "instance", req); string(again.Value) != string(got.Value) {
			t.Fatal(again)
		}
		req.Javascript = "return 2"
		if again := s.htmlDebug.run(t.Context(), session, "instance", req); again.Reason != "interrupted" {
			t.Fatal(again)
		}
		for _, reason := range []string{"cancelled", "timeout"} {
			ctx, cancel := context.WithCancel(t.Context())
			req.CallID = reason
			req.DeadlineMS = time.Now().Add(time.Second).UnixMilli()
			go func() { attached <- post(session, "claim", `{"clientId":"`+client+`"}`) }()
			synctest.Wait()
			go func() { result <- s.htmlDebug.run(ctx, session, "instance", req) }()
			w = <-attached
			if json.Unmarshal(w.Body.Bytes(), &claim) != nil {
				t.Fatal(w.Code)
			}
			if reason == "cancelled" {
				cancel()
			}
			got := <-result
			cancel()
			if got.Reason != reason || done(session, client, claim.ClaimToken) != 409 {
				t.Fatal(got)
			}
		}
	})
}

func TestHTMLDebugObservationBounds(t *testing.T) {
	ok := false
	events := make([]string, 200)
	for i := range events {
		events[i] = strings.Repeat("<", 1500)
	}
	r, valid := (htmlDebugReport{OK: &ok, Reason: "app_exception", Console: events, Errors: events, Value: json.RawMessage(`null`)}).observation()
	encoded, _ := json.Marshal(r)
	if !valid || r.OK || !r.Truncated || r.Reason != "app_exception" || len(r.Errors) > 50 || len(r.Console) > 100 || len(r.Value) != 0 || len(encoded) > 64<<10 {
		t.Fatal(len(encoded), valid, r.Reason)
	}
	ok = true
	r, valid = (htmlDebugReport{OK: &ok, Value: json.RawMessage(`"` + strings.Repeat("a", 40000) + `"`)}).observation()
	if !valid || r.OK || !r.Truncated || r.Reason != "result_too_large" {
		t.Fatal(r)
	}
}

func TestHTMLDebugEndpointAdmission(t *testing.T) {
	for _, tc := range []struct {
		flag, token, bearer, origin, ref string
		want                             int
	}{
		{"", "secret", "secret", "", "", 404}, {"1", "", "", "", "", 404}, {"1", "secret", "", "", "", 401}, {"1", "secret", "secret", "null", "", 403}, {"1", "secret", "secret", "", "remote:", 404}, {"1", "secret", "secret", "", "", 400},
	} {
		t.Run(tc.flag+tc.ref+tc.origin, func(t *testing.T) {
			t.Setenv("EVENER_HTML_INTERACTIVE", tc.flag)
			s := newTestWebServerWithConfig(t, hubcore.WebConfig{AuthToken: tc.token})
			req := httptest.NewRequest("POST", "/api/html-debug/"+tc.ref+identifier.MustNewSessionID()+"/result", strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("status %d want %d", w.Code, tc.want)
			}
		})
	}
}
