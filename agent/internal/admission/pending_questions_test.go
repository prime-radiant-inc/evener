package admission

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// The pending-question owner keeps the live ask set, the answer pause and the
// hold decisions that sample them together. These decisions must agree without
// reaching back into Session.
func TestPendingQuestionsProjectsLiveSetAndCombinedHolds(t *testing.T) {
	t.Parallel()
	var p PendingQuestions
	excerpt, state := p.Snapshot("session-instance", "boot-7")
	if excerpt != nil || state.Version != 1 || state.InstanceID != "session-instance" || state.BootGeneration != "boot-7" ||
		state.Revision != 0 || len(state.Calls) != 0 || state.CompositeTotal != 0 || state.CalllessCount != 0 {
		t.Fatalf("empty snapshot = (%+v, %+v)", excerpt, state)
	}
	if p.HasQuestions() || p.HasPendingAskOrAnswer() || p.HasPendingAnswerPrompt() || p.BlocksIdle() {
		t.Fatal("empty owner holds a question or answer")
	}

	args, err := json.Marshal(agenttest.AskUserArgsValid())
	if err != nil {
		t.Fatal(err)
	}
	p.AppendCall([]AskQuestion{{
		Header:   "DB choice",
		Question: "Which datastore for the ingest path?",
		Options:  []string{"Postgres", "SQLite"},
	}}, args, "turn-q1", "call-1")
	p.SetAwaitingAnswer(true, "turn-await")

	if got := len(p.Questions()); got != 1 {
		t.Fatalf("count = %d, want 1", got)
	}
	if !p.HasQuestions() || !p.HasPendingAskOrAnswer() || !p.HasPendingAnswerPrompt() || !p.BlocksIdle() {
		t.Fatal("combined pending ask and awaiting answer holds are incomplete")
	}
	if awaiting, turnID := p.AwaitingAnswerState(); !awaiting || turnID != "turn-await" {
		t.Fatalf("awaitingAnswerState = (%t, %q), want (true, %q)", awaiting, turnID, "turn-await")
	}
	if askAwaiting, awaitingAnswer := p.DrainGates(false); !askAwaiting || !awaitingAnswer {
		t.Fatalf("combined drainGates = (%t, %t), want both holds", askAwaiting, awaitingAnswer)
	}
	if got := p.AskTurnIDs(); !slices.Equal(got, []string{"turn-q1"}) {
		t.Fatalf("askTurnIDs = %v, want [turn-q1]", got)
	}
	if got := p.AnswerTurnIDs(); !slices.Equal(got, []string{"turn-q1", "turn-await"}) {
		t.Fatalf("answerTurnIDs = %v, want [turn-q1 turn-await]", got)
	}
	if got := p.AppendAwaitingAnswerLink([]string{"turn-q1"}, "turn-await"); !slices.Equal(got, []string{"turn-q1"}) {
		t.Fatalf("answer link excluding active execution = %v", got)
	}
	if got := p.AppendAwaitingAnswerLink([]string{"turn-q1"}, "turn-other"); !slices.Equal(got, []string{"turn-q1", "turn-await"}) {
		t.Fatalf("answer link = %v", got)
	}
	if p.ClearAwaitingAnswerIfNoQuestions() {
		t.Fatal("clearing awaiting answer dropped the pause while a question is pending")
	}
	if got := p.AwaitingOriginFor(true, "turn-other"); got != "" {
		t.Fatalf("awaitingOriginFor with pending ask = %q, want empty", got)
	}
	if got := p.AwaitingOriginFor(true, "turn-await"); got != "" {
		t.Fatalf("awaitingOriginFor(same turn) = %q, want empty", got)
	}

	p.Replace(nil)
	if p.HasQuestions() || !p.HasPendingAskOrAnswer() || !p.HasPendingAnswerPrompt() || !p.BlocksIdle() {
		t.Fatal("awaiting-only owner lost its hold")
	}
	if got := p.AwaitingOriginFor(true, "turn-other"); got != "turn-await" {
		t.Fatalf("awaiting-only origin = %q, want %q", got, "turn-await")
	}
	if got := p.AwaitingOriginFor(true, "turn-await"); got != "" {
		t.Fatalf("awaiting-only origin for same turn = %q, want empty", got)
	}
	if askAwaiting, awaitingAnswer := p.DrainGates(true); askAwaiting || !awaitingAnswer {
		t.Fatalf("awaiting-only drainGates = (%t, %t), want answer hold only", askAwaiting, awaitingAnswer)
	}
	if !p.ClearAwaitingAnswerIfNoQuestions() {
		t.Fatal("clearing awaiting answer left the pause in place without pending questions")
	}
	if p.HasPendingAskOrAnswer() || p.HasPendingAnswerPrompt() || p.BlocksIdle() {
		t.Fatal("cleared awaiting-only owner still holds")
	}

	p.SetAwaitingAnswer(true, "turn-await")
	p.SetAwaitingAnswer(false, "ignored-turn")
	if awaiting, turnID := p.AwaitingAnswerState(); awaiting || turnID != "" {
		t.Fatalf("cleared awaitingAnswerState = (%t, %q), want (false, empty)", awaiting, turnID)
	}
	if askAwaiting, awaitingAnswer := p.DrainGates(true); !askAwaiting || awaitingAnswer {
		t.Fatalf("unparseable ask drainGates = (%t, %t), want ask hold only", askAwaiting, awaitingAnswer)
	}
}

