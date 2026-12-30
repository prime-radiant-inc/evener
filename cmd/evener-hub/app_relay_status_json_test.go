package hub

import (
	"bytes"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/internal/testwait"
)

// The hub stamps four capability answers onto every relayed status frame it
// forwards for a local thread: the closed-thread set, forkFromTurn, pageBefore
// and voiceArm. Those answers are the frame's wire contract.
//
// The want values below are byte-for-byte what a subscriber receives: every
// stamped frame is re-encoded with sorted keys and compact values, and a frame
// the hub has nothing to add is passed through as the daemon sent it, keeping
// its original spacing.
func TestRelayedStatusFramesCarryTheirCapabilityAnswers(t *testing.T) {
	thread := appwire.Thread{
		ID:        "status-json",
		SessionID: "status-json",
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: "local:status-json"},
	}
	deliveries := make(chan appsource.RelayDelivery, 1)
	acknowledged := make(chan struct{}, 1)
	handoff := &recordingRelayHandoff{
		committed: make(chan struct{}),
		aborted:   make(chan struct{}),
		onCommit:  func() {},
	}
	client := relayedNotificationClient(t, thread, deliveries, handoff)

	tests := []struct {
		name   string
		params string
		want   string
	}{
		{
			name:   "active frame keeps daemon capabilities and unknown fields",
			params: `{"threadId":"status-json","ref":"local:status-json","status":{"type":"active"},"capabilities":{"send":true,"compact":true,"futureAction":true},"somethingNewer":{"a":1}}`,
			want:   `{"capabilities":{"compact":true,"forkFromTurn":true,"futureAction":true,"pageBefore":true,"send":true,"voiceArm":false},"ref":"local:status-json","somethingNewer":{"a":1},"status":{"type":"active"},"threadId":"status-json"}`,
		},
		{
			name:   "closed frame gets the closed-thread set",
			params: `{"threadId":"status-json","ref":"local:status-json","status":{"type":"closed"}}`,
			want:   `{"capabilities":{"changeModel":true,"changeVisionModel":true,"clear":true,"commandInput":true,"compact":true,"fileInput":true,"forkFromTurn":true,"goal":true,"interrupt":false,"pageBefore":true,"queue":true,"rename":true,"send":true,"sharedNotes":true,"shutdown":true,"skillInput":true,"steer":false,"voiceArm":false},"ref":"local:status-json","status":{"type":"closed"},"threadId":"status-json"}`,
		},
		{
			name:   "closed frame replaces a daemon capability set",
			params: `{"threadId":"status-json","ref":"local:status-json","status":{"type":"closed"},"capabilities":{"send":false}}`,
			want:   `{"capabilities":{"changeModel":true,"changeVisionModel":true,"clear":true,"commandInput":true,"compact":true,"fileInput":true,"forkFromTurn":true,"goal":true,"interrupt":false,"pageBefore":true,"queue":true,"rename":true,"send":true,"sharedNotes":true,"shutdown":true,"skillInput":true,"steer":false,"voiceArm":false},"ref":"local:status-json","status":{"type":"closed"},"threadId":"status-json"}`,
		},
		{
			name:   "capability frame without ref gets hub answers",
			params: `{"threadId":"status-json","capabilities":{"send":true}}`,
			want:   `{"capabilities":{"forkFromTurn":true,"pageBefore":true,"send":true,"voiceArm":false},"threadId":"status-json"}`,
		},
		{
			name:   "null status gets hub answers",
			params: `{"threadId":"status-json","ref":"local:status-json","status":null,"capabilities":{"send":true}}`,
			want:   `{"capabilities":{"forkFromTurn":true,"pageBefore":true,"send":true,"voiceArm":false},"ref":"local:status-json","status":null,"threadId":"status-json"}`,
		},
		{
			name:   "non-object status passes through untouched",
			params: `{"threadId":"status-json","ref":"local:status-json","status":"not-an-object","capabilities":{"send":true}}`,
			want:   `{"threadId":"status-json","ref":"local:status-json","status":"not-an-object","capabilities":{"send":true}}`,
		},
		{
			name:   "non-object capabilities passes through untouched",
			params: `{"threadId":"status-json","ref":"local:status-json","status":{"type":"active"},"capabilities":false}`,
			want:   `{"threadId":"status-json","ref":"local:status-json","status":{"type":"active"},"capabilities":false}`,
		},
		{
			name:   "null capabilities passes through untouched",
			params: `{"threadId":"status-json","ref":"local:status-json","status":{"type":"active"},"capabilities":null}`,
			want:   `{"threadId":"status-json","ref":"local:status-json","status":{"type":"active"},"capabilities":null}`,
		},
		{
			name:   "restartRequired clears fork",
			params: `{"threadId":"status-json","ref":"local:status-json","status":{"type":"restartRequired"},"capabilities":{"send":true,"forkFromTurn":true}}`,
			want:   `{"capabilities":{"forkFromTurn":false,"pageBefore":true,"send":true,"voiceArm":false},"ref":"local:status-json","status":{"type":"restartRequired"},"threadId":"status-json"}`,
		},
		{
			// An open status with no capability set stays untouched: a patch
			// refuses to fabricate a set, so the stamp must not add one either.
			name:   "active frame without capabilities passes through untouched",
			params: `{"threadId":"status-json","ref":"local:status-json","status":{"type":"active"}}`,
			want:   `{"threadId":"status-json","ref":"local:status-json","status":{"type":"active"}}`,
		},
		{
			// Any status but close keeps the daemon's set and receives only
			// the answers the daemon cannot know; the closed set is not
			// substituted.
			name:   "idle frame keeps daemon capabilities and gets hub answers",
			params: `{"threadId":"status-json","ref":"local:status-json","status":{"type":"idle"},"capabilities":{"send":true,"compact":true,"interrupt":true}}`,
			want:   `{"capabilities":{"compact":true,"forkFromTurn":true,"interrupt":true,"pageBefore":true,"send":true,"voiceArm":false},"ref":"local:status-json","status":{"type":"idle"},"threadId":"status-json"}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			deliveries <- appsource.RelayDelivery{
				Notification: appwire.Notification{
					Method: appwire.NotifyThreadStatusChanged,
					Params: json.RawMessage(tc.params),
				},
				Acknowledge: func() { acknowledged <- struct{}{} },
			}
			got := testwait.Receive(t, "the relayed status frame", client.Notifications())
			<-acknowledged
			if got.Method != appwire.NotifyThreadStatusChanged {
				t.Fatalf("method = %q", got.Method)
			}
			if string(got.Params) != tc.want {
				t.Errorf("params changed\n got: %s\nwant: %s", got.Params, tc.want)
			}
		})
	}
}

// A status frame whose params are absent or cannot be decoded as one JSON
// object is forwarded exactly as the daemon sent it: the hub stamps only what
// it can read, and never rewrites or fabricates a payload. The close frame with
// trailing bytes starts as a valid one, so a decoder that stops after the first
// value would stamp it.
func TestStatusCapabilityStampLeavesMalformedParamsUntouched(t *testing.T) {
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

// The relay fan-out stamps a status frame's hub-owned capability answers once
// per route, and a status frame is the frame every subscribed session's browser
// sees most (finding #6421). The four single-answer stampers used to run in
// sequence each decoded the params and re-encoded them to patch one field, so
// one route paid six to eight JSON passes and every intermediate map for one
// frame. The fan-out now resolves its three answers per route, which it must:
// each depends on the thread that route names. What it no longer does is decode
// and encode the frame once per answer.
//
// This bounds the allocations of one stamp, which is what those extra passes
// cost. It is a regression guard rather than a benchmark: the pass count itself
// is pinned by the measurement in #6421's report, since encoding/json offers no
// seam to count its passes from a test.
func TestRelayedStatusFrameStampsCapabilitiesWithoutAPassPerAnswer(t *testing.T) {
	frames := []struct {
		name   string
		params string
	}{
		// The common case: an open thread whose daemon sent a capability set.
		{"open with a capability set", `{"threadId":"t1","ref":"local:t1","status":{"type":"active"},"capabilities":{"send":true,"compact":true}}`},
		// A close carries no set, so the hub mints one.
		{"closed with no capability set", `{"threadId":"t1","ref":"local:t1","status":{"type":"closed"}}`},
		// A daemon that sent a set on its close frame.
		{"closed with a capability set", `{"threadId":"t1","ref":"local:t1","status":{"type":"closed"},"capabilities":{"send":false}}`},
	}
	answers := relayCapabilityAnswers{forkFromTurn: true, pageBefore: true, voiceArm: false}
	// Ceilings sit above the one-pass stamp's measured cost and below the
	// four-stamper sequence's, so removing the single pass fails this test.
	//
	// Measured with testing.AllocsPerRun(200) on the same three frames:
	//   one-pass stamp (this code):      41,  74,  75
	//   four stampers in sequence:      125, 225, 226
	ceilings := []float64{60, 100, 100}
	for i, frame := range frames {
		t.Run(frame.name, func(t *testing.T) {
			notification := appwire.Notification{
				Method: appwire.NotifyThreadStatusChanged,
				Params: json.RawMessage(frame.params),
			}
			allocs := testing.AllocsPerRun(200, func() {
				_ = stampStatusCapabilities(notification, answers)
			})
			if allocs > ceilings[i] {
				t.Fatalf("stamping one status frame allocated %v times, want at most %v", allocs, ceilings[i])
			}
		})
	}
}
