package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appprojector"
)

func TestSessionActivityReportPreviewFollowsSettledGeneration(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-personal-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	id := "dlg_report"
	descriptor := stableToolDescriptor(s, id, "")
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"first report"`)}
	appendEvents := func(events ...delegatestore.Event) {
		t.Helper()
		s.delegateController.mu.Lock()
		_, err := s.delegateController.appendLocked(events...)
		s.delegateController.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	appendEvents(delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}}, delegateControllerRunStartedEvent(id, 1, delegatestore.TriggerInitial, at), delegateRunFinishedEvent(delegateLease{delegateID: id, generation: 1}, delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", at.Add(time.Second), delegateDeliveryID(id, 1), &packet))
	params := appwire.SessionActivityListParams{Ref: encodeRef("", s.ID())}
	assertReport := func(want string, generation uint64) {
		t.Helper()
		for _, snapshot := range s.delegateController.Snapshot().rows {
			if snapshot.id != id {
				continue
			}
			status := delegateStatusInfoFromSnapshot(at, s.ID(), snapshot)
			if status.RunGeneration != generation || delegateUpdatedDataFromStatus(status).RunGeneration != generation {
				t.Fatal("roster/update lost current run generation")
			}
		}
		live, err := s.ListActivityDelegates(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		// Drop only this test's disposable index to prove a fresh journal replay.
		dropSessionActivityIndexCache(s.stateDir, s.ID())
		retained, err := LoadSessionActivityDelegates(t.Context(), s.stateDir, s.ID(), params)
		if err != nil {
			t.Fatal(err)
		}
		for _, page := range []appwire.SessionDelegatesResponse{live, retained} {
			if len(page.Delegates) != 1 {
				t.Fatalf("rows=%+v", page)
			}
			raw, err := json.Marshal(page.Delegates[0])
			if err != nil {
				t.Fatal(err)
			}
			var row struct {
				ReportPreview string `json:"reportPreview"` //nolint:tagliatelle // AppWire fixture asserts the public camelCase wire contract.
				RunGeneration uint64 `json:"runGeneration"` //nolint:tagliatelle // AppWire fixture asserts the public camelCase wire contract.
			}
			if err = json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
			if row.RunGeneration != generation {
				t.Fatalf("run generation=%d, want %d", row.RunGeneration, generation)
			}
			if row.ReportPreview != want {
				t.Fatalf("report preview=%q, want %q", row.ReportPreview, want)
			}
		}
	}
	assertReport("first report", 1)
	read, err := s.activityRead(t.Context(), appwire.SessionActivityReadParams{Ref: params.Ref, Scope: appwire.SessionActivityScopeSession})
	if err != nil {
		t.Fatal(err)
	}
	token, walk, err := read.index.Token(params, appwire.SessionActivityResourceDelegates, s.ID(), activityMaxTokenBytes)
	if err != nil {
		t.Fatal(err)
	}
	candidates, complete, err := read.captureDelegateCandidates(t.Context(), appwire.SessionActivityListParams{Limit: 1}, token, walk)
	read.index.release()
	if err != nil || !complete || len(candidates) != 1 {
		t.Fatalf("capture: candidates=%d complete=%v err=%v", len(candidates), complete, err)
	}
	appendEvents(delegateControllerRunStartedEvent(id, 2, delegatestore.TriggerOwnerInput, at.Add(2*time.Second)))
	assertReport("", 2)
	packet.Message = json.RawMessage(`"second report"`)
	appendEvents(delegatestore.Event{Kind: delegatestore.EventDelegateTerminalPrepared, DelegateID: id, TerminalPrepared: &delegatestore.TerminalPrepared{Generation: 2, Packet: packet}})
	assertReport("", 2)
	appendEvents(delegateRunFinishedEvent(delegateLease{delegateID: id, generation: 2}, delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", at.Add(3*time.Second), delegateDeliveryID(id, 2), nil))
	assertReport("second report", 2)
	captured := candidates[0].project()
	if captured.RunGeneration != 1 || captured.ReportPreview != "first report" {
		t.Fatalf("captured report changed with controller: %+v", captured)
	}
	appendEvents(delegateControllerRunStartedEvent(id, 3, delegatestore.TriggerAttention, at.Add(4*time.Second)), delegateRunFinishedEvent(delegateLease{delegateID: id, generation: 3}, delegatestore.OutcomeCompleted, delegatestore.DispositionCompletedNoAction, "", at.Add(5*time.Second), "", nil))
	assertReport("", 3)
}

func TestSessionActivityOpenGenerationOmitsPriorOutcome(t *testing.T) {
	t.Parallel()
	type ending struct {
		outcome       string
		reason        string
		errorText     string
		endedAt       string
		terminal      bool
		reportPreview string
	}
	for _, tc := range []struct {
		name        string
		outcome     delegatestore.OutcomeStatus
		disposition delegatestore.RunDisposition
		reason      string
		errorText   string
		packet      delegatestore.TerminalPacket
		wantReport  string
	}{
		{
			name:        "successful prior generation",
			outcome:     delegatestore.OutcomeCompleted,
			disposition: delegatestore.DispositionReported,
			packet:      delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"prior report"`)},
			wantReport:  "prior report",
		},
		{
			name:        "failed prior generation",
			outcome:     delegatestore.OutcomeFailed,
			disposition: delegatestore.DispositionTerminalError,
			reason:      "run_error",
			errorText:   "provider returned 500",
			packet:      delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"provider returned 500"`)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newActivitySession(t, "no-personal-AGENTS.md")
			at := time.Unix(100, 0).UTC()
			id := "dlg_generation_ending"
			descriptor := stableToolDescriptor(s, id, "")
			appendEvents := func(events ...delegatestore.Event) {
				t.Helper()
				s.delegateController.mu.Lock()
				_, err := s.delegateController.appendLocked(events...)
				s.delegateController.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
			}
			seedStableReadonlyFinish(t, s, id, descriptor, at, delegateFinish{outcome: tc.outcome, disposition: tc.disposition, reason: tc.reason, errorText: tc.errorText, packet: &tc.packet, endedAt: at.Add(time.Second)}, false)

			prior := ending{outcome: string(tc.outcome), reason: tc.reason, errorText: tc.errorText, endedAt: at.Add(time.Second).Format(time.RFC3339Nano), terminal: true, reportPreview: tc.wantReport}
			open := ending{}
			second := ending{outcome: string(delegatestore.OutcomeCompleted), endedAt: at.Add(3 * time.Second).Format(time.RFC3339Nano), terminal: true, reportPreview: "second report"}
			assertRows := func(stage string, generation uint64, phase delegatestore.Phase, want ending) {
				t.Helper()
				for _, scope := range []appwire.SessionActivityScope{appwire.SessionActivityScopeSession, appwire.SessionActivityScopeSubtree} {
					params := appwire.SessionActivityListParams{Ref: encodeRef("", s.ID()), Scope: scope}
					live, err := s.ListActivityDelegates(t.Context(), params)
					if err != nil {
						t.Fatalf("%s scope=%s live: %v", stage, scope, err)
					}
					// Remove this test's disposable index so the retained read folds the journal afresh.
					dropSessionActivityIndexCache(s.stateDir, s.ID())
					retained, err := LoadSessionActivityDelegates(t.Context(), s.stateDir, s.ID(), params)
					if err != nil {
						t.Fatalf("%s scope=%s replay: %v", stage, scope, err)
					}
					for source, page := range map[string]appwire.SessionDelegatesResponse{"live": live, "replayed": retained} {
						if len(page.Delegates) != 1 {
							t.Fatalf("%s scope=%s source=%s rows=%+v", stage, scope, source, page)
						}
						row := page.Delegates[0]
						if row.RunGeneration != generation || row.Phase != string(phase) {
							t.Fatalf("%s scope=%s source=%s did not reach generation=%d phase=%s: %+v", stage, scope, source, generation, phase, row)
						}
						got := ending{outcome: row.Outcome, reason: row.Reason, errorText: row.Error, endedAt: row.RunEndedAt, terminal: row.Terminal, reportPreview: row.ReportPreview}
						if got != want {
							t.Fatalf("%s scope=%s source=%s generation=%d ending=%+v, want %+v; row=%+v", stage, scope, source, generation, got, want, row)
						}
					}
				}
			}
			assertProjectedFrame := func(stage string, generation uint64, phase delegatestore.Phase, want ending) {
				t.Helper()
				var snapshot delegateSnapshot
				for _, candidate := range s.delegateController.Snapshot().rows {
					if candidate.id == id {
						snapshot = candidate
					}
				}
				data := delegateUpdatedDataFromStatus(delegateFrameStatusInfo(at, s.ID(), snapshot))
				projector := appprojector.NewAppEventProjector(s.ID(), encodeRef("", s.ID()))
				notifications := projector.Project(events.SessionEvent{Kind: events.EventDelegateUpdated, SessionID: s.ID(), Data: data})
				if len(notifications) != 1 {
					t.Fatalf("%s projected notifications=%+v, want one", stage, notifications)
				}
				params, ok := notifications[0].Params.(appwire.EvenerDelegateParams)
				if !ok {
					t.Fatalf("%s projected params=%T, want appwire.EvenerDelegateParams", stage, notifications[0].Params)
				}
				frame := params.Delegate
				if frame.RunGeneration != generation || frame.Phase != string(phase) {
					t.Fatalf("%s projected frame did not reach generation=%d phase=%s: %+v", stage, generation, phase, frame)
				}
				got := ending{outcome: frame.Outcome, reason: frame.Reason, errorText: frame.Error, endedAt: frame.RunEndedAt, terminal: frame.Terminal, reportPreview: frame.ReportPreview}
				if got != want {
					t.Fatalf("%s projected generation=%d ending=%+v, want %+v; frame=%+v", stage, generation, got, want, frame)
				}
				fresh, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: encodeRef("", s.ID()), Scope: appwire.SessionActivityScopeSession})
				if err != nil || len(fresh.Delegates) != 1 {
					t.Fatalf("%s fresh parity read rows=%d err=%v", stage, len(fresh.Delegates), err)
				}
				if frame.RunGeneration != fresh.Delegates[0].RunGeneration || frame.ProjectionRevision != fresh.Delegates[0].ProjectionRevision {
					t.Fatalf("%s frame generation/revision=%d/%d, fresh read=%d/%d", stage, frame.RunGeneration, frame.ProjectionRevision, fresh.Delegates[0].RunGeneration, fresh.Delegates[0].ProjectionRevision)
				}
			}
			assertRows("settled prior generation", 1, delegatestore.PhaseIdle, prior)

			read, err := s.activityRead(t.Context(), appwire.SessionActivityReadParams{Ref: encodeRef("", s.ID()), Scope: appwire.SessionActivityScopeSession})
			if err != nil {
				t.Fatal(err)
			}
			token, walk, err := read.index.Token(appwire.SessionActivityListParams{Ref: encodeRef("", s.ID()), Scope: appwire.SessionActivityScopeSession}, appwire.SessionActivityResourceDelegates, s.ID(), activityMaxTokenBytes)
			if err != nil {
				read.index.release()
				t.Fatal(err)
			}
			candidates, complete, err := read.captureDelegateCandidates(t.Context(), appwire.SessionActivityListParams{Limit: 1}, token, walk)
			read.index.release()
			if err != nil || !complete || len(candidates) != 1 {
				t.Fatalf("capture: candidates=%d complete=%v err=%v", len(candidates), complete, err)
			}

			appendEvents(delegateControllerRunStartedEvent(id, 2, delegatestore.TriggerOwnerInput, at.Add(2*time.Second)))
			assertRows("open generation", 2, delegatestore.PhaseRunning, open)
			assertProjectedFrame("open generation", 2, delegatestore.PhaseRunning, open)
			packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"second report"`)}
			appendEvents(delegatestore.Event{Kind: delegatestore.EventDelegateTerminalPrepared, DelegateID: id, TerminalPrepared: &delegatestore.TerminalPrepared{Generation: 2, Packet: packet}})
			assertRows("prepared open generation", 2, delegatestore.PhaseSettling, open)
			assertProjectedFrame("prepared open generation", 2, delegatestore.PhaseSettling, open)
			appendEvents(delegateRunFinishedEvent(delegateLease{delegateID: id, generation: 2}, delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", at.Add(3*time.Second), delegateDeliveryID(id, 2), nil))
			assertRows("settled second generation", 2, delegatestore.PhaseIdle, second)
			assertProjectedFrame("settled second generation", 2, delegatestore.PhaseIdle, second)

			captured := candidates[0].project()
			capturedEnding := ending{outcome: captured.Outcome, reason: captured.Reason, errorText: captured.Error, endedAt: captured.RunEndedAt, terminal: captured.Terminal, reportPreview: captured.ReportPreview}
			if captured.RunGeneration != 1 || capturedEnding != prior {
				t.Fatalf("captured generation one changed after generation two settlement: %+v", captured)
			}
		})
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
		{"large unicode", delegatestore.PacketReported, mustReportJSON(t, strings.Repeat("界", activityMaxDelegateProseRunes*10)), strings.Repeat("界", activityMaxDelegateProseRunes-1) + "…", true},
		{"empty", delegatestore.PacketReported, json.RawMessage(`""`), "", false},
		{"structured", delegatestore.PacketReported, json.RawMessage(`{"ok":true}`), "", false},
		{"terminal error", delegatestore.PacketTerminalError, json.RawMessage(`"failed"`), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			aggregate := &delegatestore.Aggregate{DelegateID: "dlg", Phase: delegatestore.PhaseIdle, LatestOutcome: &delegatestore.Outcome{Status: delegatestore.OutcomeCompleted}, LatestPacket: &delegatestore.TerminalPacket{Kind: tc.kind, Message: tc.message}}
			row := captureSessionActivityDelegate("root", delegatestore.State{"dlg": aggregate}, aggregate, time.Unix(100, 0)).project()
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

func TestSessionActivityReportPreviewPreservesPageMembership(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-personal-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	report := strings.Repeat("\x01", activityMaxDelegateProseRunes+1)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: mustReportJSON(t, report)}
	for i := range 50 {
		id := fmt.Sprintf("dlg_report_%02d", i)
		descriptor := stableToolDescriptor(s, id, "")
		seedStableReadonlyFinish(t, s, id, descriptor, at, delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported, endedAt: at.Add(time.Second), packet: &packet}, true)
	}
	params := appwire.SessionActivityListParams{Ref: encodeRef("", s.ID()), Limit: 200}
	seen := make(map[string]bool)
	complete := false
	for pageNumber := range 10 {
		page, err := s.ListActivityDelegates(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		if pageNumber == 0 && (page.Page.Complete || len(page.Delegates) == 0 || len(page.Delegates) >= 50) {
			t.Fatalf("byte admission must retain excluded candidates for continuation: rows=%d complete=%v", len(page.Delegates), page.Page.Complete)
		}
		encoded, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) > activityquery.PageBytes {
			t.Fatalf("page bytes=%d exceeds cap", len(encoded))
		}
		for _, row := range page.Delegates {
			if seen[row.DelegateID] || row.ReportPreview == "" || !row.ReportPreviewTruncated {
				t.Fatalf("lost bounded report or duplicated row: %+v", row)
			}
			seen[row.DelegateID] = true
		}
		if page.Page.Complete {
			complete = true
			break
		}
		if page.Page.NextCursor == "" || params.Cursor == page.Page.NextCursor {
			t.Fatal("page did not advance")
		}
		params.Cursor = page.Page.NextCursor
	}
	if !complete || len(seen) != 50 {
		t.Fatalf("page membership=%d complete=%v", len(seen), complete)
	}
}

