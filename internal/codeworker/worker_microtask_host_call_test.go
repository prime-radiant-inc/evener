package codeworker_test

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/internal/codeworker"
)

// TestWorker_MicrotaskHostCallPromiseReturns checks that a cell returning a
// promise from a microtask keeps host calls open until the returned promise
// settles, including through for-await, class-property, and shorthand-method
// syntax.
func TestWorker_MicrotaskHostCallPromiseReturns(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name               string
		buildID            string
		reqID              string
		code               string
		compileCheckAbsent []string
		replyResult        string
		wantResultContains string
		wantResultRaw      string
	}{
		{
			name:               "direct_promise_return",
			buildID:            "build-promise-ret",
			reqID:              "c-ret-promise",
			code:               `return Promise.resolve().then(() => globalThis.__hostCall("tool", JSON.stringify({ name: "read_file", args: {} })));`,
			replyResult:        `{"content":"hello-from-microtask"}`,
			wantResultContains: "hello-from-microtask",
		},
		{
			name:    "for_await_loop_return",
			buildID: "build-for-await",
			reqID:   "c-for-await",
			code: `
				async function* items() { yield 1; }
				for await (const _ of items()) {
					return Promise.resolve().then(() => globalThis.__hostCall("tool", JSON.stringify({ name: "read_file", args: {} })));
				}
			`,
			replyResult:   `"for-await-ok"`,
			wantResultRaw: `"for-await-ok"`,
		},
		{
			name:    "class_property_key_before_return",
			buildID: "build-class-prop",
			reqID:   "c-class-prop",
			code: `
				const meta = { class: "widget", function: "fn" };
				return Promise.resolve().then(() => globalThis.__hostCall("tool", JSON.stringify({ name: "read_file", args: meta })));
			`,
			replyResult:   `"class-prop-ok"`,
			wantResultRaw: `"class-prop-ok"`,
		},
		{
			name:    "shorthand_catch_method_return",
			buildID: "build-catch-method",
			reqID:   "c-catch-method",
			code: strings.Join([]string{
				`const handler = {`,
				`  catch() {`,
				`    return "inner-catch";`,
				`  },`,
				`};`,
				`return Promise.resolve().then(() => globalThis.__hostCall("tool", JSON.stringify({ name: "read_file", args: { got: handler.catch() } })));`,
			}, "\n"),
			compileCheckAbsent: []string{
				`__evener_ret__(("inner-catch"))`,
				`__evener_ret__(( "inner-catch"))`,
			},
			replyResult:   `"catch-method-ok"`,
			wantResultRaw: `"catch-method-ok"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if len(tc.compileCheckAbsent) > 0 {
				compiled, _, err := codeworker.CompileCellMapped(tc.code)
				if err != nil {
					t.Fatalf("CompileCellMapped: %v", err)
				}
				for _, absent := range tc.compileCheckAbsent {
					if strings.Contains(compiled, absent) {
						t.Fatalf("shorthand catch() method return was rewritten as cell return:\n%s", compiled)
					}
				}
			}
			h := startWorker(t, tc.buildID, 1)
			h.initOK(nil, nil)
			res := h.pumpCell(1, tc.code, pumpCellOptions{
				reqID: tc.reqID,
				reply: func(_ int, _ codemodewire.Frame, _ codemodewire.HostCallPayload) (codemodewire.HostResponsePayload, bool) {
					return codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(tc.replyResult)}, true
				},
			})
			if len(res.hostCalls) != 1 {
				t.Fatalf("host calls = %d, want 1", len(res.hostCalls))
			}
			if !res.done.OK {
				t.Fatalf("cell failed: code=%q err=%q", res.done.ErrorCode, res.done.Error)
			}
			if tc.wantResultContains != "" && !strings.Contains(string(res.done.Result), tc.wantResultContains) {
				t.Fatalf("result = %s, want %q", string(res.done.Result), tc.wantResultContains)
			}
			if tc.wantResultRaw != "" && string(res.done.Result) != tc.wantResultRaw {
				t.Fatalf("result = %s, want %s", string(res.done.Result), tc.wantResultRaw)
			}
		})
	}
}
