package contextmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"pgregory.net/rapid"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/llm"
)

// FuzzCheckpointExtract drives the checkpoint parse seam
// (extractCheckpointConversation + extractCheckpointWorkingNotes), which spans
// markdown-section parsing and the JSON-tag fallback (json.Unmarshal of the
// <conversation>/<user_messages>/… payloads). Input is arbitrary checkpoint
// text. Beyond no-panic it asserts a render→extract→render fixed point: the
// cleaned conversation, rendered with this package's own renderer and re-parsed,
// recovers the same entries — proving the writer and reader agree.
func FuzzCheckpointExtract(f *testing.F) {
	seeds := []string{
		"## Conversation\n\n### User\n\n```text\nhello\n```\n\n### Agent\n\n```text\nhi there\n```\n",
		"<conversation>[{\"role\":\"user\",\"text\":\"a\"},{\"role\":\"agent\",\"text\":\"b\"}]</conversation>",
		"<user_messages>[\"task one\"]</user_messages>\n<agent_responses>[\"did it\"]</agent_responses>",
		"## Working Notes\n\n### Note\n\n```text\nremember this\n```\n",
		"Original task: build the thing\n",
		"plain text with no structure",
		"",
		"## Conversation\n\n### Agent\n\n```````text\n``` nested fence\n```````\n",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, text string) {
		entries := extractCheckpointConversation(text)
		_ = extractCheckpointWorkingNotes(text)

		// Render the cleaned entries back to markdown and re-extract: the
		// renderer + markdown parser must form a fixed point.
		rendered := renderCheckpointConversation(entries)
		roundTripped := extractCheckpointConversation(rendered)

		// renderCheckpointConversation re-cleans, so compare against the same
		// cleaning applied to the original extraction.
		want := cleanCheckpointConversation(entries)
		if len(want) == 0 && len(roundTripped) == 0 {
			return
		}
		if !reflect.DeepEqual(want, roundTripped) {
			t.Fatalf("checkpoint conversation render/extract not a fixed point:\n want=%#v\n got =%#v\n rendered=%q",
				want, roundTripped, rendered)
		}
	})
}

// TestCompactionSeqFuzz is roadmap item 8.3's compaction/context-manager
// stateful model. Every non-crash bug this project has hit has been a STATE
// bug, and the context manager's deterministic checkpoint (Layer 3) is the
// surface behind what survives a reload after compaction. The existing unit
// tests each pin ONE checkpoint of ONE hand-built history; none drives the
// real accumulate -> compact -> continue -> compact-again loop and checks
// invariants that must hold ACROSS the whole SEQUENCE.
//
// This rapid state machine does. It draws a sequence of legal session
// transitions — adding user turns, assistant text, working notes, paired
// tool-call/result rounds, and terminal communicate replies — building real
// schema.Turn history one op at a time, and interleaves compactions driven
// through the production /compact entry point (Manager.ForceCompact with a nil
// LLM client, which runs exactly the deterministic checkpoint layer). After
// each op it checks, weakest-first:
//
//	I1 (length monotonicity / shrink-only): every non-compact op strictly grows
//	   history (we always append a turn); a compact op never grows it. Together
//	   these prove history length shrinks ONLY across a compaction — never
//	   spontaneously.
//	I2 (single checkpoint, at the front): at most one TurnCheckpoint exists in
//	   history at any time, and when present it is at index 0. A compaction folds
//	   any prior checkpoint into the new one (cutoff>=1), and continuation appends
//	   to the tail, so the checkpoint is never duplicated or buried — the property
//	   a reload depends on.
//	I3 (no orphaned tool result): walking history in order, every tool result
//	   references a tool call that appeared EARLIER. Compaction must never drop an
//	   assistant tool call while keeping its result — safeCutoff guarantees the
//	   preserved tail never STARTS with a bare tool-result turn, so call/result
//	   pairs are never split.
//	I4 (no dangling tool call): symmetrically, every assistant tool call has a
//	   matching result somewhere in history — a call+result pair is compacted as a
//	   unit (both in the dropped prefix or both in the kept tail), never half.
//	I5 (retained content survives, even across REPEATED compaction): every user
//	   message, every terminal agent reply, and every working note ever added
//	   still appears verbatim in the current history — either live in the tail or
//	   folded into the checkpoint, which on re-compaction re-extracts and
//	   re-renders conversation + working notes so they survive each pass.
//	I6 (preserved tail is verbatim): after a compaction that produced a
//	   checkpoint, the turns after the checkpoint are a byte-identical suffix of
//	   the pre-compaction history — recent turns are carried through untouched.
//	I7 (checkpoint is deterministic): running the pure checkpoint extractor twice
//	   on the same history yields identical content (timestamps aside) — the
//	   property that makes a checkpoint reproducible on reload.
//
// The op table only proposes transitions the real session could emit (paired
// call/result turns, end_turn communicate replies), so generated histories are
// always legal shapes, not arbitrary bytes.
//
// Run hard with: EVENER_FUZZ_TESTS=1 go test -run '^TestCompactionSeqFuzz$' -rapid.checks=5000 .
// Steps are bounded and tokens kept small so the checkpoint's char budget never
// sheds content (which would otherwise be a legitimate, by-design loss the
// survival invariant must not mistake for a bug).
//
// SCOPE: the LLM summarization layer (Layer 4) is intentionally excluded. Its
// output is model-generated prose with no deterministic content contract, so it
// cannot be asserted at the unit level without mocking the very logic under
// test. The deterministic checkpoint layer IS the state-preserving surface and
// is exercised through its real ForceCompact entry point.
// evener:fuzz rapid
func TestCompactionSeqFuzz(t *testing.T) {
	if os.Getenv("EVENER_FUZZ_TESTS") != "1" {
		t.Skip("fuzz: skipped by default; run `make test-fuzz`, or EVENER_FUZZ_TESTS=1 go test ./agent/internal/contextmgr -run TestCompactionSeqFuzz -count=1 -v")
	}
	rapid.Check(t, func(rt *rapid.T) {
		m := newCompactionModel(rapid.IntRange(1, 4).Draw(rt, "preserveRecent"))
		steps := rapid.IntRange(1, 25).Draw(rt, "steps")
		for i := range steps {
			op := rapid.SampledFrom(compactionOps).Draw(rt, "op")
			lenBefore := len(m.history)
			m.applyOp(rt, op, i)
			if op == opCompact {
				if len(m.history) > lenBefore {
					rt.Fatalf("step %d: compaction GREW history %d -> %d", i, lenBefore, len(m.history))
				}
			} else if len(m.history) <= lenBefore {
				rt.Fatalf("step %d: add op %d did not grow history (was %d, now %d)", i, op, lenBefore, len(m.history))
			}
			m.checkInvariants(rt, i)
		}
	})
}

// --- op vocabulary ---

type compactionOp int

const (
	opAddUser compactionOp = iota
	opAddAck
	opAddNote
	opAddEdit
	opAddRead
	opAddCommunicate
	opCompact
)

var compactionOps = []compactionOp{
	opAddUser, opAddAck, opAddNote, opAddEdit, opAddRead, opAddCommunicate, opCompact,
}

// --- the model ---

type compactionModel struct {
	history        []schema.Turn
	preserveRecent int
	cm             *Manager

	userTokens  []string // verbatim user message tokens that must survive
	agentTokens []string // terminal communicate reply tokens that must survive
	noteTokens  []string // working-note tokens that must survive

	ctr int
}

func newCompactionModel(preserveRecent int) *compactionModel {
	cm := NewManager(testProfile("openai", "test", 1_000_000), nil, newAuxCaller(nil))
	cm.PreserveRecentTurns = preserveRecent
	return &compactionModel{preserveRecent: preserveRecent, cm: cm}
}

func noopEmit(events.EventKind, events.EventData) {}

