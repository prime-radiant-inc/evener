package codeworker_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
)

func readEmbeddedBootstrapForWorkerTest(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "agent", "internal", "codemode", "bootstrap.js"))
	if err != nil {
		t.Fatalf("read bootstrap.js: %v", err)
	}
	return string(b)
}

func evalWithRealBootstrap(t *testing.T, h *testHarness, gen uint64, code string) (codemodewire.CellDonePayload, []codemodewire.HostCallPayload) {
	t.Helper()
	h.send(codemodewire.FrameEvalCell, gen, "cell-diag", codemodewire.EvalCellPayload{Code: code})
	var calls []codemodewire.HostCallPayload
	for {
		f := h.readFrame()
		switch f.Type {
		case codemodewire.FrameHostCall:
			var hc codemodewire.HostCallPayload
			if err := codemodewire.DecodePayload(f, &hc); err != nil {
				t.Fatalf("decode host_call: %v", err)
			}
			calls = append(calls, hc)
			h.send(codemodewire.FrameHostResponse, gen, f.ReqID, codemodewire.HostResponsePayload{
				OK:     true,
				Result: hc.Args,
			})
		case codemodewire.FrameCellDone:
			var done codemodewire.CellDonePayload
			if err := codemodewire.DecodePayload(f, &done); err != nil {
				t.Fatalf("decode cell_done: %v", err)
			}
			return done, calls
		}
	}
}

