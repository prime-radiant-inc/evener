package appsource

import (
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/appwire"
)

// The remote hub answers the attach to a stopped session from saved history,
// and no frame of a daemon that starts later reaches that subscription. The
// remote's own resync is the only word of the change, so the subscription is
// renewed before the resync is passed on; a renewal that cannot carry the
// thread ends the stream, which is what makes the relay attach anew.
func TestRemoteHubResyncRenewsTheSubscription(t *testing.T) {
	read := func(threadID, bootGeneration string) scriptedReply {
		return scriptedReply{result: appwire.ThreadReadResponse{
			BootGeneration: bootGeneration,
			Thread: appwire.Thread{
				ID: threadID, Source: "local", Evener: appwire.EvenerThread{Ref: "local:" + threadID},
			},
		}}
	}
	refused := appwire.SessionUnavailable("no daemon")
	for name, tc := range map[string]struct {
		resync    appwire.ThreadResyncParams
		renewal   scriptedReply
		wantReads int
		wantEnd   bool
	}{
		"the remote hub's own": {
			resync: appwire.ThreadResyncParams{ThreadID: "S", Ref: "local:S"}, renewal: read("S", "1"), wantReads: 2,
		},
		"a daemon's": {
			resync: appwire.ThreadResyncParams{ThreadID: "S", Ref: "local:S", BootGeneration: "1", Epoch: 2}, renewal: read("S", "1"), wantReads: 1,
		},
		"renewal refused": {
			resync: appwire.ThreadResyncParams{ThreadID: "S", Ref: "local:S"}, renewal: scriptedReply{wireErr: &refused}, wantReads: 2, wantEnd: true,
		},
		"renewal answers for another thread": {
			resync: appwire.ThreadResyncParams{ThreadID: "S", Ref: "local:S"}, renewal: read("T", "1"), wantReads: 2, wantEnd: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var reads atomic.Int32
			remote := newPushableRemote(t, "host", func(string, json.RawMessage) scriptedReply {
				if reads.Add(1) == 1 {
					return read("S", appwire.DaemonlessBootGeneration)
				}
				return tc.renewal
			})
			out, err := remote.source.SubscribeThread(t.Context(), appwire.ThreadReadParams{Ref: "host:S"})
			if err != nil {
				t.Fatalf("SubscribeThread: %v", err)
			}
			expectResync(t, out, "S", "host:S")

			if err := remote.push(appwire.NotifyEvenerThreadResync, tc.resync); err != nil {
				t.Fatalf("push resync: %v", err)
			}
			got, ok := recvNotification(t, out)
			if ok == tc.wantEnd {
				t.Fatalf("after the resync: frame %q delivered=%t, want stream ended=%t", got.Method, ok, tc.wantEnd)
			}
			var asked []appwire.ThreadReadParams
			for _, call := range remote.calls() {
				if call.method != appwire.MethodThreadRead {
					continue
				}
				var params appwire.ThreadReadParams
				if err := json.Unmarshal(call.params, &params); err != nil {
					t.Fatal(err)
				}
				asked = append(asked, params)
			}
			if len(asked) != tc.wantReads || slices.ContainsFunc(asked, func(p appwire.ThreadReadParams) bool {
				return !p.Subscribe || p.Ref != "local:S"
			}) {
				t.Fatalf("reads before the resync was passed on = %+v, want %d subscribed reads of local:S", asked, tc.wantReads)
			}
			if tc.wantEnd {
				return
			}
			want := tc.resync
			want.Ref = "host:S"
			if resync := decodeNotificationParams[appwire.ThreadResyncParams](t, got); got.Method != appwire.NotifyEvenerThreadResync || resync != want {
				t.Fatalf("passed on %q %+v, want the remote's resync %+v", got.Method, resync, want)
			}
			if err := remote.push(appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{ThreadID: "S", Ref: "local:S"}); err != nil {
				t.Fatalf("push status: %v", err)
			}
			if next, ok := recvNotification(t, out); !ok || next.Method != appwire.NotifyThreadStatusChanged {
				t.Fatalf("frame behind the resync = %q delivered=%t", next.Method, ok)
			}
		})
	}
}
