package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/shorthash"
)

// failureLoopExcerptRunes bounds the failure excerpt carried by the structural
// intervention, so a huge tool output cannot swamp the steering message.
const failureLoopExcerptRunes = 500

const (
	shellOutputLoopStreak = 6
	loopOutputSep         = "|out="
)

// stuckEscalation returns the steering message for the nth loop detection.
// Later detections get increasingly direct about abandoning the current
// approach. It changes no session setting: steering the model is the whole
// intervention.
func (s *Session) stuckEscalation(count int) string {
	switch count {
	case 1:
		return "You are stuck in a loop. " +
			"Stop and think about why your current approach is not working. " +
			"What assumption are you making that might be wrong?"
	case 2:
		return "You are still stuck. Your current approach is fundamentally not working. " +
			"Abandon it completely and try a different strategy. " +
			"What is the simplest possible way to achieve the goal?"
	default:
		return "You have been stuck for a long time. " +
			"If you cannot make progress, report what you tried and what failed."
	}
}

// looksLikeQuestion returns true when the assistant text appears to be asking
// the user a question or requesting input (ends with "?" or ":").
func looksLikeQuestion(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	return strings.HasSuffix(trimmed, "?") || strings.HasSuffix(trimmed, ":")
}

// failureLoopIntervention is the steering for a detected loop whose whole window
// failed. Thinking harder cannot help when nothing in the window succeeded, so
// this names the structural problem — a repeated failing call — and shows the
// most recent failure instead of escalating reasoning effort.
func failureLoopIntervention(signatures []string, windowSize int, lastFailure string) string {
	return fmt.Sprintf(
		"Every one of the last %d tool calls failed, and they repeat the same pattern: %s. "+
			"Repeating a failing call cannot make it succeed. The most recent failure was:\n\n%s\n\n"+
			"Stop. Either change the arguments, or take a different approach to the goal.",
		windowSize,
		strings.Join(windowToolNames(signatures, windowSize), ", "),
		tool.TruncateRunes(lastFailure, failureLoopExcerptRunes),
	)
}

// windowToolNames returns the distinct tool names in the last windowSize
// signatures, in first-seen order. Signatures are "name:argsHash".
func windowToolNames(signatures []string, windowSize int) []string {
	if windowSize <= 0 || len(signatures) < windowSize {
		windowSize = len(signatures)
	}
	seen := make(map[string]bool, windowSize)
	names := make([]string, 0, windowSize)
	for _, sig := range signatures[len(signatures)-windowSize:] {
		name := sig
		if before, _, ok := strings.CutLast(sig, ":"); ok {
			name = before
		}
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

// allFailed reports whether every one of the last windowSize tool calls failed.
// A single success inside the window means the run contains real progress, so
// the loop is not a pure failure loop.
func allFailed(failed []bool, windowSize int) bool {
	if windowSize <= 0 || len(failed) < windowSize {
		return false
	}
	for _, f := range failed[len(failed)-windowSize:] {
		if !f {
			return false
		}
	}
	return true
}

// detectLoop checks the last windowSize tool call signatures for repeating
// patterns of length 1, 2, or 3.
func detectLoop(signatures []string, windowSize int) bool {
	if windowSize <= 0 || len(signatures) < windowSize {
		return false
	}
	recent := signatures[len(signatures)-windowSize:]
	for patLen := 1; patLen <= 3; patLen++ {
		if windowSize%patLen != 0 {
			continue
		}
		pattern := recent[:patLen]
		allMatch := true
		for i := patLen; i < windowSize; i++ {
			if loopBaseSignature(recent[i]) != loopBaseSignature(pattern[i%patLen]) {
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

func loopBaseSignature(sig string) string {
	base, _, _ := strings.Cut(sig, loopOutputSep)
	return base
}

func loopToolSignature(name string, rawArgs []byte) string {
	return name + ":" + shorthash.Sum(canonicalLoopArgs(name, rawArgs))
}

func canonicalLoopArgs(name string, rawArgs []byte) []byte {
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
	if name != "run_code" {
		delete(obj, "timeout")
		delete(obj, "timeout_ms")
	}
	if rawCmd, ok := obj["command"]; ok && slices.Contains(transcript.ShellToolNames, name) {
		var cmd string
		if json.Unmarshal(rawCmd, &cmd) == nil {
			if norm, err := json.Marshal(normalizeShellCommandWhitespace(cmd)); err == nil {
				obj["command"] = norm
			}
		}
	}
	canonical, err := json.Marshal(obj)
	if err != nil {
		return rawArgs
	}
	return canonical
}

// normalizeShellCommandWhitespace collapses unquoted runs of spaces/tabs and
// trims outer ASCII whitespace while preserving quoted or escaped content.
func normalizeShellCommandWhitespace(cmd string) string {
	trimmed := strings.Trim(cmd, " \t\r\n")
	if trimmed == "" {
		return ""
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return cmd
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	var quote byte
	inSpace := false
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if quote == '\'' {
			b.WriteByte(c)
			if c == '\'' {
				quote = 0
			}
			continue
		}
		if c == '\\' {
			if i+1 >= len(trimmed) {
				return cmd
			}
			if inSpace {
				b.WriteByte(' ')
				inSpace = false
			}
			b.WriteByte(c)
			i++
			b.WriteByte(trimmed[i])
			continue
		}
		if quote == '"' {
			if c == '$' || c == '`' {
				return cmd
			}
			b.WriteByte(c)
			if c == '"' {
				quote = 0
			}
			continue
		}
		if c == ' ' || c == '\t' {
			inSpace = true
			continue
		}
		if c == '<' && i+1 < len(trimmed) && trimmed[i+1] == '<' {
			return cmd
		}
		if c == '`' || (c == '$' && i+1 < len(trimmed) && trimmed[i+1] == '(') {
			return cmd
		}
		if inSpace {
			b.WriteByte(' ')
			inSpace = false
		}
		if c == '\'' || c == '"' {
			quote = c
		}
		b.WriteByte(c)
	}
	if quote != 0 {
		return cmd
	}
	return b.String()
}

func shellComparableOutput(res tool.ExecResult) string {
	if sv, ok := res.StructuredValue.(map[string]any); ok {
		if rawOut, hasOut := sv["output"].(string); hasOut {
			if strings.TrimSpace(rawOut) == "" {
				return ""
			}
			return rawOut
		}
	}
	out := res.FullOutput
	if out == "" {
		out = res.Output
	}
	if strings.TrimSpace(out) == "" {
		return ""
	}
	return out
}

func detectShellOutputLoop(signatures []string, streak int) bool {
	if streak <= 0 || len(signatures) < streak {
		return false
	}
	recent := signatures[len(signatures)-streak:]
	_, firstOut, ok := strings.Cut(recent[0], loopOutputSep)
	if !ok || firstOut == "" {
		return false
	}
	for _, sig := range recent[1:] {
		if _, out, ok := strings.Cut(sig, loopOutputSep); !ok || out != firstOut {
			return false
		}
	}
	return true
}
