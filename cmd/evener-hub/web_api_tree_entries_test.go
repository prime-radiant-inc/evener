package hub

import (
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
)

// TestAppThreadTreeEntries_ForkedRemoteThreadStampsDivergenceTurn pins issue
// #152: a remote thread with a ParentRef (forked) must not leave DivergenceTurn
// at zero. The kata 96cp invariant is ParentSessionID != "" implies DivergenceTurn
// >= 1 (every fork writer validates divergenceTurn >= 1; a zero with a parent
// implies a spawned delegate). A hub-synthesized meta with ParentSessionID set
// and DivergenceTurn 0 would be misclassified as a delegate by any consumer
// applying the invariant.
func TestAppThreadTreeEntries_ForkedRemoteThreadStampsDivergenceTurn(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "child-thread-1",
		SessionID: "child-session-1",
		Evener: appwire.EvenerThread{
			Ref:       "remote:child-thread-1",
			ParentRef: "remote:parent-thread-1",
		},
	}
	meta, _, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatalf("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if meta.ParentSessionID == "" {
		t.Fatalf("ParentSessionID is empty; the thread's ParentRef did not resolve (setup error)")
	}
	if meta.DivergenceTurn == 0 {
		t.Fatalf("issue #152: DivergenceTurn is 0 while ParentSessionID=%q is set; "+
			"the kata 96cp invariant (ParentSessionID != \"\" implies DivergenceTurn >= 1, i.e. a fork not a delegate) "+
			"is violated. A hub-synthesized meta with a parent and zero divergence would be "+
			"misclassified as a delegate by any consumer applying the invariant.", meta.ParentSessionID)
	}
	if meta.DivergenceTurn != 1 {
		t.Fatalf("DivergenceTurn=%d; the stamp must be exactly 1 — the true divergence turn is "+
			"unknowable from remote thread metadata, so 1 (the minimum legal fork turn) is the "+
			"deliberate marker value, and any other value would masquerade as real turn data",
			meta.DivergenceTurn)
	}
}

// TestAppThreadTreeEntries_SubagentKeepsDivergenceTurnZero pins the stamp's
// gate: a remote delegate (Kind "subagent") keeps DivergenceTurn 0 even though
// its ParentRef sets ParentSessionID. Parent-set-with-zero-divergence IS the
// delegate signal the 96cp invariant encodes; stamping a delegate would
// misclassify it as a fork — the same bug issue #152 fixes, mirrored.
func TestAppThreadTreeEntries_SubagentKeepsDivergenceTurnZero(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "delegate-thread-1",
		SessionID: "delegate-session-1",
		Evener: appwire.EvenerThread{
			Ref:       "remote:delegate-thread-1",
			ParentRef: "remote:parent-thread-1",
			Kind:      "subagent",
		},
	}
	meta, _, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatalf("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if !meta.IsSubagent || meta.ParentSessionID == "" {
		t.Fatalf("setup error: want a subagent with a parent, got IsSubagent=%v ParentSessionID=%q",
			meta.IsSubagent, meta.ParentSessionID)
	}
	if meta.DivergenceTurn != 0 {
		t.Fatalf("DivergenceTurn=%d on a delegate; must stay 0 — a stamped delegate would be "+
			"misclassified as a fork by any consumer applying the 96cp invariant", meta.DivergenceTurn)
	}
}

// TestAppThreadTreeEntries_NoParentLeavesDivergenceTurnZero pins the flip
// side: a thread with no ParentRef must leave DivergenceTurn at zero (it's not
// a fork).
func TestAppThreadTreeEntries_NoParentLeavesDivergenceTurnZero(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "standalone-thread",
		SessionID: "standalone-session",
		Evener: appwire.EvenerThread{
			Ref: "remote:standalone-thread",
		},
	}
	meta, _, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatalf("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if meta.ParentSessionID != "" {
		t.Fatalf("ParentSessionID=%q should be empty for a thread with no ParentRef", meta.ParentSessionID)
	}
	if meta.DivergenceTurn != 0 {
		t.Fatalf("DivergenceTurn=%d should be 0 for a thread with no parent (not a fork)", meta.DivergenceTurn)
	}
}

