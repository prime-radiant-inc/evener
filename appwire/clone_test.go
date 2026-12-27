package appwire

import (
	"encoding/json"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/provenance"
)

func TestCloneThreadOwnsNestedMutableState(t *testing.T) {
	turnStarted, turnCompleted, turnDuration := int64(1), int64(2), int64(3)
	itemStarted, itemCompleted, itemDuration, itemExit := int64(4), int64(5), int64(6), int64(7)
	itemPosition := ThreadItemPosition{Entry: 8, Item: 9}
	jobExit, runningFor, quietFor, delegateDuration := 8, int64(9), int64(10), int64(11)
	resumable, structuredValid := true, true
	failedToolCalls := 12
	original := Thread{
		Status:  ThreadStatus{ActiveFlags: []string{"active"}},
		GitInfo: &GitInfo{Branch: "main"},
		Turns: []Turn{{
			StartedAt:   &turnStarted,
			CompletedAt: &turnCompleted,
			DurationMS:  &turnDuration,
			Usage:       &EvenerUsage{InputTokens: 13},
			Error: &TurnError{
				CodexErrorInfo: json.RawMessage(`{"kind":"provider"}`),
				Cause:          &DiagnosticCause{Kind: "provider", Status: 500},
			},
			Items: []ThreadItem{{
				Images:       []InputItem{{Data: []byte("image"), Metadata: map[string]string{"key": "value"}}},
				OutputImages: []OutputImage{{Name: "output"}},
				StartedAt:    &itemStarted,
				CompletedAt:  &itemCompleted,
				DurationMS:   &itemDuration,
				ExitCode:     &itemExit,
				Position:     &itemPosition,
				Raw:          json.RawMessage(`{"raw":true}`),
			}},
		}},
		Evener: EvenerThread{
			Diagnostics: &EvenerDiagnostics{
				MCP:        []EvenerMCPServerInfo{{Tools: []string{"tool"}}},
				HookEvents: []EvenerHookEventStatus{{Event: "hook", Count: 1}},
				Jobs:       []EvenerJobInfo{{Resumable: &resumable, ExitCode: &jobExit}},
				Delegates: []EvenerDelegateInfo{{
					RunningForMS:     &runningFor,
					QuietForMS:       &quietFor,
					DurationMS:       &delegateDuration,
					StructuredValid:  &structuredValid,
					Usage:            &EvenerUsage{OutputTokens: 14},
					Worktree:         &JobActivityWorktree{Branch: "feature"},
					Message:          json.RawMessage(`{"message":true}`),
					StructuredResult: json.RawMessage(`{"result":true}`),
					Warnings:         []string{"warning"},
				}},
				TurnSlots: &EvenerTurnSlots{InUse: 1, Cap: 2, Jobs: 3, Drives: 4},
			},
			Queue: QueueState{
				Preview:           []string{"preview"},
				IDs:               []string{"id"},
				ClientMutationIDs: []string{"mutation"},
				Texts:             []string{"text"},
			},
			PendingMutations: []PendingMutation{{
				Input:         []InputItem{{Data: []byte("pending"), Metadata: map[string]string{"pending": "value"}}},
				QueueEntryIDs: []string{"queued"},
			}},
			Tasks:                 &TaskAggregate{Total: 2, Done: 1, Current: &TaskSummary{ID: 2, Description: "current task"}},
			Goal:                  &GoalState{Status: "active", Iterations: 1},
			SessionURLs:           []SessionURL{{ID: "u1", URL: "https://x.test/"}},
			Usage:                 &EvenerUsage{TotalTokens: 15},
			FailedToolCalls:       &failedToolCalls,
			Subagents:             &SubagentTally{Running: 1, Failed: 2, Done: 3},
			ReasoningEffortLevels: []string{"low", "high"},
			PendingEscalations:    []SandboxEscalationRequested{{EscalationID: "esc"}},
		},
	}

	clone := CloneThread(original)
	if !reflect.DeepEqual(original, clone) {
		t.Fatal("clone changed values while copying")
	}
	if clone.GitInfo == original.GitInfo || clone.Turns[0].StartedAt == original.Turns[0].StartedAt || clone.Turns[0].Usage == original.Turns[0].Usage || clone.Turns[0].Error.Cause == original.Turns[0].Error.Cause || clone.Turns[0].Items[0].StartedAt == original.Turns[0].Items[0].StartedAt || clone.Turns[0].Items[0].Position == original.Turns[0].Items[0].Position || clone.Evener.Tasks == original.Evener.Tasks || clone.Evener.Goal == original.Evener.Goal || clone.Evener.Usage == original.Evener.Usage || clone.Evener.FailedToolCalls == original.Evener.FailedToolCalls || clone.Evener.Subagents == original.Evener.Subagents {
		t.Fatal("top-level nested pointers were shared")
	}
	if clone.Evener.Diagnostics.Jobs[0].Resumable == original.Evener.Diagnostics.Jobs[0].Resumable || clone.Evener.Diagnostics.Jobs[0].ExitCode == original.Evener.Diagnostics.Jobs[0].ExitCode || clone.Evener.Diagnostics.Delegates[0].RunningForMS == original.Evener.Diagnostics.Delegates[0].RunningForMS || clone.Evener.Diagnostics.Delegates[0].Usage == original.Evener.Diagnostics.Delegates[0].Usage || clone.Evener.Diagnostics.Delegates[0].Worktree == original.Evener.Diagnostics.Delegates[0].Worktree || clone.Evener.Diagnostics.TurnSlots == original.Evener.Diagnostics.TurnSlots {
		t.Fatal("nested mutable pointers were shared")
	}

	clone.Status.ActiveFlags[0] = "changed"
	clone.GitInfo.Branch = "changed"
	*clone.Turns[0].StartedAt = 101
	*clone.Turns[0].Usage = EvenerUsage{InputTokens: 102}
	*clone.Turns[0].Error.Cause = DiagnosticCause{Status: 501}
	clone.Turns[0].Error.CodexErrorInfo.(json.RawMessage)[0] = '['
	clone.Turns[0].Items[0].Images[0].Data[0] = 'X'
	clone.Turns[0].Items[0].Images[0].Metadata["key"] = "changed"
	clone.Turns[0].Items[0].OutputImages[0].Name = "changed"
	*clone.Turns[0].Items[0].StartedAt = 107
	clone.Turns[0].Items[0].Position.Entry = 99
	clone.Turns[0].Items[0].Raw[0] = '['
	*clone.Evener.Diagnostics.Jobs[0].Resumable = false
	*clone.Evener.Diagnostics.Jobs[0].ExitCode = 108
	*clone.Evener.Diagnostics.Delegates[0].RunningForMS = 103
	clone.Evener.Diagnostics.Delegates[0].Worktree.Branch = "changed"
	clone.Evener.Diagnostics.Delegates[0].Message[0] = '['
	clone.Evener.Diagnostics.Delegates[0].Warnings[0] = "changed"
	clone.Evener.Diagnostics.TurnSlots.InUse = 110
	clone.Evener.Queue.Preview[0] = "changed"
	clone.Evener.PendingMutations[0].Input[0].Data[0] = 'X'
	clone.Evener.PendingMutations[0].Input[0].Metadata["pending"] = "changed"
	*clone.Evener.Tasks = TaskAggregate{Total: 104}
	*clone.Evener.Goal = GoalState{Status: "blocked"}
	clone.Evener.SessionURLs[0].URL = "mutated"
	*clone.Evener.Usage = EvenerUsage{TotalTokens: 105}
	*clone.Evener.FailedToolCalls = 106
	*clone.Evener.Subagents = SubagentTally{Failed: 9}

	if original.Status.ActiveFlags[0] != "active" || original.GitInfo.Branch != "main" || *original.Turns[0].StartedAt != 1 || original.Turns[0].Usage.InputTokens != 13 {
		t.Fatal("thread state was changed through its clone")
	}
	if string(original.Turns[0].Error.CodexErrorInfo.(json.RawMessage)) != `{"kind":"provider"}` || original.Turns[0].Error.Cause.Status != 500 || original.Turns[0].Items[0].Images[0].Data[0] != 'i' || original.Turns[0].Items[0].Images[0].Metadata["key"] != "value" || original.Turns[0].Items[0].OutputImages[0].Name != "output" || *original.Turns[0].Items[0].StartedAt != 4 || original.Turns[0].Items[0].Position.Entry != 8 || original.Turns[0].Items[0].Raw[0] != '{' {
		t.Fatal("turn or item state was changed through its clone")
	}
	if *original.Evener.Diagnostics.Jobs[0].Resumable != true || *original.Evener.Diagnostics.Jobs[0].ExitCode != 8 || *original.Evener.Diagnostics.Delegates[0].RunningForMS != 9 || original.Evener.Diagnostics.Delegates[0].Worktree.Branch != "feature" || string(original.Evener.Diagnostics.Delegates[0].Message) != `{"message":true}` || original.Evener.Diagnostics.Delegates[0].Warnings[0] != "warning" || original.Evener.Diagnostics.TurnSlots.InUse != 1 {
		t.Fatal("diagnostic state was changed through its clone")
	}
	if original.Evener.Queue.Preview[0] != "preview" || original.Evener.PendingMutations[0].Input[0].Data[0] != 'p' || original.Evener.PendingMutations[0].Input[0].Metadata["pending"] != "value" || original.Evener.Tasks.Total != 2 || original.Evener.Goal.Status != "active" || original.Evener.SessionURLs[0].URL != "https://x.test/" || original.Evener.Usage.TotalTokens != 15 || *original.Evener.FailedToolCalls != 12 || original.Evener.Subagents.Failed != 2 {
		t.Fatal("evener state was changed through its clone")
	}
}

