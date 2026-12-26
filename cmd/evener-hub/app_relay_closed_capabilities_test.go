package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

type relayedCloseFrameCase struct {
	name     string
	thread   appwire.Thread
	params   func(t *testing.T, thread appwire.Thread) json.RawMessage
	announce bool
	verify   func(t *testing.T, params json.RawMessage)
}

func TestRelayedCloseFrameCapabilities(t *testing.T) {
	for _, tc := range []relayedCloseFrameCase{
		{
			name: "ended thread",
			thread: appwire.Thread{
				ID: "thread-closed", SessionID: "thread-closed", Source: "local",
				Evener: appwire.EvenerThread{Ref: "local:thread-closed"},
			},
			announce: true,
			params: func(t *testing.T, thread appwire.Thread) json.RawMessage {
				return testRawJSON(t, appwire.ThreadStatusChangedParams{
					ThreadID: thread.ID,
					Ref:      thread.Evener.Ref,
					Status:   appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
				})
			},
			verify: func(t *testing.T, raw json.RawMessage) {
				var params appwire.ThreadStatusChangedParams
				if err := json.Unmarshal(raw, &params); err != nil {
					t.Fatalf("unmarshal relayed close frame: %v", err)
				}
				if params.Status.Type != appwire.ThreadStatusClosed {
					t.Fatalf("relayed status = %q, want %q", params.Status.Type, appwire.ThreadStatusClosed)
				}
				if params.Capabilities == nil {
					t.Fatalf("relayed close frame carried no capabilities; the client keeps the mid-turn set the departing daemon left behind")
				}
				if want := pastThreadCapabilities(); *params.Capabilities != want {
					t.Fatalf("relayed close capabilities = %+v, want %+v", *params.Capabilities, want)
				}
			},
		},
		{
			name: "stopped persisted descendant",
			thread: appwire.Thread{
				ID: "subagent-closed", SessionID: "subagent-closed", Source: "local",
				Evener: appwire.EvenerThread{Ref: "local:subagent-closed", Kind: "subagent"},
			},
			params: func(t *testing.T, thread appwire.Thread) json.RawMessage {
				return testRawJSON(t, map[string]any{
					"threadId":        thread.ID,
					"ref":             thread.Evener.Ref,
					"status":          appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
					"descendant_note": "preserve",
				})
			},
			verify: func(t *testing.T, raw json.RawMessage) {
				var params struct {
					Capabilities   appwire.ThreadCapabilities `json:"capabilities"`
					DescendantNote string                     `json:"descendant_note"`
				}
				if err := json.Unmarshal(raw, &params); err != nil {
					t.Fatalf("unmarshal relayed descendant close frame: %v", err)
				}
				if !params.Capabilities.ForkFromTurn {
					t.Fatalf("stopped persisted descendant close capabilities omit fork: %+v", params.Capabilities)
				}
				if !params.Capabilities.Send || !params.Capabilities.Compact || params.DescendantNote != "preserve" {
					t.Fatalf("descendant close capabilities or unknown field changed: capabilities=%+v note=%q", params.Capabilities, params.DescendantNote)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deliveries := make(chan appsource.RelayDelivery, 1)
			acknowledged := make(chan struct{})
			handoff := &recordingRelayHandoff{
				committed: make(chan struct{}),
				aborted:   make(chan struct{}),
				onCommit: func() {
					ack := func() {}
					if tc.announce {
						ack = func() { close(acknowledged) }
					}
					deliveries <- appsource.RelayDelivery{
						Notification: appwire.Notification{
							Method: appwire.NotifyThreadStatusChanged,
							Params: tc.params(t, tc.thread),
						},
						Acknowledge: ack,
					}
				},
			}
			client := relayedNotificationClient(t, tc.thread, deliveries, handoff)
			notification := <-client.Notifications()
			if tc.announce {
				<-acknowledged
				if notification.Method != appwire.NotifyThreadStatusChanged {
					t.Fatalf("notification method = %q, want %q", notification.Method, appwire.NotifyThreadStatusChanged)
				}
			}
			tc.verify(t, notification.Params)
		})
	}
}

func TestRelayedCloseFrameRechecksRecoveryLocksAfterSubscription(t *testing.T) {
	thread := appwire.Thread{ID: "recovering", SessionID: "recovering", Source: "local", Evener: appwire.EvenerThread{Ref: "local:recovering"}}
	deliveries := make(chan appsource.RelayDelivery, 1)
	handoff := &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})}
	locks := hubcore.NewResumeLocks()
	client := relayedNotificationClient(t, thread, deliveries, handoff, func(cfg *hubcore.WebConfig) { cfg.ResumeLocks = locks })
	// The subscription has captured an idle snapshot before recovery begins.
	beginForceStopRecoveryForTest(t, locks, []string{"recovering"}, "recovering").Finish(false)
	deliveries <- appsource.RelayDelivery{Notification: appwire.Notification{
		Method: appwire.NotifyThreadStatusChanged,
		Params: testRawJSON(t, appwire.ThreadStatusChangedParams{ThreadID: thread.ID, Ref: thread.Evener.Ref, Status: appwire.ThreadStatus{Type: appwire.ThreadStatusClosed}}),
	}, Acknowledge: func() {}}
	select {
	case notification := <-client.Notifications():
		var params appwire.ThreadStatusChangedParams
		if err := json.Unmarshal(notification.Params, &params); err != nil {
			t.Fatal(err)
		}
		if params.Capabilities == nil || params.Capabilities.ForkFromTurn {
			t.Fatalf("recovery lock re-enabled fork: %+v", params.Capabilities)
		}
	case <-t.Context().Done():
		t.Fatal("no close notification after recovery began")
	}
}

