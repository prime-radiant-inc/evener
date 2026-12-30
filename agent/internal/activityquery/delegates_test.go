package activityquery

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/appwire"
)

func TestSessionActivityContextDelegateNamesRejectInvalidLineage(t *testing.T) {
	t.Parallel()
	d := delegatestore.Descriptor{ParentDelegateID: "dlg_missing_parent", OwnerSessionID: "child-dlg_missing_parent", VisibleSessionID: "root", ChildSessionID: "child-dlg_invalid", Name: "Unproven name"}
	state := delegatestore.State{"dlg_invalid": {DelegateID: "dlg_invalid", Descriptor: d}}
	context := appwire.SessionActivityContext{SessionID: d.ChildSessionID, RootRef: bucketref.LocalScheme + "root"}
	if ContextFromDelegates(&context, "root", state, "") || context.DelegateID != "" || context.ParentRef != "" || len(context.Ancestors) != 0 {
		t.Fatalf("invalid chain published partial lineage: %+v", context)
	}
	data, err := json.Marshal(context)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if _, present := fields["delegateName"]; present {
		t.Fatal("invalid chain published partial name")
	}
}

// Subtree membership is transitive: a subagent lists its grandchildren too,
// not only the delegates it spawned itself.
func TestSessionSubtreeDelegateIDs_ReachesEveryDepth(t *testing.T) {
	t.Parallel()
	created := func(parentID, childSessionID string) *delegatestore.Aggregate {
		return &delegatestore.Aggregate{Descriptor: delegatestore.Descriptor{OwnerSessionID: "root", ParentDelegateID: parentID, ChildSessionID: childSessionID}}
	}
	state := delegatestore.State{
		"dlg_a": created("", "session-a"),
		"dlg_b": created("dlg_a", "session-b"),
		"dlg_c": created("dlg_b", "session-c"),
		"dlg_d": created("", "session-d"),
	}
	for sessionID, want := range map[string][]string{
		"root":      {"dlg_a", "dlg_b", "dlg_c", "dlg_d"},
		"session-a": {"dlg_b", "dlg_c"},
		"session-b": {"dlg_c"},
		"session-c": nil,
		"session-d": nil,
	} {
		if got := SubtreeDelegateIDs(state, sessionID); !slices.Equal(got, want) {
			t.Fatalf("%s subtree = %v, want %v", sessionID, got, want)
		}
	}
}

// TestSessionActivityDelegateReadProjectsTheBoundedFoldedIntent pins the
// capture's folded projection: a journal's intent — however whitespace-laden —
// reads as the same single-line excerpt the projector pushes, so a pushed frame
// and a read produce identical strings for the same intent.
func TestSessionActivityDelegateReadProjectsTheBoundedFoldedIntent(t *testing.T) {
	t.Parallel()
	nasty := "Reading  the\tvery\nmessy   board's row tests " + strings.Repeat("and more words ", 60)
	aggregate := &delegatestore.Aggregate{
		DelegateID:     "dlg",
		Phase:          delegatestore.PhaseRunning,
		CurrentRunOpen: true,
		LatestIntent:   nasty,
	}
	candidate := captureDelegate("root", delegatestore.State{"dlg": aggregate}, aggregate)
	candidate.joinObservation(aggregate, DelegateObservation{})
	row := candidate.Project()
	want := appwire.Excerpt(nasty, appwire.MaxIntentRunes)
	if row.LatestIntent != want {
		t.Fatalf("read intent = %q, want the exact excerpt %q", row.LatestIntent, want)
	}
	if strings.ContainsAny(row.LatestIntent, "\n\t") {
		t.Fatalf("read intent keeps flattened whitespace: %q", row.LatestIntent)
	}
}

