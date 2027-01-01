package hooks

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// FuzzMatchTarget drives matchTarget — the Claude-compatible hook matcher that
// classifies a matcher string into wildcard / exact-or-list / regexp modes
// and tests it against a target tool name. Input is an arbitrary matcher and an
// arbitrary target.
//
// Oracles (never bare no-panic):
//   - A trimmed "" or "*" matcher matches every target with no error.
//   - When the trimmed matcher matches exactMatcherClassRe ([A-Za-z0-9_|,-] and
//     space only), the result is never an error and equals membership of target
//     in the segments split on '|' and ',', each trimmed — pure set membership,
//     independent of regexp. The class is derived here, not from isExactMatcher,
//     so a wrong exact-class definition in the implementation fails the fuzz.
//   - When matchTarget falls through to regexp mode and compiles, its verdict
//     equals regexp.MatchString; a compile error yields (false, err).
//   - matchTarget is deterministic.
func FuzzMatchTarget(f *testing.F) {
	f.Add("Bash", "Bash")
	f.Add("Edit|Write", "Write")
	f.Add("Edit, Write", "Write")
	f.Add("code-reviewer", "code-reviewers")
	f.Add("Bash", "BashOutput")
	f.Add(" Bash ", "Bash")
	f.Add("*", "anything")
	f.Add("", "anything")
	f.Add("^Bash.*", "BashOutput")
	f.Add("[", "x")
	f.Add("a|b|c", "")
	f.Add("Read", "read")

	f.Fuzz(func(t *testing.T, matcher, target string) {
		ok, err := matchTarget(matcher, target)

		// Determinism.
		if ok2, err2 := matchTarget(matcher, target); ok2 != ok || (err == nil) != (err2 == nil) {
			t.Fatalf("matchTarget not deterministic for (%q,%q)", matcher, target)
		}

		m := strings.TrimSpace(matcher)

		switch {
		case m == "" || m == "*":
			if !ok || err != nil {
				t.Fatalf("wildcard matcher %q: got (%v,%v), want (true,nil)", matcher, ok, err)
			}

		case exactMatcherClassRe.MatchString(m):
			if err != nil {
				t.Fatalf("exact matcher %q returned error %v", matcher, err)
			}
			want := slices.Contains(trimmedSplit(m), target)
			if ok != want {
				t.Fatalf("exact matcher %q vs %q: got %v, want %v", matcher, target, ok, want)
			}

		default:
			// Regexp mode: verdict must equal a fresh RE2 match, or be a
			// (false, err) on compile failure.
			re, compileErr := regexp.Compile(m)
			if compileErr != nil {
				if ok || err == nil {
					t.Fatalf("uncompilable matcher %q: got (%v,%v), want (false, err)", matcher, ok, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("compilable regexp matcher %q returned error %v", matcher, err)
			}
			if want := re.MatchString(target); ok != want {
				t.Fatalf("regexp matcher %q vs %q: got %v, want %v", matcher, target, ok, want)
			}
		}
	})
}

// exactMatcherClassRe is the exact-matcher character class, written as a regex
// independent of isExactMatcher. Note that "" does not match it; the empty
// matcher is the wildcard branch.
var exactMatcherClassRe = regexp.MustCompile(`^[A-Za-z0-9_|, -]+$`)

// trimmedSplit returns an exact matcher's alternatives split on '|' and ',',
// each trimmed. It is written independently of splitExactMatcher so the oracle
// stays a real check rather than a mirror of the implementation.
func trimmedSplit(m string) []string {
	parts := strings.FieldsFunc(m, func(r rune) bool { return r == '|' || r == ',' })
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// FuzzParseHookOutput drives parseHookOutput — the package's real hook-stdout
// decode seam (json.Unmarshal of the hook JSON protocol, with plain-text
// fallback). Input is the hook's stdout plus its exit code. Beyond no-panic it
// asserts the exit-code contract: a non-zero exit is always reported as an error
// carrying the raw output, and the recorded RawExitCode always echoes the input.
func FuzzParseHookOutput(f *testing.F) {
	seeds := []struct {
		out  string
		code int
	}{
		{`{"continue":false,"systemMessage":"stop"}`, 0},
		{`{"decision":"block","reason":"nope"}`, 0},
		{`{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"x","updatedInput":{"a":1},"additionalContext":"ctx"}}`, 0},
		{`{"suppressOutput":true,"terminalSequence":"\u001b[0m"}`, 0},
		{"plain text message", 0},
		{"error happened", 2},
		{"", 0},
		{"not json {", 0},
		{`{"decision":"approve"}`, 0},
	}
	for _, s := range seeds {
		f.Add(s.out, s.code)
	}

	f.Fuzz(func(t *testing.T, out string, code int) {
		result := parseHookOutput(out, code, nil)

		if result.RawExitCode != code {
			t.Fatalf("RawExitCode = %d, want echoed input %d", result.RawExitCode, code)
		}
		if code != 0 {
			if !result.IsError {
				t.Fatalf("non-zero exit %d not reported as error", code)
			}
			if result.SystemMessage != out {
				t.Fatalf("non-zero exit dropped raw output: got %q want %q", result.SystemMessage, out)
			}
		}
	})
}