// The invariant, stated: what the close frame pushes is what the very next read
// returns. A reload is what used to heal a session that ended mid-turn, and it
// healed it by asking the hub — so the pushed set has to BE the hub's answer,
// not a second opinion that drifts away from it.
func TestClosedThreadCapabilitiesMatchTheReadThatWouldAnswerTheReload(t *testing.T) {
	entry := pastEntryWithMeta(t, schema.SessionMeta{Model: "claude-opus-4-5"})
	read := requirePastEntryThread(t, hubcore.WebConfig{StateDir: entry.StateDir}, entry, false)

	if got := pastThreadCapabilities(); got != read.Evener.Capabilities {
		t.Fatalf("close-frame capabilities = %+v, want the read's %+v", got, read.Evener.Capabilities)
	}
	if !read.Evener.Capabilities.Send {
		t.Fatalf("a cold thread's read advertises send=false; the composer this fix restores would have nothing to send with")
	}
}

// Every other status is the daemon's own to describe, and it already does. The
// hub rewriting that set wholesale would be the same wedge in the other
// direction: a live daemon's set replaced by the set for a thread that is not
// running. So on any status but close the daemon's own capability set is kept,
// and the hub only answers the fields the daemon cannot know (forkFromTurn,
// pageBefore, voiceArm) — it does not substitute pastThreadCapabilities.
func TestRelayedStatusFramesOtherThanCloseAreLeftToTheDaemon(t *testing.T) {
	daemonSet := appwire.ThreadCapabilities{Send: true, Compact: true, Interrupt: true}
	original := appwire.Notification{
		Method: appwire.NotifyThreadStatusChanged,
		Params: testRawJSON(t, appwire.ThreadStatusChangedParams{
			ThreadID:     "thread-idle",
			Ref:          "local:thread-idle",
			Status:       appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Capabilities: &daemonSet,
		}),
	}

	got := stampStatusCapabilities(original, relayCapabilityAnswers{forkFromTurn: true})

	var params appwire.ThreadStatusChangedParams
	if err := json.Unmarshal(got.Params, &params); err != nil {
		t.Fatalf("unmarshal stamped idle frame: %v", err)
	}
	if params.Capabilities == nil {
		t.Fatalf("stamped idle frame lost the daemon's set: %s", got.Params)
	}
	// The daemon's own answers survive...
	if !params.Capabilities.Send || !params.Capabilities.Compact || !params.Capabilities.Interrupt {
		t.Fatalf("stamped idle capabilities = %+v, want the daemon's send/compact/interrupt", *params.Capabilities)
	}
	// ...and the close-only set is not substituted for them.
	if params.Capabilities.Queue || params.Capabilities.Shutdown || params.Capabilities.SkillInput {
		t.Fatalf("idle frame received the closed-thread set: %+v", *params.Capabilities)
	}
	// The fields this hub owns are answered on any status, which is what keeps
	// the composer's fork action from vanishing at the first status change.
	if !params.Capabilities.ForkFromTurn {
		t.Fatalf("idle frame lost the hub's fork answer: %+v", *params.Capabilities)
	}
}