func TestCloneThreadClonesTaskAggregateCurrent(t *testing.T) {
	source := Thread{Evener: EvenerThread{Tasks: &TaskAggregate{
		Current: &TaskSummary{ID: 2, Description: "wire current work"},
	}}}
	clone := CloneThread(source)

	source.Evener.Tasks.Current.Description = "changed source task"
	if clone.Evener.Tasks.Current.Description != "wire current work" {
		t.Fatalf("clone current task = %+v, changed with source", clone.Evener.Tasks.Current)
	}
}

// TestCloneThreadDeepCopiesQueueSkillNames pins the queue's per-entry skill
// selections. CloneThread feeds cached thread state and remote-cache snapshots,
// so a mutation through the clone must never reach the original — neither the
// outer per-entry slice nor the names inside an entry.
func TestCloneThreadDeepCopiesQueueSkillNames(t *testing.T) {
	original := Thread{Evener: EvenerThread{Queue: QueueState{
		SkillNames: [][]string{{"pkg:a"}, {"pkg:b"}},
	}}}
	clone := CloneThread(original)
	if len(clone.Evener.Queue.SkillNames) != 2 {
		t.Fatalf("clone queue skillNames = %v, want two entries", clone.Evener.Queue.SkillNames)
	}

	clone.Evener.Queue.SkillNames[0][0] = "mutated"
	clone.Evener.Queue.SkillNames[1] = append(clone.Evener.Queue.SkillNames[1], "extra")

	if got := original.Evener.Queue.SkillNames[0][0]; got != "pkg:a" {
		t.Fatalf("inner slice aliased: original[0][0] = %q, want pkg:a", got)
	}
	if got := len(original.Evener.Queue.SkillNames[1]); got != 1 {
		t.Fatalf("outer slice aliased: original[1] has %d entries, want 1", got)
	}
}