// The delegates-list preview, the shared bound helper and the pushed
// delegate/updated frame must agree for the same settled generation, so a client
// that merges the frame sees exactly what a collection read would have served.
func TestSessionActivityReportPreviewMatchesProjectedFrame(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-personal-AGENTS.md")
	at := time.Unix(300, 0).UTC()
	id := "dlg_preview_parity"
	message := json.RawMessage(`"` + strings.Repeat("界", activityMaxDelegateProseRunes*2) + `"`)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message}
	seedStableReadonlyFinish(t, s, id, stableToolDescriptor(s, id, ""), at, delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported, endedAt: at.Add(time.Second), packet: &packet}, true)

	page, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: encodeRef("", s.ID()), Scope: appwire.SessionActivityScopeSubtree})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Delegates) != 1 {
		t.Fatalf("rows = %d, want 1", len(page.Delegates))
	}
	row := page.Delegates[0]
	if row.ProjectionRevision == 0 {
		t.Fatal("read row did not seed ProjectionRevision")
	}

	helperPreview, helperTruncated := activitybound.ReportPreview(message)
	if row.ReportPreview != helperPreview || row.ReportPreviewTruncated != helperTruncated {
		t.Fatalf("read preview %q/%v, helper %q/%v", row.ReportPreview, row.ReportPreviewTruncated, helperPreview, helperTruncated)
	}

	var snapshotRow delegateSnapshot
	for _, candidate := range s.delegateController.Snapshot().rows {
		if candidate.id == id {
			snapshotRow = candidate
		}
	}
	data := delegateUpdatedDataFromStatus(delegateStatusInfoFromSnapshot(at, s.ID(), snapshotRow))
	if data.PacketKind != string(delegatestore.PacketReported) || !data.Terminal {
		t.Fatalf("fixture is not a settled reported packet: kind=%q terminal=%v", data.PacketKind, data.Terminal)
	}
	projector := appprojector.NewAppEventProjector(s.ID(), encodeRef("", s.ID()))
	out := projector.Project(events.SessionEvent{Kind: events.EventDelegateUpdated, SessionID: s.ID(), Data: data})
	if len(out) != 1 {
		t.Fatalf("projector notifications = %+v, want 1", out)
	}
	params, ok := out[0].Params.(appwire.EvenerDelegateParams)
	if !ok {
		t.Fatalf("frame params = %T", out[0].Params)
	}
	if params.Delegate.ReportPreview != row.ReportPreview || params.Delegate.ReportPreviewTruncated != row.ReportPreviewTruncated {
		t.Fatalf("frame preview %q/%v, read %q/%v", params.Delegate.ReportPreview, params.Delegate.ReportPreviewTruncated, row.ReportPreview, row.ReportPreviewTruncated)
	}
	if params.Delegate.ProjectionRevision != row.ProjectionRevision {
		t.Fatalf("frame revision %d, read revision %d", params.Delegate.ProjectionRevision, row.ProjectionRevision)
	}
}

