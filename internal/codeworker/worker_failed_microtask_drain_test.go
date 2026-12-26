package codeworker_test

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
)

// TestWorker_FailedMicrotaskDrainRetiresWorker checks that a worker whose
// post-settlement microtask drain fails stops without publishing a checkpoint.
func TestWorker_FailedMicrotaskDrainRetiresWorker(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                 string
		buildID              string
		reqID                string
		code                 string
		cancelAfterHostCalls int
		wantHostCalls        int
		wantErrorCode        string
	}{
		{
			name:    "cancel_with_slow_rejection_cleanup",
			buildID: "build-drain-cancel",
			reqID:   "c-drain-cancel",
			code: `
				const p1 = globalThis.__hostCall("tool", "{}");
				p1.catch(() => {
					const end = Date.now() + 200;
					while (Date.now() < end) {}
				});
				const p2 = globalThis.__hostCall("tool", "{}");
				p2.catch(() => {
					globalThis.__leaked = true;
				});
				// Third call acts as a barrier proving both catch handlers are registered.
				const barrier = globalThis.__hostCall("tool", "{}");
				await Promise.all([p1, p2, barrier]);
			`,
			cancelAfterHostCalls: 3,
			wantHostCalls:        3,
			wantErrorCode:        codemodewire.ErrCodeInterrupted,
		},
		{
			name:    "success_path_with_slow_detached_cleanup",
			buildID: "build-drain-ok",
			reqID:   "c-drain-ok",
			code: `
				const saved = "should-not-checkpoint";
				const p1 = globalThis.__hostCall("tool", "{}");
				p1.catch(() => {
					const end = Date.now() + 200;
					while (Date.now() < end) {}
				});
				return "done";
			`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := startWorker(t, tc.buildID, 1)
			h.initOK(nil, nil)
			res := h.pumpCell(1, tc.code, pumpCellOptions{
				reqID: tc.reqID,
				reply: func(idx int, _ codemodewire.Frame, _ codemodewire.HostCallPayload) (codemodewire.HostResponsePayload, bool) {
					if tc.cancelAfterHostCalls > 0 && idx+1 == tc.cancelAfterHostCalls {
						h.send(codemodewire.FrameCancelCell, 1, "cancel-drain", codemodewire.CancelCellPayload{})
					}
					return codemodewire.HostResponsePayload{}, false
				},
			})
			if tc.wantHostCalls > 0 && len(res.hostCalls) != tc.wantHostCalls {
				t.Fatalf("host calls = %d, want %d", len(res.hostCalls), tc.wantHostCalls)
			}
			if res.done.OK {
				t.Fatalf("expected OK=false for %s, got OK=true snap=%d", tc.name, len(res.done.WorkspaceSnapshot))
			}
			if tc.wantErrorCode != "" && res.done.ErrorCode != tc.wantErrorCode {
				t.Fatalf("cell_done = ok:%v code:%q, want %q", res.done.OK, res.done.ErrorCode, tc.wantErrorCode)
			}
			if len(res.done.WorkspaceSnapshot) != 0 || len(res.done.BlobIDs) != 0 {
				t.Fatalf("failed drain published checkpoint: snap=%d blobs=%v", len(res.done.WorkspaceSnapshot), res.done.BlobIDs)
			}
			select {
			case <-h.doneCh:
			case <-time.After(2 * time.Second):
				t.Fatal("worker did not retire after failed microtask drain")
			}
		})
	}
}
