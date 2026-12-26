package hubcore

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// A turn that merely ended on needs_response is finished, not blocked: the
// session stays live and keeps its row, but neither the badge summary nor the
// attention entry counts it as needing a person. #2629.
func TestDeriveAttention_PlainAwaitingLeavesNeedsYou(t *testing.T) {
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01FIN", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01ASK", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01FIN", Status: appwire.ThreadStatusAwaiting},
		{PID: 2, SessionID: "01ASK", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
	}
	entries, sum := DeriveAttention(metas, live, nil)
	if sum.NeedsYou != 1 {
		t.Fatalf("summary = %+v, want NeedsYou:1 (only the pending question)", sum)
	}
	if got := entries["01FIN"].Level; got != "idle" {
		t.Errorf("finished entry Level = %q, want idle", got)
	}
	if got := entries["01ASK"].Level; got != "needs_you" {
		t.Errorf("question entry Level = %q, want needs_you", got)
	}
}

func TestDeriveAttention_SummaryCountsTierEligibleOnly(t *testing.T) {
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "01A", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01SUB", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}, IsSubagent: true, ParentSessionID: "01A"},
		{ID: "01ARCH", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01ERR", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01WORK", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01A", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 2, SessionID: "01SUB", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 3, SessionID: "01ARCH", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 4, SessionID: "01ERR", Status: appwire.ThreadStatusSystemError},
		{PID: 5, SessionID: "01WORK", Status: appwire.ThreadStatusActive},
	}
	decisions := map[ArchiveKey]bool{{Kind: "session", ID: "01ARCH"}: true}
	m, sum := DeriveAttention(metas, live, decisions)
	if sum.NeedsYou != 1 || sum.Error != 1 || sum.Working != 1 {
		t.Fatalf("summary = %+v, want NeedsYou:1 Error:1 Working:1 (subagent + archived excluded)", sum)
	}
	if m["01A"].Level != "needs_you" || m["01ERR"].Level != "error" || m["01WORK"].Level != "working" {
		t.Fatalf("levels = %v", m)
	}
	if _, ok := m["01SUB"]; ok {
		t.Fatal("subagent must not carry attention")
	}
	if _, ok := m["01ARCH"]; ok {
		t.Fatal("archived must not carry attention")
	}
}