func TestSessionActivityDelegateReadJoinsObservation(t *testing.T) {
	t.Parallel()
	at := time.Unix(100, 123).In(time.FixedZone("offset", 3600))
	aggregate := &delegatestore.Aggregate{DelegateID: "dlg", LatestActivityAt: at, LatestIntent: "folded"}
	project := func(facts DelegateObservation) appwire.SessionDelegate {
		candidate := captureDelegate("root", delegatestore.State{"dlg": aggregate}, aggregate)
		candidate.joinObservation(aggregate, facts)
		return candidate.Project()
	}
	path := strings.Repeat("界", activitybound.MaxDelegateProseRunes+1)
	label := strings.Repeat("b", activitybound.MaxLabelRunes+1)
	facts := DelegateObservation{
		HasLive: true, LiveActivityAt: at.Add(time.Second), LiveIntent: "live",
		Worktree: &appwire.JobActivityWorktree{Path: path, Branch: label, HeadSHA: label},
		HeldJobs: true, JobCount: 2, OldestJob: at,
		HeldSubagents: true, SubagentCount: 3, HoldSequence: 4,
	}
	row := project(facts)
	if row.LatestActivityAt != facts.LiveActivityAt.UTC().Format(time.RFC3339Nano) || row.LatestIntent != facts.LiveIntent {
		t.Fatalf("live clock=%q intent=%q", row.LatestActivityAt, row.LatestIntent)
	}
	if !row.DrainHeldByJobs || row.RunningJobCount != 2 || row.OldestRunningJobStartedAt != at.UTC().Format(time.RFC3339Nano) || !row.DrainHeldBySubagents || row.RunningSubagentCount != 3 || row.HoldSequence != 4 {
		t.Fatalf("held row: %+v", row)
	}
	wantLabel := activitybound.Truncate(label, activitybound.MaxLabelRunes)
	if wt := row.Worktree; wt == nil || wt.Path != activitybound.Truncate(path, activitybound.MaxDelegateProseRunes) || wt.Branch != wantLabel || wt.HeadSHA != wantLabel {
		t.Fatal("worktree fields did not use their respective prose and label bounds")
	}
	facts.LiveActivityAt, facts.LiveIntent = at.Add(-time.Second), ""
	facts.HeldJobs, facts.HeldSubagents, facts.HoldSequence = false, false, 5
	row = project(facts)
	if row.LatestActivityAt != at.UTC().Format(time.RFC3339Nano) || row.LatestIntent != aggregate.LatestIntent {
		t.Fatalf("folded clock=%q intent=%q", row.LatestActivityAt, row.LatestIntent)
	}
	if row.DrainHeldByJobs || row.RunningJobCount != 0 || row.OldestRunningJobStartedAt != "" || row.DrainHeldBySubagents || row.RunningSubagentCount != 0 || row.HoldSequence != 5 {
		t.Fatalf("cleared row: %+v", row)
	}
	// An absent controller offers no clock, even when the stored timestamp
	// sorts before Go's zero time.
	aggregate.LatestActivityAt = time.Time{}.Add(-time.Second)
	if got := project(DelegateObservation{}).LatestActivityAt; got != aggregate.LatestActivityAt.Format(time.RFC3339Nano) {
		t.Fatalf("retained clock=%q", got)
	}
	if got := project(DelegateObservation{HasLive: true}).LatestActivityAt; got != (time.Time{}).Format(time.RFC3339Nano) {
		t.Fatalf("sampled zero clock=%q", got)
	}
}

// TestSessionActivityDelegateReadCarriesNeedsAttention pins the producer half
// of the shared dot's attention input: the aggregate's NeedsAttention reaches
// the SessionDelegate row the read and the pushed frame both use.
func TestSessionActivityDelegateReadCarriesNeedsAttention(t *testing.T) {
	t.Parallel()
	aggregate := &delegatestore.Aggregate{
		DelegateID:     "dlg",
		Phase:          delegatestore.PhaseRunning,
		CurrentRunOpen: true,
		NeedsAttention: true,
	}
	row := captureDelegate("root", delegatestore.State{"dlg": aggregate}, aggregate).Project()
	if !row.NeedsAttention {
		t.Fatal("SessionDelegate lost the aggregate's NeedsAttention")
	}
	aggregate.NeedsAttention = false
	row = captureDelegate("root", delegatestore.State{"dlg": aggregate}, aggregate).Project()
	if row.NeedsAttention {
		t.Fatal("SessionDelegate invented NeedsAttention")
	}
}