// The stamp reaches into one field of one method. Anything else on the local
// relay's stream — every item, every turn — passes through byte for byte.
func TestNonStatusNotificationsPassTheCloseStampUntouched(t *testing.T) {
	original := appwire.Notification{
		Method: appwire.NotifyHistoryUpdated,
		Params: testRawJSON(t, map[string]any{
			"threadId": "thread-turn",
			"ref":      "local:thread-turn",
			// Only the method tells this frame from a close the hub would stamp.
			"status": appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
			"turns":  []appwire.Turn{{ID: "turn_5", Status: appwire.TurnStatusCompleted}},
		}),
	}

	got := stampStatusCapabilities(original, relayCapabilityAnswers{forkFromTurn: true})

	if string(got.Params) != string(original.Params) {
		t.Fatalf("history/updated was rewritten to %s, want it untouched (%s)", got.Params, original.Params)
	}
}

// A status frame whose params are absent or cannot be decoded as one JSON
// object is forwarded exactly as the daemon sent it: the hub stamps only what
// it can read, and never rewrites or fabricates a payload. The close frame with
// trailing bytes starts as a valid one, so a decoder that stops after the first
// value would stamp it.
func TestMalformedStatusFramesPassTheCapabilityStampUntouched(t *testing.T) {
	tests := []struct {
		name   string
		params []byte
	}{
		{name: "nil params", params: nil},
		{name: "not json", params: []byte(`{invalid json`)},
		{name: "close frame with trailing bytes", params: []byte(`{"threadId":"t1","ref":"local:t1","status":{"type":"closed"}} trailing`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			original := appwire.Notification{Method: appwire.NotifyThreadStatusChanged, Params: tt.params}

			got := stampStatusCapabilities(original, relayCapabilityAnswers{forkFromTurn: true, pageBefore: true, voiceArm: true})

			if got.Method != original.Method || !bytes.Equal(got.Params, original.Params) {
				t.Fatalf("stamped frame = %s %q, want it untouched (%q)", got.Method, got.Params, original.Params)
			}
		})
	}
}

// A close frame carrying fields this hub does not know about keeps them: the
// stamp adds one key, it does not re-mint the payload from the fields it
// happens to understand (the shape enrichOutputImageNotification uses on the
// same stream, for the same forward-compatibility reason).
func TestCloseStampPreservesFieldsItDoesNotUnderstand(t *testing.T) {
	original := appwire.Notification{
		Method: appwire.NotifyThreadStatusChanged,
		Params: testRawJSON(t, map[string]any{
			"threadId":       "thread-closed",
			"ref":            "local:thread-closed",
			"status":         appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
			"somethingNewer": "keep me",
		}),
	}

	got := stampStatusCapabilities(original, relayCapabilityAnswers{forkFromTurn: true})

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(got.Params, &fields); err != nil {
		t.Fatalf("unmarshal stamped close frame: %v", err)
	}
	if string(fields["somethingNewer"]) != `"keep me"` {
		t.Fatalf("unknown field after stamp = %s, want %q", fields["somethingNewer"], "keep me")
	}
	if len(fields["capabilities"]) == 0 {
		t.Fatalf("stamped close frame carried no capabilities: %s", got.Params)
	}
}

