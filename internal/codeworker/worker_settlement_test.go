package codeworker_test

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
)

// TestWorker_SettledCellFencesDetachedMicrotaskHostCalls checks that a cell
// which has already returned cannot start host-call work from a microtask.
func TestWorker_SettledCellFencesDetachedMicrotaskHostCalls(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		buildID        string
		epoch          uint64
		gen            uint64
		reqID          string
		code           string
		replyResult    string
		wantJSONString string
		wantRawResult  string
	}{
		{
			name:           "async_host_call",
			buildID:        "build-test",
			epoch:          2,
			gen:            1,
			reqID:          "cell-fence",
			code:           `Promise.resolve().then(() => __hostCall("should_not_fire", "{}")); return "done";`,
			replyResult:    `{}`,
			wantJSONString: "done",
		},
		{
			name:        "sync_host_call",
			buildID:     "build-sync",
			epoch:       3,
			gen:         1,
			reqID:       "cell-sync",
			code:        `Promise.resolve().then(() => { JSON.parse(__hostCallSync("late", "{}")); }); return "done";`,
			replyResult: `{}`,
		},
		{
			name:          "plain_return_with_catch",
			buildID:       "build-promise-ret",
			epoch:         1,
			gen:           2,
			reqID:         "c-ret-plain",
			code:          `Promise.resolve().then(() => globalThis.__hostCall("tool", JSON.stringify({ name: "detached", args: {} })).catch(() => {})); return "plain-ok";`,
			replyResult:   `"leaked"`,
			wantRawResult: `"plain-ok"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := startWorker(t, tc.buildID, tc.epoch)
			h.initOK(nil, nil)
			res := h.pumpCell(tc.gen, tc.code, pumpCellOptions{
				reqID: tc.reqID,
				reply: func(_ int, _ codemodewire.Frame, _ codemodewire.HostCallPayload) (codemodewire.HostResponsePayload, bool) {
					return codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(tc.replyResult)}, true
				},
			})
			if len(res.hostCalls) != 0 {
				t.Fatalf("detached microtask emitted %d host_call RPCs, want 0", len(res.hostCalls))
			}
			if !res.done.OK {
				t.Fatalf("cell failed: code=%q err=%q", res.done.ErrorCode, res.done.Error)
			}
			if tc.wantJSONString != "" {
				var got string
				if err := json.Unmarshal(res.done.Result, &got); err != nil || got != tc.wantJSONString {
					t.Fatalf("result = %q (%v), want %q", string(res.done.Result), err, tc.wantJSONString)
				}
			}
			if tc.wantRawResult != "" && string(res.done.Result) != tc.wantRawResult {
				t.Fatalf("result = %s, want %s", string(res.done.Result), tc.wantRawResult)
			}
		})
	}
}