// TestAppThreadTreeEntries_CopiesManagerRole pins issue #8279's saved remote
// half: a remote thread's Manager bit must reach the synthesized metadata, or
// an ended or offline host's last-known row loses the badge its live row
// showed.
func TestAppThreadTreeEntries_CopiesManagerRole(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "manager-thread-1",
		SessionID: "manager-session-1",
		Evener: appwire.EvenerThread{
			Ref:            "remote:manager-thread-1",
			Manager:        true,
			ProjectManager: true,
		},
	}
	meta, live, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatalf("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if !meta.Manager || !meta.ProjectManager || !live.Manager || !live.ProjectManager {
		t.Fatal("remote Manager lost its role in the saved or live projection")
	}
}

// TestAppThreadTreeEntries_CopiesGitRepository pins the repository identity a
// remote row's saved meta carries: the owning hub's normalized value from the
// row, copied as given, so the tree never derives one from the row's origin
// URL (which the owner's sanitizer may have left empty).
func TestAppThreadTreeEntries_CopiesGitRepository(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "repository-thread-1",
		SessionID: "repository-session-1",
		Evener:    appwire.EvenerThread{Ref: "remote:repository-thread-1"},
		GitInfo:   &appwire.GitInfo{Repository: "gitbox/~/repos/tool"},
	}
	meta, _, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatal("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if meta.EnvInfo.GitRepository != "gitbox/~/repos/tool" || meta.EnvInfo.GitOriginURL != "" {
		t.Fatalf("tree meta git = repository %q origin %q, want the row's repository and no origin",
			meta.EnvInfo.GitRepository, meta.EnvInfo.GitOriginURL)
	}
}

func TestAppThreadTreeEntriesPreserveRemoteLineageAndKind(t *testing.T) {
	meta, _, ok := appThreadTreeEntries(appwire.Thread{
		ID:     "child",
		Source: "remote",
		Evener: appwire.EvenerThread{
			Ref:       "remote:child",
			ParentRef: "remote:parent",
			Kind:      "subagent",
		},
	})
	if !ok {
		t.Fatal("appThreadTreeEntries rejected remote subagent")
	}
	if meta.ID != "remote:child" || meta.ParentSessionID != "remote:parent" || !meta.IsSubagent {
		t.Fatalf("remote subagent metadata = %+v", meta)
	}
}

// A remote host's session carries its unanswered question and its blocked
// escalation cards into the live entry, as a local session's probe does, so
// its rows show them and the approval promotes it into NeedsYou.
func TestAppThreadTreeEntriesCarryRemoteAskAndApproval(t *testing.T) {
	cards := []appwire.SandboxEscalationRequested{
		{ThreadID: "thread-remote", Ref: "remote:thread-remote", EscalationID: "esc_1", Tool: "write_file", Kind: "file_tool", DeniedPath: "/srv/docs/a.md"},
		{ThreadID: "thread-remote", Ref: "remote:thread-remote", EscalationID: "esc_2", Tool: "edit_file", Kind: "file_tool", DeniedPath: "/srv/docs/b.md"},
	}
	_, entry, ok := appThreadTreeEntries(appwire.Thread{
		ID:     "thread-remote",
		Source: "remote",
		Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		Evener: appwire.EvenerThread{Ref: "remote:thread-remote", AskPending: true, PendingEscalations: cards},
	})
	if !ok {
		t.Fatal("appThreadTreeEntries rejected a valid remote thread")
	}
	if !entry.PendingAsk {
		t.Fatalf("entry = %+v, want the remote question carried", entry)
	}
	if !entry.PendingEscalation || !slices.Equal(entry.PendingEscalations, cards) {
		t.Fatalf("entry flag %v, cards %+v; want the flag and both cards in raise order", entry.PendingEscalation, entry.PendingEscalations)
	}

	_, quiet, ok := appThreadTreeEntries(appwire.Thread{
		ID:     "thread-quiet",
		Source: "remote",
		Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		Evener: appwire.EvenerThread{Ref: "remote:thread-quiet"},
	})
	if !ok {
		t.Fatal("appThreadTreeEntries rejected a valid remote thread")
	}
	if quiet.PendingAsk || quiet.PendingEscalation || len(quiet.PendingEscalations) != 0 {
		t.Fatalf("entry = %+v, want no question and no approval on a working remote row", quiet)
	}
}

