package codeworker_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
)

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
				name:      "llm.query_batched suggests llm.map",
				code:      `await llm.query_batched(["a"], (x) => x);`,
				wantHints: []string{"llm.query_batched", "llm.map", "query"},
			},
			{
				name:      "artifacts.readLines suggests artifacts.lines",
				code:      `await artifacts.readLines("artifact:1", { startLine: 1 });`,
				wantHints: []string{"artifacts.readLines", "artifacts.lines", "stat"},
			},
			{
				name:      "agents.delegate suggests agents.run",
				code:      `await agents.delegate({ prompt: "hi" });`,
				wantHints: []string{"agents.delegate", "agents.run", "spawn"},
			},
			{
				name:      "workspace.get suggests load",
				code:      `workspace.get("k");`,
				wantHints: []string{"workspace.get", "load", "keys"},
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

	t.Run("namespace proxies preserve enumeration and non-thenable Promise resolution", func(t *testing.T) {
		done, calls := evalWithRealBootstrap(t, h, nextGen(), `
const wsKeys = Object.keys(workspace).sort();
const llmKeys = Object.keys(llm).sort();
const artKeys = Object.keys(artifacts).sort();
const agKeys = Object.keys(agents).sort();
const resolved = await Promise.all([
  Promise.resolve(llm),
  Promise.resolve(artifacts),
  Promise.resolve(agents),
  Promise.resolve(workspace),
]);
return {
  wsKeys,
  llmKeys,
  artKeys,
  agKeys,
  sameRefs: resolved[0] === llm && resolved[1] === artifacts && resolved[2] === agents && resolved[3] === workspace,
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
			LLMKeys  []string `json:"llmKeys"`
			ArtKeys  []string `json:"artKeys"`
			AgKeys   []string `json:"agKeys"`
			SameRefs bool     `json:"sameRefs"`
		}
		if err := json.Unmarshal(done.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !out.SameRefs {
			t.Fatal("Promise.resolve(namespace) did not resolve to the namespace proxy itself")
		}
		if strings.Join(out.WSKeys, ",") != "budget,keys,reset" {
			t.Fatalf("workspace keys = %v, want [budget keys reset]", out.WSKeys)
		}
		if strings.Join(out.LLMKeys, ",") != "map,query" {
			t.Fatalf("llm keys = %v, want [map query]", out.LLMKeys)
		}
		if strings.Join(out.ArtKeys, ",") != "lines,read,search,stat" {
			t.Fatalf("artifacts keys = %v, want [lines read search stat]", out.ArtKeys)
		}
		if strings.Join(out.AgKeys, ",") != "run,send,spawn" {
			t.Fatalf("agents keys = %v, want [run send spawn]", out.AgKeys)
		}
	})

	t.Run("llm.query accepts object-form arguments and rejects malformed objects", func(t *testing.T) {
		done, calls := evalWithRealBootstrap(t, h, nextGen(), `
const res = await llm.query({ prompt: "classify log", model: "fast", max_tokens: 256, intent: "Classify" });
return res;
`)
		if !done.OK {
			t.Fatalf("object-form llm.query failed: %+v", done)
		}
		if len(calls) != 1 || calls[0].Method != "llm_query" {
			t.Fatalf("calls = %+v, want 1 llm_query call", calls)
		}
		var sent struct {
			Prompt    string `json:"prompt"`
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
			Intent    string `json:"intent"`
		}
		if err := json.Unmarshal(calls[0].Args, &sent); err != nil {
			t.Fatalf("unmarshal llm_query args: %v", err)
		}
		if sent.Prompt != "classify log" || sent.Model != "fast" || sent.MaxTokens != 256 || sent.Intent != "Classify" {
			t.Fatalf("llm.query object-form sent %+v, want prompt='classify log' model='fast' max_tokens=256", sent)
		}

		badDone, badCalls := evalWithRealBootstrap(t, h, nextGen(), `await llm.query({ text: "missing prompt key" });`)
		if badDone.OK {
			t.Fatalf("expected error for object without prompt key, got OK=%s", string(badDone.Result))
		}
		if len(badCalls) != 0 {
			t.Fatalf("expected zero host RPCs on malformed llm.query object, got %d", len(badCalls))
		}
		if !strings.Contains(badDone.Error, "prompt") {
			t.Errorf("malformed llm.query error %q missing 'prompt'", badDone.Error)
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

		// Valid camelCase options still reach the host unchanged.
		okDone, okCalls := evalWithRealBootstrap(t, h, nextGen(), `
const [st, rd, ln, sr] = await Promise.all([
  artifacts.stat("artifact:1"),
  artifacts.read("artifact:1", { offsetBytes: 12, maxBytes: 40000 }),
  artifacts.lines("artifact:1", { startLine: 5, count: 20 }),
  artifacts.search("artifact:1", "ERR", { limit: 10, ignoreCase: true, contextLines: 2 }),
]);
return { st, rd, ln, sr };
`)
		if !okDone.OK {
			t.Fatalf("valid camelCase artifacts.* calls failed: %+v", okDone)
		}
		if len(okCalls) != 4 {
			t.Fatalf("valid artifacts.* host RPCs = %d, want 4", len(okCalls))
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
		// Barrier-free proof: fast item completed stage 2 BEFORE slow item entered stage 2.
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

	t.Run("agents.send and delegation_allowance forward cleanly and validate client-side", func(t *testing.T) {
		done, calls := evalWithRealBootstrap(t, h, nextGen(), `
const r1 = await agents.run({ prompt: "leaf task", delegation_allowance: 0, intent: "Run leaf" });
const r2 = await agents.send("dlg_123", "fix finding 1", { timeout_ms: 5000, intent: "Send fix", phase: "fix-1" });
return { r1, r2 };
`)
		if !done.OK {
			t.Fatalf("agents.run/send cell failed: %+v", done)
		}
		if len(calls) != 2 || calls[0].Method != "agent_run" || calls[1].Method != "agent_send" {
			t.Fatalf("calls = %+v, want [agent_run, agent_send]", calls)
		}
		var runArgs struct {
			DelegationAllowance *int `json:"delegation_allowance"`
		}
		if err := json.Unmarshal(calls[0].Args, &runArgs); err != nil || runArgs.DelegationAllowance == nil || *runArgs.DelegationAllowance != 0 {
			t.Fatalf("agent_run args = %s, want delegation_allowance=0", string(calls[0].Args))
		}
		var sendArgs struct {
			DelegateID string `json:"delegate_id"`
			Message    string `json:"message"`
			TimeoutMS  int    `json:"timeout_ms"`
			Intent     string `json:"intent"`
			Phase      string `json:"phase"`
		}
		if err := json.Unmarshal(calls[1].Args, &sendArgs); err != nil {
			t.Fatalf("unmarshal agent_send args: %v", err)
		}
		if sendArgs.DelegateID != "dlg_123" || sendArgs.Message != "fix finding 1" || sendArgs.TimeoutMS != 5000 || sendArgs.Phase != "fix-1" {
			t.Fatalf("agent_send args = %+v", sendArgs)
		}

		for _, badCode := range []string{
			`await agents.send("", "msg");`,
			`await agents.send("dlg_1", "msg", { timeout_ms: 0 });`,
			`await agents.send("dlg_1", "msg", { timeout_ms: -5 });`,
			`await agents.send("dlg_1", "msg", { timeout_ms: "5000" });`,
		} {
			badDone, badCalls := evalWithRealBootstrap(t, h, nextGen(), badCode)
			if badDone.OK || len(badCalls) != 0 {
				t.Fatalf("%s must fail client-side with 0 RPCs: ok=%v calls=%d", badCode, badDone.OK, len(badCalls))
			}
		}
	})

	t.Run("scheduleDAG detects cycles and missing deps upfront, maximizes parallelism, and skips downstream on collect", func(t *testing.T) {
		done, calls := evalWithRealBootstrap(t, h, nextGen(), `
// 1. Cycle rejected before running a single task.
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

// 2. Missing dep rejected before running a single task.
let missingErr = null;
try {
  await scheduleDAG([{ id: "a", deps: ["ghost"] }], { run: () => {} });
} catch (e) {
  missingErr = { name: e.name, kind: e.kind, msg: e.message };
}

// 3. Maximal concurrency: a & b start together, c waits for a+b and gets depResults.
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

// 4. Collect mode marks failed node and skips its transitive downstream without running them.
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

	t.Run("pass-through errors rethrow even under on_error collect and store merge helpers work", func(t *testing.T) {
		done, _ := evalWithRealBootstrap(t, h, nextGen(), `
const lim = new LimitError("budget exhausted", { code: "budget_exceeded" });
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

// store.append / addSet / merge
store.append("events_log", "e1");
store.append("events_log", "e2");
store.addSet("seen_set", { id: "x", v: 1 }, (o) => o.id);
store.addSet("seen_set", { id: "x", v: 2 }, (o) => o.id);
store.addSet("seen_set", { id: "y", v: 3 }, (o) => o.id);
store.merge("status_map", { a: 1 });
store.merge("status_map", { b: 2 });
store.merge("max_rank", 2, (cur, d) => Math.max(cur || 0, d));
store.merge("max_rank", 1, (cur, d) => Math.max(cur || 0, d));

return {
  ptLim: isPassThroughError(lim),
  ptTool: isPassThroughError(toolErr),
  ptCancel: isPassThroughError(cancelErr),
  pipeRethrew,
  dagRethrew,
  log: load("events_log"),
  set: load("seen_set"),
  smap: load("status_map"),
  rank: load("max_rank"),
};
`)
		if !done.OK {
			t.Fatalf("pass-through / store merge cell failed: %+v", done)
		}
		//nolint:tagliatelle // Decodes camelCase properties returned by JS test cells.
		var out struct {
			PtLim       bool           `json:"ptLim"`
			PtTool      bool           `json:"ptTool"`
			PtCancel    bool           `json:"ptCancel"`
			PipeRethrew string         `json:"pipeRethrew"`
			DagRethrew  string         `json:"dagRethrew"`
			Log         []string       `json:"log"`
			Set         []any          `json:"set"`
			Smap        map[string]int `json:"smap"`
			Rank        int            `json:"rank"`
		}
		if err := json.Unmarshal(done.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !out.PtLim || out.PtTool || !out.PtCancel {
			t.Fatalf("passThrough flags = %+v, want true/false/true", out)
		}
		if out.PipeRethrew != "LimitError:budget" || out.DagRethrew != "ToolError:cancelled" {
			t.Fatalf("rethrow = pipe:%q dag:%q", out.PipeRethrew, out.DagRethrew)
		}
		if strings.Join(out.Log, ",") != "e1,e2" || len(out.Set) != 2 || out.Smap["a"] != 1 || out.Smap["b"] != 2 || out.Rank != 2 {
			t.Fatalf("store merge results = %+v", out)
		}
	})

	t.Run("llm.query cache/repair and agents.run budget forward and validate client-side", func(t *testing.T) {
		done, calls := evalWithRealBootstrap(t, h, nextGen(), `
await llm.query("vote", { cache: false, repair: false, model: "fast" });
await agents.run({ prompt: "scoped", budget: { max_tokens: 50000, max_llm_queries: 4, wallclock_ms: 30000 } });
return { ok: true };
`)
		if !done.OK {
			t.Fatalf("cache/budget forwarding failed: %+v", done)
		}
		if len(calls) != 2 {
			t.Fatalf("calls = %d, want 2", len(calls))
		}
		var qArgs struct {
			Cache  *bool `json:"cache"`
			Repair *bool `json:"repair"`
		}
		if err := json.Unmarshal(calls[0].Args, &qArgs); err != nil || qArgs.Cache == nil || *qArgs.Cache || qArgs.Repair == nil || *qArgs.Repair {
			t.Fatalf("llm_query args = %s, want cache=false repair=false", string(calls[0].Args))
		}
		var aArgs struct {
			Budget struct {
				MaxTokens     int64 `json:"max_tokens"`
				MaxLLMQueries int   `json:"max_llm_queries"`
				WallclockMS   int   `json:"wallclock_ms"`
			} `json:"budget"`
		}
		if err := json.Unmarshal(calls[1].Args, &aArgs); err != nil || aArgs.Budget.MaxTokens != 50000 || aArgs.Budget.MaxLLMQueries != 4 || aArgs.Budget.WallclockMS != 30000 {
			t.Fatalf("agent_run budget args = %s", string(calls[1].Args))
		}

		for _, badCode := range []string{
			`await agents.run({ prompt: "x", budget: "bad" });`,
			`await agents.run({ prompt: "x", budget: { max_tokens: -1 } });`,
			`await agents.run({ prompt: "x", budget: { wallclock_ms: 0 } });`,
		} {
			badDone, badCalls := evalWithRealBootstrap(t, h, nextGen(), badCode)
			if badDone.OK || len(badCalls) != 0 {
				t.Fatalf("%s must fail client-side with 0 RPCs: ok=%v calls=%d", badCode, badDone.OK, len(badCalls))
			}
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
const rf = await tools.read_file({ file_path: "a.txt", intent: "test" });
return {
  shSame: sh.text === sh.stdout,
  shHasEnumText: Object.keys(sh).includes("text"),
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
			RfRaw         string `json:"rfRaw"`
			RfHasEnumRaw  bool   `json:"rfHasEnumRaw"`
		}
		if err := json.Unmarshal(done.Result, &out); err != nil {
			t.Fatalf("unmarshal result: %v (%s)", err, string(done.Result))
		}
		if !out.ShSame || out.ShHasEnumText {
			t.Fatalf("shell getter mismatch: %+v, want ShSame=true ShHasEnumText=false", out)
		}
		if out.RfRaw != "alpha\n\tbeta\ngamma" || out.RfHasEnumRaw {
			t.Fatalf("read_file raw getter mismatch: %+v, want RfRaw=%q RfHasEnumRaw=false", out, "alpha\n\tbeta\ngamma")
		}
	})

	t.Run("Promise.all over 40 tools.* calls queues client-side to <=16 in-flight", func(t *testing.T) {
		h.send(codemodewire.FrameEvalCell, 2, "cell-queue", codemodewire.EvalCellPayload{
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
			h.send(codemodewire.FrameHostResponse, 2, f.ReqID, codemodewire.HostResponsePayload{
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
					// Drain one wave of pending calls after verifying whether more arrived.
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
}