func (m *compactionModel) applyOp(rt *rapid.T, op compactionOp, step int) {
	switch op {
	case opAddUser:
		appendUserTurn(&m.history, &m.userTokens, &m.ctr)

	case opAddAck:
		appendAckTurn(&m.history)

	case opAddNote:
		appendNoteTurn(&m.history, &m.noteTokens, &m.ctr)

	case opAddEdit:
		appendEditRound(&m.history, &m.ctr)

	case opAddRead:
		appendReadRound(&m.history, &m.ctr)

	case opAddCommunicate:
		appendCommunicateRound(&m.history, &m.agentTokens, &m.ctr)

	case opCompact:
		m.compact(rt, step)
	}
}

// compact runs the production /compact entry point and verifies the
// compaction-step-local invariants (I6 tail-verbatim, I7 determinism, plus the
// checkpoint header and safeCutoff tail-head guarantees).
func (m *compactionModel) compact(rt *rapid.T, step int) {
	before := cloneHistory(m.history)

	// I7: the pure checkpoint extractor is deterministic on identical input
	// (timestamps aside — checkpoint stamps the new turn with time.Now()).
	if _, ok := deterministicCheckpoint(rt, step, before, m.preserveRecent); !ok {
		return
	}

	m.cm.ForceCompact(context.Background(), &m.history, "", noopEmit)
	after := m.history

	if len(after) == 0 || after[0].Kind != schema.TurnCheckpoint {
		// No compaction happened (history too short, or safeCutoff backed off
		// the whole prefix). Length-shrink is checked by the caller.
		return
	}

	txt := after[0].Message.Text()
	if !strings.Contains(txt, "[CONTEXT CHECKPOINT]") || !strings.Contains(txt, "[END CHECKPOINT]") {
		rt.Fatalf("step %d: checkpoint turn missing header/footer: %q", step, txt)
		return
	}

	// I6: the kept tail is a byte-identical suffix of the pre-compaction history.
	tail := after[1:]
	if len(tail) > len(before) {
		rt.Fatalf("step %d: tail (%d) longer than pre-compaction history (%d)", step, len(tail), len(before))
		return
	}
	wantTail := before[len(before)-len(tail):]
	if !reflect.DeepEqual(tail, wantTail) {
		rt.Fatalf("step %d: preserved tail is not a verbatim suffix of pre-compaction history", step)
		return
	}

	// safeCutoff guarantee: the tail never STARTS with a bare tool/steering turn
	// (its tool call would be orphaned in the dropped prefix).
	requireSafeTailHead(rt, step, tail)
}

// --- invariants checked over the whole history after every op ---

func (m *compactionModel) checkInvariants(rt *rapid.T, step int) {
	// I2: at most one checkpoint, and it lives at index 0.
	checkpoints := 0
	for idx, t := range m.history {
		if t.Kind == schema.TurnCheckpoint {
			checkpoints++
			if idx != 0 {
				rt.Fatalf("step %d: checkpoint at index %d, must be 0", step, idx)
				return
			}
		}
	}
	if checkpoints > 1 {
		rt.Fatalf("step %d: %d checkpoint turns in history, want <=1", step, checkpoints)
		return
	}

	// I3/I4: every tool result references an earlier call, and every call has a result.
	requireToolCallPairing(rt, step, m.history)

	// I5: all retained content survives, including across repeated compaction.
	requireTrackedTokens(rt, step, m.history, m.userTokens, m.agentTokens, m.noteTokens)
}

// This file fuzzes the compaction / context-management core of the contextmgr
// package: the deterministic checkpoint distiller (collectCheckpointData +
// formatCheckpoint), the LLM summarizer (summarizeFold), and the
// pluggable ManageContext strategy (SessionLogStrategy).
//
// All new top-level identifiers are prefixed with the lane token "ctxmgr_" so
// this file never collides with a sibling fuzz lane editing the same package. It
// reuses existing package test helpers (communicateCall, fakeStrategyHost,
// testOpenAIProfileWithContextWindow, NewManager, ...) and the shared
// agenttest.ScriptedAdapter rather than redefining them.

// ctxmgr_richHistorySeed is a hand-built byte payload that ctxmgr_buildHistory
// decodes into a history covering every turn shape and tool branch the
// compaction code inspects. Used as a seed so the reproducible seed-replay walks
// the full distiller rather than a thin subset.
var ctxmgr_richHistorySeed = []byte("\x00\x17original task: fix auth\x03\x00\x0a/a/edit.go\x03\x01\x0b/a/write.go\x03\x02\x0c/a/patchA.go\x0c/a/patchB.go\x03\x03\x09using-git\x03\x04\x0a/a/read.go\x03\x05\x07pattern\x04\x05query\x06\x0dgo test ./...\x010\x05\x11here is my answer\x02\x51this is a fairly long analytical note about the debugging approach used here okay\x07\x0fagent said this\x0ekeep this note\x08\x0dprior summary\x09\x0csystem steer\x0a\x07visible\x10hidden reasoning\x01\x09older msg")

// ctxmgr_reader is a tiny cursor over fuzzer bytes used to build varied but
// well-formed transcript/turn state deterministically.
type ctxmgr_reader struct {
	b []byte
	i int
}

func (r *ctxmgr_reader) byte() byte {
	if r.i >= len(r.b) {
		return 0
	}
	v := r.b[r.i]
	r.i++
	return v
}

func (r *ctxmgr_reader) more() bool { return r.i < len(r.b) }

// str reads a length-prefixed string of at most limit bytes.
func (r *ctxmgr_reader) str(limit int) string {
	if limit <= 0 {
		return ""
	}
	n := int(r.byte()) % (limit + 1)
	if n == 0 {
		return ""
	}
	out := make([]byte, 0, n)
	for range n {
		out = append(out, r.byte())
	}
	return string(out)
}

// ctxmgr_buildHistory turns fuzzer bytes into a plausible conversation history.
// It emits every turn shape the compaction code inspects: plain and
// compaction-framed user input, assistant text (working-note candidates),
// assistant tool calls for each file/shell/skill/web-search branch, matched
// tool-result turns (communicate + shell), thinking parts, checkpoints,
// summaries, and steering turns.
func ctxmgr_buildHistory(r *ctxmgr_reader) []schema.Turn {
	var history []schema.Turn
	id := 0
	nextID := func() string {
		id++
		return "call_" + string(rune('a'+id%26)) + strings.Repeat("x", id%3)
	}
	const maxTurns = 60
	for r.more() && len(history) < maxTurns {
		switch r.byte() % 12 {
		case 0: // plain user input
			history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User(r.str(300))))
		case 1: // old-format compaction stored as user input
			text := "[CONTEXT CHECKPOINT]\n## Conversation\n\n### User\n\n```text\n" + r.str(120) + "\n```\n"
			history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User(text)))
		case 2: // assistant analytical text (working-note candidate when long)
			history = append(history, schema.NewTurn(schema.TurnAssistant, llm.Assistant(r.str(400))))
		case 3: // assistant tool call
			history = append(history, schema.NewTurn(schema.TurnAssistant, ctxmgr_toolCallMsg(r, nextID())))
		case 4: // assistant web search part
			msg := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{Query: r.str(40), Raw: json.RawMessage(`{}`)}},
			}}
			history = append(history, schema.NewTurn(schema.TurnAssistant, msg))
		case 5: // communicate pair: assistant call + matching terminal result
			cid := nextID()
			msg := r.str(200)
			history = append(history,
				schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: new(agenttest.CommunicateCall(cid, msg))},
				}}),
				schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(cid, "communicate", "ok", false)),
			)
		case 6: // shell pair: assistant call + matching result carrying an exit code
			cid := nextID()
			args, _ := json.Marshal(map[string]any{"command": r.str(80)})
			history = append(history,
				schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: cid, Name: "shell", Arguments: args, Type: "function"}},
				}}),
				schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(cid, "shell", "exit_code="+r.str(4)+"\noutput", false)),
			)
		case 7: // checkpoint turn with framed conversation + working notes
			text := "[CONTEXT CHECKPOINT]\n## Conversation\n\n### Agent\n\n```text\n" + r.str(120) + "\n```\n## Working Notes\n\n### Note\n\n```text\n" + r.str(80) + "\n```\n[END CHECKPOINT]\n"
			history = append(history, schema.NewTurn(schema.TurnCheckpoint, llm.User(text)))
		case 8: // summary turn
			history = append(history, schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\n"+r.str(200)+"\n[END SUMMARY]")))
		case 9: // steering
			history = append(history, schema.NewTurn(schema.TurnSteering, llm.User(r.str(120))))
		case 10: // assistant thinking part
			msg := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: r.str(80)},
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: r.str(200)}},
			}}
			history = append(history, schema.NewTurn(schema.TurnAssistant, msg))
		case 11: // deprecated TurnTool with a plain tool result
			cid := nextID()
			history = append(history, schema.NewTurn(schema.TurnTool, llm.ToolResultNamed(cid, r.str(20), r.str(120), false)))
		}
	}
	return history
}