// The pushed evener/delegate/updated frame names the same child ref the read
// row keys on (#4258 item 5): a client matches the frame to its row by the
// (delegateId, childRef) identity the collection read already preserves, so a
// delegate id that names two rows can never swallow another child's update.
func TestDelegateFrameCarriesReadRowChildRef(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-personal-AGENTS.md")
	at := time.Unix(300, 0).UTC()
	id := "dlg_childref_parity"
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"fixed"`)}
	seedStableReadonlyFinish(t, s, id, stableToolDescriptor(s, id, ""), at, delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported, endedAt: at.Add(time.Second), packet: &packet}, true)

	page, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: encodeRef("", s.ID()), Scope: appwire.SessionActivityScopeSubtree})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Delegates) != 1 {
		t.Fatalf("rows = %d, want 1", len(page.Delegates))
	}
	row := page.Delegates[0]
	if row.ChildRef != encodeRef("", "child-"+id) {
		t.Fatalf("read row childRef = %q, want the descriptor child's ref", row.ChildRef)
	}

	var snapshotRow delegateSnapshot
	for _, candidate := range s.delegateController.Snapshot().rows {
		if candidate.id == id {
			snapshotRow = candidate
		}
	}
	status := delegateFrameStatusInfo(at, s.ID(), snapshotRow)
	data := delegateUpdatedDataFromStatus(status)
	if data.ChildRef != encodeRef("", data.ChildSessionID) {
		t.Fatalf("frame child ref = %q, want encodeRef of child session %q", data.ChildRef, data.ChildSessionID)
	}
	if data.ChildRef != row.ChildRef {
		t.Fatalf("frame child ref = %q, read row childRef = %q", data.ChildRef, row.ChildRef)
	}
	// The roster row shares the read model's mapping, so the transcript's
	// delegate rows carry the same identity the activity frame names.
	if roster := status.AppwireInfo(); roster.ChildRef != row.ChildRef {
		t.Fatalf("roster child ref = %q, read row childRef = %q", roster.ChildRef, row.ChildRef)
	}
	projector := appprojector.NewAppEventProjector(s.ID(), encodeRef("", s.ID()))
	out := projector.Project(events.SessionEvent{Kind: events.EventDelegateUpdated, SessionID: s.ID(), Data: data})
	if len(out) != 1 {
		t.Fatalf("projector notifications = %+v, want 1", out)
	}
	params, ok := out[0].Params.(appwire.EvenerDelegateParams)
	if !ok {
		t.Fatalf("frame params = %T", out[0].Params)
	}
	if params.Delegate.ChildRef != row.ChildRef {
		t.Fatalf("projected frame child ref = %q, read row childRef = %q", params.Delegate.ChildRef, row.ChildRef)
	}
}

func TestSessionActivityReportPreviewReadsBoundedPrefix(t *testing.T) {
	// A surrogate pair occupies twelve encoded bytes but one Unicode code point.
	message := json.RawMessage(`"` + strings.Repeat(`\ud83d\ude00`, 100000) + `"`)
	aggregate := &delegatestore.Aggregate{DelegateID: "dlg", Generation: 1, Phase: delegatestore.PhaseIdle, LatestOutcome: &delegatestore.Outcome{Status: delegatestore.OutcomeCompleted}, LatestPacket: &delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message}}
	state := delegatestore.State{"dlg": aggregate}
	candidate := captureSessionActivityDelegate("root", state, aggregate, time.Unix(100, 0))
	maxPrefixBytes := 1 + 12*(activityMaxDelegateProseRunes+1)
	t.Run("retained prefix", func(t *testing.T) {
		if len(candidate.report) > maxPrefixBytes {
			t.Fatalf("preview retains %d report bytes, limit %d", len(candidate.report), maxPrefixBytes)
		}
	})
	row := candidate.project()
	if row.ReportPreview != strings.Repeat("😀", activityMaxDelegateProseRunes-1)+"…" || !row.ReportPreviewTruncated {
		t.Fatalf("surrogate preview: runes=%d truncated=%v", utf8.RuneCountInString(row.ReportPreview), row.ReportPreviewTruncated)
	}
	if len(aggregate.LatestPacket.Message) != len(message) {
		t.Fatal("preview changed the durable full report")
	}
	// The allocation ceiling is the existing public page budget, independent
	// of the much larger durable tail. It includes capture and rendering.
	measurement := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			captureSessionActivityDelegate("root", state, aggregate, time.Unix(100, 0)).project()
		}
	})
	t.Logf("bounded preview allocation: %d bytes per row", measurement.AllocedBytesPerOp())
	if measurement.AllocedBytesPerOp() > activityquery.PageBytes {
		t.Fatalf("preview allocated %d bytes per row, page budget %d", measurement.AllocedBytesPerOp(), activityquery.PageBytes)
	}
}

func TestSessionActivityReportPreviewEncodedBoundaries(t *testing.T) {
	t.Parallel()
	runeLimit := activityMaxDelegateProseRunes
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
			aggregate := &delegatestore.Aggregate{DelegateID: "dlg", Generation: 1, Phase: delegatestore.PhaseIdle, LatestOutcome: &delegatestore.Outcome{Status: delegatestore.OutcomeCompleted}, LatestPacket: &delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: tc.message}}
			row := captureSessionActivityDelegate("root", delegatestore.State{"dlg": aggregate}, aggregate, time.Unix(100, 0)).project()
			if row.ReportPreview != tc.want || row.ReportPreviewTruncated != tc.truncated || !utf8.ValidString(row.ReportPreview) {
				t.Fatalf("preview runes=%d truncated=%v, want runes=%d truncated=%v", utf8.RuneCountInString(row.ReportPreview), row.ReportPreviewTruncated, utf8.RuneCountInString(tc.want), tc.truncated)
			}
		})
	}
}

func TestSessionActivityReportPreviewHugeRetainedReport(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-personal-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	id := "dlg_huge_report"
	message := json.RawMessage(`"` + strings.Repeat(`\ud83d\ude00`, 100000) + `"`)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message}
	seedStableReadonlyFinish(t, s, id, stableToolDescriptor(s, id, ""), at, delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported, endedAt: at.Add(time.Second), packet: &packet}, true)
	params := appwire.SessionActivityListParams{Ref: encodeRef("", s.ID())}
	live, err := s.ListActivityDelegates(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	// Drop this fixture's live cache so the retained read reconstructs the journal.
	dropSessionActivityIndexCache(s.stateDir, s.ID())
	retained, err := LoadSessionActivityDelegates(t.Context(), s.stateDir, s.ID(), params)
	if err != nil {
		t.Fatal(err)
	}
	for _, page := range []appwire.SessionDelegatesResponse{live, retained} {
		if len(page.Delegates) != 1 {
			t.Fatalf("rows=%d", len(page.Delegates))
		}
		row := page.Delegates[0]
		if row.RunGeneration != 1 || row.ReportPreview != strings.Repeat("😀", activityMaxDelegateProseRunes-1)+"…" || !row.ReportPreviewTruncated {
			t.Fatalf("generation=%d preview runes=%d truncated=%v", row.RunGeneration, utf8.RuneCountInString(row.ReportPreview), row.ReportPreviewTruncated)
		}
		encoded, err := json.Marshal(page)
		if err != nil || len(encoded) > activityquery.PageBytes {
			t.Fatalf("page bytes=%d err=%v", len(encoded), err)
		}
	}
	events, err := s.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatal(err)
	}
	durable := replayed[id]
	if durable == nil || durable.Generation != 1 || durable.LatestPacket == nil || !bytes.Equal(durable.LatestPacket.Message, message) {
		t.Fatal("durable full report lost its generation or tail")
	}
}
