//go:build evenerfuzz

package agent

import (
	"encoding/json"
	"testing"
	"time"
)

// FuzzLifecycleSequence bridges the stateful lifecycle sequence fuzzer
// (TestLifecycleSeqFuzz, a rapid.Check property) into a native `go test -fuzz`
// target so the WHOLE agent turn-loop / handleModelError / drain / compaction /
// delegate / job orchestration it drives counts toward fuzz-reachable coverage
// (the `^Fuzz` metric skips rapid Test* functions) and go-fuzz can mutate whole
// op sequences. Each input is a JSON-encoded lifecycleArtifact; it is decoded and
// CLAMPED to a structurally valid op sequence, then replayed through the same
// offline harness (deny env, fake clock, scripted adapter) and checked by the
// same oracles via lifecycleOracleRun. The seed corpus drives the big paths
// end-to-end — every handleModelError fault arm, web-search/thinking content,
// foreground+background shell, delegate, background delegate, goal, interrupt,
// steer, compaction, close — so replaying the seeds alone reaches deep into the
// orchestration; mutation explores from there.
func FuzzLifecycleSequence(f *testing.F) {
	seeds := []lifecycleArtifact{
		// A plain tool-using turn to completion.
		{Ops: []opRecord{{Code: int(opProcessInput), Script: []int{int(kindReadFile), int(kindFinal)}, Text: "hi"}}},
		// Every handleModelError arm (one fault per op, one-shot).
		{Ops: []opRecord{{Code: int(opLLMError), Script: []int{int(kindFinal)}, Text: "x", FaultKind: int(faultContentFilter)}}},
		{Ops: []opRecord{{Code: int(opLLMError), Script: []int{int(kindFinal)}, Text: "x", FaultKind: int(faultAuth)}}},
		{Ops: []opRecord{{Code: int(opLLMError), Script: []int{int(kindFinal)}, Text: "x", FaultKind: int(faultContextLength)}}},
		{Ops: []opRecord{{Code: int(opLLMError), Script: []int{int(kindFinal)}, Text: "x", FaultKind: int(faultRateLimit)}}},
		{Ops: []opRecord{{Code: int(opLLMError), Script: []int{int(kindFinal)}, Text: "x", FaultKind: int(faultServer)}}},
		// Web-search + thinking content responses (recordResponseUsage + classify).
		{Ops: []opRecord{
			{Code: int(opProcessInput), Script: []int{int(kindWebSearch)}, Text: "x"},
			{Code: int(opProcessInput), Script: []int{int(kindThinking), int(kindFinal)}, Text: "y"},
		}},
		// Foreground shell + forced compaction in one turn.
		{Ops: []opRecord{{Code: int(opProcessInput), Script: []int{int(kindShell), int(kindCompact), int(kindFinal)}, Text: "run"}}},
		// Leaf delegate + background shell + background delegate.
		{Ops: []opRecord{{Code: int(opDelegate), Script: []int{int(kindDelegate)}, Text: "task", ChildScript: []int{int(kindFinal)}}}},
		{Ops: []opRecord{{Code: int(opBackgroundShell), Script: []int{int(kindShellBackground)}, Text: "bg"}}},
		{Ops: []opRecord{{Code: int(opBackgroundDelegate), Script: []int{int(kindDelegate)}, Text: "bg", ChildScript: []int{int(kindText), int(kindFinal)}}}},
		// Many tool rounds in one turn (persistToolResults over several results),
		// then usage-bearing text (recordResponseUsage record branch) to completion.
		{Ops: []opRecord{
			{Code: int(opProcessInput), Script: []int{int(kindReadFile), int(kindGrep), int(kindGlob), int(kindShell), int(kindText), int(kindFinal)}, Text: "work"},
		}},
		// Multi-turn conversation with an awaiting turn, its reply, then an enqueue.
		{Ops: []opRecord{
			{Code: int(opProcessInput), Script: []int{int(kindText), int(kindAwait)}, Text: "q1"},
			{Code: int(opProcessInput), Script: []int{int(kindFinal)}, Text: "q2"},
			{Code: int(opEnqueue), Text: "q3"},
		}},
		// Goal set/run/clear, and interrupt+steer+close.
		{Ops: []opRecord{{Code: int(opSetGoal), Text: "goal"}, {Code: int(opProcessInput), Script: []int{int(kindFinal)}, Text: "go"}, {Code: int(opClearGoal)}}},
		{Ops: []opRecord{
			{Code: int(opProcessInterrupted), Script: []int{int(kindReadFile), int(kindReadFile)}, Text: "x", IntAt: 1},
			{Code: int(opSteer), Text: "steer"},
			{Code: int(opClose)},
		}},
	}
	for _, s := range seeds {
		b, err := json.Marshal(s)
		if err != nil {
			f.Fatalf("marshal seed: %v", err)
		}
		f.Add(b)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		var art lifecycleArtifact
		if err := json.Unmarshal(data, &art); err != nil {
			return // not a valid artifact encoding — skip (not a corpus failure)
		}
		art = clampLifecycleArtifact(art)
		if len(art.Ops) == 0 {
			return
		}
		if fl := lifecycleOracleRun(art); fl != nil {
			t.Fatalf("lifecycle oracle: %s", fl.Detail)
		}
	})
}