// A remote row's live entry carries the same thread-row facts a local probe
// does — the ask flag, cards, jobs, watches, turn end and tasks, and the row
// summary fields beside them — because both read the one shared reader (#2638).
// Before that reader, the remote tree built these fields by hand and dropped
// the ones below it did not list.
func TestAppThreadTreeEntriesCarryTheSharedThreadRowFacts(t *testing.T) {
	ended := time.Date(2026, 9, 29, 10, 0, 0, 0, time.UTC)
	tally := appwire.SubagentTally{Running: 1, Failed: 1, Done: 2}
	activity := &appwire.ThreadActivity{Minutes: []int{1, 2, 3}, LastActivityAt: ended.UnixMilli()}
	tasks := &appwire.TaskAggregate{Total: 3, Done: 1, Current: &appwire.TaskSummary{ID: 2, Description: "Resume the migration"}}
	question := &appwire.PendingQuestion{Question: "keep or drop?", Options: []string{"keep", "drop"}, Count: 1}
	failure := &appwire.ThreadFailure{Title: "Provider error"}
	thread := appwire.Thread{
		ID: "thread-remote", Source: "remote", ModelProvider: "gpt-5.6",
		Status: appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting},
		Evener: appwire.EvenerThread{
			Ref:             "remote:thread-remote",
			AskPending:      true,
			PendingQuestion: question,
			Failure:         failure,
			Profile:         "codex-jesse-fsck.com",
			LastMessage:     "the opening line",
			Tasks:           tasks,
			Activity:        activity,
			Subagents:       &tally,
			LastTurnEndedAt: ended.UnixMilli(),
			Diagnostics: &appwire.EvenerDiagnostics{
				Jobs: []appwire.EvenerJobInfo{
					{JobID: "job-live", JobType: "shell", Status: "running"},
					{JobID: "job-done", JobType: "shell", Status: "completed"},
				},
				Watches: []appwire.EvenerWatchInfo{{ID: "watch-a", Source: "timer"}},
			},
		},
	}
	_, entry, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatal("appThreadTreeEntries rejected a valid remote thread")
	}
	if entry.Status != appwire.ThreadStatusAwaiting {
		t.Errorf("entry status = %q, want %q", entry.Status, appwire.ThreadStatusAwaiting)
	}
	if !entry.PendingAsk || entry.PendingQuestion == nil || entry.PendingQuestion.Question != "keep or drop?" {
		t.Errorf("entry ask = %v/%+v, want the row's pending question", entry.PendingAsk, entry.PendingQuestion)
	}
	if entry.Failure == nil || entry.Failure.Title != "Provider error" {
		t.Errorf("entry failure = %+v, want the row's failure", entry.Failure)
	}
	if got := entry.RunningJobs; len(got) != 1 || got[0].JobID != "job-live" {
		t.Errorf("entry running jobs = %+v, want only job-live", got)
	}
	if got := entry.CompletedJobs; len(got) != 1 || got[0].JobID != "job-done" {
		t.Errorf("entry completed jobs = %+v, want only job-done", got)
	}
	if len(entry.Watches) != 1 || entry.Watches[0].ID != "watch-a" {
		t.Errorf("entry watches = %+v, want watch-a", entry.Watches)
	}
	if entry.Subagents != tally {
		t.Errorf("entry subagents = %+v, want %+v", entry.Subagents, tally)
	}
	if !entry.LastTurnEndedAt.Equal(ended) {
		t.Errorf("entry turn end = %v, want %v", entry.LastTurnEndedAt, ended)
	}
	if entry.Tasks == nil || entry.Tasks.Total != 3 {
		t.Errorf("entry tasks = %+v, want the row's task progress", entry.Tasks)
	}
	if entry.Activity == nil || len(entry.Activity.Minutes) != 3 {
		t.Errorf("entry activity = %+v, want the row's sample", entry.Activity)
	}
	if entry.Profile != "codex-jesse-fsck.com" || entry.LastMessage != "the opening line" || entry.CurrentModel != "gpt-5.6" {
		t.Errorf("entry profile/model/message = %q/%q/%q, want the row's", entry.Profile, entry.CurrentModel, entry.LastMessage)
	}
	// Only a local probe reads capabilities; the remote row keeps the tree's own
	// projection for that.
	if entry.CapabilitiesKnown {
		t.Errorf("entry capabilities = %v, want the remote row's own (none)", entry.CapabilitiesKnown)
	}
}