func reportAggregate(generation uint64, kind delegatestore.PacketKind, message json.RawMessage) *delegatestore.Aggregate {
	return &delegatestore.Aggregate{
		DelegateID: "dlg", Generation: generation, Phase: delegatestore.PhaseIdle,
		LatestOutcome: &delegatestore.Outcome{Status: delegatestore.OutcomeCompleted},
		LatestPacket:  &delegatestore.TerminalPacket{Kind: kind, Message: message},
	}
}

func TestSessionActivityReportPreviewKeepsBoundedText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		kind      delegatestore.PacketKind
		message   json.RawMessage
		want      string
		truncated bool
	}{
		{"text", delegatestore.PacketReported, json.RawMessage(`"report"`), "report", false},
		{"large unicode", delegatestore.PacketReported, mustReportJSON(t, strings.Repeat("界", activitybound.MaxDelegateProseRunes*10)), strings.Repeat("界", activitybound.MaxDelegateProseRunes-1) + "…", true},
		{"empty", delegatestore.PacketReported, json.RawMessage(`""`), "", false},
		{"structured", delegatestore.PacketReported, json.RawMessage(`{"ok":true}`), "", false},
		{"terminal error", delegatestore.PacketTerminalError, json.RawMessage(`"failed"`), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			aggregate := reportAggregate(0, tc.kind, tc.message)
			row := captureDelegate("root", delegatestore.State{"dlg": aggregate}, aggregate).Project()
			raw, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			var preview struct {
				Text      string `json:"reportPreview"`          //nolint:tagliatelle // AppWire fixture asserts the public camelCase wire contract.
				Truncated bool   `json:"reportPreviewTruncated"` //nolint:tagliatelle // AppWire fixture asserts the public camelCase wire contract.
			}
			if err = json.Unmarshal(raw, &preview); err != nil {
				t.Fatal(err)
			}
			if preview.Text != tc.want || preview.Truncated != tc.truncated || !utf8.ValidString(preview.Text) {
				t.Fatalf("preview runes=%d truncated=%v, want runes=%d truncated=%v", utf8.RuneCountInString(preview.Text), preview.Truncated, utf8.RuneCountInString(tc.want), tc.truncated)
			}
		})
	}
}
func mustReportJSON(t *testing.T, text string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestSessionActivityReportPreviewReadsBoundedPrefix(t *testing.T) {
	// A surrogate pair occupies twelve encoded bytes but one Unicode code point.
	message := json.RawMessage(`"` + strings.Repeat(`\ud83d\ude00`, 100000) + `"`)
	aggregate := reportAggregate(1, delegatestore.PacketReported, message)
	state := delegatestore.State{"dlg": aggregate}
	candidate := captureDelegate("root", state, aggregate)
	maxPrefixBytes := 1 + 12*(activitybound.MaxDelegateProseRunes+1)
	t.Run("retained prefix", func(t *testing.T) {
		if len(candidate.report) != maxPrefixBytes {
			t.Fatalf("preview retains %d report bytes, want %d", len(candidate.report), maxPrefixBytes)
		}
		// Mutating an owned candidate must not mutate its durable packet.
		original := candidate.report[0]
		candidate.report[0] = ' '
		aliases := aggregate.LatestPacket.Message[0] != original
		candidate.report[0] = original
		if aliases {
			t.Fatal("candidate retains the durable report backing array")
		}
	})
	row := candidate.Project()
	if row.ReportPreview != strings.Repeat("😀", activitybound.MaxDelegateProseRunes-1)+"…" || !row.ReportPreviewTruncated {
		t.Fatalf("surrogate preview: runes=%d truncated=%v", utf8.RuneCountInString(row.ReportPreview), row.ReportPreviewTruncated)
	}
	if len(aggregate.LatestPacket.Message) != len(message) {
		t.Fatal("preview changed the durable full report")
	}
	// The allocation ceiling is the existing public page budget, independent
	// of the much larger durable tail. It includes capture and rendering.
	measurement := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			captureDelegate("root", state, aggregate).Project()
		}
	})
	t.Logf("bounded preview allocation: %d bytes per row", measurement.AllocedBytesPerOp())
	if measurement.AllocedBytesPerOp() > PageBytes {
		t.Fatalf("preview allocated %d bytes per row, page budget %d", measurement.AllocedBytesPerOp(), PageBytes)
	}
}

