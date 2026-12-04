package schema

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCommunicateToolStateQuietNote(t *testing.T) {
	t.Parallel()
	tr := true
	fa := false

	rawQuiet, err := json.Marshal(CommunicateToolState{
		Accepted:  &tr,
		EndTurn:   &tr,
		Quiet:     &tr,
		QuietNote: "  waiting on go test  ",
	})
	if err != nil {
		t.Fatalf("Marshal quiet state: %v", err)
	}
	if got := QuietCommunicateNote(rawQuiet); got != "waiting on go test" {
		t.Fatalf("QuietCommunicateNote(quiet) = %q, want %q", got, "waiting on go test")
	}

	rawLoud, err := json.Marshal(CommunicateToolState{
		Accepted:  &tr,
		EndTurn:   &tr,
		Quiet:     &fa,
		QuietNote: "ignored when not quiet",
	})
	if err != nil {
		t.Fatalf("Marshal non-quiet state: %v", err)
	}
	if got := QuietCommunicateNote(rawLoud); got != "" {
		t.Fatalf("QuietCommunicateNote(non-quiet) = %q, want empty", got)
	}

	if got := QuietCommunicateNote(nil); got != "" {
		t.Fatalf("QuietCommunicateNote(nil) = %q, want empty", got)
	}
	if got := QuietCommunicateNote(json.RawMessage(`{invalid`)); got != "" {
		t.Fatalf("QuietCommunicateNote(invalid) = %q, want empty", got)
	}
}

func TestTurnQuietYieldJSONRoundTrip(t *testing.T) {
	t.Parallel()
	data, err := json.Marshal(Turn{Kind: TurnAssistant, QuietYield: true})
	if err != nil {
		t.Fatalf("Marshal Turn: %v", err)
	}
	var got Turn
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal Turn: %v", err)
	}
	if !got.QuietYield {
		t.Fatalf("QuietYield = false after round-trip, raw=%s", data)
	}
}

func TestQuietCommunicateCommentary(t *testing.T) {
	t.Parallel()
	tr := true
	fa := false

	rawQuiet, err := json.Marshal(CommunicateToolState{
		Accepted:        &tr,
		EndTurn:         &tr,
		Quiet:           &tr,
		QuietNote:       "waiting on CI",
		QuietCommentary: "  Running the suite now.  ",
	})
	if err != nil {
		t.Fatalf("Marshal quiet state: %v", err)
	}
	if got := QuietCommunicateCommentary(rawQuiet); got != "Running the suite now." {
		t.Fatalf("QuietCommunicateCommentary(quiet) = %q, want trimmed commentary", got)
	}
	if got := QuietCommunicateNote(rawQuiet); got != "waiting on CI" {
		t.Fatalf("QuietCommunicateNote(quiet) = %q, want %q", got, "waiting on CI")
	}

	rawNoCommentary, err := json.Marshal(CommunicateToolState{
		Accepted: &tr,
		EndTurn:  &tr,
		Quiet:    &tr,
	})
	if err != nil {
		t.Fatalf("Marshal quiet state without commentary: %v", err)
	}
	if got := QuietCommunicateCommentary(rawNoCommentary); got != "" {
		t.Fatalf("QuietCommunicateCommentary(no commentary) = %q, want empty", got)
	}

	rawLoud, err := json.Marshal(CommunicateToolState{
		Accepted:        &tr,
		EndTurn:         &tr,
		Quiet:           &fa,
		QuietCommentary: "ignored when not quiet",
	})
	if err != nil {
		t.Fatalf("Marshal non-quiet state: %v", err)
	}
	if got := QuietCommunicateCommentary(rawLoud); got != "" {
		t.Fatalf("QuietCommunicateCommentary(non-quiet) = %q, want empty", got)
	}

	if got := QuietCommunicateCommentary(nil); got != "" {
		t.Fatalf("QuietCommunicateCommentary(nil) = %q, want empty", got)
	}
	if got := QuietCommunicateCommentary(json.RawMessage(`{invalid`)); got != "" {
		t.Fatalf("QuietCommunicateCommentary(invalid) = %q, want empty", got)
	}
}

func TestTurnQuietCompanionJSONRoundTrip(t *testing.T) {
	t.Parallel()
	data, err := json.Marshal(Turn{Kind: TurnAssistant, QuietCompanion: true})
	if err != nil {
		t.Fatalf("Marshal Turn: %v", err)
	}
	var got Turn
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal Turn: %v", err)
	}
	if !got.QuietCompanion {
		t.Fatalf("QuietCompanion = false after round-trip, raw=%s", data)
	}
	if got.QuietYield {
		t.Fatalf("QuietYield = true after round-trip, raw=%s", data)
	}
}

