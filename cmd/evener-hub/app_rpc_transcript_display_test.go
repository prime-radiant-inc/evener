package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func TestHubRPCTranscriptDisplayGetReturnsCanonicalShippedDefaults(t *testing.T) {
	hub := newHubRPCTestServer(t, hubcore.WebConfig{HubStateRoot: t.TempDir()})
	defer hub.Close()

	client := dialHubRPC(t, hub)
	defer client.Close()
	init, err := client.Initialize(context.Background(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion})
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if !init.Features.TranscriptDisplaySettings {
		t.Fatalf("transcript display capability is false: %+v", init.Features)
	}

	var got appwire.TranscriptDisplayDefaults
	if err := client.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayGet, appwire.EmptyParams{}, &got); err != nil {
		t.Fatalf("GET: %v", err)
	}
	if want := appwire.TranscriptDisplayShippedDefaults(); !equalTranscriptDisplayDefaults(got, want) {
		t.Fatalf("GET defaults = %#v, want %#v", got, want)
	}
}

func TestHubRPCTranscriptDisplayPatchBroadcastsCanonicalValue(t *testing.T) {
	store, err := hubcore.NewTranscriptDisplayStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hub := newHubRPCTestServer(t, hubcore.WebConfig{TranscriptDisplayStore: store})
	defer hub.Close()

	clientA := dialHubRPC(t, hub)
	defer clientA.Close()
	clientB := dialHubRPC(t, hub)
	defer clientB.Close()
	for _, client := range []*appwire.Client{clientA, clientB} {
		mustInitializeHubClient(t, client)
	}

	config := appwire.TranscriptDisplayShippedDefaults().Desktop.Config
	config.Content.Level = appwire.TranscriptLevelActivity
	var result appwire.TranscriptDisplayDefaultsPatchResponse
	if err := clientA.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayPatch,
		appwire.TranscriptDisplayDefaultsPatchParams{
			Layout:           appwire.TranscriptViewportDesktop,
			ExpectedRevision: 0,
			Config:           config,
		}, &result); err != nil {
		t.Fatal(err)
	}
	if result.Layout != appwire.TranscriptViewportDesktop || result.Revision != 1 || result.Config != config {
		t.Fatalf("PATCH result = %#v, want desktop revision 1 and canonical config", result)
	}
	for _, client := range []*appwire.Client{clientA, clientB} {
		notification := receiveNotification[appwire.TranscriptDisplayChangedParams](t, client, appwire.NotifyEvenerSettingsTranscriptDisplayChanged, "transcript display")
		if notification.Layout != result.Layout || notification.Revision != result.Revision || notification.Config != result.Config {
			t.Fatalf("notification = %#v, result = %#v", notification, result)
		}
	}
}

