package codeworker_test

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
)

// TestWorker_RetainedResolverFromUnsettledCellDoesNotSettleNextCell checks that
// resolving the previous cell's unsettled promise from the next cell neither
// settles nor hijacks the current cell's own host call.
func TestWorker_RetainedResolverFromUnsettledCellDoesNotSettleNextCell(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-retained-res", 1)
	h.initOK(nil, nil)

	done1, _ := h.evalSimple(1, `
		let resolve1;
		const p1 = new Promise((r) => { resolve1 = r; });
		return await p1;
	`)
	if done1.OK || done1.ErrorCode != codemodewire.ErrCodeUnsettledPromise {
		t.Fatalf("cell 1 = ok:%v code:%q, want unsettled_promise", done1.OK, done1.ErrorCode)
	}

	// Cell 2 invokes cell 1's retained resolver, then performs its own host call.
	res := h.pumpCell(2, `
		resolve1("stale-from-cell-1");
		const r = await globalThis.__hostCall("tool", JSON.stringify({ name: "ping", args: {} }));
		return { fromHost: r };
	`, pumpCellOptions{
		reqID: "c2-retained",
		reply: func(_ int, _ codemodewire.Frame, _ codemodewire.HostCallPayload) (codemodewire.HostResponsePayload, bool) {
			return codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`"cell-2-pong"`)}, true
		},
	})
	sawHostCall := len(res.hostCalls) > 0
	if !sawHostCall || !res.done.OK || !strings.Contains(string(res.done.Result), "cell-2-pong") {
		t.Fatalf("cell 2 = sawHostCall:%v ok:%v result:%s err:%q, want cell-2-pong", sawHostCall, res.done.OK, string(res.done.Result), res.done.Error)
	}
}

// TestWorker_ReturnPromiseControlFlowCompilesAndSettles checks that returning
// a promise from switch, labeled for-await, try/catch/finally, finally, and
// trailing-comment async generator statements compiles and settles.
func TestWorker_ReturnPromiseControlFlowCompilesAndSettles(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "switch case return promise",
			src:  `switch (1) { case 1: return Promise.resolve().then(() => globalThis.__hostCall("tool", "{}")); }`,
			want: `"ok"`,
		},
		{
			name: "labeled for-await return promise",
			src:  `outer: for await (const x of [1]) { return Promise.resolve().then(() => globalThis.__hostCall("tool", "{}")); }`,
			want: `"ok"`,
		},
		{
			name: "try catch finally return promise",
			src:  `try { throw new Error("x"); } catch { return Promise.resolve().then(() => globalThis.__hostCall("tool", "{}")); }`,
			want: `"ok"`,
		},
		{
			name: "finally return promise",
			src:  `try { const a = 1; } finally { return Promise.resolve().then(() => globalThis.__hostCall("tool", "{}")); }`,
			want: `"ok"`,
		},
		{
			name: "trailing line comment after const and hoisted async generator",
			src: strings.Join([]string{
				`const first = await af() // trailing comment`,
				`let second = 0 // another comment`,
				`for await (const v of ag()) { second += v; }`,
				`return first + second // return comment`,
				`async function af() { return 10; }`,
				`async function* ag() { yield 20; yield 12; }`,
			}, "\n"),
			want: `42`,
		},
	}
	for i, tc := range cases {
		h := startWorker(t, "build-cf-"+tc.name, uint64(i+1))
		h.initOK(nil, nil)
		res := h.pumpCell(uint64(i+1), tc.src, pumpCellOptions{
			reqID: tc.name,
			reply: func(_ int, _ codemodewire.Frame, _ codemodewire.HostCallPayload) (codemodewire.HostResponsePayload, bool) {
				return codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`"ok"`)}, true
			},
		})
		if !res.done.OK || string(res.done.Result) != tc.want {
			t.Fatalf("%s: got ok:%v result:%s err:%q, want %s", tc.name, res.done.OK, string(res.done.Result), res.done.Error, tc.want)
		}
	}
}