// ctxmgr_toolCallMsg builds an assistant message carrying a single tool call for
// one of the file/skill tools collectCheckpointData recognizes.
//
//go:fix inline
func ctxmgr_toolCallMsg(r *ctxmgr_reader, id string) llm.Message {
	var name string
	var args map[string]any
	switch r.byte() % 6 {
	case 0:
		name, args = "edit_file", map[string]any{"file_path": r.str(60)}
	case 1:
		name, args = "write_file", map[string]any{"file_path": r.str(60)}
	case 2:
		name = "apply_patch"
		args = map[string]any{"patch": "*** Update File: " + r.str(40) + "\n*** Add File: " + r.str(40) + "\n"}
	case 3:
		name, args = "use_skill", map[string]any{"skill_name": r.str(30)}
	case 4:
		name, args = "read_file", map[string]any{"file_path": r.str(60)}
	default:
		name, args = "grep", map[string]any{"pattern": r.str(30)}
	}
	raw, _ := json.Marshal(args)
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: id, Name: name, Arguments: raw, Type: "function"}},
	}}
}

// ctxmgr_faultResponder returns a ScriptedAdapter.FaultResponder that fails
// roughly one call in four, deterministically, from a plan of fuzzer bytes —
// mirroring fuzz/fault's Schedule sparsity while using its exported ErrInjected
// on the adapter seam (Schedule.trip itself is unexported). An empty plan
// injects nothing, so the success path still runs.
func ctxmgr_faultResponder(plan []byte) func(req llm.Request) error {
	n := 0
	return func(_ llm.Request) error {
		if len(plan) == 0 {
			return nil
		}
		b := plan[n%len(plan)]
		n++
		if b%4 != 0 {
			return nil
		}
		return fault.ErrInjected
	}
}

// ctxmgr_scriptedClient builds an llm.Client whose single provider answers with
// reply, failing calls per the fault plan. The provider name matches the
// profile's own id so summarizeFold's routes resolve to it.
func ctxmgr_scriptedClient(provider, reply string, plan []byte) *llm.Client {
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{
		Provider: provider,
		Responder: func(req llm.Request) llm.Response {
			return llm.Response{Model: req.Model, Message: llm.Assistant(reply)}
		},
		FaultResponder: ctxmgr_faultResponder(plan),
	})
	return client
}

// ctxmgr_msgFingerprint captures a turn's kind and full message content
// (excluding the nondeterministic Turn.Timestamp) so two runs can be compared
// for determinism.
func ctxmgr_msgFingerprint(t schema.Turn) string {
	b, _ := json.Marshal(t.Message)
	return string(t.Kind) + "\x00" + string(b)
}

func ctxmgr_fingerprints(h []schema.Turn) []string {
	out := make([]string, len(h))
	for i, t := range h {
		out[i] = ctxmgr_msgFingerprint(t)
	}
	return out
}

// ctxmgr_countToolParts independently counts the tool-call and web-search parts
// in the assistant turns of history[:cutoff] — the exact set
// collectCheckpointData tallies into toolCounts.
func ctxmgr_countToolParts(history []schema.Turn, cutoff int) int {
	n := 0
	for i := 0; i < cutoff && i < len(history); i++ {
		if history[i].Kind != schema.TurnAssistant {
			continue
		}
		for _, p := range history[i].Message.Content {
			switch p.Kind {
			case llm.ContentWebSearch:
				n++
			case llm.ContentToolCall:
				if p.ToolCall != nil {
					n++
				}
			}
		}
	}
	return n
}

// FuzzCtxmgrCheckpointData drives the deterministic checkpoint distiller —
// collectCheckpointData (which walks history[:cutoff] extracting modified files,
// tool counts, shell results, conversation, and working notes) and
// formatCheckpoint (which renders that into the [CONTEXT CHECKPOINT] block within
// a char budget, shedding oldest content first).
//
// Oracles (never bare no-panic):
//   - collectCheckpointData is deterministic (same input → DeepEqual output).
//   - count preservation: sumCounts(toolCounts) equals an independent count of
//     the tool-call + web-search parts in the walked prefix, so no call is
//     dropped or double-counted.
//   - formatCheckpoint is deterministic and always emits the exact frame
//     ("[CONTEXT CHECKPOINT]\n" … "[END CHECKPOINT]\n").
//   - the metadata (files modified, per-tool counts, activated skills) survives
//     into the rendered checkpoint verbatim, unless it alone exceeds the budget:
//     then the checkpoint carries the truncation marker and the transcript
//     pointer stays at its head.
func FuzzCtxmgrCheckpointData(f *testing.F) {
	f.Add([]byte("\x00\x05hello\x03\x03cat\x05\x04msg1"), uint8(3), "sess-1")
	f.Add([]byte("\x03\x00\x06/x/y.go\x06\x02ls\x040"), uint8(2), "")
	f.Add([]byte{}, uint8(0), "")
	f.Add([]byte("\x07data\x08sum\x09steer\x0a\x02hi\x04think"), uint8(4), "S")
	// A rich, hand-built history exercising every collectCheckpointData branch
	// (edit/write/apply_patch/read/grep/use_skill/shell/communicate/web_search/
	// thinking/checkpoint/summary/steering), walked to the very end (cutoff=all).
	f.Add(ctxmgr_richHistorySeed, uint8(255), "sess-rich")

	f.Fuzz(func(t *testing.T, data []byte, cutoffSel uint8, sessionID string) {
		r := &ctxmgr_reader{b: data}
		history := ctxmgr_buildHistory(r)

		cutoff := 0
		if len(history) > 0 {
			cutoff = int(cutoffSel) % (len(history) + 1)
		}
		const resultTool = "communicate"

		got := collectCheckpointData(history, cutoff, resultTool)
		again := collectCheckpointData(history, cutoff, resultTool)
		if !reflect.DeepEqual(got, again) {
			t.Fatalf("collectCheckpointData not deterministic")
		}

		// Count preservation: no tool call or web-search part is dropped.
		if sum, want := sumCounts(got.toolCounts), ctxmgr_countToolParts(history, cutoff); sum != want {
			t.Fatalf("toolCounts sum=%d want=%d", sum, want)
		}

		meta := &CompactionMeta{SessionID: sessionID}

		cp := formatCheckpoint(got, meta, 60_000)
		if cp2 := formatCheckpoint(got, meta, 60_000); cp != cp2 {
			t.Fatalf("formatCheckpoint not deterministic")
		}
		if !strings.HasPrefix(cp, "[CONTEXT CHECKPOINT]\n") {
			t.Fatalf("checkpoint missing opening frame: %q", cp[:min(40, len(cp))])
		}
		if !strings.HasSuffix(cp, "[END CHECKPOINT]\n") {
			t.Fatalf("checkpoint missing closing frame: %q", cp[max(0, len(cp)-40):])
		}
		// Metadata survives verbatim unless it alone exceeds the budget, in which
		// case the cut is disclosed by the marker and the leading transcript
		// pointer (when there is one) is kept.
		if truncated := strings.Contains(cp, checkpointMetadataTruncated); !truncated {
			for fpath := range got.fileWrites {
				if !strings.Contains(cp, checkpointMetadataValue(fpath)) {
					t.Fatalf("modified file %q missing from checkpoint", fpath)
				}
			}
			for name := range got.toolCounts {
				if !strings.Contains(cp, checkpointMetadataValue(name)) {
					t.Fatalf("tool name %q missing from checkpoint", name)
				}
			}
			for s := range got.activatedSkills {
				if !strings.Contains(cp, checkpointMetadataValue(s)) {
					t.Fatalf("activated skill %q missing from checkpoint", s)
				}
			}
		} else if pointer := meta.compactionPointer("checkpoint"); pointer != "" && !strings.HasPrefix(cp, "[CONTEXT CHECKPOINT]\n"+pointer) {
			t.Fatalf("truncated checkpoint lost its leading transcript pointer")
		}
	})
}