// A write broadcasts exactly once: the store's OnCommitted port is the only
// path, so the handler's former manual broadcast cannot double it, and a
// direct store write that never passes through the handler still reaches
// every client.
func TestHubRPCTranscriptDisplayPatchBroadcastsExactlyOnce(t *testing.T) {
	store, err := hubcore.NewTranscriptDisplayStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hub, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{TranscriptDisplayStore: store})
	defer hub.Close()

	clientA := dialHubRPC(t, hub)
	defer clientA.Close()
	clientB := dialHubRPC(t, hub)
	defer clientB.Close()
	for _, client := range []*appwire.Client{clientA, clientB} {
		mustInitializeHubClient(t, client)
	}

	config := appwire.TranscriptDisplayShippedDefaults().Desktop.Config
	config.Content.Level = appwire.TranscriptLevelActivity
	var result appwire.TranscriptDisplayDefaultsPatchResponse
	if err := clientA.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayPatch,
		appwire.TranscriptDisplayDefaultsPatchParams{
			Layout:           appwire.TranscriptViewportDesktop,
			ExpectedRevision: 0,
			Config:           config,
		}, &result); err != nil {
		t.Fatal(err)
	}
	if result.Layout != appwire.TranscriptViewportDesktop || result.Revision != 1 || result.Config != config {
		t.Fatalf("PATCH result = %#v, want desktop revision 1 and canonical config", result)
	}
	for _, client := range []*appwire.Client{clientA, clientB} {
		notification := receiveNotification[appwire.TranscriptDisplayChangedParams](t, client, appwire.NotifyEvenerSettingsTranscriptDisplayChanged, "transcript display")
		if notification.Layout != result.Layout || notification.Revision != result.Revision || notification.Config != result.Config {
			t.Fatalf("notification = %#v, result = %#v", notification, result)
		}
	}
	requireNothingDelivered(t, web.appRPC, clientA, clientB)

	directConfig := config
	directConfig.Content.Level = appwire.TranscriptLevelFull
	if _, err := store.Patch(appwire.TranscriptDisplayDefaultsPatchParams{
		Layout:           appwire.TranscriptViewportDesktop,
		ExpectedRevision: 1,
		Config:           directConfig,
	}); err != nil {
		t.Fatal(err)
	}
	for _, client := range []*appwire.Client{clientA, clientB} {
		notification := receiveNotification[appwire.TranscriptDisplayChangedParams](t, client, appwire.NotifyEvenerSettingsTranscriptDisplayChanged, "transcript display")
		if notification.Layout != appwire.TranscriptViewportDesktop || notification.Revision != 2 || notification.Config != directConfig {
			t.Fatalf("direct-write notification = %#v, want desktop revision 2", notification)
		}
	}
	requireNothingDelivered(t, web.appRPC, clientA, clientB)
}

func TestHubRPCTranscriptDisplayPatchPostApplyErrorStillBroadcasts(t *testing.T) {
	// A durable failure AFTER the rename means the patch applied: the store
	// published the new revision, and the error the patching client gets back
	// must not leave every OTHER client stale. The hub therefore broadcasts
	// the applied layout before surfacing the failure (mirrors
	// TestHubRPCKeybindingsPatchPostRenameErrorStillBroadcasts).
	wantFailure := errors.New("after rename failed")
	store, err := hubcore.NewTranscriptDisplayStoreForTest(t.TempDir(), func() error { return wantFailure })
	if err != nil {
		t.Fatal(err)
	}
	hub := newHubRPCTestServer(t, hubcore.WebConfig{TranscriptDisplayStore: store})
	defer hub.Close()

	clientA := dialHubRPC(t, hub)
	defer clientA.Close()
	clientB := dialHubRPC(t, hub)
	defer clientB.Close()
	for _, client := range []*appwire.Client{clientA, clientB} {
		mustInitializeHubClient(t, client)
	}

	config := appwire.TranscriptDisplayShippedDefaults().Desktop.Config
	config.Content.Level = appwire.TranscriptLevelActivity
	var result appwire.TranscriptDisplayDefaultsPatchResponse
	err = clientA.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayPatch,
		appwire.TranscriptDisplayDefaultsPatchParams{
			Layout:           appwire.TranscriptViewportDesktop,
			ExpectedRevision: 0,
			Config:           config,
		}, &result)
	if err == nil {
		t.Fatal("PATCH with a post-apply fault returned no error")
	}
	// The error must carry the APPLIED canonical value so the requesting
	// client reconciles from it rather than treating its write as rejected.
	wire := requireWireError(t, err, appwire.CodeInternalError)
	dataJSON, merr := json.Marshal(wire.Data)
	if merr != nil {
		t.Fatal(merr)
	}
	var data appwire.TranscriptDisplayPostApplyData
	if err := json.Unmarshal(dataJSON, &data); err != nil {
		t.Fatalf("decode post-apply error data: %v", err)
	}
	if data.EvenerErrorInfo != appwire.ErrorTranscriptDisplayPostApply {
		t.Fatalf("evenerErrorInfo = %q, want %q", data.EvenerErrorInfo, appwire.ErrorTranscriptDisplayPostApply)
	}
	if data.Layout != appwire.TranscriptViewportDesktop || data.Applied.Revision != 1 || data.Applied.Config != config {
		t.Fatalf("applied = %#v, want desktop revision 1 and the canonical config", data)
	}
	for _, client := range []*appwire.Client{clientA, clientB} {
		notification := receiveNotification[appwire.TranscriptDisplayChangedParams](t, client, appwire.NotifyEvenerSettingsTranscriptDisplayChanged, "transcript display")
		if notification.Layout != appwire.TranscriptViewportDesktop || notification.Revision != 1 || notification.Config != config {
			t.Fatalf("notification = %#v, want desktop revision 1 and the canonical config", notification)
		}
	}
}

