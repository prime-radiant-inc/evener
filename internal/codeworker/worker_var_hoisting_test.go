package codeworker_test

import (
	"encoding/json"
	"testing"
)

// TestWorker_CellScopedVarHoistingPersistsAcrossCellsWithoutLeakingNestedBindings
// checks that var declarations in blocks and loops persist across cells while
// nested let, const, and function-local var bindings stay local.
func TestWorker_CellScopedVarHoistingPersistsAcrossCellsWithoutLeakingNestedBindings(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-var-hoist", 1)
	h.initOK(nil, nil)

	// Cell 1:
	// - fresh self-referencing top-level `var count = (count || 0) + 1`
	// - `var` inside `if`, single-stmt `if`/`else`, `for`, `for..of`, `for..in`, `try`/`catch`
	// - nested `let`/`const` stay local (must NOT leak to cell 2)
	// - `var` inside nested function stays local to that function
	done1, _ := h.evalSimple(1, `
		var count = (count || 0) + 1;
		if (true) {
			var fromIf = 10;
			let localLet = 99;
			const localConst = 88;
		}
		if (false) var skippedBranch = 77;
		else var elseBranch = 5;
		var sum = 0;
		for (var idx = 0; idx < 3; idx++) {
			sum += idx;
		}
		for (var lo = 0, hi = 3; lo < hi; lo++, hi--) {
			sum += hi;
		}
		var everRan = false;
		for (var waiting; waiting === undefined; waiting = 1) {
			everRan = true;
		}
		for (var [dq] = [7]; dq < 8; dq++) {
			sum += dq;
		}
		for (var item of [4, 6]) {
			sum += item;
		}
		for (var { p } of [{ p: 2 }]) {
			sum += p;
		}
		for (var k in { a: 1 }) {
			var lastKey = k;
		}
		function inner() {
			var fnLocal = 123;
			return fnLocal;
		}
		return [count, fromIf, skippedBranch === undefined, elseBranch, idx, item, p, lastKey, everRan, lo, hi, waiting, dq, sum, inner()];
	`)
	if !done1.OK {
		t.Fatalf("cell 1 failed: code=%q err=%q", done1.ErrorCode, done1.Error)
	}
	if string(done1.Result) != `[1,10,true,5,3,6,2,"a",true,2,1,1,8,27,123]` {
		t.Fatalf("cell 1 result = %s, want [1,10,true,5,3,6,2,\"a\",true,2,1,1,8,27,123]", string(done1.Result))
	}

	// Cell 2: all cell-scoped `var` bindings persist, initializer-free `var count;` preserves
	// existing value, and nested `let`/`const`/function-local `var` did not leak.
	done2, _ := h.evalSimple(2, `
		var count;
		var count = (count || 0) + 1;
		return {
			count,
			from_if: fromIf,
			skipped_undef: skippedBranch === undefined && ("skippedBranch" in globalThis.__evener_ws__),
			else_branch: elseBranch,
			idx,
			item,
			p,
			last_key: lastKey,
			ever_ran: everRan,
			lo,
			hi,
			waiting,
			dq,
			sum,
			no_local_let: typeof localLet === "undefined",
			no_local_const: typeof localConst === "undefined",
			no_fn_local: typeof fnLocal === "undefined",
		};
	`)
	if !done2.OK {
		t.Fatalf("cell 2 failed: code=%q err=%q", done2.ErrorCode, done2.Error)
	}
	var got struct {
		Count        int    `json:"count"`
		FromIf       int    `json:"from_if"`
		SkippedUndef bool   `json:"skipped_undef"`
		ElseBranch   int    `json:"else_branch"`
		Idx          int    `json:"idx"`
		Item         int    `json:"item"`
		P            int    `json:"p"`
		LastKey      string `json:"last_key"`
		EverRan      bool   `json:"ever_ran"`
		Lo           int    `json:"lo"`
		Hi           int    `json:"hi"`
		Waiting      int    `json:"waiting"`
		Dq           int    `json:"dq"`
		Sum          int    `json:"sum"`
		NoLocalLet   bool   `json:"no_local_let"`
		NoLocalConst bool   `json:"no_local_const"`
		NoFnLocal    bool   `json:"no_fn_local"`
	}
	if err := json.Unmarshal(done2.Result, &got); err != nil {
		t.Fatalf("unmarshal cell 2: %v (%s)", err, string(done2.Result))
	}
	if got.Count != 2 || got.FromIf != 10 || !got.SkippedUndef || got.ElseBranch != 5 ||
		got.Idx != 3 || got.Item != 6 || got.P != 2 || got.LastKey != "a" ||
		!got.EverRan || got.Lo != 2 || got.Hi != 1 || got.Waiting != 1 || got.Dq != 8 || got.Sum != 27 ||
		!got.NoLocalLet || !got.NoLocalConst || !got.NoFnLocal {
		t.Fatalf("cell 2 persisted vars = %+v", got)
	}
}