func TestCommunicateArgsOutcome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                   string
		raw                    string
		wantEndTurn, wantQuiet bool
		wantOK                 bool
	}{
		{name: "empty", raw: ``, wantOK: false},
		{name: "malformed", raw: `{not json`, wantOK: false},
		{name: "omitted_defaults_send_and_end_turn", raw: `{"message":"hi"}`, wantEndTurn: true, wantOK: true},
		{name: "explicit_send_and_end_turn", raw: `{"message":"hi","next":"send_and_end_turn"}`, wantEndTurn: true, wantOK: true},
		{name: "send_and_continue", raw: `{"message":"hi","next":"send_and_continue"}`, wantOK: true},
		{name: "send_and_await_answer", raw: `{"message":"hi","next":"send_and_await_answer"}`, wantEndTurn: true, wantOK: true},
		{name: "log_quietly_and_end_turn", raw: `{"message":"waiting","next":"log_quietly_and_end_turn"}`, wantQuiet: true, wantOK: true},
		{name: "legacy_end_turn_true", raw: `{"end_turn":true}`, wantEndTurn: true, wantOK: true},
		{name: "legacy_end_turn_false", raw: `{"end_turn":false}`, wantOK: true},
	} {
		endTurn, quiet, ok := CommunicateArgsOutcome(json.RawMessage(tc.raw))
		if endTurn != tc.wantEndTurn || quiet != tc.wantQuiet || ok != tc.wantOK {
			t.Errorf("%s: got (endTurn=%v quiet=%v ok=%v), want (%v, %v, %v)",
				tc.name, endTurn, quiet, ok, tc.wantEndTurn, tc.wantQuiet, tc.wantOK)
		}
	}
}

func TestCommunicateArgsAwaitAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  string
		want bool
	}{
		{name: "empty", raw: ``, want: false},
		{name: "malformed", raw: `{not json`, want: false},
		{name: "omitted", raw: `{"message":"hi"}`, want: false},
		{name: "send_and_end_turn", raw: `{"message":"hi","next":"send_and_end_turn"}`, want: false},
		{name: "send_and_continue", raw: `{"message":"hi","next":"send_and_continue"}`, want: false},
		{name: "log_quietly_and_end_turn", raw: `{"message":"waiting","next":"log_quietly_and_end_turn"}`, want: false},
		{name: "send_and_await_answer", raw: `{"message":"Which db?","next":"send_and_await_answer"}`, want: true},
		{name: "padded_send_and_await_answer", raw: `{"message":"Which db?","next":" send_and_await_answer "}`, want: true},
	} {
		if got := CommunicateArgsAwaitAnswer(json.RawMessage(tc.raw)); got != tc.want {
			t.Errorf("%s: CommunicateArgsAwaitAnswer = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCommunicateToolStateIsAwaitAnswer(t *testing.T) {
	t.Parallel()
	tr := true
	fa := false
	if got := (CommunicateToolState{}).IsAwaitAnswer(); got {
		t.Errorf("zero state IsAwaitAnswer = true, want false")
	}
	if got := (CommunicateToolState{Quiet: &tr}).IsAwaitAnswer(); got {
		t.Errorf("quiet-only state IsAwaitAnswer = true, want false")
	}
	if got := (CommunicateToolState{AwaitAnswer: &fa}).IsAwaitAnswer(); got {
		t.Errorf("explicit false IsAwaitAnswer = true, want false")
	}
	if got := (CommunicateToolState{AwaitAnswer: &tr}).IsAwaitAnswer(); !got {
		t.Errorf("explicit true IsAwaitAnswer = false, want true")
	}
}

func TestNormalizeQuietNote(t *testing.T) {
	t.Parallel()
	if got := NormalizeQuietNote("  waiting\non\t\tbuild\n  step 2  "); got != "waiting on build step 2" {
		t.Fatalf("NormalizeQuietNote whitespace = %q", got)
	}
	long := "Palm is in: " + strings.Repeat("y", 400) + "  \n\ttrailing detail"
	want := "Palm is in: " + strings.Repeat("y", 400) + " trailing detail"
	if got := NormalizeQuietNote(long); got != want {
		t.Fatalf("NormalizeQuietNote truncated or altered long note: got len=%d tail=%q, want len=%d", len(got), got[max(0, len(got)-30):], len(want))
	}
}