// TestCloneEvenerDiagnosticsOwnsDelegateDiagnostics proves the diagnostics clone
// owns the delegate-subsystem diagnostics as well. They are the slice the hub
// appends to AFTER cloning a cached projection (app_threadread.go attaches
// delegates.jsonl diagnostics to the returned thread), so an aliased slice there
// lets a later write reach the cached block through the clone.
func TestCloneEvenerDiagnosticsOwnsDelegateDiagnostics(t *testing.T) {
	source := &EvenerDiagnostics{DelegateDiagnostics: []string{"delegates.jsonl: line too long"}}
	clone := CloneEvenerDiagnostics(source)
	if !reflect.DeepEqual(clone, source) {
		t.Fatalf("clone = %+v, want a copy of %+v", clone, source)
	}
	clone.DelegateDiagnostics[0] = "mutated"
	if source.DelegateDiagnostics[0] != "delegates.jsonl: line too long" {
		t.Fatalf("source delegate diagnostics changed through its clone: %+v", source.DelegateDiagnostics)
	}
}

// TestCloneEvenerDiagnosticsOwnsWatches proves the diagnostics clone deep-copies
// the watch list: mutating the clone's rows, cadence, or events must not reach
// the source, which stays aliased in caches otherwise.
func TestCloneEvenerDiagnosticsOwnsWatches(t *testing.T) {
	source := &EvenerDiagnostics{Watches: []EvenerWatchInfo{{
		ID:            "w1",
		Source:        "self",
		Note:          "wake me",
		Cadence:       []EvenerWatchCadence{{Kind: "every", Seconds: 10}},
		Events:        []string{"assistant.tool"},
		DeliveryTimes: []string{"1970-01-01T00:16:40Z", "1970-01-01T00:16:41Z"},
		Active:        true,
	}}}
	clone := CloneEvenerDiagnostics(source)
	if !reflect.DeepEqual(clone, source) {
		t.Fatalf("clone = %+v, want a copy of %+v", clone, source)
	}
	clone.Watches[0].ID = "mutated"
	clone.Watches[0].Cadence[0].Kind = "mutated"
	clone.Watches[0].Events[0] = "mutated"
	clone.Watches[0].DeliveryTimes[0] = "mutated"
	if source.Watches[0].ID != "w1" ||
		source.Watches[0].Cadence[0].Kind != "every" ||
		source.Watches[0].Events[0] != "assistant.tool" ||
		source.Watches[0].DeliveryTimes[0] != "1970-01-01T00:16:40Z" {
		t.Fatalf("source watch changed through its clone: %+v", source.Watches[0])
	}
	clone.Watches = append(clone.Watches, EvenerWatchInfo{ID: "w2"})
	if len(source.Watches) != 1 {
		t.Fatalf("appending to the clone's slice changed the source: %d rows", len(source.Watches))
	}
	if CloneEvenerWatches(nil) != nil {
		t.Fatal("CloneEvenerWatches(nil) must stay nil")
	}
}