// An older daemon omits the watches field entirely, and a probe that listed
// nothing carries no diagnostics. Both must project an empty watch list onto
// the tree entry rather than failing the thread.
func TestAppThreadTreeEntryWithoutWatchesYieldsEmptyList(t *testing.T) {
	for _, tc := range []struct {
		name string
		diag *appwire.EvenerDiagnostics
	}{
		{name: "nil diagnostics", diag: nil},
		{name: "diagnostics without watches", diag: &appwire.EvenerDiagnostics{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, entry, ok := appThreadTreeEntries(appwire.Thread{
				ID:     "thread-empty",
				Source: "remote",
				Evener: appwire.EvenerThread{Ref: "remote:thread-empty", Diagnostics: tc.diag},
			})
			if !ok {
				t.Fatal("appThreadTreeEntries rejected a valid remote thread")
			}
			if len(entry.Watches) != 0 {
				t.Fatalf("entry.Watches = %+v, want empty when diagnostics omit Watches", entry.Watches)
			}
		})
	}
}

// A watch is reported by the session's own daemon. Two sessions that can both
// see a receiver watch each carry their own diagnostics rows; the entry must
// never aggregate the other session's rows, or a rollup would double count.
func TestAppThreadTreeEntryCarriesOnlyItsOwnWatches(t *testing.T) {
	threadA := appwire.Thread{
		ID:     "thread-a",
		Source: "remote",
		Evener: appwire.EvenerThread{
			Ref: "remote:thread-a",
			Diagnostics: &appwire.EvenerDiagnostics{Watches: []appwire.EvenerWatchInfo{
				{ID: "watch-a", Source: "timer", Note: "owner watch"},
			}},
		},
	}
	threadB := appwire.Thread{
		ID:     "thread-b",
		Source: "remote",
		Evener: appwire.EvenerThread{
			Ref: "remote:thread-b",
			Diagnostics: &appwire.EvenerDiagnostics{Watches: []appwire.EvenerWatchInfo{
				{ID: "watch-b", Source: "output", Note: "receiver watch"},
			}},
		},
	}

	_, entryA, okA := appThreadTreeEntries(threadA)
	_, entryB, okB := appThreadTreeEntries(threadB)
	if !okA || !okB {
		t.Fatalf("entries rejected: a=%v b=%v", okA, okB)
	}
	if len(entryA.Watches) != 1 || entryA.Watches[0].ID != "watch-a" {
		t.Fatalf("session A watches = %+v, want only watch-a", entryA.Watches)
	}
	if len(entryB.Watches) != 1 || entryB.Watches[0].ID != "watch-b" {
		t.Fatalf("session B watches = %+v, want only watch-b", entryB.Watches)
	}
	for _, watch := range entryB.Watches {
		if watch.ID == "watch-a" {
			t.Fatalf("session B carries session A's watch: %+v", entryB.Watches)
		}
	}
}
