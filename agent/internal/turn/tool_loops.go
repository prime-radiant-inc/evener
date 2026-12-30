package turn

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/internal/shorthash"
	"primeradiant.com/evener/llm"
)

// ToolLoops tracks calls in execution order across the rounds of one input.
type ToolLoops []loopCall

type loopCall struct {
	signature string
	failed    bool
}

// LoopDecision distinguishes ordinary repetition from a window with no successes.
type LoopDecision struct {
	Detected bool
	Failure  *FailureLoop
}

// FailureLoop describes the repeating window and its most recent failure.
type FailureLoop struct {
	Window  int
	Tools   []string
	Excerpt string
}

const failureLoopExcerptRunes = 500

// Observe records the whole batch even while detection is disabled. Only a
// nonempty batch can trigger a warning, using the current round's settings.
func (l *ToolLoops) Observe(calls []llm.ToolCallData, results []tool.ExecResult, enabled bool, windowSize int) LoopDecision {
	// A partial result batch can't be matched positionally, so none of its
	// calls count as failures.
	aligned := len(results) == len(calls)
	for i, call := range calls {
		*l = append(*l, loopCall{
			signature: loopToolSignature(call.Name, call.Arguments),
			failed:    aligned && results[i].IsError,
		})
	}
	if len(calls) == 0 || !enabled || len(*l) < windowSize {
		return LoopDecision{}
	}
	recent := (*l)[len(*l)-windowSize:]
	if !recent.repeats() {
		return LoopDecision{}
	}
	for _, call := range recent {
		if !call.failed {
			return LoopDecision{Detected: true}
		}
	}
	// An all-failed window ends in an aligned result from this batch.
	return LoopDecision{Detected: true, Failure: &FailureLoop{
		Window:  windowSize,
		Tools:   recent.toolNames(),
		Excerpt: tool.TruncateRunes(results[len(results)-1].Output, failureLoopExcerptRunes),
	}}
}

// repeats checks for whole periods of one, two or three calls. The outcome
// of each call affects the intervention, not whether the pattern repeats.
func (recent ToolLoops) repeats() bool {
	for patLen := 1; patLen <= 3; patLen++ {
		if len(recent)%patLen != 0 {
			continue
		}
		allMatch := true
		for i := patLen; i < len(recent); i++ {
			if recent[i].signature != recent[i%patLen].signature {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true
		}
	}
	return false
}

// toolNames returns distinct names in first-seen order. Only the final colon
// separates the tool name from the argument hash.
func (recent ToolLoops) toolNames() []string {
	seen := make(map[string]bool, len(recent))
	names := make([]string, 0, len(recent))
	for _, call := range recent {
		name, _, _ := strings.CutLast(call.signature, ":")
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

// loopToolSignature hashes a tool call after stripping non-semantic top-level
// intent and description prose and canonicalizing top-level JSON key order.
func loopToolSignature(name string, rawArgs []byte) string {
	return name + ":" + shorthash.Sum(canonicalLoopArgs(rawArgs))
}

func canonicalLoopArgs(rawArgs []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return rawArgs
	}
	if _, eof := dec.Token(); eof != io.EOF {
		return rawArgs
	}
	delete(obj, "intent")
	delete(obj, "description")
	canonical, err := json.Marshal(obj)
	if err != nil {
		return rawArgs
	}
	return canonical
}