// FuzzCtxmgrSummarizeSteered drives summarizeFold against a scripted,
// fault-injected adapter so both the success path (a SUMMARY turn replaces the
// old prefix) and the model-error path (every route fails → error returned) are
// reached without any network call.
//
// Oracles:
//   - never panic; the returned slice is never nil when err is nil.
//   - preserved-suffix invariant: on success the recent turns are carried through
//     byte-identical — result[1:] is exactly the matching-length suffix of the
//     input history (order + content preserved, nothing reordered).
//   - when compaction actually happened the leading turn is a SUMMARY turn framed
//     "[CONTEXT SUMMARY]\n" … "[END SUMMARY]".
//   - determinism: same input + same fault plan → same result (compared by turn
//     kind + message content, excluding the new turn's timestamp).
func FuzzCtxmgrSummarizeSteered(f *testing.F) {
	f.Add([]byte("\x00\x05hello\x02\x04work\x00\x03end"), uint8(2), []byte(nil), "", true)
	f.Add([]byte("\x03\x06/a/b.go\x06\x02ls\x040\x00\x02hi"), uint8(3), []byte{0x00, 0x04, 0x08}, "keep exact IDs", false)
	f.Add([]byte{}, uint8(6), []byte(nil), "", true)

	f.Fuzz(func(t *testing.T, data []byte, preserveSel uint8, faultPlan []byte, instructions string, withCheap bool) {
		run := func() ([]schema.Turn, []schema.Turn, error) {
			r := &ctxmgr_reader{b: data}
			history := ctxmgr_buildHistory(r)
			preserve := int(preserveSel) % 10

			profile := testOpenAIProfileWithContextWindow(minSummarizingWindow)
			if withCheap {
				profile = WithCheapModel(profile, "cheap-model")
			}
			client := ctxmgr_scriptedClient(profile.ID(), "## Progress\nhandoff summary body", faultPlan)
			cm := NewManager(profile, client, newAuxCaller(client))

			result, err := cm.summarizeFold(context.Background(), history, preserve, instructions, nil)
			return result, history, err
		}

		result, history, err := run()
		if err != nil {
			return
		}
		// A history with turns to fold is summarized: the window is one
		// compaction summarizes on, so only the fold's own early returns leave
		// the history as it was.
		if preserve := int(preserveSel) % 10; attentionTransparentTurnCount(history) > preserve && foldCutoff(history, preserve) >= 0 &&
			reflect.DeepEqual(ctxmgr_fingerprints(result), ctxmgr_fingerprints(history)) {
			t.Fatalf("a foldable history came back unsummarized")
		}
		// A nil result is only legitimate when the input history was itself nil
		// (the early no-op returns history unchanged).
		if result == nil && len(history) > 0 {
			t.Fatalf("summarizeFold returned nil result for non-empty history")
		}

		// Preserved-suffix invariant.
		k := len(result) - 1
		if k >= 0 {
			if k > len(history) {
				t.Fatalf("result longer than input: len(result)=%d len(history)=%d", len(result), len(history))
			}
			if !reflect.DeepEqual(result[1:], history[len(history)-k:]) {
				t.Fatalf("preserved suffix not carried through verbatim")
			}
		}

		// If compaction happened the head is a framed SUMMARY turn.
		if !reflect.DeepEqual(ctxmgr_fingerprints(result), ctxmgr_fingerprints(history)) {
			if len(result) == 0 || result[0].Kind != schema.TurnSummary {
				t.Fatalf("compacted head is not a SUMMARY turn")
			}
			head := result[0].Message.Text()
			if !strings.HasPrefix(head, "[CONTEXT SUMMARY]\n") || !strings.HasSuffix(head, "[END SUMMARY]") {
				t.Fatalf("summary turn not framed: %q", head)
			}
		}

		// Determinism.
		result2, _, err2 := run()
		if err2 != nil {
			t.Fatalf("summarize nondeterministic error: run2 err=%v", err2)
		}
		if !reflect.DeepEqual(ctxmgr_fingerprints(result), ctxmgr_fingerprints(result2)) {
			t.Fatalf("summarizeFold not deterministic")
		}
	})
}

// ctxmgr_manageThresholds derives compaction thresholds and a preserve count
// from fuzzer bytes. The checkpoint layer defaults low (fires readily); the summarize layer
// toggles between firing and skipping so the pipeline is explored both ways.
func ctxmgr_manageThresholds(cm *Manager, sel uint8, preserveSel uint8) {
	cm.CheckpointThreshold = float64(sel%4) * 0.0001
	if sel&0x80 != 0 {
		cm.SummarizeThreshold = 0.0001
	} else {
		cm.SummarizeThreshold = 2.0
	}
	cm.PreserveRecentTurns = 1 + int(preserveSel)%8
}

// FuzzCtxmgrSessionLogManageContext drives SessionLogStrategy.ManageContext:
// the session-log checkpoint (which replaces the old
// prefix with a checkpoint turn built from the session log + original prompt),
// and LLM summarization on a fault-injected adapter. The session log lives under
// a t.TempDir sandbox; no real network or process is touched.
//
// Oracles: never panic; ManageContext returns nil; compaction never grows
// history; determinism over the same input + fault plan.
func FuzzCtxmgrSessionLogManageContext(f *testing.F) {
	f.Add([]byte("\x00\x05hello\x02\x04work\x03\x06/a/b.go\x00\x03end\x02\x03more"), uint8(0x80), uint8(2), []byte(nil))
	f.Add([]byte("\x07cp\x08sum\x00\x04task\x02\x03aaa\x05\x02hi"), uint8(0x02), uint8(3), []byte{0x00})
	f.Add([]byte{}, uint8(0), uint8(1), []byte(nil))
	// Rich history forces the session-log checkpoint layer (original-prompt
	// extraction + log-backed checkpoint build) and the summarize layer.
	f.Add(ctxmgr_richHistorySeed, uint8(0x80), uint8(2), []byte(nil))
	f.Add(ctxmgr_richHistorySeed, uint8(0x82), uint8(3), []byte{0x00})

	f.Fuzz(func(t *testing.T, data []byte, thrSel uint8, preserveSel uint8, faultPlan []byte) {
		run := func() []schema.Turn {
			r := &ctxmgr_reader{b: data}
			history := ctxmgr_buildHistory(r)

			profile := testOpenAIProfileWithContextWindow(minSummarizingWindow)
			client := ctxmgr_scriptedClient(profile.ID(), "## Progress\nsession summary body", faultPlan)
			cm := NewManager(profile, client, newAuxCaller(client))
			ctxmgr_manageThresholds(cm, thrSel, preserveSel)

			host := &fakeStrategyHost{stateDir: t.TempDir(), id: "CTXMGR-FUZZ", profile: profile}
			s, err := NewSessionLogStrategy(cm, host)
			if err != nil {
				t.Fatalf("NewSessionLogStrategy: %v", err)
			}
			before := len(history)
			if err := s.ManageContext(context.Background(), &history, int(thrSel), ctxmgr_noopEmit); err != nil {
				t.Fatalf("ManageContext returned error: %v", err)
			}
			if len(history) > before {
				t.Fatalf("compaction grew history: %d -> %d", before, len(history))
			}
			return history
		}
		a := run()
		b := run()
		if !reflect.DeepEqual(ctxmgr_fingerprints(a), ctxmgr_fingerprints(b)) {
			t.Fatalf("SessionLogStrategy.ManageContext not deterministic")
		}
	})
}

// ctxmgr_noopEmit is a shared no-op event sink for the ManageContext fuzzers.
func ctxmgr_noopEmit(events.EventKind, events.EventData) {}