func TestWorker_BootstrapProxyDiagnosticsAndValidation(t *testing.T) {
	t.Parallel()
	bootstrapJS := readEmbeddedBootstrapForWorkerTest(t)
	h := startWorker(t, "test-proxy-diag", 1)
	h.send(codemodewire.FrameInit, 0, "init-proxy", codemodewire.InitPayload{
		ProtocolVersion: codemodewire.ProtocolVersion,
		BuildID:         "test-proxy-diag",
		BootstrapJS:     bootstrapJS,
	})
	if rf := h.readFrame(); rf.Type != codemodewire.FrameReady {
		t.Fatalf("expected ready, got %q", rf.Type)
	}

	var gen uint64
	nextGen := func() uint64 {
		gen++
		return gen
	}

	t.Run("unknown namespace methods fail with target API suggestions", func(t *testing.T) {
		cases := []struct {
			name      string
			code      string
			wantHints []string
		}{
			{
				name:      "artifacts.readLines suggests artifacts.lines",
				code:      `await artifacts.readLines("artifact:1", { startLine: 1 });`,
				wantHints: []string{"artifacts.readLines", "artifacts.lines", "stat"},
			},
			{
				name:      "workspace.get suggests load",
				code:      `workspace.get("k");`,
				wantHints: []string{"workspace.get", "load", "keys"},
			},
			{
				name:      "llm.query_batched suggests llm.map",
				code:      `await llm.query_batched(["a"], x => x);`,
				wantHints: []string{"llm.query_batched", "llm.map", "query"},
			},
			{
				name:      "agents.delegate suggests agents.run",
				code:      `await agents.delegate({ prompt: "hi" });`,
				wantHints: []string{"agents.delegate", "agents.run", "spawn"},
			},
			{
				name:      "agents.resume suggests agents.send",
				code:      `await agents.resume("dlg_1", "hi");`,
				wantHints: []string{"agents.resume", "agents.send"},
			},
			{
				name:      "workspace.set suggests store",
				code:      `workspace.set("k", 1);`,
				wantHints: []string{"workspace.set", "store", "reset"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				done, calls := evalWithRealBootstrap(t, h, nextGen(), tc.code)
				if done.OK {
					t.Fatalf("expected error for %s, got OK result=%s", tc.name, string(done.Result))
				}
				if len(calls) != 0 {
					t.Fatalf("expected zero host RPCs on unknown namespace method, got %d", len(calls))
				}
				for _, hint := range tc.wantHints {
					if !strings.Contains(done.Error, hint) {
						t.Errorf("error %q missing diagnostic token %q", done.Error, hint)
					}
				}
			})
		}
	})

	t.Run("llm.map and agents.run/spawn validate argument shapes client-side", func(t *testing.T) {
		for _, tc := range []struct {
			code      string
			wantToken string
		}{
			{`await llm.map(["a"], "not-a-fn");`, "buildPrompt"},
			{`await llm.map(["a"], () => ({ system: "missing prompt" }));`, "prompt"},
			{`await agents.run("audit pkg/auth");`, "prompt"},
			{`await agents.spawn("audit pkg/auth");`, "prompt"},
			{`await agents.send("", "follow up");`, "delegate_id"},
			{`await agents.send("dlg_1", "   ");`, "message"},
			{`await agents.send("dlg_1", "follow up", { timeout_ms: 0 });`, "positive integer"},
			{`await agents.send("dlg_1", "follow up", "opts");`, "opts"},
		} {
			done, calls := evalWithRealBootstrap(t, h, nextGen(), tc.code)
			if done.OK {
				t.Fatalf("expected error for %s, got OK=%s", tc.code, string(done.Result))
			}
			if len(calls) != 0 {
				t.Fatalf("expected zero host RPCs for %s, got %d", tc.code, len(calls))
			}
			if !strings.Contains(done.Error, tc.wantToken) {
				t.Errorf("error %q for %s missing %q", done.Error, tc.code, tc.wantToken)
			}
		}
	})

	t.Run("namespace proxies preserve enumeration and non-thenable Promise resolution", func(t *testing.T) {
		done, calls := evalWithRealBootstrap(t, h, nextGen(), `
const wsKeys = Object.keys(workspace).sort();
const artKeys = Object.keys(artifacts).sort();
const llmKeys = Object.keys(llm).sort();
const agKeys = Object.keys(agents).sort();
const resolved = await Promise.all([
  Promise.resolve(artifacts),
  Promise.resolve(workspace),
  Promise.resolve(llm),
  Promise.resolve(agents),
]);
return {
  wsKeys,
  artKeys,
  llmKeys,
  agKeys,
  sameRefs: resolved[0] === artifacts && resolved[1] === workspace && resolved[2] === llm && resolved[3] === agents,
};
`)
		if !done.OK {
			t.Fatalf("cell failed: %+v", done)
		}
		if len(calls) != 0 {
			t.Fatalf("expected zero host RPCs, got %d", len(calls))
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var out struct {
			WSKeys   []string `json:"wsKeys"`
			ArtKeys  []string `json:"artKeys"`
			LLMKeys  []string `json:"llmKeys"`
			AgKeys   []string `json:"agKeys"`
			SameRefs bool     `json:"sameRefs"`
		}
		if err := json.Unmarshal(done.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !out.SameRefs {
			t.Fatal("Promise.resolve(namespace) did not resolve to the namespace proxy itself")
		}
		if strings.Join(out.WSKeys, ",") != "keys,reset" {
			t.Fatalf("workspace keys = %v, want [keys reset]", out.WSKeys)
		}
		if strings.Join(out.ArtKeys, ",") != "last,lines,list,read,search,stat" {
			t.Fatalf("artifacts keys = %v, want [last lines list read search stat]", out.ArtKeys)
		}
		if strings.Join(out.LLMKeys, ",") != "map,query" {
			t.Fatalf("llm keys = %v, want [map query]", out.LLMKeys)
		}
		if strings.Join(out.AgKeys, ",") != "run,send,spawn" {
			t.Fatalf("agents keys = %v, want [run send spawn]", out.AgKeys)
		}
	})

	t.Run("artifacts.* rejects snake_case and unknown options with camelCase and return-shape hints", func(t *testing.T) {
		cases := []struct {
			code       string
			wantTokens []string
		}{
			{
				code:       `await artifacts.stat("artifact:1", { maxBytes: 10 });`,
				wantTokens: []string{"maxBytes", "stat"},
			},
			{
				code:       `await artifacts.read("artifact:1", { max_bytes: 40000, offset_bytes: 10 });`,
				wantTokens: []string{"max_bytes", "maxBytes", "offset_bytes", "offsetBytes", "data"},
			},
			{
				code:       `await artifacts.lines("artifact:1", { start_line: 10, max_lines: 50 });`,
				wantTokens: []string{"start_line", "startLine", "max_lines", "count", "lines"},
			},
			{
				code:       `await artifacts.search("artifact:1", "ERR", { context_lines: 2, ignore_case: true });`,
				wantTokens: []string{"context_lines", "contextLines", "ignore_case", "ignoreCase", "matches"},
			},
			{
				code:       `await artifacts.list({ max_results: 5 });`,
				wantTokens: []string{"max_results", "limit"},
			},
		}
		for _, tc := range cases {
			done, calls := evalWithRealBootstrap(t, h, nextGen(), `
try {
  `+tc.code+`
  return { threw: false };
} catch (err) {
  return { threw: true, name: err.name, code: err.code, message: err.message };
}
`)
			if !done.OK {
				t.Fatalf("wrapper cell failed: %+v", done)
			}
			if len(calls) != 0 {
				t.Fatalf("expected zero host RPCs for invalid artifact opts, got %d", len(calls))
			}
			var out struct {
				Threw   bool   `json:"threw"`
				Name    string `json:"name"`
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(done.Result, &out); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !out.Threw || out.Name != "ToolError" || out.Code != "validation" {
				t.Fatalf("got %+v, want ToolError with code=validation", out)
			}
			for _, tok := range tc.wantTokens {
				if !strings.Contains(out.Message, tok) {
					t.Errorf("artifact validation message %q missing %q", out.Message, tok)
				}
			}
		}

		okDone, okCalls := evalWithRealBootstrap(t, h, nextGen(), `
const [st, rd, ln, sr, ls, lt] = await Promise.all([
  artifacts.stat("artifact:1"),
  artifacts.read("artifact:1", { offsetBytes: 12, maxBytes: 40000 }),
  artifacts.lines("artifact:1", { startLine: 5, count: 20 }),
  artifacts.search("artifact:1", "ERR", { limit: 10, ignoreCase: true, contextLines: 2 }),
  artifacts.list({ limit: 5 }),
  artifacts.last("shell"),
]);
return { st, rd, ln, sr, ls, lt };
`)
		if !okDone.OK {
			t.Fatalf("valid camelCase artifacts.* calls failed: %+v", okDone)
		}
		if len(okCalls) != 6 {
			t.Fatalf("valid artifacts.* host RPCs = %d, want 6", len(okCalls))
		}
	})

	t.Run("llm.query accepts object-form arguments, forwards repair, and rejects malformed objects", func(t *testing.T) {
		done, calls := evalWithRealBootstrap(t, h, nextGen(), `
const res = await llm.query({ prompt: "classify log", model: "fast", max_tokens: 256, repair: false, intent: "Classify" });
return { res };
`)
		if !done.OK {
			t.Fatalf("object-form llm.query failed: %+v", done)
		}
		if len(calls) != 1 || calls[0].Method != "llm_query" {
			t.Fatalf("calls = %+v, want [llm_query]", calls)
		}
		var sent struct {
			Prompt    string `json:"prompt"`
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
			Repair    *bool  `json:"repair"`
			Intent    string `json:"intent"`
		}
		if err := json.Unmarshal(calls[0].Args, &sent); err != nil {
			t.Fatalf("unmarshal llm_query args: %v", err)
		}
		if sent.Prompt != "classify log" || sent.Model != "fast" || sent.MaxTokens != 256 || sent.Intent != "Classify" ||
			sent.Repair == nil || *sent.Repair {
			t.Fatalf("llm.query object-form sent %+v", sent)
		}

		for _, tc := range []struct {
			code      string
			wantToken string
		}{
			{`await llm.query({ text: "missing prompt key" });`, "prompt"},
			{`await llm.map(["a"], "not-a-fn");`, "buildPrompt"},
			{`await llm.map(["a"], () => ({ system: "missing prompt" }));`, "prompt"},
		} {
			badDone, badCalls := evalWithRealBootstrap(t, h, nextGen(), tc.code)
			if badDone.OK {
				t.Fatalf("expected error for %s, got OK=%s", tc.code, string(badDone.Result))
			}
			if len(badCalls) != 0 {
				t.Fatalf("expected zero host RPCs for %s, got %d", tc.code, len(badCalls))
			}
			if !strings.Contains(badDone.Error, tc.wantToken) {
				t.Errorf("error %q for %s missing %q", badDone.Error, tc.code, tc.wantToken)
			}
		}
	})

	t.Run("pipeline runs variadic multi-stage chains barrier-free and reports failing stage", func(t *testing.T) {
		done, calls := evalWithRealBootstrap(t, h, nextGen(), `
const order = [];
let releaseSlow;
const slowGate = new Promise((res) => { releaseSlow = res; });

const chained = await pipeline(
  ["slow", "fast"],
  async (item, idx) => {
    order.push("s1-start:" + item + ":" + idx);
    if (item === "slow") await slowGate;
    return item.toUpperCase();
  },
  async (prev, orig, idx) => {
    order.push("s2:" + prev + ":" + orig + ":" + idx);
    if (orig === "fast") releaseSlow();
    return prev + "!";
  },
  async (prev, orig) => prev + ":" + orig,
  { concurrency: 2 }
);

const collected = await pipeline(
  ["ok", "boom"],
  (x) => x + "-1",
  (prev, orig) => {
    if (orig === "boom") throw new Error("stage-two-fail");
    return prev + "-2";
  },
  { concurrency: 2, on_error: "collect" }
);

const singleStage = await pipeline([10, 20], (x, i) => x + i);

let missingStageErr = "";
try {
  await pipeline([1], { concurrency: 2 });
} catch (e) {
  missingStageErr = String(e);
}

return { order, chained, collected, singleStage, missingStageErr };
`)
		if !done.OK {
			t.Fatalf("multi-stage pipeline cell failed: %+v", done)
		}
		if len(calls) != 0 {
			t.Fatalf("expected zero host RPCs, got %d", len(calls))
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var out struct {
			Order           []string `json:"order"`
			Chained         []string `json:"chained"`
			SingleStage     []int    `json:"singleStage"`
			MissingStageErr string   `json:"missingStageErr"`
			Collected       []struct {
				OK    bool   `json:"ok"`
				Stage int    `json:"stage"`
				Value string `json:"value"`
			} `json:"collected"`
		}
		if err := json.Unmarshal(done.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if strings.Join(out.Chained, ",") != "SLOW!:slow,FAST!:fast" {
			t.Fatalf("chained = %v, want [SLOW!:slow FAST!:fast]", out.Chained)
		}
		fastS2, slowS2 := -1, -1
		for i, ev := range out.Order {
			if strings.HasPrefix(ev, "s2:FAST:") {
				fastS2 = i
			}
			if strings.HasPrefix(ev, "s2:SLOW:") {
				slowS2 = i
			}
		}
		if fastS2 < 0 || slowS2 < 0 || fastS2 >= slowS2 {
			t.Fatalf("expected barrier-free interleaving (fast s2 before slow s2), got order=%v", out.Order)
		}
		if len(out.Collected) != 2 || !out.Collected[0].OK || out.Collected[0].Value != "ok-1-2" || out.Collected[1].OK || out.Collected[1].Stage != 1 {
			t.Fatalf("collected = %+v, want [ok-1-2, {ok:false stage:1}]", out.Collected)
		}
		if len(out.SingleStage) != 2 || out.SingleStage[0] != 10 || out.SingleStage[1] != 21 {
			t.Fatalf("singleStage = %v, want [10 21]", out.SingleStage)
		}
		if out.MissingStageErr == "" {
			t.Fatal("expected TypeError when pipeline called without stage functions")
		}
	})

	t.Run("checkpoint memoizes by semantic key across cells including falsy values and supports clear/keys", func(t *testing.T) {
		done1, _ := evalWithRealBootstrap(t, h, nextGen(), `
let ran = 0;
const a = await checkpoint("task:1", async () => { ran++; return { ok: true }; });
const z = await checkpoint("task:zero", () => { ran++; return 0; });
const f = await checkpoint("task:false", () => { ran++; return false; });
const n = await checkpoint("task:null", () => { ran++; return null; });
const e = await checkpoint("other:empty", () => { ran++; return ""; });
return { ran, a, z, f, n, e, keys: checkpoint.keys() };
`)
		if !done1.OK {
			t.Fatalf("checkpoint cell 1 failed: %+v", done1)
		}
		done2, _ := evalWithRealBootstrap(t, h, nextGen(), `
let ran2 = 0;
const a = await checkpoint("task:1", () => { ran2++; return { ok: false }; });
const hasBefore = checkpoint.has("task:1");
const hasZero = checkpoint.has("task:zero");
const hasMissing = checkpoint.has("missing:key");
const z = await checkpoint("task:zero", () => { ran2++; return 99; });
const f = await checkpoint("task:false", () => { ran2++; return true; });
const n = await checkpoint("task:null", () => { ran2++; return "not-null"; });
const e = await checkpoint("other:empty", () => { ran2++; return "non-empty"; });
checkpoint.clear("task:");
const afterPrefixClear = checkpoint.keys();
const hasAfterClear = checkpoint.has("task:1");
checkpoint.clear();
const afterFullClear = checkpoint.keys();
return { ran2, hasBefore, hasZero, hasMissing, hasAfterClear, a, z, f, n, e, afterPrefixClear, afterFullClear };
`)
		if !done2.OK {
			t.Fatalf("checkpoint cell 2 failed: %+v", done2)
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var out struct {
			Ran2             int      `json:"ran2"`
			HasBefore        bool     `json:"hasBefore"`
			HasZero          bool     `json:"hasZero"`
			HasMissing       bool     `json:"hasMissing"`
			HasAfterClear    bool     `json:"hasAfterClear"`
			Z                int      `json:"z"`
			F                bool     `json:"f"`
			N                any      `json:"n"`
			E                string   `json:"e"`
			AfterPrefixClear []string `json:"afterPrefixClear"`
			AfterFullClear   []string `json:"afterFullClear"`
		}
		if err := json.Unmarshal(done2.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out.Ran2 != 0 || !out.HasBefore || !out.HasZero || out.HasMissing || out.HasAfterClear {
			t.Fatalf("unexpected checkpoint.has/ran2 state: %+v", out)
		}
		if out.Z != 0 || out.F != false || out.N != nil || out.E != "" {
			t.Fatalf("falsy checkpoint values corrupted: %+v", out)
		}
		if strings.Join(out.AfterPrefixClear, ",") != "other:empty" {
			t.Fatalf("afterPrefixClear = %v, want [other:empty]", out.AfterPrefixClear)
		}
		if len(out.AfterFullClear) != 0 {
			t.Fatalf("afterFullClear = %v, want []", out.AfterFullClear)
		}
	})

	t.Run("scheduleDAG detects cycles and missing deps upfront, maximizes parallelism, and skips downstream on collect", func(t *testing.T) {
		done, calls := evalWithRealBootstrap(t, h, nextGen(), `
let cycleRan = 0;
let cycleErr = null;
try {
  await scheduleDAG([
    { id: "a", deps: ["b"] },
    { id: "b", deps: ["a"] },
  ], { run: () => { cycleRan++; } });
} catch (e) {
  cycleErr = { name: e.name, kind: e.kind, cycle: e.cycle, msg: e.message };
}

let missingErr = null;
try {
  await scheduleDAG([{ id: "a", deps: ["ghost"] }], { run: () => {} });
} catch (e) {
  missingErr = { name: e.name, kind: e.kind, msg: e.message };
}

const events = [];
let releaseB;
const bGate = new Promise((res) => { releaseB = res; });
const out = await scheduleDAG([
  { id: "a", deps: [] },
  { id: "b", deps: [] },
  { id: "c", deps: ["a"] },
  { id: "d", deps: ["a", "b"] },
], {
  concurrency: 3,
  run: async (task, depResults) => {
    events.push("start:" + task.id);
    if (task.id === "b") await bGate;
    if (task.id === "c") releaseB();
    events.push("done:" + task.id);
    return { id: task.id, got: Object.keys(depResults).sort() };
  },
});

let ranDownstream = false;
const collected = await scheduleDAG([
  { id: "ok", deps: [] },
  { id: "bad", deps: [] },
  { id: "after_bad", deps: ["ok", "bad"] },
  { id: "leaf_after_bad", deps: ["after_bad"] },
], {
  on_error: "collect",
  run: async (task) => {
    if (task.id === "bad") throw new Error("boom");
    if (task.id === "after_bad" || task.id === "leaf_after_bad") ranDownstream = true;
    return task.id + ":ok";
  },
});

return { cycleRan, cycleErr, missingErr, events, out, ranDownstream, collected };
`)
		if !done.OK {
			t.Fatalf("scheduleDAG cell failed: %+v", done)
		}
		if len(calls) != 0 {
			t.Fatalf("expected 0 host RPCs, got %d", len(calls))
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var res struct {
			CycleRan int `json:"cycleRan"`
			CycleErr struct {
				Name  string   `json:"name"`
				Kind  string   `json:"kind"`
				Cycle []string `json:"cycle"`
				Msg   string   `json:"msg"`
			} `json:"cycleErr"`
			MissingErr struct {
				Name string `json:"name"`
				Kind string `json:"kind"`
			} `json:"missingErr"`
			Events        []string                  `json:"events"`
			Out           map[string]any            `json:"out"`
			RanDownstream bool                      `json:"ranDownstream"`
			Collected     map[string]map[string]any `json:"collected"`
		}
		if err := json.Unmarshal(done.Result, &res); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if res.CycleRan != 0 || res.CycleErr.Name != "DAGError" || res.CycleErr.Kind != "dag" || len(res.CycleErr.Cycle) != 2 {
			t.Fatalf("cycle detection failed: ran=%d err=%+v", res.CycleRan, res.CycleErr)
		}
		if res.MissingErr.Name != "DAGError" || res.MissingErr.Kind != "dag" {
			t.Fatalf("missing dep error = %+v, want DAGError(kind=dag)", res.MissingErr)
		}
		if len(res.Out) != 4 {
			t.Fatalf("out len = %d, want 4: %+v", len(res.Out), res.Out)
		}
		if res.RanDownstream {
			t.Fatal("downstream of failed task ran under on_error:collect")
		}
		if res.Collected["ok"]["ok"] != true || res.Collected["bad"]["ok"] != false ||
			res.Collected["after_bad"]["skipped"] != true || res.Collected["leaf_after_bad"]["skipped"] != true {
			t.Fatalf("collected DAG state = %+v", res.Collected)
		}
	})

	t.Run("pass-through errors rethrow even under on_error collect and parallel handles array and object shapes", func(t *testing.T) {
		done, _ := evalWithRealBootstrap(t, h, nextGen(), `
const lim = new LimitError("limit exceeded", { code: "max_llm_queries" });
const toolErr = new ToolError("transient", { tool: "shell", code: "tool_error" });
const cancelErr = new ToolError("canceled", { tool: "llm.query", code: "canceled" });

let pipeRethrew = "";
try {
  await pipeline([1, 2], (x) => {
    if (x === 1) throw lim;
    return x;
  }, { on_error: "collect" });
} catch (e) {
  pipeRethrew = e.name + ":" + e.kind;
}

let dagRethrew = "";
try {
  await scheduleDAG([{ id: "a" }], {
    on_error: "collect",
    run: () => { throw cancelErr; },
  });
} catch (e) {
  dagRethrew = e.name + ":" + e.kind;
}

const parArr = await parallel([() => 1, Promise.resolve(2)]);
const parObj = await parallel({ first: async () => "a", second: "b" });

return {
  ptLim: isPassThroughError(lim),
  ptTool: isPassThroughError(toolErr),
  ptCancel: isPassThroughError(cancelErr),
  pipeRethrew,
  dagRethrew,
  parArr,
  parObj,
};
`)
		if !done.OK {
			t.Fatalf("pass-through / parallel cell failed: %+v", done)
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var out struct {
			PtLim       bool              `json:"ptLim"`
			PtTool      bool              `json:"ptTool"`
			PtCancel    bool              `json:"ptCancel"`
			PipeRethrew string            `json:"pipeRethrew"`
			DagRethrew  string            `json:"dagRethrew"`
			ParArr      []int             `json:"parArr"`
			ParObj      map[string]string `json:"parObj"`
		}
		if err := json.Unmarshal(done.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !out.PtLim || out.PtTool || !out.PtCancel {
			t.Fatalf("passThrough flags = %+v, want true/false/true", out)
		}
		if out.PipeRethrew != "LimitError:limit" || out.DagRethrew != "ToolError:cancelled" {
			t.Fatalf("rethrow = pipe:%q dag:%q", out.PipeRethrew, out.DagRethrew)
		}
		if len(out.ParArr) != 2 || out.ParArr[0] != 1 || out.ParArr[1] != 2 || out.ParObj["first"] != "a" || out.ParObj["second"] != "b" {
			t.Fatalf("parallel results = arr:%v obj:%v", out.ParArr, out.ParObj)
		}
	})

	t.Run("scheduleDAG and object-form parallel keep __proto__ ids as own data properties", func(t *testing.T) {
		done, calls := evalWithRealBootstrap(t, h, nextGen(), `
let depSeen = null;
const dag = await scheduleDAG([
  { id: "__proto__" },
  { id: "after", deps: ["__proto__"] },
], {
  run: (task, depResults) => {
    if (task.id === "__proto__") return "proto-value";
    depSeen = {
      has: Object.prototype.hasOwnProperty.call(depResults, "__proto__"),
      value: depResults["__proto__"],
    };
    return "after-value";
  },
});
const dagJSON = JSON.parse(JSON.stringify(dag));

const collected = await scheduleDAG([
  { id: "__proto__" },
], {
  on_error: "collect",
  run: () => { throw new Error("boom"); },
});

const skipped = await scheduleDAG([
  { id: "root" },
  { id: "__proto__", deps: ["root"] },
], {
  on_error: "collect",
  run: () => { throw new Error("boom"); },
});

const par = await parallel({ ["__proto__"]: async () => "proto-par", normal: () => 2 });
const parJSON = JSON.parse(JSON.stringify(par));

return {
  dagHas: Object.prototype.hasOwnProperty.call(dag, "__proto__"),
  dagValue: dag["__proto__"],
  depHas: depSeen.has,
  depValue: depSeen.value,
  dagJSONHas: Object.prototype.hasOwnProperty.call(dagJSON, "__proto__"),
  dagJSONValue: dagJSON["__proto__"],
  collectedHas: Object.prototype.hasOwnProperty.call(collected, "__proto__"),
  collectedOK: collected["__proto__"].ok,
  skippedHas: Object.prototype.hasOwnProperty.call(skipped, "__proto__"),
  skippedFlag: skipped["__proto__"].skipped,
  parHas: Object.prototype.hasOwnProperty.call(par, "__proto__"),
  parValue: par["__proto__"],
  parNormal: par.normal,
  parJSONHas: Object.prototype.hasOwnProperty.call(parJSON, "__proto__"),
  parJSONValue: parJSON["__proto__"],
};
`)
		if !done.OK {
			t.Fatalf("__proto__ key cell failed: %+v", done)
		}
		if len(calls) != 0 {
			t.Fatalf("expected 0 host RPCs, got %d", len(calls))
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var res struct {
			DagHas       bool `json:"dagHas"`
			DagValue     any  `json:"dagValue"`
			DepHas       bool `json:"depHas"`
			DepValue     any  `json:"depValue"`
			DagJSONHas   bool `json:"dagJSONHas"`
			DagJSONValue any  `json:"dagJSONValue"`
			CollectedHas bool `json:"collectedHas"`
			CollectedOK  any  `json:"collectedOK"`
			SkippedHas   bool `json:"skippedHas"`
			SkippedFlag  any  `json:"skippedFlag"`
			ParHas       bool `json:"parHas"`
			ParValue     any  `json:"parValue"`
			ParNormal    any  `json:"parNormal"`
			ParJSONHas   bool `json:"parJSONHas"`
			ParJSONValue any  `json:"parJSONValue"`
		}
		if err := json.Unmarshal(done.Result, &res); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !res.DagHas || res.DagValue != "proto-value" || !res.DepHas || res.DepValue != "proto-value" {
			t.Fatalf("scheduleDAG lost the __proto__ id: %+v", res)
		}
		if !res.DagJSONHas || res.DagJSONValue != "proto-value" {
			t.Fatalf("scheduleDAG JSON lost the __proto__ id: %+v", res)
		}
		if !res.CollectedHas || res.CollectedOK != false {
			t.Fatalf("scheduleDAG collect error lost the __proto__ id: %+v", res)
		}
		if !res.SkippedHas || res.SkippedFlag != true {
			t.Fatalf("scheduleDAG skipped result lost the __proto__ id: %+v", res)
		}
		if !res.ParHas || res.ParValue != "proto-par" || res.ParNormal != float64(2) {
			t.Fatalf("object-form parallel lost the __proto__ key: %+v", res)
		}
		if !res.ParJSONHas || res.ParJSONValue != "proto-par" {
			t.Fatalf("object-form parallel JSON lost the __proto__ key: %+v", res)
		}
	})

	t.Run("concurrent checkpoints singleflight, retry after rejection, and clear while in flight", func(t *testing.T) {
		done, calls := evalWithRealBootstrap(t, h, nextGen(), `
let dupRuns = 0;
let releaseDup;
const dupGate = new Promise((resolve) => { releaseDup = resolve; });
const dupP = pipeline([1, 2], () => checkpoint("dup", async () => {
  dupRuns++;
  await dupGate;
  return "shared";
}), { concurrency: 2 });
releaseDup();
const dup = await dupP;

let errRuns = 0;
let releaseErr;
const errGate = new Promise((resolve) => { releaseErr = resolve; });
const errP1 = checkpoint("err", async () => { errRuns++; await errGate; throw new Error("boom"); });
const errP2 = checkpoint("err", async () => { errRuns++; return "second"; });
releaseErr();
const errSettled = await Promise.allSettled([errP1, errP2]);
const errRunsBeforeRetry = errRuns;
const recovered = await checkpoint("err", async () => { errRuns++; return "recovered"; });

let inflightRuns = 0;
let releaseInflight;
const inflightGate = new Promise((resolve) => { releaseInflight = resolve; });
const inflightP = checkpoint("inflight", async () => {
  inflightRuns++;
  await inflightGate;
  return "stale";
});
let unrelatedRuns = 0;
let releaseUnrelated;
const unrelatedGate = new Promise((resolve) => { releaseUnrelated = resolve; });
const unrelatedP = checkpoint("unrelated", async () => {
  unrelatedRuns++;
  await unrelatedGate;
  return "keep";
});
const clearedCount = checkpoint.clear("inflight");
const hasWhilePending = checkpoint.has("inflight");
releaseInflight();
const staleValue = await inflightP;
const hasAfterSettle = checkpoint.has("inflight");
const fresh = await checkpoint("inflight", async () => {
  inflightRuns++;
  return "fresh";
});
const freshHas = checkpoint.has("inflight");
releaseUnrelated();
const unrelatedValue = await unrelatedP;
const unrelatedHas = checkpoint.has("unrelated");

return {
  dupRuns,
  dup,
  dupHas: checkpoint.has("dup"),
  errRuns,
  errRunsBeforeRetry,
  errStatuses: errSettled.map((r) => r.status),
  recovered,
  clearedCount,
  hasWhilePending,
  staleValue,
  hasAfterSettle,
  fresh,
  freshHas,
  inflightRuns,
  unrelatedValue,
  unrelatedHas,
  unrelatedRuns,
};
`)
		if !done.OK {
			t.Fatalf("checkpoint concurrency cell failed: %+v", done)
		}
		if len(calls) != 0 {
			t.Fatalf("expected 0 host RPCs, got %d", len(calls))
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var res struct {
			DupRuns            int      `json:"dupRuns"`
			Dup                []string `json:"dup"`
			DupHas             bool     `json:"dupHas"`
			ErrRuns            int      `json:"errRuns"`
			ErrRunsBeforeRetry int      `json:"errRunsBeforeRetry"`
			ErrStatuses        []string `json:"errStatuses"`
			Recovered          string   `json:"recovered"`
			ClearedCount       int      `json:"clearedCount"`
			HasWhilePending    bool     `json:"hasWhilePending"`
			StaleValue         string   `json:"staleValue"`
			HasAfterSettle     bool     `json:"hasAfterSettle"`
			Fresh              string   `json:"fresh"`
			FreshHas           bool     `json:"freshHas"`
			InflightRuns       int      `json:"inflightRuns"`
			UnrelatedValue     string   `json:"unrelatedValue"`
			UnrelatedHas       bool     `json:"unrelatedHas"`
			UnrelatedRuns      int      `json:"unrelatedRuns"`
		}
		if err := json.Unmarshal(done.Result, &res); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if res.DupRuns != 1 || len(res.Dup) != 2 || res.Dup[0] != "shared" || res.Dup[1] != "shared" || !res.DupHas {
			t.Fatalf("concurrent checkpoints = %+v, want one shared resolved value persisted", res)
		}
		if res.ErrRunsBeforeRetry != 1 || len(res.ErrStatuses) != 2 ||
			res.ErrStatuses[0] != "rejected" || res.ErrStatuses[1] != "rejected" {
			t.Fatalf("concurrent rejected checkpoint = %+v, want both callers to share one rejection", res)
		}
		if res.Recovered != "recovered" {
			t.Fatalf("checkpoint retry after rejection = %q, want a fresh success", res.Recovered)
		}
		if res.ClearedCount != 0 || res.HasWhilePending || res.StaleValue != "stale" {
			t.Fatalf("clear while pending = %+v, want no persisted slot and the in-flight value still returned", res)
		}
		if res.HasAfterSettle {
			t.Fatalf("checkpoint.clear while in flight allowed a stale write: %+v", res)
		}
		if res.Fresh != "fresh" || !res.FreshHas || res.InflightRuns != 2 {
			t.Fatalf("checkpoint after clear = %+v, want a fresh execution persisted", res)
		}
		if res.UnrelatedValue != "keep" || !res.UnrelatedHas || res.UnrelatedRuns != 1 {
			t.Fatalf("unrelated in-flight checkpoint = %+v, want it untouched", res)
		}
	})
}

func TestWorker_BootstrapToolResultGettersAndConcurrencyQueue(t *testing.T) {
	t.Parallel()

	bootstrapJS := readEmbeddedBootstrapForWorkerTest(t)
	h := startWorker(t, "test-getters-queue", 1)
	h.send(codemodewire.FrameInit, 0, "init-gq", codemodewire.InitPayload{
		ProtocolVersion: codemodewire.ProtocolVersion,
		BuildID:         "test-getters-queue",
		BootstrapJS:     bootstrapJS,
	})
	if rf := h.readFrame(); rf.Type != codemodewire.FrameReady {
		t.Fatalf("expected ready, got %q", rf.Type)
	}

	t.Run("shell .text and read_file .raw are non-enumerable getters", func(t *testing.T) {
		h.send(codemodewire.FrameEvalCell, 1, "cell-getters", codemodewire.EvalCellPayload{
			Code: `
const sh = await tools.shell({ command: "echo hi", intent: "test" });
const ec = await tools.exec_command({ command: "echo hi2", intent: "test" });
const rf = await tools.read_file({ file_path: "a.txt", intent: "test" });
return {
  shSame: sh.text === sh.stdout,
  shHasEnumText: Object.keys(sh).includes("text"),
  ecSame: ec.text === ec.output,
  ecHasEnumText: Object.keys(ec).includes("text"),
  rfRaw: rf.raw,
  rfHasEnumRaw: Object.keys(rf).includes("raw"),
};
`,
		})
		var done codemodewire.CellDonePayload
		for {
			f := h.readFrame()
			switch f.Type {
			case codemodewire.FrameHostCall:
				var hc codemodewire.HostCallPayload
				if err := codemodewire.DecodePayload(f, &hc); err != nil {
					t.Fatalf("decode host_call: %v", err)
				}
				var args struct {
					Name string `json:"name"`
				}
				_ = json.Unmarshal(hc.Args, &args)
				var raw json.RawMessage
				switch args.Name {
				case "shell":
					raw = json.RawMessage(`{"stdout":"hi\n","exit_code":0}`)
				case "exec_command":
					raw = json.RawMessage(`{"output":"hi2\n","exit_code":0}`)
				case "read_file":
					raw = json.RawMessage(`{"content":"1\talpha\n2:\tbeta\n3\tgamma"}`)
				}
				h.send(codemodewire.FrameHostResponse, 1, f.ReqID, codemodewire.HostResponsePayload{
					OK:     true,
					Result: raw,
				})
			case codemodewire.FrameCellDone:
				if err := codemodewire.DecodePayload(f, &done); err != nil {
					t.Fatalf("decode cell_done: %v", err)
				}
				goto gotGetters
			}
		}
	gotGetters:
		if !done.OK {
			t.Fatalf("getters cell failed: %+v", done)
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var out struct {
			ShSame        bool   `json:"shSame"`
			ShHasEnumText bool   `json:"shHasEnumText"`
			EcSame        bool   `json:"ecSame"`
			EcHasEnumText bool   `json:"ecHasEnumText"`
			RfRaw         string `json:"rfRaw"`
			RfHasEnumRaw  bool   `json:"rfHasEnumRaw"`
		}
		if err := json.Unmarshal(done.Result, &out); err != nil {
			t.Fatalf("unmarshal result: %v (%s)", err, string(done.Result))
		}
		if !out.ShSame || out.ShHasEnumText {
			t.Fatalf("shell getter mismatch: %+v, want ShSame=true ShHasEnumText=false", out)
		}
		if !out.EcSame || out.EcHasEnumText {
			t.Fatalf("exec_command getter mismatch: %+v, want EcSame=true EcHasEnumText=false", out)
		}
		if out.RfRaw != "alpha\n\tbeta\ngamma" || out.RfHasEnumRaw {
			t.Fatalf("read_file raw getter mismatch: %+v, want RfRaw=%q RfHasEnumRaw=false", out, "alpha\n\tbeta\ngamma")
		}
	})

	t.Run("read_file .raw excludes window EOF, unnumbered tail header, and truncation footers while keeping them in .content", func(t *testing.T) {
		h.send(codemodewire.FrameEvalCell, 2, "cell-raw-window", codemodewire.EvalCellPayload{
			Code: `
const rfJson = await tools.read_file({ file_path: "pkg.json", offset: 1, limit: 100, intent: "read json" });
const rfPaged = await tools.read_file({ file_path: "paged.txt", offset: 10, limit: 2, intent: "read paged" });
const rfTail = await tools.read_file({ file_path: "huge.jsonl", offset: -12, limit: 2, intent: "read tail" });
const parsed = JSON.parse(rfJson.raw);
const tailRecords = rfTail.raw.split("\n").map((line) => JSON.parse(line));
return {
  ok: parsed.ok,
  itemsLen: parsed.items.length,
  jsonContentHasEOF: rfJson.content.includes("[lines 1-4/4 (EOF)]"),
  pagedRaw: rfPaged.raw,
  pagedContentHasFooter: rfPaged.content.includes("[lines 10-11/20; offset=12]"),
  pagedTruncated: rfPaged.truncated,
  tailCount: tailRecords.length,
  tailFirstMsg: tailRecords[0].msg,
  tailSecondId: tailRecords[1].id,
  tailContentHasHeader: rfTail.content.includes("[tail huge.jsonl:"),
  tailContentHasMore: rfTail.content.includes("[10 more tail lines; offset=-10]"),
};
`,
		})
		var done codemodewire.CellDonePayload
		for {
			f := h.readFrame()
			switch f.Type {
			case codemodewire.FrameHostCall:
				var hc codemodewire.HostCallPayload
				if err := codemodewire.DecodePayload(f, &hc); err != nil {
					t.Fatalf("decode host_call: %v", err)
				}
				var callArgs struct {
					Args struct {
						FilePath string `json:"file_path"`
					} `json:"args"`
				}
				_ = json.Unmarshal(hc.Args, &callArgs)
				var raw json.RawMessage
				switch callArgs.Args.FilePath {
				case "pkg.json":
					raw = json.RawMessage(`{"content":"1\t{\n2\t  \"ok\": true,\n3\t  \"items\": [1, 2]\n4\t}\n[lines 1-4/4 (EOF)]","start_line":1,"end_line":4,"numbered":true,"truncated":false}`)
				case "paged.txt":
					raw = json.RawMessage(`{"content":"10\talpha\n11\tbeta\n[lines 10-11/20; offset=12]\n[1 line(s) truncated at 2000 chars; offset=N limit=1 reads uncut]","start_line":10,"end_line":11,"numbered":true,"truncated":true}`)
				case "huge.jsonl":
					raw = json.RawMessage(`{"content":"[tail huge.jsonl: 2 lines from -12 (>2 MiB, unnumbered)]\n{\"id\":1,\"msg\":\"1:keep\\tliteral\"}\n{\"id\":2,\"msg\":\"second\"}\n[10 more tail lines; offset=-10]","numbered":false,"header_lines":1,"shown_lines":2,"truncated":true}`)
				}
				h.send(codemodewire.FrameHostResponse, 2, f.ReqID, codemodewire.HostResponsePayload{
					OK:     true,
					Result: raw,
				})
			case codemodewire.FrameCellDone:
				if err := codemodewire.DecodePayload(f, &done); err != nil {
					t.Fatalf("decode cell_done: %v", err)
				}
				goto gotRawWindow
			}
		}
	gotRawWindow:
		if !done.OK {
			t.Fatalf("raw-window cell failed: %+v", done)
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var out struct {
			OK                    bool   `json:"ok"`
			ItemsLen              int    `json:"itemsLen"`
			JSONContentHasEOF     bool   `json:"jsonContentHasEOF"`
			PagedRaw              string `json:"pagedRaw"`
			PagedContentHasFooter bool   `json:"pagedContentHasFooter"`
			PagedTruncated        bool   `json:"pagedTruncated"`
			TailCount             int    `json:"tailCount"`
			TailFirstMsg          string `json:"tailFirstMsg"`
			TailSecondID          int    `json:"tailSecondId"`
			TailContentHasHeader  bool   `json:"tailContentHasHeader"`
			TailContentHasMore    bool   `json:"tailContentHasMore"`
		}
		if err := json.Unmarshal(done.Result, &out); err != nil {
			t.Fatalf("unmarshal raw-window result: %v (%s)", err, string(done.Result))
		}
		if !out.OK || out.ItemsLen != 2 || !out.JSONContentHasEOF || out.PagedRaw != "alpha\nbeta" || !out.PagedContentHasFooter || !out.PagedTruncated {
			t.Fatalf("raw-window result = %+v", out)
		}
		if out.TailCount != 2 || out.TailFirstMsg != "1:keep\tliteral" || out.TailSecondID != 2 || !out.TailContentHasHeader || !out.TailContentHasMore {
			t.Fatalf("unnumbered tail raw result = %+v", out)
		}
	})

	t.Run("Promise.all over 40 tools.* calls queues client-side to <=16 in-flight", func(t *testing.T) {
		h.send(codemodewire.FrameEvalCell, 3, "cell-queue", codemodewire.EvalCellPayload{
			Code: `
const ids = Array.from({ length: 40 }, (_, i) => "f" + i);
const results = await Promise.all(ids.map((p) => tools.read_file({ file_path: p, intent: "read" })));
return { count: results.length, last: results[39].raw };
`,
		})

		frameCh := make(chan codemodewire.Frame, 64)
		go func() {
			for {
				f := h.readFrame()
				frameCh <- f
				if f.Type == codemodewire.FrameCellDone {
					return
				}
			}
		}()

		var pending []codemodewire.Frame
		maxInFlight := 0
		totalCalls := 0
		var done codemodewire.CellDonePayload
		replyOne := func(f codemodewire.Frame) {
			h.send(codemodewire.FrameHostResponse, 3, f.ReqID, codemodewire.HostResponsePayload{
				OK:     true,
				Result: json.RawMessage(`{"content":"1\tok"}`),
			})
		}
		for {
			select {
			case f := <-frameCh:
				switch f.Type {
				case codemodewire.FrameHostCall:
					pending = append(pending, f)
					totalCalls++
					if len(pending) > maxInFlight {
						maxInFlight = len(pending)
					}
				case codemodewire.FrameCellDone:
					if err := codemodewire.DecodePayload(f, &done); err != nil {
						t.Fatalf("decode cell_done: %v", err)
					}
					goto gotQueue
				}
			case <-time.After(25 * time.Millisecond):
				if len(pending) > 0 {
					replyOne(pending[0])
					pending = pending[1:]
				}
			}
		}
	gotQueue:
		if !done.OK {
			t.Fatalf("queue cell failed: %+v", done)
		}
		if totalCalls != 40 {
			t.Fatalf("totalCalls = %d, want 40", totalCalls)
		}
		if maxInFlight > 16 {
			t.Fatalf("maxInFlight = %d, want <= 16 (client-side concurrency queue)", maxInFlight)
		}
	})

	t.Run("chunks rejects fractional widths that floor to zero or zero step", func(t *testing.T) {
		done, calls := evalWithRealBootstrap(t, h, 4, `
const checkErr = (fn) => {
  try { fn(); return "no-error"; } catch (e) { return e.name; }
};
return {
  subOneWidth: checkErr(() => chunks("abc", 0.5, 0)),
  zeroStep: checkErr(() => chunks("abc", 1.9, 1.1)),
  valid: chunks("abcdef", 3, 1),
};
`)
		if !done.OK {
			t.Fatalf("chunks validation cell failed: %+v", done)
		}
		if len(calls) != 0 {
			t.Fatalf("expected zero host RPCs, got %d", len(calls))
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var out struct {
			SubOneWidth string   `json:"subOneWidth"`
			ZeroStep    string   `json:"zeroStep"`
			Valid       []string `json:"valid"`
		}
		if err := json.Unmarshal(done.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out.SubOneWidth != "RangeError" || out.ZeroStep != "RangeError" {
			t.Fatalf("chunks invalid fractional args = %+v, want RangeError for both", out)
		}
		if strings.Join(out.Valid, ",") != "abc,cde,ef" {
			t.Fatalf("chunks valid = %v, want [abc cde ef]", out.Valid)
		}
	})

	t.Run("Promise.all over 40 artifacts.read and 40 tools.describe calls queues client-side to <=16 in-flight", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			cellGen uint64
			code    string
			reply   json.RawMessage
		}{
			{
				name:    "artifacts.read",
				cellGen: 5,
				code: `
const pages = await Promise.all(Array.from({ length: 40 }, (_, i) => artifacts.read("artifact:a", { offsetBytes: i, maxBytes: 1 })));
return { count: pages.length };
`,
				reply: json.RawMessage(`{"data":"x","encoding":"utf8","offsetBytes":0,"bytesRead":1,"totalBytes":40,"eof":false}`),
			},
			{
				name:    "tools.describe",
				cellGen: 6,
				code: `
const specs = await Promise.all(Array.from({ length: 40 }, (_, i) => tools.describe("tool_" + i)));
return { count: specs.length };
`,
				reply: json.RawMessage(`"declare function tool_0(): Promise<any>;"`),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h.send(codemodewire.FrameEvalCell, tc.cellGen, "cell-queue-"+tc.name, codemodewire.EvalCellPayload{
					Code: tc.code,
				})
				frameCh := make(chan codemodewire.Frame, 64)
				go func() {
					for {
						f := h.readFrame()
						frameCh <- f
						if f.Type == codemodewire.FrameCellDone {
							return
						}
					}
				}()

				var pending []codemodewire.Frame
				maxInFlight := 0
				totalCalls := 0
				var done codemodewire.CellDonePayload
				for {
					select {
					case f := <-frameCh:
						switch f.Type {
						case codemodewire.FrameHostCall:
							pending = append(pending, f)
							totalCalls++
							if len(pending) > maxInFlight {
								maxInFlight = len(pending)
							}
						case codemodewire.FrameCellDone:
							if err := codemodewire.DecodePayload(f, &done); err != nil {
								t.Fatalf("decode cell_done: %v", err)
							}
							goto gotSubQueue
						}
					case <-time.After(15 * time.Millisecond):
						if len(pending) > 0 {
							h.send(codemodewire.FrameHostResponse, tc.cellGen, pending[0].ReqID, codemodewire.HostResponsePayload{
								OK:     true,
								Result: tc.reply,
							})
							pending = pending[1:]
						}
					}
				}
			gotSubQueue:
				if !done.OK {
					t.Fatalf("%s queue cell failed: %+v", tc.name, done)
				}
				if totalCalls != 40 {
					t.Fatalf("%s totalCalls = %d, want 40", tc.name, totalCalls)
				}
				if maxInFlight > 16 {
					t.Fatalf("%s maxInFlight = %d, want <= 16 (client-side concurrency queue)", tc.name, maxInFlight)
				}
			})
		}
	})

	t.Run("globalThis.image and globalThis.chunks work when workspace bindings shadow image and chunks", func(t *testing.T) {
		done1, _ := evalWithRealBootstrap(t, h, 7, `
const image = { mediaRef: "media_saved_1" };
const chunks = ["kept-binding"];
return { savedRef: image.mediaRef, savedChunk: chunks[0] };
`)
		if !done1.OK {
			t.Fatalf("cell 1 failed: %+v", done1)
		}

		h.send(codemodewire.FrameEvalCell, 8, "cell-shadow-helpers", codemodewire.EvalCellPayload{
			Code: `
const forwarded = await globalThis.image(image);
const split = globalThis.chunks("abcdef", 2, 0);
return {
  savedRef: image.mediaRef,
  savedChunk: chunks[0],
  forwardedMediaRef: forwarded.mediaRef,
  split,
};
`,
		})
		var done2 codemodewire.CellDonePayload
		for {
			f := h.readFrame()
			switch f.Type {
			case codemodewire.FrameHostCall:
				var hc codemodewire.HostCallPayload
				if err := codemodewire.DecodePayload(f, &hc); err != nil {
					t.Fatalf("decode host_call: %v", err)
				}
				var args struct {
					MediaRef string `json:"mediaRef"` //nolint:tagliatelle // JS image() wire payload is camelCase
				}
				_ = json.Unmarshal(hc.Args, &args)
				reply, _ := json.Marshal(map[string]any{"attached": true, "mediaRef": args.MediaRef})
				h.send(codemodewire.FrameHostResponse, 8, f.ReqID, codemodewire.HostResponsePayload{
					OK:     true,
					Result: reply,
				})
			case codemodewire.FrameCellDone:
				if err := codemodewire.DecodePayload(f, &done2); err != nil {
					t.Fatalf("decode cell_done: %v", err)
				}
				goto gotShadow
			}
		}
	gotShadow:
		if !done2.OK {
			t.Fatalf("shadowed-helpers cell failed: %+v", done2)
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var out struct {
			SavedRef          string   `json:"savedRef"`
			SavedChunk        string   `json:"savedChunk"`
			ForwardedMediaRef string   `json:"forwardedMediaRef"`
			Split             []string `json:"split"`
		}
		if err := json.Unmarshal(done2.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out.SavedRef != "media_saved_1" || out.SavedChunk != "kept-binding" || out.ForwardedMediaRef != "media_saved_1" || strings.Join(out.Split, ",") != "ab,cd,ef" {
			t.Fatalf("shadowed-helpers result = %+v", out)
		}
	})

	t.Run("chunks counts widths and overlap in Unicode code points without splitting surrogate pairs", func(t *testing.T) {
		done, _ := evalWithRealBootstrap(t, h, 9, `return {
			overlap: globalThis.chunks("a\u{1F600}b\u{1F680}c", 2, 1),
			noOverlap: globalThis.chunks("\u{1F600}\u{1F680}\u{1F389}", 2, 0),
		};`)
		if !done.OK {
			t.Fatalf("unicode chunks cell failed: %+v", done)
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var got struct {
			Overlap   []string `json:"overlap"`
			NoOverlap []string `json:"noOverlap"`
		}
		if err := json.Unmarshal(done.Result, &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		wantOverlap := []string{"a😀", "😀b", "b🚀", "🚀c"}
		if strings.Join(got.Overlap, "|") != strings.Join(wantOverlap, "|") {
			t.Fatalf("chunks overlap = %q, want %q", got.Overlap, wantOverlap)
		}
		wantNoOverlap := []string{"😀🚀", "🎉"}
		if strings.Join(got.NoOverlap, "|") != strings.Join(wantNoOverlap, "|") {
			t.Fatalf("chunks noOverlap = %q, want %q", got.NoOverlap, wantNoOverlap)
		}
	})

	t.Run("shell .stdout/.data aliases stay snapshot-safe and artifacts.last decorates .stdout", func(t *testing.T) {
		h.send(codemodewire.FrameEvalCell, 10, "cell-shell-shape", codemodewire.EvalCellPayload{
			Code: `
const shellRes = await tools.shell({ command: "echo ok", intent: "probe shell shape" });
const bufShell = await tools.shell({ command: "echo buf", intent: "probe buffered shell" });
const shellSet = await tools.shell({ command: "echo set", intent: "probe .data setter" });
shellSet.data = "custom";
const mcpRes = await tools.mcp__demo__op({ x: 1 });
const lastShell = await artifacts.last("shell");
const lastShellBin = await artifacts.last("exec_command");
const lastRead = await artifacts.last({ tool: "read_file" });
return {
  shellSetData: shellSet.data,
  mcpHasData: "data" in mcpRes,
  output: shellRes.output,
  stdout: shellRes.stdout,
  text: shellRes.text,
  dataOutput: shellRes.data.output,
  dataStdout: shellRes.data.stdout,
  dataSameRef: shellRes.data === shellRes,
  hasEnumStdout: Object.keys(shellRes).includes("stdout"),
  shellJSONHasStdout: JSON.stringify(shellRes).includes('"stdout"'),
  bufStdout: bufShell.stdout,
  bufStderr: bufShell.stderr,
  bufHasEnumStdout: Object.keys(bufShell).includes("stdout"),
  bufHasEnumStderr: Object.keys(bufShell).includes("stderr"),
  bufJSONHasStdout: JSON.stringify(bufShell).includes('"stdout"'),
  hasEnumData: Object.keys(shellRes).includes("data"),
  hasEnumText: Object.keys(shellRes).includes("text"),
  lastShellStdout: lastShell.stdout,
  lastShellData: lastShell.data,
  lastShellBinStdout: lastShellBin.stdout,
  lastShellBinData: lastShellBin.data,
  lastShellHasEnumStdout: Object.keys(lastShell).includes("stdout"),
  lastShellJSONHasStdout: JSON.stringify(lastShell).includes('"stdout"'),
  lastReadStdout: lastRead.stdout,
  lastReadData: lastRead.data,
  lastReadHasEnumStdout: Object.keys(lastRead).includes("stdout"),
  lastReadJSONHasStdout: JSON.stringify(lastRead).includes('"stdout"'),
};
`,
		})
		var done1 codemodewire.CellDonePayload
		for {
			f := h.readFrame()
			switch f.Type {
			case codemodewire.FrameHostCall:
				var hc codemodewire.HostCallPayload
				if err := codemodewire.DecodePayload(f, &hc); err != nil {
					t.Fatalf("decode host_call: %v", err)
				}
				var raw json.RawMessage
				switch hc.Method {
				case "tool":
					var call struct {
						Name string `json:"name"`
						Args struct {
							Command string `json:"command"`
						} `json:"args"`
					}
					_ = json.Unmarshal(hc.Args, &call)
					if call.Name == "mcp__demo__op" {
						raw = json.RawMessage(`{"ok":true}`)
					} else if call.Args.Command == "echo buf" {
						raw = json.RawMessage(`{"stdout":"buf-out\n","stderr":"buf-err\n","exit_code":0,"status":"completed","mode":"foreground"}`)
					} else {
						raw = json.RawMessage(`{"output":"ok\n","stderr":"","exit_code":0,"status":"completed","mode":"foreground"}`)
					}
				case "artifact":
					var a struct {
						Op  string `json:"op"`
						Ref string `json:"ref"`
					}
					_ = json.Unmarshal(hc.Args, &a)
					switch {
					case a.Op == "last" && a.Ref == "shell":
						raw = json.RawMessage(`{"tool":"shell","callId":"c-1","data":"ls out\n","bytes":7,"ref":"call:c-1"}`)
					case a.Op == "last" && a.Ref == "exec_command":
						raw = json.RawMessage(`{"tool":"shell","callId":"c-bin","data":"//8=","encoding":"base64","bytes":2,"ref":"call:c-bin"}`)
					default:
						raw = json.RawMessage(`{"tool":"read_file","callId":"c-2","data":"1\tfile line","bytes":12,"ref":"call:c-2"}`)
					}
				}
				h.send(codemodewire.FrameHostResponse, 10, f.ReqID, codemodewire.HostResponsePayload{
					OK:     true,
					Result: raw,
				})
			case codemodewire.FrameCellDone:
				if err := codemodewire.DecodePayload(f, &done1); err != nil {
					t.Fatalf("decode cell_done: %v", err)
				}
				goto gotShellShape
			}
		}
	gotShellShape:
		if !done1.OK {
			t.Fatalf("shell shape cell failed: %+v", done1)
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var out struct {
			ShellSetData           string `json:"shellSetData"`
			MCPHasData             bool   `json:"mcpHasData"`
			Output                 string `json:"output"`
			Stdout                 string `json:"stdout"`
			Text                   string `json:"text"`
			DataOutput             string `json:"dataOutput"`
			DataStdout             string `json:"dataStdout"`
			DataSameRef            bool   `json:"dataSameRef"`
			HasEnumStdout          bool   `json:"hasEnumStdout"`
			ShellJSONHasStdout     bool   `json:"shellJSONHasStdout"`
			BufStdout              string `json:"bufStdout"`
			BufStderr              string `json:"bufStderr"`
			BufHasEnumStdout       bool   `json:"bufHasEnumStdout"`
			BufHasEnumStderr       bool   `json:"bufHasEnumStderr"`
			BufJSONHasStdout       bool   `json:"bufJSONHasStdout"`
			HasEnumData            bool   `json:"hasEnumData"`
			HasEnumText            bool   `json:"hasEnumText"`
			LastShellStdout        string `json:"lastShellStdout"`
			LastShellData          string `json:"lastShellData"`
			LastShellBinStdout     string `json:"lastShellBinStdout"`
			LastShellBinData       string `json:"lastShellBinData"`
			LastShellHasEnumStdout bool   `json:"lastShellHasEnumStdout"`
			LastShellJSONHasStdout bool   `json:"lastShellJSONHasStdout"`
			LastReadStdout         string `json:"lastReadStdout"`
			LastReadData           string `json:"lastReadData"`
			LastReadHasEnumStdout  bool   `json:"lastReadHasEnumStdout"`
			LastReadJSONHasStdout  bool   `json:"lastReadJSONHasStdout"`
		}
		if err := json.Unmarshal(done1.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v (%s)", err, string(done1.Result))
		}
		if out.ShellSetData != "custom" || out.MCPHasData {
			t.Fatalf("shell .data setter or MCP .data scoping mismatch: %+v", out)
		}
		if out.Output != "ok\n" || out.Stdout != "ok\n" || out.Text != "ok\n" ||
			out.DataOutput != "ok\n" || out.DataStdout != "ok\n" || !out.DataSameRef ||
			out.HasEnumStdout || out.ShellJSONHasStdout ||
			out.HasEnumData || out.HasEnumText {
			t.Fatalf("shell result decoration mismatch: %+v", out)
		}
		if out.BufStdout != "buf-out\n" || out.BufStderr != "buf-err\n" ||
			!out.BufHasEnumStdout || !out.BufHasEnumStderr || !out.BufJSONHasStdout {
			t.Fatalf("buffered shell native stdout/stderr must remain enumerable: %+v", out)
		}
		if out.LastShellStdout != "ls out\n" || out.LastShellData != "ls out\n" || out.LastShellHasEnumStdout || out.LastShellJSONHasStdout ||
			out.LastShellBinStdout != "" || out.LastShellBinData != "//8=" ||
			out.LastReadStdout != "" || out.LastReadData != "1\tfile line" || out.LastReadHasEnumStdout || out.LastReadJSONHasStdout {
			t.Fatalf("artifacts.last stdout decoration mismatch: %+v", out)
		}
		if len(done1.WorkspaceSnapshot) == 0 {
			t.Fatal("expected non-empty WorkspaceSnapshot after binding shellRes")
		}

		// Restore the snapshot in a fresh worker to prove non-enumerable .data never causes circularity.
		h2 := startWorker(t, "test-getters-restore", 1)
		h2.send(codemodewire.FrameInit, 0, "init-restore", codemodewire.InitPayload{
			ProtocolVersion:   codemodewire.ProtocolVersion,
			BuildID:           "test-getters-restore",
			BootstrapJS:       bootstrapJS,
			WorkspaceSnapshot: done1.WorkspaceSnapshot,
		})
		if rf := h2.readFrame(); rf.Type != codemodewire.FrameReady {
			t.Fatalf("expected ready on restored worker, got %q", rf.Type)
		}
		done2, _ := evalWithRealBootstrap(t, h2, 1, `return { output: shellRes.output, bufStdout: bufShell.stdout, bufStderr: bufShell.stderr };`)
		if !done2.OK {
			t.Fatalf("restored worker cell failed: %+v", done2)
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var restored struct {
			Output    string `json:"output"`
			BufStdout string `json:"bufStdout"`
			BufStderr string `json:"bufStderr"`
		}
		if err := json.Unmarshal(done2.Result, &restored); err != nil || restored.Output != "ok\n" || restored.BufStdout != "buf-out\n" || restored.BufStderr != "buf-err\n" {
			t.Fatalf("restored shell results = %s (err=%v), want output=ok\\n bufStdout=buf-out\\n bufStderr=buf-err\\n", string(done2.Result), err)
		}

		// Verify frozen/non-extensible host return objects and throwing decorators never hang or crash.
		done3, _ := evalWithRealBootstrap(t, h2, 2, `
const orig = globalThis.__hostCall;
globalThis.__hostCall = () => Promise.resolve(Object.freeze({ output: "frozen" }));
try {
  const fr = await tools.shell({ command: "true", intent: "frozen" });
  globalThis.__hostCall = () => Promise.resolve({ get output() { throw new Error("boom-getter"); } });
  let caught = "";
  try { await tools.shell({ command: "true", intent: "throw" }); } catch (e) { caught = e.message; }
  return { frozenOut: fr.output, caught };
} finally {
  globalThis.__hostCall = orig;
}
`)
		if !done3.OK {
			t.Fatalf("frozen/throwing decorator cell failed: %+v", done3)
		}
		if !strings.Contains(string(done3.Result), `"frozenOut":"frozen"`) || !strings.Contains(string(done3.Result), `"caught":"boom-getter"`) {
			t.Fatalf("frozen/throwing decorator result = %s", string(done3.Result))
		}
	})
}

func TestWorker_BootstrapTextTimerAndProgressHelpers(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "test-helpers", 1)
	h.send(codemodewire.FrameInit, 0, "init-helpers", codemodewire.InitPayload{
		ProtocolVersion: codemodewire.ProtocolVersion,
		BuildID:         "test-helpers",
		BootstrapJS:     readEmbeddedBootstrapForWorkerTest(t),
	})
	if rf := h.readFrame(); rf.Type != codemodewire.FrameReady {
		t.Fatalf("expected ready, got %q", rf.Type)
	}

	for i, tc := range []struct {
		name  string
		code  string
		want  string
		calls []string
	}{
		{
			name: "lines drops the final newline and keeps blank lines",
			code: `return [lines("a\r\nb\n\nc\n"), lines("\n"), lines(""), lines(null)];`,
			want: `[["a","b","","c"],[""],[],[]]`,
		},
		{
			// A global pattern carries lastIndex from line to line unless it is reset.
			name: "grepLines returns each matching line with its number",
			code: `const text = "alpha\nbeta\nalpine\n"; return [grepLines(text, /al/g), grepLines(text, "^b"), grepLines(text, "z")];`,
			want: `[[{"line":1,"text":"alpha"},{"line":3,"text":"alpine"}],[{"line":2,"text":"beta"}],[]]`,
		},
		{
			name: "setTimeout runs its callback after the delay and clearTimeout stops it",
			code: `
const ran = [];
setTimeout((a, b) => ran.push(a + b), 7.9, "x", "y");
clearTimeout(setTimeout(() => ran.push("cleared"), 8));
const before = ran.length;
await sleep(9);
return [before, ran];
`,
			want:  `[0,["xy"]]`,
			calls: []string{`sleep {"ms":7}`, `sleep {"ms":8}`, `sleep {"ms":9}`},
		},
		{
			name: "log carries the active phase",
			code: `await log("early"); await phase("parse"); await log({ rows: 3 }); return null;`,
			want: `null`,
			calls: []string{
				`log {"message":"early","phase":""}`,
				`phase {"phase":"parse"}`,
				`log {"message":"{\"rows\":3}","phase":"parse"}`,
			},
		},
		{
			name: "communicate is refused inside a cell",
			code: `try { communicate("hi"); } catch (err) { return [err instanceof ToolError, err.tool, err.code]; }`,
			want: `[true,"communicate","outer_tool_only"]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done, calls := evalWithRealBootstrap(t, h, uint64(i+1), tc.code)
			if !done.OK {
				t.Fatalf("cell failed: %+v", done)
			}
			if got := string(done.Result); got != tc.want {
				t.Errorf("result = %s, want %s", got, tc.want)
			}
			var got []string
			for _, call := range calls {
				got = append(got, call.Method+" "+string(call.Args))
			}
			if !slices.Equal(got, tc.calls) {
				t.Errorf("host calls = %v, want %v", got, tc.calls)
			}
		})
	}
}