func TestCloneThreadOwnsActivity(t *testing.T) {
	original := Thread{Evener: EvenerThread{Activity: &ThreadActivity{Minutes: []int{0, 1, 2, 3, 4, 5, 6}, LastActivityAt: 7}}}
	clone := CloneThread(original)
	if !reflect.DeepEqual(clone, original) {
		t.Fatal("clone changed values while copying")
	}
	clone.Evener.Activity.Minutes[6] = 99
	clone.Evener.Activity.LastActivityAt = 8
	if original.Evener.Activity.Minutes[6] != 6 || original.Evener.Activity.LastActivityAt != 7 {
		t.Fatalf("activity was changed through its clone: %+v", original.Evener.Activity)
	}
	if CloneThreadActivity(nil) != nil {
		t.Fatal("a nil sample cloned to a non-nil one")
	}
}

func TestCloneThreadOwnsThePendingQuestion(t *testing.T) {
	original := Thread{Evener: EvenerThread{PendingQuestion: &PendingQuestion{Question: "Which datastore?", Options: []string{"Postgres", "SQLite"}, Count: 2}}}
	clone := CloneThread(original)
	if !reflect.DeepEqual(clone, original) {
		t.Fatal("clone changed values while copying")
	}
	clone.Evener.PendingQuestion.Options[0] = "changed"
	clone.Evener.PendingQuestion.Count = 9
	if original.Evener.PendingQuestion.Options[0] != "Postgres" || original.Evener.PendingQuestion.Count != 2 {
		t.Fatalf("the pending question was changed through its clone: %+v", original.Evener.PendingQuestion)
	}
	if ClonePendingQuestion(nil) != nil {
		t.Fatal("a nil question cloned to a non-nil one")
	}
}

func TestCloneThreadOwnsTheFailure(t *testing.T) {
	original := Thread{Evener: EvenerThread{Failure: &ThreadFailure{Title: "Provider error", Cause: &DiagnosticCause{Kind: "provider", Status: 401}}}}
	clone := CloneThread(original)
	if !reflect.DeepEqual(clone, original) {
		t.Fatal("clone changed values while copying")
	}
	clone.Evener.Failure.Title = "changed"
	clone.Evener.Failure.Cause.Status = 500
	if original.Evener.Failure.Title != "Provider error" || original.Evener.Failure.Cause.Status != 401 {
		t.Fatalf("the failure was changed through its clone: %+v", original.Evener.Failure)
	}
	if CloneThreadFailure(nil) != nil {
		t.Fatal("a nil failure cloned to a non-nil one")
	}
}

