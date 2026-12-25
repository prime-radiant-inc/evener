package appsource

import (
	"context"
	"reflect"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

const listProjectionStartModel = "kimi-k3"

// listProjectionCase populates one field on a roster entry and reads it back
// from the listed row. The roster's second entry leaves the field empty.
type listProjectionCase struct {
	name string
	// populate sets the field on the populated entry, building a fresh value
	// on every call so the roster owns its copy.
	populate func(*LocalDaemonEntry)
	get      func(appwire.Thread) any
	want     any
	// wantEmpty is what the entry that leaves the field empty lists.
	wantEmpty any
	// mutate changes the value on a returned row. The roster's value must
	// survive it.
	mutate func(appwire.Thread)
}

func listProjectionCases() []listProjectionCase {
	question := func() *appwire.PendingQuestion {
		return &appwire.PendingQuestion{Question: "Keep or drop the implied options?", Options: []string{"Drop them", "Keep them"}, Count: 1}
	}
	failure := func() *appwire.ThreadFailure {
		return &appwire.ThreadFailure{Title: "Provider error", Cause: &appwire.DiagnosticCause{Kind: "provider", Provider: "codex-jesse-fsck.com", Status: 401}}
	}
	tasks := func() *appwire.TaskAggregate {
		return &appwire.TaskAggregate{Total: 7, Done: 3, Remaining: 4, Current: &appwire.TaskSummary{ID: 4, Description: "Fix the settle/drain race"}}
	}
	tally := appwire.SubagentTally{Running: 2, Failed: 1, Done: 5}
	return []listProjectionCase{
		{
			name:      "ask pending",
			populate:  func(e *LocalDaemonEntry) { e.PendingAsk = true },
			get:       func(th appwire.Thread) any { return th.Evener.AskPending },
			want:      true,
			wantEmpty: false,
		},
		{
			name:      "pending question",
			populate:  func(e *LocalDaemonEntry) { e.PendingQuestion = question() },
			get:       func(th appwire.Thread) any { return th.Evener.PendingQuestion },
			want:      question(),
			wantEmpty: (*appwire.PendingQuestion)(nil),
			mutate:    func(th appwire.Thread) { th.Evener.PendingQuestion.Options[0] = "changed" },
		},
		{
			name:      "current model over start model",
			populate:  func(e *LocalDaemonEntry) { e.CurrentModel = "gpt-5.6" },
			get:       func(th appwire.Thread) any { return th.ModelProvider },
			want:      "gpt-5.6",
			wantEmpty: listProjectionStartModel,
		},
		{
			name:      "failure",
			populate:  func(e *LocalDaemonEntry) { e.Failure = failure() },
			get:       func(th appwire.Thread) any { return th.Evener.Failure },
			want:      failure(),
			wantEmpty: (*appwire.ThreadFailure)(nil),
			mutate:    func(th appwire.Thread) { th.Evener.Failure.Cause.Status = 500 },
		},
		{
			name:      "subagent tally",
			populate:  func(e *LocalDaemonEntry) { e.Subagents = tally },
			get:       func(th appwire.Thread) any { return th.Evener.Subagents },
			want:      &tally,
			wantEmpty: (*appwire.SubagentTally)(nil),
		},
		{
			name:      "last turn ended at",
			populate:  func(e *LocalDaemonEntry) { e.LastTurnEndedAt = 1_790_000_000_123 },
			get:       func(th appwire.Thread) any { return th.Evener.LastTurnEndedAt },
			want:      int64(1_790_000_000_123),
			wantEmpty: int64(0),
		},
		{
			name:      "last message",
			populate:  func(e *LocalDaemonEntry) { e.LastMessage = "Three layouts are ready for review." },
			get:       func(th appwire.Thread) any { return th.Evener.LastMessage },
			want:      "Three layouts are ready for review.",
			wantEmpty: "",
		},
		{
			name:      "tasks",
			populate:  func(e *LocalDaemonEntry) { e.Tasks = tasks() },
			get:       func(th appwire.Thread) any { return th.Evener.Tasks },
			want:      tasks(),
			wantEmpty: (*appwire.TaskAggregate)(nil),
			mutate:    func(th appwire.Thread) { th.Evener.Tasks.Current.Description = "changed" },
		},
	}
}

func TestLocalDaemonSourceListProjectsEachRosterField(t *testing.T) {
	for _, tc := range listProjectionCases() {
		t.Run(tc.name, func(t *testing.T) {
			populated := LocalDaemonEntry{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1/populated", ThreadID: "th_populated", SessionID: "sess_populated", Model: listProjectionStartModel}, Status: appwire.ThreadStatusIdle}
			empty := LocalDaemonEntry{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1/empty", ThreadID: "th_empty", SessionID: "sess_empty", Model: listProjectionStartModel}, Status: appwire.ThreadStatusIdle}
			tc.populate(&populated)
			source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
				return []LocalDaemonEntry{populated, empty}
			}, nil)
			list := func() map[string]appwire.Thread {
				resp, err := source.ListThreads(context.Background(), appwire.ThreadListParams{})
				if err != nil {
					t.Fatalf("ListThreads: %v", err)
				}
				byID := map[string]appwire.Thread{}
				for _, thread := range resp.Data {
					byID[thread.ID] = thread
				}
				return byID
			}

			rows := list()
			if got := tc.get(rows["th_populated"]); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("populated row = %#v, want %#v", got, tc.want)
			}
			if got := tc.get(rows["th_empty"]); !reflect.DeepEqual(got, tc.wantEmpty) {
				t.Fatalf("empty row = %#v, want %#v", got, tc.wantEmpty)
			}
			if tc.mutate == nil {
				return
			}
			tc.mutate(rows["th_populated"])
			if got := tc.get(list()["th_populated"]); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("a listed row aliases the roster: relisted row = %#v, want %#v", got, tc.want)
			}
		})
	}
}