func TestDeriveAttention_StaleUnarchivedNeverDecays(t *testing.T) {
	// A live awaiting session whose meta is older than the sidebar's 14-day
	// age-archive window must STILL carry attention unless the user explicitly
	// archived it: the badge summary is defined as the tier-eligible set, and
	// the NeedsYou tier suppresses only manual archive decisions (tree.go).
	// needs_you never decays (spec v5) — age-based auto-archive must not
	// silently drop a session from the badge while the tier still shows it.
	now := time.Now()
	stale := now.Add(-30 * 24 * time.Hour)
	metas := []schema.SessionMeta{
		{ID: "01STALE", UpdatedAt: stale, CreatedAt: stale, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
		{ID: "01STALEUN", UpdatedAt: stale, CreatedAt: stale, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01STALE", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 2, SessionID: "01STALEUN", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
	}
	// 01STALE has NO decision; 01STALEUN has an explicit un-archive (false)
	// decision. Both are tier-eligible: only decision==true suppresses.
	decisions := map[ArchiveKey]bool{{Kind: "session", ID: "01STALEUN"}: false}
	m, sum := DeriveAttention(metas, live, decisions)
	if sum.NeedsYou != 2 {
		t.Fatalf("summary = %+v, want NeedsYou:2 (stale-but-live sessions never decay out of the badge)", sum)
	}
	if m["01STALE"].Level != "needs_you" {
		t.Fatalf("stale undecided session = %+v, want Level needs_you (no age decay)", m["01STALE"])
	}
	if m["01STALEUN"].Level != "needs_you" {
		t.Fatalf("stale explicitly-unarchived session = %+v, want Level needs_you", m["01STALEUN"])
	}
}

func TestAttentionWatcher_DiffEmitsOncePerChangeAndSeedsSilently(t *testing.T) {
	var emitted []appwire.AttentionChangedPayload
	w := NewAttentionWatcher(func(p appwire.AttentionChangedPayload) { emitted = append(emitted, p) })
	first := map[string]appwire.AttentionEntry{"01A": {ID: "01A", Level: "needs_you"}}
	w.Tick(first, appwire.AttentionSummary{NeedsYou: 1})
	if len(emitted) != 0 {
		t.Fatalf("first tick must seed silently, emitted %d", len(emitted))
	}
	w.Tick(first, appwire.AttentionSummary{NeedsYou: 1})
	if len(emitted) != 0 {
		t.Fatal("no change, no emit")
	}
	second := map[string]appwire.AttentionEntry{"01A": {ID: "01A", Level: "working"}}
	w.Tick(second, appwire.AttentionSummary{Working: 1})
	if len(emitted) != 1 || len(emitted[0].Changed) != 1 ||
		emitted[0].Changed[0].Level != "working" || emitted[0].Changed[0].PrevLevel != "needs_you" {
		t.Fatalf("emitted = %+v", emitted)
	}
	// A session disappearing (daemon gone) transitions to idle-family: emit with prevLevel.
	w.Tick(map[string]appwire.AttentionEntry{}, appwire.AttentionSummary{})
	if len(emitted) != 2 || emitted[1].Changed[0].Level != "idle" {
		t.Fatalf("disappearance emit = %+v", emitted)
	}
}

func TestDeriveAttention_CarriesAskPending(t *testing.T) {
	metas := []schema.SessionMeta{{ID: "01A", EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}}}
	live := []LiveEntry{{SessionID: "01A", Status: "awaiting", PendingAsk: true}}
	entries, _ := DeriveAttention(metas, live, nil)
	if !entries["01A"].AskPending {
		t.Fatalf("expected AttentionEntry.AskPending=true, got %+v", entries["01A"])
	}
}

// TestDeriveAttention_CarriesNeedsResponse: a session that rests
// awaiting without a pending question ended its turn with needs_response, and
// the entry says so, so a client can treat a needs-your-reply like a question.
// A plain reply rests idle, so it never carries the flag.
func TestDeriveAttention_CarriesNeedsResponse(t *testing.T) {
	metas := []schema.SessionMeta{{ID: "01A", EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}}}
	for _, tc := range []struct {
		name string
		live LiveEntry
		want bool
	}{
		{"needs_response rest", LiveEntry{SessionID: "01A", Status: appwire.ThreadStatusAwaiting}, true},
		{"pending question", LiveEntry{SessionID: "01A", Status: appwire.ThreadStatusAwaiting, PendingAsk: true}, false},
		{"awaiting answer", LiveEntry{SessionID: "01A", Status: appwire.ThreadStatusAwaiting, AwaitingAnswer: true}, false},
		{"plain reply", LiveEntry{SessionID: "01A", Status: appwire.ThreadStatusIdle}, false},
		{"pending approval", LiveEntry{SessionID: "01A", Status: appwire.ThreadStatusActive, PendingEscalation: true}, false},
		{"approval over a needs_response rest", LiveEntry{SessionID: "01A", Status: appwire.ThreadStatusAwaiting, PendingEscalation: true}, true},
		{"failure", LiveEntry{SessionID: "01A", Status: appwire.ThreadStatusSystemError}, false},
		{"warning", LiveEntry{SessionID: "01A", Status: appwire.ThreadStatusWarning}, false},
		{"restart required", LiveEntry{SessionID: "01A", Status: appwire.ThreadStatusRestartRequired}, false},
	} {
		entries, _ := DeriveAttention(metas, []LiveEntry{tc.live}, nil)
		if got := entries["01A"].NeedsResponse; got != tc.want {
			t.Fatalf("%s: NeedsResponse = %v, want %v (entry %+v)", tc.name, got, tc.want, entries["01A"])
		}
	}
}

