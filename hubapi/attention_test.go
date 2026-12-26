package hubapi

import (
	"encoding/json"
	"os"
	"testing"
)

func TestAttentionRank(t *testing.T) {
	cases := []struct {
		in                      string
		ask, approval, awaiting bool
		want                    int
	}{
		{"errored", false, false, false, 5},
		{"awaiting", true, false, false, 4},
		{"awaiting", false, false, true, 4},
		{"active", false, true, false, 4},
		{"active", false, false, false, 3},
		{"active", false, false, true, 3},
		{"warning", false, false, false, 2},
		// A turn that merely ended on needs_response is finished, not
		// attention: it rests at idle's rank.
		{"awaiting", false, false, false, 1},
		{"idle", false, false, false, 1},
		{"ended", false, false, false, 0},
		{"unknown", false, false, false, 0},
	}
	for _, c := range cases {
		if got := AttentionRank(c.in, c.ask, c.approval, c.awaiting); got != c.want {
			t.Errorf("AttentionRank(%q, %v, %v, %v) = %d, want %d", c.in, c.ask, c.approval, c.awaiting, got, c.want)
		}
	}
}

func TestRollupRank(t *testing.T) {
	cases := []struct {
		in                      string
		ask, approval, awaiting bool
		want                    int
	}{
		{"errored", false, false, false, 5},
		{"awaiting", true, false, false, 4},
		{"awaiting", false, false, true, 4},
		{"active", false, true, false, 4},
		{"warning", false, false, false, 3},
		{"active", false, false, false, 2},
		{"active", false, false, true, 2},
		{"awaiting", false, false, false, 1},
		{"idle", false, false, false, 1},
		{"ended", false, false, false, 0},
		{"unknown", false, false, false, 0},
	}
	for _, c := range cases {
		if got := RollupRank(c.in, c.ask, c.approval, c.awaiting); got != c.want {
			t.Errorf("RollupRank(%q, %v, %v, %v) = %d, want %d", c.in, c.ask, c.approval, c.awaiting, got, c.want)
		}
	}
}

func TestAttentionRanks(t *testing.T) {
	cases := []struct {
		in                      string
		ask, approval, awaiting bool
		attention, rollup       int
	}{
		{"errored", false, false, false, 5, 5},
		{"awaiting", true, false, false, 4, 4},
		{"awaiting", false, false, true, 4, 4},
		{"active", false, true, false, 4, 4},
		{"active", false, false, false, 3, 2},
		{"active", false, false, true, 3, 2},
		{"warning", false, false, false, 2, 3},
		// A turn that merely ended on needs_response is finished, not
		// attention: it rests at idle's rank.
		{"awaiting", false, false, false, 1, 1},
		{"idle", false, false, false, 1, 1},
		{"ended", false, false, false, 0, 0},
		{"unknown", false, false, false, 0, 0},
	}
	for _, c := range cases {
		if got := AttentionRank(c.in, c.ask, c.approval, c.awaiting); got != c.attention {
			t.Errorf("AttentionRank(%q, %v, %v, %v) = %d, want %d", c.in, c.ask, c.approval, c.awaiting, got, c.attention)
		}
		if got := RollupRank(c.in, c.ask, c.approval, c.awaiting); got != c.rollup {
			t.Errorf("RollupRank(%q, %v, %v, %v) = %d, want %d", c.in, c.ask, c.approval, c.awaiting, got, c.rollup)
		}
	}
}

func TestAttentionRank_ErroredOutranksAwaiting(t *testing.T) {
	if AttentionRank("errored", false, false, false) <= AttentionRank("awaiting", true, false, false) {
		t.Fatal("errored must outrank awaiting")
	}
	if RollupRank("errored", false, false, false) <= RollupRank("awaiting", false, false, true) {
		t.Fatal("RollupRank: errored must outrank an awaiting answer")
	}
}