func TestCloneDelegateInfoOwnsEveryMutableField(t *testing.T) {
	newSource := func() EvenerDelegateInfo {
		int64Value := int64(1)
		boolValue := true
		return EvenerDelegateInfo{
			RunningForMS:        &int64Value,
			QuietForMS:          &int64Value,
			DurationMS:          &int64Value,
			Message:             json.RawMessage(`{"a":1}`),
			StructuredResult:    json.RawMessage(`{"b":2}`),
			StructuredValid:     &boolValue,
			Warnings:            []string{"w"},
			Diagnostics:         []string{"d"},
			ExhaustionResumable: &boolValue,
			Usage:               &EvenerUsage{InputTokens: 1},
			Worktree:            &JobActivityWorktree{Path: "/a"},
		}
	}
	source := newSource()
	clone := CloneDelegateInfo(source)

	*clone.RunningForMS = 2
	*clone.QuietForMS = 2
	*clone.DurationMS = 2
	clone.Message[2] = 'z'
	clone.StructuredResult[2] = 'z'
	*clone.StructuredValid = false
	clone.Warnings[0] = "x"
	clone.Diagnostics[0] = "x"
	*clone.ExhaustionResumable = false
	clone.Usage.InputTokens = 2
	clone.Worktree.Path = "/b"

	if !reflect.DeepEqual(source, newSource()) {
		t.Fatalf("mutating the clone changed the source: %+v", source)
	}
}

func TestCloneQueueStateOwnsEveryMutableField(t *testing.T) {
	source := QueueState{
		Preview: []string{"p"}, IDs: []string{"i"}, ClientMutationIDs: []string{"c"}, Texts: []string{"t"},
		Actors:     []SessionActor{{Kind: "manager", ManagerRef: "local:sender"}},
		SkillNames: [][]string{{"s"}}, CommandNames: [][]string{{"n"}},
		Mentions: [][]InputMention{{{}}}, FileCounts: []int{2},
	}
	clone := CloneQueueState(source)
	clone.Preview[0], clone.IDs[0], clone.ClientMutationIDs[0], clone.Texts[0] = "x", "x", "x", "x"
	clone.SkillNames[0][0], clone.CommandNames[0][0] = "x", "x"
	clone.Mentions[0][0] = InputMention{Kind: "x"}
	clone.FileCounts[0] = 9
	clone.Actors[0].ManagerRef = "local:other"
	if source.Preview[0] != "p" || source.IDs[0] != "i" || source.ClientMutationIDs[0] != "c" || source.Texts[0] != "t" ||
		source.SkillNames[0][0] != "s" || source.CommandNames[0][0] != "n" || source.Mentions[0][0] != (InputMention{}) ||
		source.FileCounts[0] != 2 || source.Actors[0].ManagerRef != "local:sender" {
		t.Fatalf("mutating the clone changed the source: %+v", source)
	}
}

func TestClonePointerOwnsItsValue(t *testing.T) {
	if got := ClonePointer[int](nil); got != nil {
		t.Fatalf("nil pointer cloned to %v", got)
	}
	value := 1
	clone := ClonePointer(&value)
	*clone = 2
	if value != 1 {
		t.Fatal("mutating the clone changed the source")
	}
}

func TestCloneThreadItemOwnsFiles(t *testing.T) {
	original := ThreadItem{Files: []AttachedFile{{
		Name: "report.csv", MediaType: "text/csv", Size: 4, SHA: "abc", Path: "/scratch/uploads/report.csv", Marker: 1,
	}}}
	clone := CloneThreadItem(original)
	if !reflect.DeepEqual(clone, original) {
		t.Fatalf("clone = %+v, want a copy of %+v", clone, original)
	}
	clone.Files[0].Name = "changed.csv"
	clone.Files[0].Path = "/changed"
	clone.Files = append(clone.Files, AttachedFile{Name: "extra.csv"})
	if original.Files[0].Name != "report.csv" || original.Files[0].Path != "/scratch/uploads/report.csv" || len(original.Files) != 1 {
		t.Fatalf("file attachments changed through the clone: %+v", original.Files)
	}
}