func TestHubRPCTranscriptDisplayPatchRawUnknownFieldRejectedWithoutNotification(t *testing.T) {
	hub, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{HubStateRoot: t.TempDir()})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	config := appwire.TranscriptDisplayShippedDefaults().Desktop.Config
	raw, err := json.Marshal(map[string]any{
		"layout":           appwire.TranscriptViewportDesktop,
		"expectedRevision": 0,
		"config":           config,
		"unknown":          true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var result appwire.TranscriptDisplayDefaultsPatchResponse
	err = client.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayPatch, json.RawMessage(raw), &result)
	requireWireError(t, err, appwire.CodeInvalidParams)
	requireNothingDelivered(t, web.appRPC, client)
}

func TestHubRPCTranscriptDisplayPatchFailuresDoNotNotify(t *testing.T) {
	root := t.TempDir()
	store, err := hubcore.NewTranscriptDisplayStore(root)
	if err != nil {
		t.Fatal(err)
	}
	hub, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{TranscriptDisplayStore: store})
	defer hub.Close()
	clientA := dialHubRPC(t, hub)
	defer clientA.Close()
	clientB := dialHubRPC(t, hub)
	defer clientB.Close()
	for _, client := range []*appwire.Client{clientA, clientB} {
		mustInitializeHubClient(t, client)
	}

	defaults := appwire.TranscriptDisplayShippedDefaults()
	var noOp appwire.TranscriptDisplayDefaultsPatchResponse
	if err := clientA.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayPatch,
		appwire.TranscriptDisplayDefaultsPatchParams{
			Layout:           appwire.TranscriptViewportDesktop,
			ExpectedRevision: 0,
			Config:           defaults.Desktop.Config,
		}, &noOp); err != nil {
		t.Fatalf("no-op PATCH: %v", err)
	}
	if noOp.Revision != 0 {
		t.Fatalf("no-op revision = %d, want 0", noOp.Revision)
	}
	requireNothingDelivered(t, web.appRPC, clientA, clientB)

	invalidConfig := defaults.Desktop.Config
	invalidConfig.Version = 99
	invalidRaw, err := json.Marshal(map[string]any{
		"layout":           appwire.TranscriptViewportDesktop,
		"expectedRevision": 0,
		"config":           invalidConfig,
	})
	if err != nil {
		t.Fatal(err)
	}
	var invalidResult appwire.TranscriptDisplayDefaultsPatchResponse
	err = clientA.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayPatch, json.RawMessage(invalidRaw), &invalidResult)
	requireWireError(t, err, appwire.CodeInvalidParams)
	requireNothingDelivered(t, web.appRPC, clientA, clientB)

	changed := defaults.Desktop.Config
	changed.Content.Level = appwire.TranscriptLevelActivity
	var first appwire.TranscriptDisplayDefaultsPatchResponse
	if err := clientA.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayPatch,
		appwire.TranscriptDisplayDefaultsPatchParams{
			Layout:           appwire.TranscriptViewportDesktop,
			ExpectedRevision: 0,
			Config:           changed,
		}, &first); err != nil {
		t.Fatalf("first PATCH: %v", err)
	}
	for _, client := range []*appwire.Client{clientA, clientB} {
		if got := receiveNotification[appwire.TranscriptDisplayChangedParams](t, client, appwire.NotifyEvenerSettingsTranscriptDisplayChanged, "transcript display"); got.Layout != appwire.TranscriptViewportDesktop || got.Revision != 1 || got.Config != changed {
			t.Fatalf("notification = %#v, want desktop revision 1 and the saved config", got)
		}
	}

	var staleResult appwire.TranscriptDisplayDefaultsPatchResponse
	err = clientA.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayPatch,
		appwire.TranscriptDisplayDefaultsPatchParams{
			Layout:           appwire.TranscriptViewportDesktop,
			ExpectedRevision: 0,
			Config:           defaults.Desktop.Config,
		}, &staleResult)
	var conflict appwire.WireError
	if !errors.As(err, &conflict) || conflict.Code != appwire.CodeConflict {
		t.Fatalf("stale PATCH error = %T %v, want conflict", err, err)
	}
	var conflictData appwire.TranscriptDisplayConflictData
	conflictJSON, err := json.Marshal(conflict.Data)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(conflictJSON, &conflictData); err != nil {
		t.Fatalf("decode conflict data: %v", err)
	}
	if conflictData.EvenerErrorInfo != appwire.ErrorConflict || conflictData.Layout != appwire.TranscriptViewportDesktop || conflictData.Current.Revision != 1 || conflictData.Current.Config != changed {
		t.Fatalf("conflict data = %#v, want current desktop revision 1", conflictData)
	}
	requireNothingDelivered(t, web.appRPC, clientA, clientB)

	if err := os.RemoveAll(filepath.Join(root, "transcript-display")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "transcript-display"), []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	failedConfig := changed
	failedConfig.Content.Level = appwire.TranscriptLevelFull
	var failedResult appwire.TranscriptDisplayDefaultsPatchResponse
	err = clientA.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayPatch,
		appwire.TranscriptDisplayDefaultsPatchParams{
			Layout:           appwire.TranscriptViewportDesktop,
			ExpectedRevision: 1,
			Config:           failedConfig,
		}, &failedResult)
	requireWireError(t, err, appwire.CodeInternalError)
	requireNothingDelivered(t, web.appRPC, clientA, clientB)
}