// clampLifecycleArtifact maps an arbitrary decoded artifact onto the structurally
// valid space drawLifecycleArtifact produces, so a mutated/garbage input can never
// panic the harness itself (only a genuine defect in the code under test can): the
// op count and per-op script/child lengths are bounded, op codes and fault/response
// kinds are folded into range, and structural ops (delegate / background shell /
// background delegate) get their required scripts re-derived — mirroring the rapid
// draw — so those spawn paths stay reachable regardless of the raw bytes.
func clampLifecycleArtifact(art lifecycleArtifact) lifecycleArtifact {
	const maxOps, maxScript, maxChild = 24, 5, 4
	if len(art.Ops) > maxOps {
		art.Ops = art.Ops[:maxOps]
	}
	for i := range art.Ops {
		op := &art.Ops[i]
		code := allLifecycleOps[nonNegMod(op.Code, len(allLifecycleOps))]
		op.Code = int(code)
		op.FaultKind = nonNegMod(op.FaultKind, int(numFaultKinds))
		if op.Dur < 0 {
			op.Dur = 0
		} else if op.Dur > int64(5*time.Minute) {
			op.Dur = int64(5 * time.Minute)
		}
		if len(op.Script) > maxScript {
			op.Script = op.Script[:maxScript]
		}
		for j := range op.Script {
			op.Script[j] = nonNegMod(op.Script[j], int(numResponseKinds))
		}
		if len(op.ChildScript) > maxChild {
			op.ChildScript = op.ChildScript[:maxChild]
		}
		for j := range op.ChildScript {
			op.ChildScript[j] = nonNegMod(op.ChildScript[j], int(numResponseKinds))
		}
		switch code {
		case opProcessInput, opProcessInterrupted, opLLMError:
			if len(op.Script) == 0 {
				op.Script = []int{int(kindFinal)}
			}
			if op.IntAt < 0 {
				op.IntAt = 0
			} else if op.IntAt > len(op.Script) {
				op.IntAt = len(op.Script)
			}
		case opDelegate, opBackgroundDelegate:
			op.Script = []int{int(kindDelegate)}
			if len(op.ChildScript) == 0 {
				op.ChildScript = []int{int(kindFinal)}
			}
		case opBackgroundShell:
			op.Script = []int{int(kindShellBackground)}
		default:
			op.Script = nil
			op.ChildScript = nil
		}
	}
	return art
}

// nonNegMod returns x mod n folded into [0,n) (never negative); 0 when n<=0.
func nonNegMod(x, n int) int {
	if n <= 0 {
		return 0
	}
	x %= n
	if x < 0 {
		x += n
	}
	return x
}