func TestCloneThreadOwnsObservationEvidence(t *testing.T) {
	// A copy preserves the original's values, so a present-but-empty causal
	// must stay present and empty; only provenance.Clone normalizes it to nil.
	t.Run("an empty causal survives the copy", func(t *testing.T) {
		empty := &SessionObservationMetadata{Causal: &provenance.Causal{}}
		copied := CloneSessionObservationMetadata(empty)
		if copied.Causal == nil {
			t.Fatal("an empty causal became nil through the clone")
		}
		if !reflect.DeepEqual(copied, empty) {
			t.Fatalf("clone = %+v, want a copy of %+v", copied, empty)
		}
	})

	accepted := true
	original := Thread{Turns: []Turn{{ID: "turn", Items: []ThreadItem{{
		ID:   "answer",
		Type: "userMessage",
		Observation: &SessionObservationMetadata{
			Ref:                    "local:thread",
			AnswerToTurnIDs:        []string{"asked-turn"},
			ResolvedAskCalls:       []PendingAskCall{{TurnID: "asked-turn", CallID: "call-1"}},
			ResolvedAskLegacyCount: 2,
			TerminalAccepted:       &accepted,
			Causal: &provenance.Causal{
				WatchKeys: []provenance.WatchKey{{WatchID: "w", WatchGeneration: "1"}},
				Chain:     []provenance.Entry{{Kind: "watch", WatchID: "w", WatchGeneration: "1", DeliveryID: "delivery"}},
				FireKeys:  []provenance.FireKey{{WatchID: "w", WatchGeneration: "1", DeliveryID: "delivery"}},

				SessionMessageIDs: []string{"message"},
			},
		},
	}}}}}
	clone := CloneThread(original)
	if !reflect.DeepEqual(clone, original) {
		t.Fatal("clone changed values while copying")
	}
	observation := clone.Turns[0].Items[0].Observation
	if observation == original.Turns[0].Items[0].Observation {
		t.Fatal("clone shares the observation with the original")
	}
	if observation.TerminalAccepted == original.Turns[0].Items[0].Observation.TerminalAccepted {
		t.Fatal("clone shares the terminal-accepted flag with the original")
	}
	observation.ResolvedAskCalls[0] = PendingAskCall{TurnID: "other", CallID: "other"}
	observation.AnswerToTurnIDs[0] = "other"
	*observation.TerminalAccepted = false
	observation.Causal.WatchKeys[0] = provenance.WatchKey{WatchID: "other", WatchGeneration: "9"}
	observation.Causal.Chain[0].DeliveryID = "other"
	observation.Causal.FireKeys[0].DeliveryID = "other"
	observation.Causal.SessionMessageIDs[0] = "other"
	held := original.Turns[0].Items[0].Observation
	if held.ResolvedAskCalls[0].CallID != "call-1" {
		t.Fatalf("a cloned call pair changed the original: %+v", held.ResolvedAskCalls)
	}
	if held.AnswerToTurnIDs[0] != "asked-turn" {
		t.Fatalf("a cloned turn link changed the original: %v", held.AnswerToTurnIDs)
	}
	if held.TerminalAccepted == nil || *held.TerminalAccepted != true {
		t.Fatalf("a cloned terminal-accepted flag changed the original: %v", held.TerminalAccepted)
	}
	if held.Causal.WatchKeys[0].WatchID != "w" {
		t.Fatalf("a cloned causal key changed the original: %+v", held.Causal.WatchKeys)
	}
	if held.Causal.Chain[0].DeliveryID != "delivery" {
		t.Fatalf("a cloned causal chain changed the original: %+v", held.Causal.Chain)
	}
	if held.Causal.FireKeys[0].DeliveryID != "delivery" {
		t.Fatalf("a cloned causal fire key changed the original: %+v", held.Causal.FireKeys)
	}
	if held.Causal.SessionMessageIDs[0] != "message" {
		t.Fatalf("a cloned session message ID changed the original: %v", held.Causal.SessionMessageIDs)
	}
	if CloneSessionObservationMetadata(nil) != nil {
		t.Fatal("a nil observation cloned to a non-nil one")
	}
}
