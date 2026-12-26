package contextmgr

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"pgregory.net/rapid"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Shared helpers for the three rapid compaction state machines. Each model
// keeps its own state struct, op table, and invariants wherever they differ;
// only helpers copied verbatim into more than one model live here.

// nextModelID returns a globally-unique, delimiter-bounded token. The leading
// and trailing underscores prevent prefix aliasing (e.g. "USER_1_" is never a
// substring of "USER_12_"), so the survival check cannot have a token's loss
// masked by a later token that contains it.
func nextModelID(ctr *int, prefix string) string {
	*ctr = *ctr + 1
	return prefix + "_" + strconv.Itoa(*ctr) + "_"
}

// appendUserTurn appends a user turn carrying a fresh tracked token.
func appendUserTurn(history *[]schema.Turn, userTokens *[]string, ctr *int) {
	tok := nextModelID(ctr, "USER")
	*history = append(*history, schema.Turn{Kind: schema.TurnUserInput, Message: llm.User(tok)})
	*userTokens = append(*userTokens, tok)
}

// appendAckTurn appends short assistant text (<50 chars): neither a working
// note nor a conversation entry, so it is NOT retained by compaction. Not tracked.
func appendAckTurn(history *[]schema.Turn) {
	*history = append(*history, schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("ok")})
}

// appendNoteTurn appends an assistant turn (>50 and <500 chars) captured
// verbatim as a working note and tracks its token.
func appendNoteTurn(history *[]schema.Turn, noteTokens *[]string, ctr *int) {
	tok := nextModelID(ctr, "NOTE")
	// >50 and <500 chars: captured verbatim as a working note.
	text := tok + strings.Repeat("x", 55)
	*history = append(*history, schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant(text)})
	*noteTokens = append(*noteTokens, tok)
}

// appendEditRound appends a paired edit_file call/result round.
func appendEditRound(history *[]schema.Turn, ctr *int) {
	id := nextModelID(ctr, "call")
	path := "f" + nextModelID(ctr, "p") + ".go"
	*history = append(*history,
		schema.Turn{Kind: schema.TurnAssistant, Message: assistantWithToolCall(id, "edit_file", `{"file_path":"`+path+`"}`)},
		schema.Turn{Kind: schema.TurnTool, Message: llm.ToolResultNamed(id, "edit_file", "OK", false)},
	)
}

// appendReadRound appends a paired read_file call/result round.
func appendReadRound(history *[]schema.Turn, ctr *int) {
	id := nextModelID(ctr, "call")
	*history = append(*history,
		schema.Turn{Kind: schema.TurnAssistant, Message: assistantWithToolCall(id, "read_file", `{"file_path":"r.go"}`)},
		schema.Turn{Kind: schema.TurnTool, Message: llm.ToolResultNamed(id, "read_file", "1 | x\n", false)},
	)
}

// appendCommunicateRound appends a terminal communicate call/result round and
// tracks the agent reply token.
func appendCommunicateRound(history *[]schema.Turn, agentTokens *[]string, ctr *int) {
	tok := nextModelID(ctr, "AGENT")
	id := nextModelID(ctr, "call")
	cc := agenttest.CommunicateCall(id, tok)
	*history = append(*history,
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &cc}},
		}},
		schema.Turn{Kind: schema.TurnTool, Message: llm.ToolResultNamed(id, "communicate", `{"delivered":true}`, false)},
	)
	*agentTokens = append(*agentTokens, tok)
}

// deterministicCheckpoint extracts the pure checkpoint twice and fails unless
// both renders match (timestamps aside; checkpoint stamps the new turn with
// time.Now()). It returns the first checkpoint.
func deterministicCheckpoint(rt *rapid.T, step int, before []schema.Turn, preserveRecent int) ([]schema.Turn, bool) {
	c1 := checkpoint(cloneHistory(before), preserveRecent, &CompactionMeta{}, "communicate")
	c2 := checkpoint(cloneHistory(before), preserveRecent, &CompactionMeta{}, "communicate")
	if !bytes.Equal(mustJSON(zeroTimestamps(c1)), mustJSON(zeroTimestamps(c2))) {
		rt.Fatalf("step %d: checkpoint nondeterministic:\n a=%s\n b=%s", step, mustJSON(zeroTimestamps(c1)), mustJSON(zeroTimestamps(c2)))
		return nil, false
	}
	return c1, true
}