// The same fixture drives appwire-client's approvalWaiting test, so the hub
// and the clients cannot disagree about which states an approval escalates.
func TestAttentionState(t *testing.T) {
	raw, err := os.ReadFile("../testdata/attention/approval_state.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		State           string `json:"state"`
		ApprovalPending bool   `json:"approval_pending"`
		Want            string `json:"want"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if got := AttentionState(c.State, c.ApprovalPending); got != c.Want {
			t.Errorf("AttentionState(%q, %v) = %q, want %q", c.State, c.ApprovalPending, got, c.Want)
		}
	}
}

// The same fixture drives appwire-client's attentionState test, so the hub's
// NeedsAction/NeedsResponse and the clients' board classes cannot disagree
// about an awaited answer. running_children and offline are client display
// facts the hub never sees: they shape the fixture's attention_class only.
func TestNeedsActionFixture(t *testing.T) {
	raw, err := os.ReadFile("../testdata/attention/needs_action.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		State           string `json:"state"`
		AskPending      bool   `json:"ask_pending"`
		ApprovalPending bool   `json:"approval_pending"`
		AwaitingAnswer  bool   `json:"awaiting_answer"`
		NeedsAction     bool   `json:"needs_action"`
		NeedsResponse   bool   `json:"needs_response"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if got := NeedsAction(c.State, c.AskPending, c.ApprovalPending, c.AwaitingAnswer); got != c.NeedsAction {
			t.Errorf("NeedsAction(%q, %v, %v, %v) = %v, want %v", c.State, c.AskPending, c.ApprovalPending, c.AwaitingAnswer, got, c.NeedsAction)
		}
		if got := NeedsResponse(c.State, c.AskPending, c.AwaitingAnswer); got != c.NeedsResponse {
			t.Errorf("NeedsResponse(%q, %v, %v) = %v, want %v", c.State, c.AskPending, c.AwaitingAnswer, got, c.NeedsResponse)
		}
	}
}

func TestNeedsYouBand(t *testing.T) {
	cases := []struct {
		state                       string
		askPending, approvalPending bool
		awaitingAnswer              bool
		want                        int
	}{
		{"errored", false, false, false, 2},
		{"errored", true, false, false, 2}, // errored always outranks ask-pending
		{"errored", false, true, false, 2}, // ...and a pending approval
		{"errored", false, false, true, 2}, // ...and an awaiting answer
		{"awaiting", true, false, false, 1},
		{"awaiting", false, false, true, 1},
		// An approval blocks mid-turn, so its session still reports "active";
		// it waits on a person the way a question does and shares its band.
		{"active", false, true, false, 1},
		// A turn that merely ended on needs_response is finished, not blocked:
		// it never reaches this tier, so it has no band (#2629).
		{"awaiting", false, false, false, 0},
		{"warning", false, false, false, 0},
		// A restart outranks the approval, as in AttentionState.
		{"restartRequired", false, true, false, 0},
	}
	for _, c := range cases {
		if got := NeedsYouBand(c.state, c.askPending, c.approvalPending, c.awaitingAnswer); got != c.want {
			t.Errorf("NeedsYouBand(%q, %v, %v, %v) = %d, want %d", c.state, c.askPending, c.approvalPending, c.awaitingAnswer, got, c.want)
		}
	}
}

// A send_and_await_answer raise blocks on a person the way a question does: it
// is actionable, sits in the blocked band, and is not the legacy needs_response
// rest. An active session that only carries the flag is still working.
func TestNeedsActionAwaitingAnswer(t *testing.T) {
	cases := []struct {
		name                                  string
		state                                 string
		askPending, approvalPending, awaiting bool
		want                                  bool
	}{
		{"awaiting answer", "awaiting", false, false, true, true},
		{"pending question", "awaiting", true, false, false, true},
		{"pending approval", "active", false, true, false, true},
		{"active while working", "active", false, false, true, false},
		{"legacy bare awaiting", "awaiting", false, false, false, false},
		{"warning", "warning", false, false, false, true},
		{"restart", "restartRequired", false, false, false, true},
		{"errored", "errored", false, false, true, false},
	}
	for _, c := range cases {
		if got := NeedsAction(c.state, c.askPending, c.approvalPending, c.awaiting); got != c.want {
			t.Errorf("%s: NeedsAction(%q, %v, %v, %v) = %v, want %v", c.name, c.state, c.askPending, c.approvalPending, c.awaiting, got, c.want)
		}
	}
}

// ---- cutover 2026-12-04: a daemon older than the awaitingAnswer wire field
// cannot send it, so a bare awaiting rest from one stays the #2629
// needs_response shape (informative, not actionable). A daemon that does send
// awaitingAnswer clears both the legacy rest and the question flag.
func TestNeedsResponseAwaitingAnswer(t *testing.T) {
	cases := []struct {
		name                 string
		state                string
		askPending, awaiting bool
		want                 bool
	}{
		{"legacy bare awaiting", "awaiting", false, false, true},
		{"awaiting answer", "awaiting", false, true, false},
		{"pending question", "awaiting", true, false, false},
		{"plain reply", "idle", false, false, false},
		{"active", "active", false, true, false},
	}
	for _, c := range cases {
		if got := NeedsResponse(c.state, c.askPending, c.awaiting); got != c.want {
			t.Errorf("%s: NeedsResponse(%q, %v, %v) = %v, want %v", c.name, c.state, c.askPending, c.awaiting, got, c.want)
		}
	}
}