// TestDeriveAttention_CarriesAwaitingAnswer: a send_and_await_answer
// raise needs a person without a pending ask_user question. The attention
// entry says so, is needs_you, and is not the legacy needs_response rest.
func TestDeriveAttention_CarriesAwaitingAnswer(t *testing.T) {
	metas := []schema.SessionMeta{{ID: "01A", EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}}}
	entries, sum := DeriveAttention(metas, []LiveEntry{{SessionID: "01A", Status: appwire.ThreadStatusAwaiting, AwaitingAnswer: true}}, nil)
	e := entries["01A"]
	if e.Level != "needs_you" || !e.AwaitingAnswer || e.NeedsResponse || e.AskPending {
		t.Fatalf("entry = %+v, want needs_you carrying AwaitingAnswer alone", e)
	}
	if sum.NeedsYou != 1 {
		t.Fatalf("summary = %+v, want one needs-you session", sum)
	}
}

// TestDeriveAttention_CarriesApprovalPending: the attention entry says
// why an escalation-promoted session needs you, beside the promotion, so a
// client can show an approval.
func TestDeriveAttention_CarriesApprovalPending(t *testing.T) {
	metas := []schema.SessionMeta{{ID: "01A", EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}}}
	live := []LiveEntry{{SessionID: "01A", Status: appwire.ThreadStatusActive, PendingEscalation: true}}
	entries, _ := DeriveAttention(metas, live, nil)
	if got := entries["01A"]; !got.ApprovalPending || got.Level != "needs_you" {
		t.Fatalf("entry = %+v, want ApprovalPending at level needs_you", got)
	}
	live = []LiveEntry{{SessionID: "01A", Status: appwire.ThreadStatusActive}}
	entries, _ = DeriveAttention(metas, live, nil)
	if entries["01A"].ApprovalPending {
		t.Fatalf("entry without an escalation carries ApprovalPending: %+v", entries["01A"])
	}
}

func TestDeriveAttention_PendingEscalationPromotesToNeedsYou(t *testing.T) {
	metas := []schema.SessionMeta{{ID: "01A", EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}}}
	// A sandbox escalation blocks MID-TURN, so the daemon status is still "active"
	// (level "working"). The pending-escalation flag must promote it to needs_you so
	// the owning session lights up cross-session.
	live := []LiveEntry{{SessionID: "01A", Status: "active", PendingEscalation: true}}
	entries, sum := DeriveAttention(metas, live, nil)
	if entries["01A"].Level != "needs_you" {
		t.Fatalf("a pending escalation must promote an active session to needs_you, got %+v", entries["01A"])
	}
	if sum.NeedsYou != 1 || sum.Working != 0 {
		t.Fatalf("summary must count it as needs_you, got %+v", sum)
	}

	// Clearing the escalation returns it to working (no residual attention).
	live = []LiveEntry{{SessionID: "01A", Status: "active", PendingEscalation: false}}
	entries, sum = DeriveAttention(metas, live, nil)
	if entries["01A"].Level != "working" || sum.NeedsYou != 0 {
		t.Fatalf("clearing the escalation must return the session to working, got %+v / %+v", entries["01A"], sum)
	}
}

func TestDeriveAttention_PendingEscalationNeverDowngradesError(t *testing.T) {
	metas := []schema.SessionMeta{{ID: "01A", EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}}}
	live := []LiveEntry{{SessionID: "01A", Status: appwire.ThreadStatusSystemError, PendingEscalation: true}}
	entries, _ := DeriveAttention(metas, live, nil)
	if entries["01A"].Level != "error" {
		t.Fatalf("a pending escalation must not downgrade an error state, got %+v", entries["01A"])
	}
}