func TestHubRPCTranscriptDisplayPatchPersistsAcrossRestart(t *testing.T) {
	root := t.TempDir()
	hub := newHubRPCTestServer(t, hubcore.WebConfig{HubStateRoot: root})
	client := dialHubRPC(t, hub)
	mustInitializeHubClient(t, client)
	defaults := appwire.TranscriptDisplayShippedDefaults()
	desktop := defaults.Desktop.Config
	desktop.Content.Level = appwire.TranscriptLevelFull
	var desktopResult appwire.TranscriptDisplayDefaultsPatchResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayPatch,
		appwire.TranscriptDisplayDefaultsPatchParams{Layout: appwire.TranscriptViewportDesktop, Config: desktop}, &desktopResult); err != nil {
		t.Fatalf("desktop PATCH: %v", err)
	}
	_ = receiveNotification[appwire.TranscriptDisplayChangedParams](t, client, appwire.NotifyEvenerSettingsTranscriptDisplayChanged, "transcript display")
	mobile := defaults.Mobile.Config
	mobile.Content.Level = appwire.TranscriptLevelChat
	var mobileResult appwire.TranscriptDisplayDefaultsPatchResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayPatch,
		appwire.TranscriptDisplayDefaultsPatchParams{Layout: appwire.TranscriptViewportMobile, Config: mobile}, &mobileResult); err != nil {
		t.Fatalf("mobile PATCH: %v", err)
	}
	_ = receiveNotification[appwire.TranscriptDisplayChangedParams](t, client, appwire.NotifyEvenerSettingsTranscriptDisplayChanged, "transcript display")
	client.Close()
	hub.Close()

	hub = newHubRPCTestServer(t, hubcore.WebConfig{HubStateRoot: root})
	defer hub.Close()
	client = dialHubRPC(t, hub)
	defer client.Close()
	mustInitializeHubClient(t, client)
	var got appwire.TranscriptDisplayDefaults
	if err := client.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayGet, appwire.EmptyParams{}, &got); err != nil {
		t.Fatalf("GET after restart: %v", err)
	}
	if got.Desktop.Revision != 1 || got.Desktop.Config != desktop || got.Mobile.Revision != 1 || got.Mobile.Config != mobile {
		t.Fatalf("GET after restart = %#v, want independent desktop/mobile revisions and configs", got)
	}
}