// TestForceCompactDoubleLayerSeqFuzz is the double-layer counterpart to
// TestCompactionSeqFuzz. That test (and its MaybeCompact sibling,
// TestFc1MaybeCompactSeqFuzz) both build their Manager with a nil LLM client,
// which is never the live shape: NewSession hard-errors before constructing a
// context manager with a nil client, so every
// live session's ForceCompact runs BOTH layers back-to-back in one call —
// Layer 1 (deterministic checkpoint, context_manager.go:442) unconditionally,
// then Layer 2 (LLM summarization via summarizeFold,
// context_manager.go:456) on the already-checkpointed history. Layer 2's
// prompt construction, its cm.client.Complete call, and its result-splice had zero property-test executions before
// this test (issue #168 / kata dk86).
//
// This drives the same stateful op-sequence model as TestCompactionSeqFuzz —
// accumulate history, then compact — but with a real, non-nil *llm.Client
// wired to the fakeAdapter test double (registered exactly as
// compaction_kind_test.go's TestSummarizeWithLLM_UsesTurnSummaryKind does),
// so ForceCompact's Layer 2 branch actually executes. The fake's response
// text is left at its trivial default (llm.Assistant("done")) deliberately:
// see I5 below for why the survival oracle must not depend on what the fake
// says.
//
// The op vocabulary adds TurnSteering, TurnHookCompleted, and
// TurnAttentionResolution turns (the marker kinds safeCutoff special-cases,
// context_manager.go:1428-1436) to the existing user/note/edit/read/communicate
// set. These are the turns most likely to land at the seam between Layer 1's
// cutoff and Layer 2's own, separate safeCutoff call on the already-checkpointed
// history — a seam neither single-layer seqfuzz test can construct, since
// Layer 2 never runs in either of them.
//
// After each op it checks, weakest-first:
//
//	I1 (length monotonicity): an add op strictly grows history; a compact op
//	   never grows it. Checked twice: once against the combined ForceCompact
//	   result (outer test loop, same as TestCompactionSeqFuzz), and once
//	   against c1 — Layer 1's own checkpoint() output — directly. The second
//	   check matters here specifically: Layer 2 fires in nearly every case
//	   Layer 1 also does, and unconditionally replaces *history with its own
//	   re-cut result, which would otherwise re-normalize a Layer-1-only growth
//	   bug down to a shrunk length and hide it from the combined-result check.
//	I2 (single compaction marker, at the front): at most one turn of kind
//	   TurnCheckpoint OR TurnSummary exists at any time (never both at once),
//	   and when present it is at index 0. Generalizes the single-layer I2:
//	   with a live client, ForceCompact's Layer 2 always subsumes Layer 1's
//	   TurnCheckpoint into its own TurnSummary in the same call — Layer 2's
//	   safeCutoff position is always >= 1 into the [checkpoint, ...tail]
//	   array Layer 1 produced, so the checkpoint turn always lands in the
//	   dropped prefix Layer 2 folds away. A history with a live TurnCheckpoint
//	   at index 0 after a compact op means Layer 2 declined (too little
//	   content past preserveRecent, or its own safeCutoff returned -1).
//	I3/I4 (orphan oracle, both directions): unchanged from TestCompactionSeqFuzz
//	   — every tool result has an earlier call, every tool call has a
//	   later-or-equal result. Checked over the full history after every op.
//	I5 (retained content survives — split from the single-layer I5): checked
//	   twice, for the same reason as I1 above. First, unconditionally against
//	   c1 — Layer 1's own checkpoint() output — before Layer 2 runs at all;
//	   this is the same guarantee TestCompactionSeqFuzz's I5 already proves
//	   true of checkpoint() in isolation, reused here to catch a Layer-1
//	   content-preservation bug directly, since the second check below cannot:
//	   whenever ForceCompact's Layer 2 fires (nearly always, once Layer 1 also
//	   would), it unconditionally replaces *history with its own re-cut
//	   result, and the `summarized`-gated pruning immediately below excuses
//	   ANY token currently missing — including one a Layer-1 bug dropped
//	   before Layer 2 ever saw it, not just one Layer 2's own opaque summary
//	   legitimately swallowed. Second, after ForceCompact: content still live
//	   in the preserved tail (I6, below) trivially still appears in history,
//	   but content folded into a Layer-2 TurnSummary has NO deterministic
//	   content contract — unlike a checkpoint, which re-extracts and
//	   re-renders tracked content verbatim on every pass, a summary is opaque
//	   model prose that might not preserve a token at all. So whenever
//	   ForceCompact actually produces a summary (its own `summarized` return
//	   value), any tracked token no longer found in the post-compaction
//	   history is pruned from the required set instead of failing the test —
//	   that loss is Layer 2's documented, by-design behavior, not a
//	   regression. Do NOT strengthen this second check back to unconditional
//	   re-extraction survival: it will spuriously fail the moment a summary
//	   (fake or real) doesn't happen to echo a token it swallowed.
//	I6 (preserved tail is verbatim): generalized to accept either marker kind
//	   at index 0 — the turns after it are a byte-identical suffix of the
//	   pre-compaction history, whether that marker is a TurnCheckpoint (Layer 2
//	   declined) or a TurnSummary (Layer 2 fired).
//	I7 (checkpoint is deterministic): unchanged from TestCompactionSeqFuzz —
//	   the pure checkpoint() extractor is deterministic on identical input.
//
// Also unchanged: the safeCutoff tail-head guarantee (the preserved tail
// never starts with a bare TurnTool/TurnToolResults/TurnSteering turn).
//
// A final check outside the per-op loop asserts Layer 2 fired at least once
// across the whole rapid.Check run, so a change that silently makes this test
// nil-client again (or otherwise starves Layer 2) fails loudly instead of
// leaving the double-layer path unexercised again.
//
// Run hard with:
//
//	EVENER_FUZZ_TESTS=1 go test ./agent/internal/contextmgr -run '^TestForceCompactDoubleLayerSeqFuzz$' -rapid.checks=400 -v
//	EVENER_FUZZ_TESTS=1 go test ./agent/internal/contextmgr -run '^TestForceCompactDoubleLayerSeqFuzz$' -rapid.checks=1200 -v
//
// evener:fuzz rapid
func TestForceCompactDoubleLayerSeqFuzz(t *testing.T) {
	if os.Getenv("EVENER_FUZZ_TESTS") != "1" {
		t.Skip("fuzz: skipped by default; run `make test-fuzz`, or EVENER_FUZZ_TESTS=1 go test ./agent/internal/contextmgr -run TestForceCompactDoubleLayerSeqFuzz -count=1 -v")
	}
	var sawLayer2 atomic.Bool
	rapid.Check(t, func(rt *rapid.T) {
		m := newDoubleLayerModel(rapid.IntRange(1, 4).Draw(rt, "preserveRecent"), &sawLayer2)
		steps := rapid.IntRange(1, 25).Draw(rt, "steps")
		for i := range steps {
			op := rapid.SampledFrom(dlOps).Draw(rt, "op")
			lenBefore := len(m.history)
			m.applyOp(rt, op, i)
			if op == dlOpCompact {
				if len(m.history) > lenBefore {
					rt.Fatalf("step %d: compaction GREW history %d -> %d", i, lenBefore, len(m.history))
				}
			} else if len(m.history) <= lenBefore {
				rt.Fatalf("step %d: add op %d did not grow history (was %d, now %d)", i, op, lenBefore, len(m.history))
			}
			m.checkInvariants(rt, i)
		}
	})
	if !sawLayer2.Load() {
		t.Fatal("Layer 2 (LLM summarization) never fired in any rapid iteration — this test would be vacuous for the double-layer path it targets")
	}
}

// --- op vocabulary ---

type dlOp int

const (
	dlOpAddUser dlOp = iota
	dlOpAddAck
	dlOpAddNote
	dlOpAddEdit
	dlOpAddRead
	dlOpAddCommunicate
	dlOpAddSteering
	dlOpAddHook
	dlOpAddAttention
	dlOpCompact
)

var dlOps = []dlOp{
	dlOpAddUser, dlOpAddAck, dlOpAddNote, dlOpAddEdit, dlOpAddRead, dlOpAddCommunicate,
	dlOpAddSteering, dlOpAddHook, dlOpAddAttention, dlOpCompact,
}