// Pending raises and escalations surface on the attention entry: an awaiting
// session carries the reason it needs a person, an escalation promotes an
// active session to needs_you, and it never downgrades an error.
func TestDeriveAttention_PendingFlagsAndEscalations(t *testing.T) {
	type derived struct {
		entry appwire.AttentionEntry
		sum   appwire.AttentionSummary
	}
	metas := []schema.SessionMeta{{ID: "01A", EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/x"}}}
	for _, tc := range []struct {
		name  string
		live  []LiveEntry
		check func(t *testing.T, got []derived)
	}{
		{
			name: "pending ask",
			live: []LiveEntry{{SessionID: "01A", Status: "awaiting", PendingAsk: true}},
			check: func(t *testing.T, got []derived) {
				if !got[0].entry.AskPending {
					t.Fatalf("expected AttentionEntry.AskPending=true, got %+v", got[0].entry)
				}
			},
		},
		{
			// A send_and_await_answer raise needs a person without a pending
			// ask_user question. The attention entry says so, is needs_you, and
			// is not the legacy needs_response rest.
			name: "awaiting answer",
			live: []LiveEntry{{SessionID: "01A", Status: appwire.ThreadStatusAwaiting, AwaitingAnswer: true}},
			check: func(t *testing.T, got []derived) {
				e := got[0].entry
				if e.Level != "needs_you" || !e.AwaitingAnswer || e.NeedsResponse || e.AskPending {
					t.Fatalf("entry = %+v, want needs_you carrying AwaitingAnswer alone", e)
				}
				if got[0].sum.NeedsYou != 1 {
					t.Fatalf("summary = %+v, want one needs-you session", got[0].sum)
				}
			},
		},
		{
			// The attention entry says why an escalation-promoted session needs
			// you, beside the promotion, so a client can show an approval.
			name: "approval pending",
			live: []LiveEntry{
				{SessionID: "01A", Status: appwire.ThreadStatusActive, PendingEscalation: true},
				{SessionID: "01A", Status: appwire.ThreadStatusActive},
			},
			check: func(t *testing.T, got []derived) {
				if e := got[0].entry; !e.ApprovalPending || e.Level != "needs_you" {
					t.Fatalf("entry = %+v, want ApprovalPending at level needs_you", e)
				}
				if got[1].entry.ApprovalPending {
					t.Fatalf("entry without an escalation carries ApprovalPending: %+v", got[1].entry)
				}
			},
		},
		{
			// A sandbox escalation blocks MID-TURN, so the daemon status is still
			// "active" (level "working"). The pending-escalation flag must promote
			// it to needs_you so the owning session lights up cross-session.
			name: "pending escalation promotes active session",
			live: []LiveEntry{
				{SessionID: "01A", Status: "active", PendingEscalation: true},
				// Clearing the escalation returns it to working (no residual attention).
				{SessionID: "01A", Status: "active", PendingEscalation: false},
			},
			check: func(t *testing.T, got []derived) {
				if got[0].entry.Level != "needs_you" {
					t.Fatalf("a pending escalation must promote an active session to needs_you, got %+v", got[0].entry)
				}
				if got[0].sum.NeedsYou != 1 || got[0].sum.Working != 0 {
					t.Fatalf("summary must count it as needs_you, got %+v", got[0].sum)
				}
				if got[1].entry.Level != "working" || got[1].sum.NeedsYou != 0 {
					t.Fatalf("clearing the escalation must return the session to working, got %+v / %+v", got[1].entry, got[1].sum)
				}
			},
		},
		{
			name: "pending escalation never downgrades error",
			live: []LiveEntry{{SessionID: "01A", Status: appwire.ThreadStatusSystemError, PendingEscalation: true}},
			check: func(t *testing.T, got []derived) {
				if got[0].entry.Level != "error" {
					t.Fatalf("a pending escalation must not downgrade an error state, got %+v", got[0].entry)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make([]derived, len(tc.live))
			for i, live := range tc.live {
				entries, sum := DeriveAttention(metas, []LiveEntry{live}, nil)
				got[i] = derived{entry: entries["01A"], sum: sum}
			}
			tc.check(t, got)
		})
	}
}

func TestAttentionWatcher_TicksOnAskOnlyFlip(t *testing.T) {
	var got []appwire.AttentionChangedPayload
	w := NewAttentionWatcher(func(p appwire.AttentionChangedPayload) { got = append(got, p) })
	base := map[string]appwire.AttentionEntry{"01A": {ID: "01A", Level: "needs_you", AskPending: false}}
	w.Tick(base, appwire.AttentionSummary{}) // seed, silent

	flipped := map[string]appwire.AttentionEntry{"01A": {ID: "01A", Level: "needs_you", AskPending: true}}
	w.Tick(flipped, appwire.AttentionSummary{})
	if len(got) != 1 {
		t.Fatalf("expected one emitted payload for an ask-only flip (Level unchanged), got %d", len(got))
	}
	if !got[0].Changed[0].AskPending {
		t.Fatalf("changed entry must carry the new AskPending=true, got %+v", got[0].Changed[0])
	}
}

// TestAttentionWatcher_TicksOnApprovalOnlyFlip: level and ask can hold
// still while the approval moves; a client keyed on the approval must hear it,
// and a session that goes away clears it.
func TestAttentionWatcher_TicksOnApprovalOnlyFlip(t *testing.T) {
	var got []appwire.AttentionChangedPayload
	w := NewAttentionWatcher(func(p appwire.AttentionChangedPayload) { got = append(got, p) })
	w.Tick(map[string]appwire.AttentionEntry{"01A": {ID: "01A", Level: "needs_you", AskPending: true}}, appwire.AttentionSummary{})
	w.Tick(map[string]appwire.AttentionEntry{"01A": {ID: "01A", Level: "needs_you", AskPending: true, ApprovalPending: true}}, appwire.AttentionSummary{})
	if len(got) != 1 || !got[0].Changed[0].ApprovalPending {
		t.Fatalf("payloads = %+v, want one change carrying ApprovalPending", got)
	}
	w.Tick(map[string]appwire.AttentionEntry{}, appwire.AttentionSummary{})
	if len(got) != 2 || got[1].Changed[0].ApprovalPending {
		t.Fatalf("payloads = %+v, want the gone entry with ApprovalPending cleared", got)
	}
}

// TestAttentionWatcher_TicksOnNeedsResponseOnlyFlip: level and ask can
// hold still while needs_response moves (a warning settling into the rest), so
// the hub reports the flip like an ask or approval flip, and a session that
// goes away clears it; the web fires when the flip makes the row loud.
func TestAttentionWatcher_TicksOnNeedsResponseOnlyFlip(t *testing.T) {
	var got []appwire.AttentionChangedPayload
	w := NewAttentionWatcher(func(p appwire.AttentionChangedPayload) { got = append(got, p) })
	w.Tick(map[string]appwire.AttentionEntry{"01A": {ID: "01A", Level: "needs_you"}}, appwire.AttentionSummary{})
	w.Tick(map[string]appwire.AttentionEntry{"01A": {ID: "01A", Level: "needs_you", NeedsResponse: true}}, appwire.AttentionSummary{})
	if len(got) != 1 || !got[0].Changed[0].NeedsResponse {
		t.Fatalf("payloads = %+v, want one change carrying NeedsResponse", got)
	}
	w.Tick(map[string]appwire.AttentionEntry{}, appwire.AttentionSummary{})
	if len(got) != 2 || got[1].Changed[0].NeedsResponse {
		t.Fatalf("payloads = %+v, want the gone entry with NeedsResponse cleared", got)
	}
}

// TestAttentionWatcher_TicksOnAwaitingAnswerOnlyFlip: level and the
// other pending flags can hold still while awaitingAnswer moves, so the hub
// reports that flip too, and a session that goes away clears it.
func TestAttentionWatcher_TicksOnAwaitingAnswerOnlyFlip(t *testing.T) {
	var got []appwire.AttentionChangedPayload
	w := NewAttentionWatcher(func(p appwire.AttentionChangedPayload) { got = append(got, p) })
	w.Tick(map[string]appwire.AttentionEntry{"01A": {ID: "01A", Level: "needs_you"}}, appwire.AttentionSummary{})
	w.Tick(map[string]appwire.AttentionEntry{"01A": {ID: "01A", Level: "needs_you", AwaitingAnswer: true}}, appwire.AttentionSummary{})
	if len(got) != 1 || !got[0].Changed[0].AwaitingAnswer {
		t.Fatalf("payloads = %+v, want one change carrying AwaitingAnswer", got)
	}
	w.Tick(map[string]appwire.AttentionEntry{}, appwire.AttentionSummary{})
	if len(got) != 2 || got[1].Changed[0].AwaitingAnswer {
		t.Fatalf("payloads = %+v, want the gone entry with AwaitingAnswer cleared", got)
	}
}

// Level and the other attention flags can hold still while any one flag moves;
// the watcher reports the flip, and a session that goes away clears every flag.
func TestAttentionWatcher_TicksOnAttentionFlagOnlyFlip(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seed    appwire.AttentionEntry
		flipped appwire.AttentionEntry
		flag    func(appwire.AttentionChanged) bool
	}{
		{"ask pending", appwire.AttentionEntry{ID: "01A", Level: "needs_you"}, appwire.AttentionEntry{ID: "01A", Level: "needs_you", AskPending: true}, func(e appwire.AttentionChanged) bool { return e.AskPending }},
		// Level and ask can hold still while the approval moves; a client
		// keyed on the approval must hear it, and a session that goes away
		// clears it.
		{"approval pending", appwire.AttentionEntry{ID: "01A", Level: "needs_you", AskPending: true}, appwire.AttentionEntry{ID: "01A", Level: "needs_you", AskPending: true, ApprovalPending: true}, func(e appwire.AttentionChanged) bool { return e.ApprovalPending }},
		// Level and ask can hold still while needs_response moves (a warning
		// settling into the rest), so the hub reports the flip like an ask or
		// approval flip, and a session that goes away clears it; the web
		// fires when the flip makes the row loud.
		{"needs response", appwire.AttentionEntry{ID: "01A", Level: "needs_you"}, appwire.AttentionEntry{ID: "01A", Level: "needs_you", NeedsResponse: true}, func(e appwire.AttentionChanged) bool { return e.NeedsResponse }},
		// Level and the other pending flags can hold still while
		// awaitingAnswer moves, so the hub reports that flip too, and a
		// session that goes away clears it.
		{"awaiting answer", appwire.AttentionEntry{ID: "01A", Level: "needs_you"}, appwire.AttentionEntry{ID: "01A", Level: "needs_you", AwaitingAnswer: true}, func(e appwire.AttentionChanged) bool { return e.AwaitingAnswer }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []appwire.AttentionChangedPayload
			w := NewAttentionWatcher(func(p appwire.AttentionChangedPayload) { got = append(got, p) })
			w.Tick(map[string]appwire.AttentionEntry{"01A": tc.seed}, appwire.AttentionSummary{})
			w.Tick(map[string]appwire.AttentionEntry{"01A": tc.flipped}, appwire.AttentionSummary{})
			if len(got) != 1 {
				t.Fatalf("expected one emitted payload for a flag-only flip (Level unchanged), got %d", len(got))
			}
			if !tc.flag(got[0].Changed[0]) {
				t.Fatalf("changed entry must carry the flipped flag, got %+v", got[0].Changed[0])
			}
			w.Tick(map[string]appwire.AttentionEntry{}, appwire.AttentionSummary{})
			if len(got) != 2 {
				t.Fatalf("payloads = %+v, want a gone entry after the flip", got)
			}
			if tc.flag(got[1].Changed[0]) {
				t.Fatalf("payloads = %+v, want the gone entry with the flag cleared", got)
			}
		})
	}
}

// A live entry with no session ID has nothing to attach attention to, so it
// gets no entry while its sessioned neighbours still do.
func TestDeriveAttentionSkipsALiveEntryWithoutSession(t *testing.T) {
	attn, _ := DeriveAttention(nil, []LiveEntry{
		{SessionID: "abcdefghijklmnop", Status: "active"},
		{SessionID: "", Status: "active"},
	}, nil)
	if _, ok := attn[""]; ok {
		t.Fatalf("attention = %#v, want no entry for a live entry without a session", attn)
	}
	if _, ok := attn["abcdefghijklmnop"]; !ok || len(attn) != 1 {
		t.Fatalf("attention = %#v, want exactly the sessioned entry", attn)
	}
}

// attentionSourcesFixture is a derive input exercising every part the shared
// sources must serve: a root with a running subagent, an awaiting root with a
// pending question, an archived root suppressed by decision, and a pathless
// live row.
func attentionSourcesFixture() ([]schema.SessionMeta, []LiveEntry, map[ArchiveKey]bool) {
	now := time.Now()
	metas := []schema.SessionMeta{
		{ID: "root-sub", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/one"}},
		{ID: "sub-child", UpdatedAt: now, ParentSessionID: "root-sub", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/one"}},
		{ID: "root-ask", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/two"}},
		{ID: "root-gone", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p/gone"}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "root-sub", Status: appwire.ThreadStatusActive, RunningSubagentIDs: []string{"sub-child"}},
		{PID: 2, SessionID: "root-ask", Status: appwire.ThreadStatusAwaiting, PendingAsk: true},
		{PID: 3, SessionID: "root-gone", Status: appwire.ThreadStatusIdle},
	}
	decisions := map[ArchiveKey]bool{{Kind: "project", ID: "gone"}: true}
	return metas, live, decisions
}

// normalizeAttentionEntries clears the per-derive PublishedAt stamps before
// an entry comparison, as the roster broker does when comparing snapshots: a
// refreshed derivation moment does not invalidate the entries' content
// (attention_subscriptions.go).
func normalizeAttentionEntries(entries map[string]appwire.AttentionEntry) map[string]appwire.AttentionEntry {
	for id, e := range entries {
		e.PublishedAt = 0
		entries[id] = e
	}
	return entries
}

// The shared sources pair must match DeriveAttention for any decisions:
// the wake derives the watcher's attention with archive decisions and the
// roster's without, and each result must equal its own DeriveAttention
// reference or shared sources drift from the single-call path.
func TestNewAttentionSourcesMatchDeriveAttentionPerDecisions(t *testing.T) {
	metas, live, decisions := attentionSourcesFixture()
	roots, meta := NewAttentionSources(metas)
	for _, tt := range []struct {
		name      string
		decisions map[ArchiveKey]bool
	}{
		{"with archive decisions", decisions},
		{"without archive decisions", nil},
	} {
		sharedEntries, sharedSum := DeriveAttentionFromRoots(roots, meta, live, tt.decisions)
		wantEntries, wantSum := DeriveAttention(metas, live, tt.decisions)
		if !reflect.DeepEqual(normalizeAttentionEntries(sharedEntries), normalizeAttentionEntries(wantEntries)) {
			t.Fatalf("%s: shared-sources entries = %#v, want DeriveAttention's %#v", tt.name, sharedEntries, wantEntries)
		}
		if sharedSum != wantSum {
			t.Fatalf("%s: shared-sources summary = %+v, want DeriveAttention's %+v", tt.name, sharedSum, wantSum)
		}
	}
}

// BenchmarkWakeAttentionDerive measures one hub wake's derive cost both ways:
// the pre-change shape of two independent DeriveAttention calls, and the
// shared-sources shape the wake now runs — one root index and meta lookup
// serving the watcher's derive (with archive decisions) and the roster's
// (without). The fixture is hub-scale: 20,000 metas of 2,000 roots.
func BenchmarkWakeAttentionDerive(b *testing.B) {
	now := time.Now()
	const roots, subsPerRoot = 2000, 9
	metas := make([]schema.SessionMeta, 0, roots*(subsPerRoot+1))
	for r := range roots {
		rootID := fmt.Sprintf("root-%05d", r)
		metas = append(metas, schema.SessionMeta{ID: rootID, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: fmt.Sprintf("/p/%d", r%50)}})
		for s := range subsPerRoot {
			metas = append(metas, schema.SessionMeta{
				ID: fmt.Sprintf("%s-sub-%02d", rootID, s), ParentSessionID: rootID, IsSubagent: true,
				UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: fmt.Sprintf("/p/%d", r%50)},
			})
		}
	}
	live := make([]LiveEntry, 0, roots)
	for r := range roots {
		status := appwire.ThreadStatusIdle
		if r%10 == 0 {
			status = appwire.ThreadStatusAwaiting
		}
		live = append(live, LiveEntry{PID: r + 1, SessionID: fmt.Sprintf("root-%05d", r), Status: status})
	}
	decisions := map[ArchiveKey]bool{{Kind: "project", ID: "suppressed"}: true}

	b.Run("two-derives", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			DeriveAttention(metas, live, decisions)
			DeriveAttention(metas, live, nil)
		}
	})
	b.Run("shared-sources", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			roots, meta := NewAttentionSources(metas)
			DeriveAttentionFromRoots(roots, meta, live, decisions)
			DeriveAttentionFromRoots(roots, meta, live, nil)
		}
	})
}