func TestPendingQuestionsResolutionKeepsLiveCallArgumentsAndIdentity(t *testing.T) {
	t.Parallel()
	var p PendingQuestions
	args1, err := json.Marshal(agenttest.AskUserArgsValid())
	if err != nil {
		t.Fatal(err)
	}
	args2, err := json.Marshal(agenttest.AskUserArgsTwoQuestions())
	if err != nil {
		t.Fatal(err)
	}
	p.AppendCall([]AskQuestion{{
		Header:   "DB choice",
		Question: "Which datastore for the ingest path?",
		Options:  []string{"Postgres", "SQLite"},
	}}, args1, "turn-1", "call-1")
	p.AppendCall([]AskQuestion{
		{Header: "DB choice", Question: "Which datastore for the ingest path?", Options: []string{"Postgres", "SQLite"}},
		{Header: "Naming", Question: "What should the ingest job be called?", Options: []string{"Ingest", "Importer"}},
	}, args2, "turn-2", "call-2")
	p.SetAwaitingAnswer(true, "turn-await")

	excerpt, state := p.Snapshot("instance-1", "boot-9")
	if excerpt == nil || excerpt.Count != 3 || excerpt.Complete == nil || *excerpt.Complete || excerpt.Truncated == nil || *excerpt.Truncated ||
		state.InstanceID != "instance-1" || state.BootGeneration != "boot-9" || state.Revision != 2 ||
		state.CompositeTotal != 2 || len(state.Calls) != 2 || state.Calls[0].CallID != "call-1" || state.Calls[1].CallID != "call-2" {
		t.Fatalf("snapshot = (%+v, %+v)", excerpt, state)
	}
	gotArgs := p.Arguments()
	if len(gotArgs) != 2 || !bytes.Equal(gotArgs[0], args1) || !bytes.Equal(gotArgs[1], args2) {
		t.Fatalf("arguments = %q", gotArgs)
	}
	gotArgs[0][0] = 'x'
	if again := p.Arguments(); !bytes.Equal(again[0], args1) {
		t.Fatal("arguments snapshot aliases the owner")
	}

	revision := p.revision
	p.ClearResolution(&schema.AskResolution{Calls: []appwire.PendingAskCall{{TurnID: "turn-1", CallID: "call-1"}}})
	if awaiting, _ := p.AwaitingAnswerState(); awaiting {
		t.Fatal("resolving resolution left the awaiting answer pause")
	}
	if got := len(p.Questions()); got != 2 {
		t.Fatalf("surviving questions = %d, want 2", got)
	}
	if p.revision != revision+1 {
		t.Fatalf("revision after partial resolution = %d, want %d", p.revision, revision+1)
	}
	if got := p.Arguments(); len(got) != 1 || !bytes.Equal(got[0], args2) {
		t.Fatalf("surviving arguments = %q, want the live second call", got)
	}
	_, state = p.Snapshot("instance-1", "boot-9")
	if len(state.Calls) != 1 || state.Calls[0] != (appwire.PendingAskCall{TurnID: "turn-2", CallID: "call-2"}) || state.Revision != revision+1 {
		t.Fatalf("snapshot after partial resolution = %+v", state)
	}

	p.SetAwaitingAnswer(true, "turn-await-2")
	revision = p.revision
	p.ClearResolution(&schema.AskResolution{Calls: []appwire.PendingAskCall{{TurnID: "turn-missing", CallID: "call-missing"}}})
	if awaiting, _ := p.AwaitingAnswerState(); awaiting {
		t.Fatal("nonmatching resolution left the awaiting answer pause")
	}
	if len(p.Questions()) != 2 || p.revision != revision {
		t.Fatalf("nonmatching resolution changed pending set: count=%d revision=%d want revision=%d", len(p.Questions()), p.revision, revision)
	}
	if got := p.Arguments(); len(got) != 1 || !bytes.Equal(got[0], args2) {
		t.Fatalf("nonmatching resolution changed live arguments: %q", got)
	}

	p.RebindCallID("call-2", "real-2")
	if p.revision != revision+1 {
		t.Fatalf("revision after rebind = %d, want %d", p.revision, revision+1)
	}
	_, state = p.Snapshot("instance-1", "boot-9")
	if len(state.Calls) != 1 || state.Calls[0] != (appwire.PendingAskCall{TurnID: "turn-2", CallID: "real-2"}) {
		t.Fatalf("snapshot after rebind = %+v", state)
	}
	if got := p.Arguments(); len(got) != 1 || !bytes.Equal(got[0], args2) {
		t.Fatalf("rebind changed live arguments: %q", got)
	}

	p.Replace([]AskQuestion{{TurnID: "restored", CallID: "restored-call", Question: "Restored?"}})
	if got := p.Arguments(); len(got) != 0 {
		t.Fatalf("replace kept stale live arguments: %q", got)
	}
	_, state = p.Snapshot("instance-1", "boot-9")
	if len(state.Calls) != 1 || state.Calls[0] != (appwire.PendingAskCall{TurnID: "restored", CallID: "restored-call"}) {
		t.Fatalf("snapshot after replace = %+v", state)
	}

	p.Replace([]AskQuestion{{Question: "legacy one"}, {Question: "legacy two"}})
	p.ClearResolution(&schema.AskResolution{LegacyCount: 1})
	if got := len(p.Questions()); got != 1 {
		t.Fatalf("legacy resolution left %d questions, want 1", got)
	}
	p.ClearResolution(nil)
	if len(p.Questions()) != 0 || p.HasPendingAskOrAnswer() || len(p.Arguments()) != 0 {
		t.Fatalf("nil resolution left count=%d holds=%t args=%q", len(p.Questions()), p.HasPendingAskOrAnswer(), p.Arguments())
	}
}