// --- the model ---

type doubleLayerModel struct {
	history        []schema.Turn
	preserveRecent int
	cm             *Manager
	sawLayer2      *atomic.Bool

	userTokens  []string // verbatim user message tokens that must survive
	agentTokens []string // terminal communicate reply tokens that must survive
	noteTokens  []string // working-note tokens that must survive

	ctr int
}

func newDoubleLayerModel(preserveRecent int, sawLayer2 *atomic.Bool) *doubleLayerModel {
	// A real, non-nil client — the shape every live session actually has —
	// wired to a scripted summarizer so Layer 2 executes for real instead of
	// being skipped like the single-layer seqfuzz tests. The reply carries a
	// summary section, or the summarizer rejects it and Layer 2 never stores.
	client := ctxmgr_scriptedClient("openai", "## Progress\nsummary", nil)

	cm := NewManager(testProfile("openai", "test", 1_000_000), client, newAuxCaller(client))
	cm.PreserveRecentTurns = preserveRecent
	return &doubleLayerModel{preserveRecent: preserveRecent, cm: cm, sawLayer2: sawLayer2}
}

func (m *doubleLayerModel) applyOp(rt *rapid.T, op dlOp, step int) {
	switch op {
	case dlOpAddUser:
		appendUserTurn(&m.history, &m.userTokens, &m.ctr)

	case dlOpAddAck:
		appendAckTurn(&m.history)

	case dlOpAddNote:
		appendNoteTurn(&m.history, &m.noteTokens, &m.ctr)

	case dlOpAddEdit:
		appendEditRound(&m.history, &m.ctr)

	case dlOpAddRead:
		appendReadRound(&m.history, &m.ctr)

	case dlOpAddCommunicate:
		appendCommunicateRound(&m.history, &m.agentTokens, &m.ctr)

	case dlOpAddSteering:
		// Not tracked: steering content has never been part of the survival
		// contract (it isn't extracted by checkpoint's collectCheckpointData
		// either), only added to probe safeCutoff's marker handling.
		tok := nextModelID(&m.ctr, "STEER")
		m.history = append(m.history, schema.NewTurn(schema.TurnSteering, llm.User(tok)))

	case dlOpAddHook:
		tok := nextModelID(&m.ctr, "HOOK")
		m.history = append(m.history, schema.NewTurn(schema.TurnHookCompleted, llm.System(tok)))

	case dlOpAddAttention:
		tok := nextModelID(&m.ctr, "ATTN")
		m.history = append(m.history, schema.NewTurn(schema.TurnAttentionResolution, llm.System(tok)))

	case dlOpCompact:
		m.compact(rt, step)
	}
}

// compact runs the production /compact entry point (with a live client, so
// both layers can fire) and verifies the compaction-step-local invariants (I6
// tail-verbatim, I7 determinism, the safeCutoff tail-head guarantee, I1/I5's
// Layer-1-isolated checks against c1, and I5's Layer-2 pruning).
func (m *doubleLayerModel) compact(rt *rapid.T, step int) {
	before := cloneHistory(m.history)

	// I7: the pure checkpoint extractor is deterministic on identical input
	// (timestamps aside — checkpoint stamps the new turn with time.Now()).
	c1, ok := deterministicCheckpoint(rt, step, before, m.preserveRecent)
	if !ok {
		return
	}

	// I1/I5, Layer-1-isolated: checked against c1 (Layer 1's own output on
	// `before`) BEFORE ForceCompact runs both layers. Layer 2 fires in nearly
	// every case Layer 1 also does (both gate on the same
	// attentionTransparentTurnCount vs preserveRecent comparison), and Layer 2
	// unconditionally replaces *history with its own re-cut result — so a
	// Layer-1-only regression (checkpoint() growing history, or dropping
	// tracked content) is invisible to the length check in the outer test loop
	// and to I5 below: both are computed against the COMBINED ForceCompact
	// result, which Layer 2 re-normalizes right past the bug. Checking c1
	// directly closes that hole; c1's own content-preservation guarantee is
	// already proven unconditionally by TestCompactionSeqFuzz's I5, so this
	// reuses a property known true of checkpoint() in isolation, not a new one.
	if len(c1) > len(before) {
		rt.Fatalf("step %d: Layer 1 checkpoint alone GREW history %d -> %d", step, len(before), len(c1))
		return
	}
	c1JSON := mustJSON(c1)
	for _, tok := range m.userTokens {
		if !bytes.Contains(c1JSON, []byte(tok)) {
			rt.Fatalf("step %d: user message %q lost from Layer 1's own checkpoint", step, tok)
			return
		}
	}
	for _, tok := range m.agentTokens {
		if !bytes.Contains(c1JSON, []byte(tok)) {
			rt.Fatalf("step %d: agent reply %q lost from Layer 1's own checkpoint", step, tok)
			return
		}
	}
	for _, tok := range m.noteTokens {
		if !bytes.Contains(c1JSON, []byte(tok)) {
			rt.Fatalf("step %d: working note %q lost from Layer 1's own checkpoint", step, tok)
			return
		}
	}

	summarized := m.cm.ForceCompact(context.Background(), &m.history, "", noopEmit)
	after := m.history

	if len(after) == 0 {
		// No compaction happened. Length-shrink is checked by the caller.
		return
	}
	switch after[0].Kind {
	case schema.TurnCheckpoint, schema.TurnSummary:
		// A compaction marker landed at the front — proceed to the
		// tail/survival checks below.
	default:
		// No compaction happened (history too short, or safeCutoff backed off
		// the whole prefix on both layers). Length-shrink is checked by the
		// caller.
		return
	}

	// I6, generalized: the kept tail is a byte-identical suffix of the
	// pre-compaction history, regardless of which marker kind fired.
	tail := after[1:]
	if len(tail) > len(before) {
		rt.Fatalf("step %d: tail (%d) longer than pre-compaction history (%d)", step, len(tail), len(before))
		return
	}
	wantTail := before[len(before)-len(tail):]
	if !reflect.DeepEqual(tail, wantTail) {
		rt.Fatalf("step %d: preserved tail is not a verbatim suffix of pre-compaction history (marker=%s)", step, after[0].Kind)
		return
	}

	// safeCutoff guarantee: the tail never STARTS with a bare tool/steering
	// turn (its tool call would be orphaned in the dropped prefix).
	requireSafeTailHead(rt, step, tail)

	// I5: content folded into a Layer-2 summary loses the re-extraction
	// survival guarantee (see the test's doc comment). Prune any tracked
	// token no longer present instead of failing — that loss is by-design.
	if summarized {
		m.sawLayer2.Store(true)
		hb := mustJSON(m.history)
		m.userTokens = pruneMissingTokens(m.userTokens, hb)
		m.agentTokens = pruneMissingTokens(m.agentTokens, hb)
		m.noteTokens = pruneMissingTokens(m.noteTokens, hb)
	}
}

// pruneMissingTokens drops tokens no longer present in hb. Used to relax I5's
// survival requirement once content has been folded into a Layer-2 summary —
// opaque prose with no re-extraction contract, unlike a checkpoint.
func pruneMissingTokens(tokens []string, hb []byte) []string {
	kept := tokens[:0]
	for _, tok := range tokens {
		if bytes.Contains(hb, []byte(tok)) {
			kept = append(kept, tok)
		}
	}
	return kept
}

// --- invariants checked over the whole history after every op ---

func (m *doubleLayerModel) checkInvariants(rt *rapid.T, step int) {
	// I2: at most one compaction-marker turn (TurnCheckpoint OR TurnSummary),
	// and if present it lives at index 0.
	markers := 0
	for idx, t := range m.history {
		if t.Kind == schema.TurnCheckpoint || t.Kind == schema.TurnSummary {
			markers++
			if idx != 0 {
				rt.Fatalf("step %d: compaction marker %s at index %d, must be 0", step, t.Kind, idx)
				return
			}
		}
	}
	if markers > 1 {
		rt.Fatalf("step %d: %d compaction marker turns in history, want <=1", step, markers)
		return
	}

	// I3/I4: every tool result references an earlier call, and every call has a result.
	requireToolCallPairing(rt, step, m.history)

	// I5: all currently-tracked content survives. compact() prunes a token
	// from these lists the moment it's folded into a Layer-2 summary, so
	// what remains here must always be found.
	requireTrackedTokens(rt, step, m.history, m.userTokens, m.agentTokens, m.noteTokens)
}