func TestHubRelayRelayKeyImageMetadata(t *testing.T) {
	const (
		rootRef    = "local:image-root"
		childRef   = "local:image-child"
		missingRef = "local:image-missing"
	)
	rootDir := t.TempDir()
	childDir := t.TempDir()
	imageBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}
	for path, contents := range map[string][]byte{
		filepath.Join(rootDir, "root.png"):                    imageBytes,
		filepath.Join(rootDir, "borrowed-only-from-root.png"): imageBytes,
		filepath.Join(childDir, "child.png"):                  imageBytes,
	} {
		if err := os.WriteFile(path, contents, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	pool := &aliasRelayPool{}
	source := &aliasRelaySource{
		pool: pool,
		canonicalRefs: map[string]appwire.Ref{
			"image-root":    {SourceID: "local", ThreadID: "image-root"},
			"image-child":   {SourceID: "local", ThreadID: "image-root"},
			"image-missing": {SourceID: "local", ThreadID: "image-root"},
		},
		threads: map[string]appwire.Thread{
			"image-root": {
				ID: "image-root", SessionID: "root-session", Source: "local", CWD: rootDir,
				Evener: appwire.EvenerThread{Ref: rootRef},
			},
			"image-child": {
				ID: "image-child", SessionID: "child-session", Source: "local", CWD: childDir,
				Evener: appwire.EvenerThread{Ref: childRef},
			},
			"image-missing": {
				ID: "image-missing", Source: "local",
				Evener: appwire.EvenerThread{Ref: missingRef},
			},
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{
		StateDir: t.TempDir(),
	}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPC(t, hub)
	defer client.Close()
	mustInitializeHubClient(t, client)
	for _, ref := range []string{rootRef, childRef, missingRef} {
		if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
			t.Fatalf("subscribe client to %s: %v", ref, err)
		}
	}
	awaitLiveHubSubscriptions(t, appServer, 3)

	tests := []struct {
		name       string
		ref        string
		threadID   string
		itemID     string
		callID     string
		path       string
		wantImages []appwire.OutputImage
	}{
		{name: "root uses root metadata", ref: rootRef, threadID: "image-root", itemID: "root-item", callID: "root-call", path: "root.png", wantImages: []appwire.OutputImage{{Source: "written-file", Path: "root.png"}}},
		{name: "child uses child metadata", ref: childRef, threadID: "image-child", itemID: "child-item", callID: "child-call", path: "child.png", wantImages: []appwire.OutputImage{{Source: "written-file", Path: "child.png"}}},
		{name: "missing metadata does not borrow root", ref: missingRef, threadID: "image-missing", itemID: "missing-item", callID: "missing-call", path: "borrowed-only-from-root.png"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool.emit(t, overlayToolNotification(map[string]any{"ref": tc.ref, "threadId": tc.threadID}, appwire.ThreadItem{
				Type: "commandExecution", ID: tc.itemID, ToolName: "write_file", CallID: tc.callID,
				ArgumentsJSON: `{"file_path":"` + tc.path + `"}`, Status: appwire.TurnStatusInProgress,
			}))
			pool.emit(t, overlayToolNotification(map[string]any{"ref": tc.ref, "threadId": tc.threadID}, appwire.ThreadItem{
				Type: "commandExecution", ID: tc.itemID, ToolName: "write_file", CallID: tc.callID,
				Output: "wrote", Status: appwire.TurnStatusCompleted,
			}))
			appServer.BroadcastAll("test/alias-barrier", map[string]any{})
			items := aliasCompletedItemsUntilBarrier(t, client, tc.itemID)
			if len(items) != 1 {
				t.Fatalf("completed item broadcasts = %d, want exactly one", len(items))
			}
			got := items[0].OutputImages
			if len(got) != len(tc.wantImages) {
				t.Fatalf("OutputImages = %+v, want %+v", got, tc.wantImages)
			}
			for i := range got {
				if got[i].Source != tc.wantImages[i].Source || got[i].Path != tc.wantImages[i].Path {
					t.Fatalf("OutputImages = %+v, want %+v", got, tc.wantImages)
				}
			}
		})
	}
}

// relayedNotificationClient stands up the hub in front of a scripted local
// relay session and subscribes to it, so a test can assert on the notification
// a browser really receives rather than on the daemon's own bytes.
func relayedNotificationClient(
	t *testing.T,
	thread appwire.Thread,
	deliveries chan appsource.RelayDelivery,
	handoff *recordingRelayHandoff,
	configure ...func(*hubcore.WebConfig),
) *appwire.Client {
	t.Helper()
	source := &relaySessionTestSource{
		thread: thread,
		lease: &scriptedRelaySessionLease{
			readResult: appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: thread},
				Handoff:  handoff,
			},
			deliveries: deliveries,
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{
		StateDir: t.TempDir(),
	})
	for _, configureConfig := range configure {
		configureConfig(&cfg)
	}
	appServer := newHubAppServer(cfg, sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref:       thread.Evener.Ref,
		Subscribe: true,
	}); err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	return client
}