// requireToolCallPairing checks I3 (every tool result references an earlier
// tool call) and I4 (every tool call has a result) over history.
func requireToolCallPairing(rt *rapid.T, step int, history []schema.Turn) {
	// I3: every tool result references a tool call seen EARLIER in history.
	seenCall := map[string]bool{}
	for _, t := range history {
		if t.Kind == schema.TurnAssistant {
			for _, p := range t.Message.Content {
				if p.Kind == llm.ContentToolCall && p.ToolCall != nil {
					seenCall[p.ToolCall.ID] = true
				}
			}
		}
		if t.Kind == schema.TurnTool || t.Kind == schema.TurnToolResults {
			for _, p := range t.Message.Content {
				if p.Kind == llm.ContentToolResult && p.ToolResult != nil && !seenCall[p.ToolResult.ToolCallID] {
					rt.Fatalf("step %d: orphaned tool result %q (no preceding call)", step, p.ToolResult.ToolCallID)
					return
				}
			}
		}
	}

	// I4: every tool call has a matching result somewhere in history.
	resultIDs := map[string]bool{}
	for _, t := range history {
		if t.Kind == schema.TurnTool || t.Kind == schema.TurnToolResults {
			for _, p := range t.Message.Content {
				if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
					resultIDs[p.ToolResult.ToolCallID] = true
				}
			}
		}
	}
	for _, t := range history {
		if t.Kind != schema.TurnAssistant {
			continue
		}
		for _, p := range t.Message.Content {
			if p.Kind == llm.ContentToolCall && p.ToolCall != nil && !resultIDs[p.ToolCall.ID] {
				rt.Fatalf("step %d: dangling tool call %q (no result)", step, p.ToolCall.ID)
				return
			}
		}
	}
}

// requireTrackedTokens checks I5: every tracked user message, agent reply, and
// working note still appears in history.
func requireTrackedTokens(rt *rapid.T, step int, history []schema.Turn, userTokens, agentTokens, noteTokens []string) {
	hb := mustJSON(history)
	for _, tok := range userTokens {
		if !bytes.Contains(hb, []byte(tok)) {
			rt.Fatalf("step %d: user message %q lost from history", step, tok)
			return
		}
	}
	for _, tok := range agentTokens {
		if !bytes.Contains(hb, []byte(tok)) {
			rt.Fatalf("step %d: agent reply %q lost from history", step, tok)
			return
		}
	}
	for _, tok := range noteTokens {
		if !bytes.Contains(hb, []byte(tok)) {
			rt.Fatalf("step %d: working note %q lost from history", step, tok)
			return
		}
	}
}

// requireSafeTailHead checks the safeCutoff tail-head guarantee: the preserved
// tail never starts with a bare tool or steering turn.
func requireSafeTailHead(rt *rapid.T, step int, tail []schema.Turn) {
	if len(tail) > 0 {
		switch tail[0].Kind {
		case schema.TurnTool, schema.TurnToolResults, schema.TurnSteering:
			rt.Fatalf("step %d: preserved tail starts with %s — its tool call was orphaned", step, tail[0].Kind)
			return
		}
	}
}

func cloneHistory(h []schema.Turn) []schema.Turn {
	out := make([]schema.Turn, len(h))
	copy(out, h)
	return out
}

func zeroTimestamps(h []schema.Turn) []schema.Turn {
	out := make([]schema.Turn, len(h))
	copy(out, h)
	for i := range out {
		out[i].Timestamp = time.Time{}
	}
	return out
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic("marshal: " + err.Error())
	}
	return b
}