// FuzzFc1EstimateUsedTokens drives estimateUsedTokens — the pure token-accounting
// core lifted out of estimatePressure and EstimateUsage (both computed the same
// used-token figure inline) — over adversarial (lastTokens, measuredLen, history,
// sysPromptChars) inputs. The estimator picks between a measured baseline (last
// API token count + only the turns appended since) and the char/4 fallback; this
// puts arbitrary shapes through both branches.
//
// Oracles (beyond never-panic):
//   - determinism: the same inputs yield the same figure;
//   - non-negativity: a used-token estimate is never negative (all inputs are the
//     non-negative production domain: token counts and char counts are lengths);
//   - baseline dominance: when the measurement applies, the baseline path returns
//     at least lastTokens (the appended-turns estimate is non-negative);
//   - append-monotonicity: appending a turn never DECREASES the estimate — the
//     property that makes rising pressure a reliable compaction trigger. This
//     holds in both branches: the fallback re-estimates a superset of turns, and
//     the baseline path estimates a superset of appended turns.
func FuzzFc1EstimateUsedTokens(f *testing.F) {
	f.Add(0, 0, 3, 0)
	f.Add(1000, 2, 5, 400)
	f.Add(500, 9, 1, 12)
	f.Add(1, 0, 0, 1)

	f.Fuzz(func(t *testing.T, lastTokens, measuredLen, nTurns, sysPromptChars int) {
		// Constrain to the production domain: token/char counts are lengths (>=0),
		// and historyLenAtMeasure is a slice length (>=0). Negative measuredLen with
		// lastTokens>0 would index history[neg:] — a state the session never creates.
		if lastTokens < 0 || measuredLen < 0 || sysPromptChars < 0 {
			return
		}
		nTurns %= 64
		if nTurns < 0 {
			nTurns += 64
		}
		history := fc1SyntheticHistory(nTurns)
		// Production invariant: a live measurement (lastTokens > 0) always records
		// the history length AT that measurement, and any later shrink resets
		// lastInputTokens to 0. So measuredLen <= len(history) holds whenever
		// lastTokens > 0. Outside that domain the estimate can legitimately flip
		// from the char/4 fallback to the (smaller) measurement baseline as history
		// grows past measuredLen — a state the session never creates.
		if lastTokens > 0 && measuredLen > len(history) {
			return
		}

		used := testEstimateUsedTokens(t, lastTokens, measuredLen, history, sysPromptChars)
		if used2 := testEstimateUsedTokens(t, lastTokens, measuredLen, history, sysPromptChars); used != used2 {
			t.Fatalf("non-deterministic: %d vs %d", used, used2)
		}
		if used < 0 {
			t.Fatalf("negative used tokens: %d", used)
		}
		baselineApplies := lastTokens > 0 && measuredLen <= len(history)
		if baselineApplies && used < lastTokens {
			t.Fatalf("baseline path returned %d < lastTokens %d", used, lastTokens)
		}

		// Append-monotonicity: growing history never lowers the estimate.
		grown := append(fc1SyntheticHistory(nTurns), schema.Turn{
			Kind:    schema.TurnUserInput,
			Message: llm.User("one more appended turn of content"),
		})
		usedGrown := testEstimateUsedTokens(t, lastTokens, measuredLen, grown, sysPromptChars)
		if usedGrown < used {
			t.Fatalf("appending a turn lowered the estimate: %d -> %d", used, usedGrown)
		}
	})
}

// fc1SyntheticHistory builds a deterministic history of n turns cycling through
// the turn shapes the estimator sees. Content is non-trivial so token estimates
// are non-zero, exercising the char/4 arithmetic.
func fc1SyntheticHistory(n int) []schema.Turn {
	out := make([]schema.Turn, 0, n)
	for i := range n {
		switch i % 3 {
		case 0:
			out = append(out, schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("user turn content here")})
		case 1:
			out = append(out, schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("assistant reply content")})
		default:
			out = append(out, schema.Turn{Kind: schema.TurnTool, Message: llm.ToolResultNamed("call", "read_file", "1 | x\n", false)})
		}
	}
	return out
}

// FuzzFc1SummarizationRoutes drives the two pure decision cores behind the
// context summarizer's provider/model selection: summarizationModels (the ordered
// route list) and shouldFallbackSummarizationModel (the per-error advance decision).
//
// Oracles for summarizationModels (beyond never-panic + determinism):
//   - at most two routes (cheap + active);
//   - every emitted route names a non-empty model;
//   - when a cheap model is configured it is the FIRST route (cheap-first);
//   - no two adjacent routes are identical (the active fallback is skipped when it
//     equals the cheap route).
//
// Oracles for shouldFallbackSummarizationModel (beyond never-panic + determinism):
//   - a nil error never advances;
//   - a cancelled/expired context never advances (the caller's own cancellation
//     is terminal, not a provider fallback);
//   - a fallback-classified error under a live context always advances.
func FuzzFc1SummarizationRoutes(f *testing.F) {
	f.Add("gpt-main", "gpt-cheap", true, uint8(0), 400, "bad request", uint8(0))
	f.Add("model-x", "", false, uint8(1), 404, "model does not exist", uint8(5))
	f.Add("", "cheapy", true, uint8(2), 403, "forbidden", uint8(3))
	f.Add("same", "same", true, uint8(0), 429, "rate limited", uint8(2))

	f.Fuzz(func(t *testing.T, model, cheapModel string, withCheap bool,
		ctxSel uint8, status int, msg string, kindSel uint8) {

		prof := testProfile("openai", model, 0)
		if withCheap {
			prof = WithCheapModel(prof, cheapModel)
		}

		routes := summarizationModels(prof)
		if routes2 := summarizationModels(prof); len(routes) != len(routes2) {
			t.Fatalf("non-deterministic route count: %d vs %d", len(routes), len(routes2))
		}
		if len(routes) > 2 {
			t.Fatalf("more than two routes: %d", len(routes))
		}
		for i, r := range routes {
			if r.model == "" {
				t.Fatalf("route %d has empty model: %+v", i, r)
			}
			if i > 0 && routes[i-1] == r {
				t.Fatalf("adjacent duplicate routes at %d: %+v", i, r)
			}
		}
		// Cheap-first: a configured, non-empty cheap model heads the list.
		if cheap := prof.ConfiguredCheapModel(); cheap != "" && len(routes) > 0 {
			if routes[0].model != cheap || routes[0].provider != prof.CheapProvider() {
				t.Fatalf("configured cheap model %q not first: %+v", cheap, routes[0])
			}
		}

		// shouldFallbackSummarizationModel over a crafted error + context state.
		ctx, err := fc1FallbackInput(ctxSel, status, msg)
		got := shouldFallbackSummarizationModel(ctx, err)
		if got2 := shouldFallbackSummarizationModel(ctx, err); got != got2 {
			t.Fatalf("non-deterministic fallback decision: %v vs %v", got, got2)
		}
		if err == nil && got {
			t.Fatalf("nil error must not advance")
		}
		if ctx != nil && ctx.Err() != nil && got {
			t.Fatalf("cancelled/expired context must not advance (err=%v)", err)
		}
		// A permanent error whose kind names a refused model or endpoint is the
		// only shape that advances to the next summarization route.
		advances := map[llm.ErrorKind]bool{llm.KindInvalidRequest: true, llm.KindNotFound: true, llm.KindAccessDenied: true}
		if err != nil && ctx.Err() == nil && llm.Classify(err) == llm.ErrorClassPermanent && advances[llm.Kind(err)] && !got {
			t.Fatalf("refused-model error under live context must advance: %v", err)
		}
	})
}