// A daemon stamps every status frame with the action set that goes with the
// status it announces — except its own close, which it cannot describe: what a
// thread can still be asked to do once its daemon is gone is the hub's answer,
// not the corpse's (server/appwire_status_stamps.go's stampCapabilitiesOnStatusChange
// and kata 06t8). This is the hub giving that answer on the way past.
func TestRelayedCloseFrameCarriesTheHubsCapabilitiesForTheEndedThread(t *testing.T) {
	thread := appwire.Thread{
		ID:        "thread-closed",
		SessionID: "thread-closed",
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: "local:thread-closed"},
	}
	deliveries := make(chan appsource.RelayDelivery, 1)
	acknowledged := make(chan struct{})
	handoff := &recordingRelayHandoff{
		committed: make(chan struct{}),
		aborted:   make(chan struct{}),
		onCommit: func() {
			deliveries <- appsource.RelayDelivery{
				Notification: appwire.Notification{
					Method: appwire.NotifyThreadStatusChanged,
					// Verbatim what a closing daemon sends: a status and nothing else.
					Params: testRawJSON(t, appwire.ThreadStatusChangedParams{
						ThreadID: thread.ID,
						Ref:      thread.Evener.Ref,
						Status:   appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
					}),
				},
				Acknowledge: func() { close(acknowledged) },
			}
		},
	}
	client := relayedNotificationClient(t, thread, deliveries, handoff)

	notification := <-client.Notifications()
	<-acknowledged

	if notification.Method != appwire.NotifyThreadStatusChanged {
		t.Fatalf("notification method = %q, want %q", notification.Method, appwire.NotifyThreadStatusChanged)
	}
	var params appwire.ThreadStatusChangedParams
	if err := json.Unmarshal(notification.Params, &params); err != nil {
		t.Fatalf("unmarshal relayed close frame: %v", err)
	}
	if params.Status.Type != appwire.ThreadStatusClosed {
		t.Fatalf("relayed status = %q, want %q", params.Status.Type, appwire.ThreadStatusClosed)
	}
	if params.Capabilities == nil {
		t.Fatalf("relayed close frame carried no capabilities; the client keeps the mid-turn set the departing daemon left behind")
	}
	want := pastThreadCapabilities()
	if *params.Capabilities != want {
		t.Fatalf("relayed close capabilities = %+v, want %+v", *params.Capabilities, want)
	}
}

func TestRelayedCloseFrameOffersForkForAStoppedPersistedDescendant(t *testing.T) {
	thread := appwire.Thread{
		ID:        "subagent-closed",
		SessionID: "subagent-closed",
		Source:    "local",
		Evener: appwire.EvenerThread{
			Ref:  "local:subagent-closed",
			Kind: "subagent",
		},
	}
	deliveries := make(chan appsource.RelayDelivery, 1)
	handoff := &recordingRelayHandoff{
		committed: make(chan struct{}),
		aborted:   make(chan struct{}),
		onCommit: func() {
			deliveries <- appsource.RelayDelivery{
				Notification: appwire.Notification{
					Method: appwire.NotifyThreadStatusChanged,
					Params: testRawJSON(t, map[string]any{
						"threadId":        thread.ID,
						"ref":             thread.Evener.Ref,
						"status":          appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
						"descendant_note": "preserve",
					}),
				},
				Acknowledge: func() {},
			}
		},
	}
	client := relayedNotificationClient(t, thread, deliveries, handoff)
	notification := <-client.Notifications()

	var params struct {
		Capabilities   appwire.ThreadCapabilities `json:"capabilities"`
		DescendantNote string                     `json:"descendant_note"`
	}
	if err := json.Unmarshal(notification.Params, &params); err != nil {
		t.Fatalf("unmarshal relayed descendant close frame: %v", err)
	}
	if !params.Capabilities.ForkFromTurn {
		t.Fatalf("stopped persisted descendant close capabilities omit fork: %+v", params.Capabilities)
	}
	if !params.Capabilities.Send || !params.Capabilities.Compact || params.DescendantNote != "preserve" {
		t.Fatalf("descendant close capabilities or unknown field changed: capabilities=%+v note=%q", params.Capabilities, params.DescendantNote)
	}
}