func TestSessionActivityReportPreviewEncodedBoundaries(t *testing.T) {
	t.Parallel()
	runeLimit := activitybound.MaxDelegateProseRunes
	for _, tc := range []struct {
		name      string
		message   json.RawMessage
		want      string
		truncated bool
	}{
		{"exact cap", mustReportJSON(t, strings.Repeat("界", runeLimit)), strings.Repeat("界", runeLimit), false},
		{"one beyond cap", mustReportJSON(t, strings.Repeat("界", runeLimit+1)), strings.Repeat("界", runeLimit-1) + "…", true},
		{"utf8 prefix cut", mustReportJSON(t, "a"+strings.Repeat("😀", runeLimit*10)), "a" + strings.Repeat("😀", runeLimit-2) + "…", true},
		{"unicode escape prefix cut", json.RawMessage(`"a` + strings.Repeat(`\u754c`, runeLimit*10) + `"`), "a" + strings.Repeat("界", runeLimit-2) + "…", true},
		{"surrogate prefix cut", json.RawMessage(`"a` + strings.Repeat(`\ud83d\ude00`, runeLimit*10) + `"`), "a" + strings.Repeat("😀", runeLimit-2) + "…", true},
		{"simple escape prefix cut", json.RawMessage(`"a` + strings.Repeat(`\n`, runeLimit*20) + `"`), "a" + strings.Repeat("\n", runeLimit-2) + "…", true},
		{"leading whitespace before huge report", json.RawMessage(strings.Repeat(" ", 100) + `"` + strings.Repeat(`\ud83d\ude00`, runeLimit*10) + `"`), strings.Repeat("😀", runeLimit-1) + "…", true},
		{"surrounding whitespace", json.RawMessage(" \n\t\"report\"\r\n "), "report", false},
		{"large trailing whitespace", json.RawMessage(`"report"` + strings.Repeat(" ", runeLimit*20)), "report", false},
		{"bounded leading whitespace", json.RawMessage(strings.Repeat(" ", runeLimit*20) + `"report"`), "", false},
		{"structured result", json.RawMessage(`{"report":"text"}`), "", false},
		{"malformed escape", json.RawMessage(`"\q` + strings.Repeat("x", runeLimit*20) + `"`), "", false},
		{"malformed unicode", json.RawMessage(`"\uZZZZ` + strings.Repeat("x", runeLimit*20) + `"`), "", false},
		{"unterminated short string", json.RawMessage(`"short`), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			aggregate := reportAggregate(1, delegatestore.PacketReported, tc.message)
			row := captureDelegate("root", delegatestore.State{"dlg": aggregate}, aggregate).Project()
			if row.ReportPreview != tc.want || row.ReportPreviewTruncated != tc.truncated || !utf8.ValidString(row.ReportPreview) {
				t.Fatalf("preview runes=%d truncated=%v, want runes=%d truncated=%v", utf8.RuneCountInString(row.ReportPreview), row.ReportPreviewTruncated, utf8.RuneCountInString(tc.want), tc.truncated)
			}
		})
	}
}