// fc1FallbackInput builds a (context, error) pair covering the branches
// shouldFallbackSummarizationModel discriminates: a live context, a
// cancelled/expired context, a nil error, and a variety of HTTP-classified
// provider errors.
func fc1FallbackInput(ctxSel uint8, status int, msg string) (context.Context, error) {
	var ctx context.Context
	switch ctxSel % 3 {
	case 0:
		ctx = context.Background()
	case 1:
		c, cancel := context.WithCancel(context.Background())
		cancel()
		ctx = c
	default:
		c, cancel := context.WithTimeout(context.Background(), 0)
		defer cancel()
		ctx = c
	}
	var err error
	switch status % 4 {
	case 0:
		err = nil
	case 1:
		err = context.Canceled
	default:
		err = llm.ErrorFromHTTPStatus("openai", status, msg, nil, nil)
	}
	return ctx, err
}

// TestFc1MaybeCompactSeqFuzz is the pressure-driven counterpart to
// TestCompactionSeqFuzz. Where the latter drives the user-initiated /compact
// entry point (ForceCompact, which always runs the checkpoint layer), this one
// drives the AUTOMATIC entry point MaybeCompact across a drawn sequence of
// turn-appends interleaved with pressure changes — both real (appending content
// grows char/4 pressure) and injected (RecordInputTokens plants an API
// measurement, the baseline MaybeCompact prefers). The client is nil, so only the
// deterministic checkpoint layer (Layer 1, gated at CheckpointThreshold) can ever
// fire; the LLM summarization layer is excluded exactly as the unit tests exclude
// it (no deterministic content contract).
//
// This exercises the parts ForceCompact never reaches: the pressure gate itself,
// the token-measurement invalidation that stops both layers cascading in one pass,
// and the interaction between a planted measurement and the char/4 fallback across
// repeated compaction. After each op it checks, weakest-first:
//
//	I1 (shrink-only): an add op grows history; a MaybeCompact op never grows it
//	   (checkpoint either shrinks or no-ops); a RecordInputTokens op leaves it
//	   unchanged. Together: history length shrinks ONLY across a compaction.
//	I2 (single checkpoint, at the front): at most one TurnCheckpoint, always at
//	   index 0 — the shape a reload depends on.
//	I3/I4 (no orphaned result / no dangling call): call/result pairs are never
//	   split by a compaction cutoff.
//	I5 (retained content survives): every user message, terminal agent reply, and
//	   working note ever added still appears verbatim — live in the tail or folded
//	   into the checkpoint (which re-extracts them on re-compaction).
//	I6 (pressure bound): the estimated post-op pressure is finite and non-negative.
//
// evener:fuzz rapid
func TestFc1MaybeCompactSeqFuzz(t *testing.T) {
	if os.Getenv("EVENER_FUZZ_TESTS") != "1" {
		t.Skip("fuzz: skipped by default; run `make test-fuzz`, or EVENER_FUZZ_TESTS=1 go test ./agent/internal/contextmgr -run TestFc1MaybeCompactSeqFuzz -count=1 -v")
	}
	rapid.Check(t, func(rt *rapid.T) {
		m := newFc1MaybeCompactModel(rapid.IntRange(1, 4).Draw(rt, "preserveRecent"))
		steps := rapid.IntRange(1, 25).Draw(rt, "steps")
		for i := range steps {
			op := rapid.SampledFrom(fc1MaybeCompactOps).Draw(rt, "op")
			lenBefore := len(m.history)
			m.applyOp(rt, op, i)
			switch op {
			case fc1OpMaybeCompact:
				if len(m.history) > lenBefore {
					rt.Fatalf("step %d: MaybeCompact GREW history %d -> %d", i, lenBefore, len(m.history))
				}
			case fc1OpRecordTokens:
				if len(m.history) != lenBefore {
					rt.Fatalf("step %d: RecordInputTokens changed history %d -> %d", i, lenBefore, len(m.history))
				}
			default:
				if len(m.history) <= lenBefore {
					rt.Fatalf("step %d: add op %d did not grow history (%d -> %d)", i, op, lenBefore, len(m.history))
				}
			}
			m.checkInvariants(rt, i)
		}
	})
}

type fc1MaybeCompactOp int

const (
	fc1OpAddUser fc1MaybeCompactOp = iota
	fc1OpAddNote
	fc1OpAddEdit
	fc1OpAddRead
	fc1OpAddCommunicate
	fc1OpRecordTokens
	fc1OpMaybeCompact
)

var fc1MaybeCompactOps = []fc1MaybeCompactOp{
	fc1OpAddUser, fc1OpAddNote, fc1OpAddEdit, fc1OpAddRead, fc1OpAddCommunicate,
	fc1OpRecordTokens, fc1OpMaybeCompact,
}

// fc1MaybeCompactSysPromptChars is the fixed system-prompt size fed to the
// pressure estimate. fc1MaybeCompactWindow is the context window; both are small
// so a handful of appended turns, or a planted measurement, can cross the
// checkpoint threshold and actually trigger compaction within a bounded sequence.
const (
	fc1MaybeCompactSysPromptChars = 400
	fc1MaybeCompactWindow         = 1200
)

type fc1MaybeCompactModel struct {
	history        []schema.Turn
	preserveRecent int
	cm             *Manager

	userTokens  []string
	agentTokens []string
	noteTokens  []string

	ctr int
}

func newFc1MaybeCompactModel(preserveRecent int) *fc1MaybeCompactModel {
	// nil client: only the deterministic checkpoint layer can fire.
	cm := NewManager(testProfile("openai", "test", fc1MaybeCompactWindow), nil, newAuxCaller(nil))
	cm.PreserveRecentTurns = preserveRecent
	return &fc1MaybeCompactModel{preserveRecent: preserveRecent, cm: cm}
}

func (m *fc1MaybeCompactModel) applyOp(rt *rapid.T, op fc1MaybeCompactOp, _ int) {
	switch op {
	case fc1OpAddUser:
		tok := nextModelID(&m.ctr, "USER")
		m.history = append(m.history, schema.Turn{Kind: schema.TurnUserInput, Message: llm.User(tok + " asks a question")})
		m.userTokens = append(m.userTokens, tok)

	case fc1OpAddNote:
		appendNoteTurn(&m.history, &m.noteTokens, &m.ctr)

	case fc1OpAddEdit:
		appendEditRound(&m.history, &m.ctr)

	case fc1OpAddRead:
		appendReadRound(&m.history, &m.ctr)

	case fc1OpAddCommunicate:
		appendCommunicateRound(&m.history, &m.agentTokens, &m.ctr)

	case fc1OpRecordTokens:
		// Plant an API measurement the estimator prefers as a baseline. Drawing up
		// to ~1.5x the window lets it push pressure across the checkpoint threshold
		// (exercising the measurement path) or sit below it (exercising the reset).
		tokens := rapid.IntRange(0, fc1MaybeCompactWindow*3/2).Draw(rt, "recordTokens")
		m.cm.RecordInputTokens(tokens, len(m.history), "")

	case fc1OpMaybeCompact:
		m.cm.MaybeCompact(context.Background(), &m.history, fc1MaybeCompactSysPromptChars, noopEmit)
	}
}

func (m *fc1MaybeCompactModel) checkInvariants(rt *rapid.T, step int) {
	// I2: at most one checkpoint, at index 0.
	checkpoints := 0
	for idx, t := range m.history {
		if t.Kind == schema.TurnCheckpoint {
			checkpoints++
			if idx != 0 {
				rt.Fatalf("step %d: checkpoint at index %d, must be 0", step, idx)
			}
		}
	}
	if checkpoints > 1 {
		rt.Fatalf("step %d: %d checkpoint turns, want <=1", step, checkpoints)
	}

	// I3/I4: every tool result references an earlier call, and every call has a result.
	requireToolCallPairing(rt, step, m.history)

	// I5: all retained content survives, including across repeated compaction.
	requireTrackedTokens(rt, step, m.history, m.userTokens, m.agentTokens, m.noteTokens)

	// I6: pressure stays a finite, non-negative fraction.
	p := m.cm.EstimatePressure(m.history, fc1MaybeCompactSysPromptChars)
	if p < 0 || p != p { // NaN check: p != p is true only for NaN.
		rt.Fatalf("step %d: pressure out of range: %v", step, p)
	}
}