// FuzzLifecycleSeq is the COVERAGE-GUIDED counterpart to TestLifecycleSeqFuzz
// (Phase 10 W3). TestLifecycleSeqFuzz draws op sequences with rapid (uniform
// random); this target decodes the fuzzer's []byte into the SAME lifecycleArtifact
// and runs the SAME oracle, so Go's coverage-guided engine steers the byte stream
// into deep op interleavings (delegate-during-compaction-during-background-shell,
// the fault op mid-sequence) that uniform sampling rarely reaches. It adds no new
// oracle — its value is REACH. The byte->op decode is intentionally stable so the
// persisted corpus keeps its meaning across edits (append new ops, never reorder).
func FuzzLifecycleSeq(f *testing.F) {
	// Seeds: short, valid op programs spanning the families. Bytes are op-stream
	// instructions, not raw transcript — see seqReader.
	f.Add([]byte{0, 1, 0, 0})                            // one process_input
	f.Add([]byte{3, 8, 0, 0, 9, 0, 1, 0, 13})            // delegate, bg-shell-ish, close-ish
	f.Add([]byte{6, 12, 0, 0, 12, 0, 0, 1, 0, 0, 13})    // llm_error fault then input
	f.Add([]byte{20, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}) // many ops

	f.Fuzz(func(t *testing.T, data []byte) {
		art := decodeLifecycleArtifact(data)
		if fail := lifecycleOracleRun(art); fail != nil {
			t.Fatalf("lifecycle oracle (coverage-guided): %s", fail.Detail)
		}
	})
}

// seqReader is a stable cursor over the fuzzer's bytes. Out of bytes -> 0, so a
// short input decodes deterministically (and a longer one is a strict superset).
type seqReader struct {
	data []byte
	pos  int
}

func (r *seqReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

// intn returns next() reduced into [0,n). n<=0 yields 0.
func (r *seqReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

// decodeLifecycleArtifact maps bytes to a lifecycleArtifact, mirroring
// drawLifecycleArtifact's per-op field shapes (so a decoded program is always a
// legal artifact the oracle can run) but driven by the coverage-guided bytes.
func decodeLifecycleArtifact(data []byte) lifecycleArtifact {
	r := &seqReader{data: data}
	nOps := r.intn(24) + 1
	ops := make([]opRecord, 0, nOps)
	for i := 0; i < nOps; i++ {
		code := allLifecycleOps[r.intn(len(allLifecycleOps))]
		rec := opRecord{Code: int(code)}
		switch code {
		case opProcessInput, opProcessInterrupted, opLLMError:
			scriptLen := r.intn(5) + 1
			rec.Script = make([]int, scriptLen)
			for j := range rec.Script {
				rec.Script[j] = r.intn(int(numResponseKinds))
			}
			rec.Text = inputTexts[r.intn(len(inputTexts))]
			if code == opProcessInterrupted {
				rec.IntAt = r.intn(scriptLen + 1)
			}
		case opSteer, opEnqueue, opSetGoal:
			rec.Text = inputTexts[r.intn(len(inputTexts))]
		case opAdvanceClock:
			rec.Dur = int64(r.next()) * int64(time.Second) // 0..255s, within the rapid range
		case opDelegate, opBackgroundDelegate:
			rec.Script = []int{int(kindDelegate)}
			rec.Text = inputTexts[r.intn(len(inputTexts))]
			csLen := r.intn(4) + 1
			rec.ChildScript = make([]int, csLen)
			for j := range rec.ChildScript {
				rec.ChildScript[j] = r.intn(int(numResponseKinds))
			}
		case opBackgroundShell:
			rec.Script = []int{int(kindShellBackground)}
			rec.Text = inputTexts[r.intn(len(inputTexts))]
		}
		ops = append(ops, rec)
	}
	return lifecycleArtifact{Ops: ops, EnvSeed: uint64(r.next())}
}
