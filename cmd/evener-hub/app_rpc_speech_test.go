package hub

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
)

func TestSpeechSettings(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("model") != "custom-speech" {
			t.Error("ignored selected model")
		}
		_, _ = io.WriteString(w, `{"text":"ok"}`)
	}))
	defer gateway.Close()
	cfg, credentials := speechTestConfig(t, gateway.URL)
	server := httptest.NewServer(newTestWebServerWithConfig(t, cfg).Handler())
	defer server.Close()
	connect := func(hub *httptest.Server) *appwire.Client {
		client := dialHubRPCWithHeaders(t, hub, http.Header{"Authorization": {"Bearer " + cfg.AuthToken}})
		t.Cleanup(func() { _ = client.Close() })
		mustInitializeHubClient(t, client)
		return client
	}
	read := func(c *appwire.Client) appwire.SpeechSettings {
		t.Helper()
		var overview appwire.SettingsOverviewResponse
		if err := c.Request(t.Context(), appwire.MethodEvenerSettingsOverview, appwire.EmptyParams{}, &overview); err != nil {
			t.Fatal(err)
		}
		if overview.Hub == nil || overview.Hub.Speech == nil {
			t.Fatal("speech settings missing")
		}
		return *overview.Hub.Speech
	}
	writer, observer := connect(server), connect(server)
	if got := read(writer); got != (appwire.SpeechSettings{}) {
		t.Fatal("expected opt-in speech")
	}
	checkSpeechCapability(t, server, cfg.AuthToken, false)
	postSpeech(t, server, []byte{1, 2}, cfg.AuthToken, "application/octet-stream", "", 503)
	var saved appwire.SpeechSettings
	set := func(params any) error {
		saved = appwire.SpeechSettings{}
		return writer.Request(t.Context(), appwire.MethodEvenerSettingsSpeechSet, params, &saved)
	}
	for _, params := range []any{
		map[string]any{"expectedRevision": 0},
		map[string]any{"provider": "", "model": ""},
		appwire.SpeechSettingsSetParams{Provider: "lunaroute"},
		appwire.SpeechSettingsSetParams{Provider: "LUNAROUTE", Model: "custom-speech"},
		appwire.SpeechSettingsSetParams{Provider: "lunaroute", Model: "custom-*"},
		appwire.SpeechSettingsSetParams{Provider: "unknown", Model: "custom-speech"},
		appwire.SpeechSettingsSetParams{Provider: "lunaroute", Model: " custom-speech"},
	} {
		requireWireError(t, set(params), appwire.CodeInvalidParams)
	}
	want := appwire.SpeechSettings{Revision: 1, Provider: "lunaroute", Model: "custom-speech", WireModel: "custom-speech", Available: true}
	if err := set(appwire.SpeechSettingsSetParams{Provider: want.Provider, Model: want.Model}); err != nil {
		t.Fatal(err)
	}
	if saved != want {
		t.Fatalf("saved speech %+v", saved)
	}
	select {
	case n := <-observer.Notifications():
		var changed appwire.SpeechSettings
		if n.Method != appwire.NotifyEvenerSettingsSpeechChanged || json.Unmarshal(n.Params, &changed) != nil || changed != want {
			t.Error("missing canonical update")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no speech notification")
	}
	requireWireError(t, set(appwire.SpeechSettingsSetParams{}), appwire.CodeConflict)
	checkSpeechCapability(t, server, cfg.AuthToken, true)
	postSpeech(t, server, []byte{1, 2}, cfg.AuthToken, "application/octet-stream", "", 200)
	restarted := httptest.NewServer(newTestWebServerWithConfig(t, cfg).Handler())
	defer restarted.Close()
	writer = connect(restarted)
	if read(writer) != want {
		t.Error("lost selection after restart")
	}
	if err := credentials.Clear("lunaroute"); err != nil {
		t.Fatal(err)
	}
	unavailable := read(writer)
	if unavailable.Available || unavailable.Provider != want.Provider || unavailable.Model != want.Model || unavailable.Revision != want.Revision {
		t.Fatalf("lost saved choice during outage: %+v", unavailable)
	}
	if err := set(appwire.SpeechSettingsSetParams{ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	if saved != (appwire.SpeechSettings{Revision: 2}) {
		t.Errorf("failed to turn off speech: %+v", saved)
	}
	checkSpeechCapability(t, restarted, cfg.AuthToken, false)
}