func TestHubRPCTranscriptDisplayMalformedStateUsesFallbackAndRemainsReadOnly(t *testing.T) {
	root := t.TempDir()
	statePath := filepath.Join(root, "transcript-display", "state.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	malformed := []byte(`{"version":1,"desktop":`)
	if err := os.WriteFile(statePath, malformed, 0o600); err != nil {
		t.Fatal(err)
	}

	hub, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{HubStateRoot: root})
	defer hub.Close()
	if web.cfg.TranscriptDisplayStore == nil || web.transcriptDisplayStoreErr == nil {
		t.Fatalf("malformed startup store=%p loadErr=%v, want non-nil fallback and diagnostic", web.cfg.TranscriptDisplayStore, web.transcriptDisplayStoreErr)
	}
	clientA := dialHubRPC(t, hub)
	defer clientA.Close()
	clientB := dialHubRPC(t, hub)
	defer clientB.Close()
	for _, client := range []*appwire.Client{clientA, clientB} {
		mustInitializeHubClient(t, client)
	}
	var got appwire.TranscriptDisplayDefaults
	if err := clientA.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayGet, appwire.EmptyParams{}, &got); err != nil {
		t.Fatalf("GET malformed state: %v", err)
	}
	if want := appwire.TranscriptDisplayShippedDefaults(); !equalTranscriptDisplayDefaults(got, want) {
		t.Fatalf("GET malformed state = %#v, want fallback %#v", got, want)
	}
	config := got.Desktop.Config
	config.Content.Level = appwire.TranscriptLevelActivity
	var result appwire.TranscriptDisplayDefaultsPatchResponse
	err := clientA.Request(context.Background(), appwire.MethodEvenerSettingsTranscriptDisplayPatch,
		appwire.TranscriptDisplayDefaultsPatchParams{Layout: appwire.TranscriptViewportDesktop, Config: config}, &result)
	requireWireError(t, err, appwire.CodeInternalError)
	requireNothingDelivered(t, web.appRPC, clientA, clientB)
	unchanged, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(unchanged, malformed) {
		t.Fatalf("malformed state was overwritten: %q", unchanged)
	}
}

func receiveTranscriptDisplayChanged(t *testing.T, client *appwire.Client) appwire.TranscriptDisplayChangedParams {
	t.Helper()
	select {
	case notification := <-client.Notifications():
		if notification.Method != appwire.NotifyEvenerSettingsTranscriptDisplayChanged {
			t.Fatalf("notification method = %q, want %q", notification.Method, appwire.NotifyEvenerSettingsTranscriptDisplayChanged)
		}
		var params appwire.TranscriptDisplayChangedParams
		if err := json.Unmarshal(notification.Params, &params); err != nil {
			t.Fatalf("decode notification: %v", err)
		}
		return params
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for transcript display notification")
		return appwire.TranscriptDisplayChangedParams{}
	}
}

func assertTranscriptDisplayWireCode(t *testing.T, err error, code int) {
	t.Helper()
	requireWireError(t, err, code)
}

func equalTranscriptDisplayDefaults(a, b appwire.TranscriptDisplayDefaults) bool {
	return a.Desktop == b.Desktop && a.Mobile == b.Mobile
}
