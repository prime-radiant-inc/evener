package agent

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// The pending-question owner keeps the live ask set, the answer pause and the
// hold decisions that sample them together. These decisions must agree without
// reaching back into Session.
func TestPendingQuestionsProjectsLiveSetAndCombinedHolds(t *testing.T) {
	t.Parallel()
	var p pendingQuestions
	excerpt, state := p.snapshot("session-instance", "boot-7")
	if excerpt != nil || state.Version != 1 || state.InstanceID != "session-instance" || state.BootGeneration != "boot-7" ||
		state.Revision != 0 || len(state.Calls) != 0 || state.CompositeTotal != 0 || state.CalllessCount != 0 {
		t.Fatalf("empty snapshot = (%+v, %+v)", excerpt, state)
	}
	if p.hasQuestions() || p.hasPendingAskOrAnswer() || p.hasPendingAnswerPrompt() || p.blocksIdle() {
		t.Fatal("empty owner holds a question or answer")
	}

	args, err := json.Marshal(askUserArgsValid())
	if err != nil {
		t.Fatal(err)
	}
	p.appendCall([]askQuestion{{
		Header:   "DB choice",
		Question: "Which datastore for the ingest path?",
		Options:  []string{"Postgres", "SQLite"},
	}}, args, "turn-q1", "call-1")
	p.setAwaitingAnswer(true, "turn-await")

	if got := p.count(); got != 1 {
		t.Fatalf("count = %d, want 1", got)
	}
	if !p.hasQuestions() || !p.hasPendingAskOrAnswer() || !p.hasPendingAnswerPrompt() || !p.blocksIdle() {
		t.Fatal("combined pending ask and awaiting answer holds are incomplete")
	}
	if awaiting, turnID := p.awaitingAnswerState(); !awaiting || turnID != "turn-await" {
		t.Fatalf("awaitingAnswerState = (%t, %q), want (true, %q)", awaiting, turnID, "turn-await")
	}
	if askAwaiting, awaitingAnswer := p.drainGates(SessionIdle); !askAwaiting || !awaitingAnswer {
		t.Fatalf("combined drainGates = (%t, %t), want both holds", askAwaiting, awaitingAnswer)
	}
	if got := p.askTurnIDs(); !slices.Equal(got, []string{"turn-q1"}) {
		t.Fatalf("askTurnIDs = %v, want [turn-q1]", got)
	}
	if got := p.answerTurnIDs(); !slices.Equal(got, []string{"turn-q1", "turn-await"}) {
		t.Fatalf("answerTurnIDs = %v, want [turn-q1 turn-await]", got)
	}
	if got := p.appendAwaitingAnswerLink([]string{"turn-q1"}, "turn-await"); !slices.Equal(got, []string{"turn-q1"}) {
		t.Fatalf("answer link excluding active execution = %v", got)
	}
	if got := p.appendAwaitingAnswerLink([]string{"turn-q1"}, "turn-other"); !slices.Equal(got, []string{"turn-q1", "turn-await"}) {
		t.Fatalf("answer link = %v", got)
	}
	if p.clearAwaitingAnswerIfNoQuestions() {
		t.Fatal("clearing awaiting answer dropped the pause while a question is pending")
	}
	if got := p.awaitingOriginFor(true, "turn-other"); got != "" {
		t.Fatalf("awaitingOriginFor with pending ask = %q, want empty", got)
	}
	if got := p.awaitingOriginFor(true, "turn-await"); got != "" {
		t.Fatalf("awaitingOriginFor(same turn) = %q, want empty", got)
	}

	p.replace(nil)
	if p.hasQuestions() || !p.hasPendingAskOrAnswer() || !p.hasPendingAnswerPrompt() || !p.blocksIdle() {
		t.Fatal("awaiting-only owner lost its hold")
	}
	if got := p.awaitingOriginFor(true, "turn-other"); got != "turn-await" {
		t.Fatalf("awaiting-only origin = %q, want %q", got, "turn-await")
	}
	if got := p.awaitingOriginFor(true, "turn-await"); got != "" {
		t.Fatalf("awaiting-only origin for same turn = %q, want empty", got)
	}
	if askAwaiting, awaitingAnswer := p.drainGates(SessionAwaiting); askAwaiting || !awaitingAnswer {
		t.Fatalf("awaiting-only drainGates = (%t, %t), want answer hold only", askAwaiting, awaitingAnswer)
	}
	if !p.clearAwaitingAnswerIfNoQuestions() {
		t.Fatal("clearing awaiting answer left the pause in place without pending questions")
	}
	if p.hasPendingAskOrAnswer() || p.hasPendingAnswerPrompt() || p.blocksIdle() {
		t.Fatal("cleared awaiting-only owner still holds")
	}

	p.setAwaitingAnswer(true, "turn-await")
	p.setAwaitingAnswer(false, "ignored-turn")
	if awaiting, turnID := p.awaitingAnswerState(); awaiting || turnID != "" {
		t.Fatalf("cleared awaitingAnswerState = (%t, %q), want (false, empty)", awaiting, turnID)
	}
	if askAwaiting, awaitingAnswer := p.drainGates(SessionAwaiting); !askAwaiting || awaitingAnswer {
		t.Fatalf("unparseable ask drainGates = (%t, %t), want ask hold only", askAwaiting, awaitingAnswer)
	}
}

func TestPendingQuestionsResolutionKeepsLiveCallArgumentsAndIdentity(t *testing.T) {
	t.Parallel()
	var p pendingQuestions
	args1, err := json.Marshal(askUserArgsValid())
	if err != nil {
		t.Fatal(err)
	}
	args2, err := json.Marshal(askUserArgsTwoQuestions())
	if err != nil {
		t.Fatal(err)
	}
	p.appendCall([]askQuestion{{
		Header:   "DB choice",
		Question: "Which datastore for the ingest path?",
		Options:  []string{"Postgres", "SQLite"},
	}}, args1, "turn-1", "call-1")
	p.appendCall([]askQuestion{
		{Header: "DB choice", Question: "Which datastore for the ingest path?", Options: []string{"Postgres", "SQLite"}},
		{Header: "Naming", Question: "What should the ingest job be called?", Options: []string{"Ingest", "Importer"}},
	}, args2, "turn-2", "call-2")
	p.setAwaitingAnswer(true, "turn-await")

	excerpt, state := p.snapshot("instance-1", "boot-9")
	if excerpt == nil || excerpt.Count != 3 || excerpt.Complete == nil || *excerpt.Complete || excerpt.Truncated == nil || *excerpt.Truncated ||
		state.InstanceID != "instance-1" || state.BootGeneration != "boot-9" || state.Revision != 2 ||
		state.CompositeTotal != 2 || len(state.Calls) != 2 || state.Calls[0].CallID != "call-1" || state.Calls[1].CallID != "call-2" {
		t.Fatalf("snapshot = (%+v, %+v)", excerpt, state)
	}
	gotArgs := p.arguments()
	if len(gotArgs) != 2 || !bytes.Equal(gotArgs[0], args1) || !bytes.Equal(gotArgs[1], args2) {
		t.Fatalf("arguments = %q", gotArgs)
	}
	gotArgs[0][0] = 'x'
	if again := p.arguments(); !bytes.Equal(again[0], args1) {
		t.Fatal("arguments snapshot aliases the owner")
	}

	revision := p.revision
	p.clearResolution(&schema.AskResolution{Calls: []appwire.PendingAskCall{{TurnID: "turn-1", CallID: "call-1"}}})
	if awaiting, _ := p.awaitingAnswerState(); awaiting {
		t.Fatal("resolving resolution left the awaiting answer pause")
	}
	if got := p.count(); got != 2 {
		t.Fatalf("surviving questions = %d, want 2", got)
	}
	if p.revision != revision+1 {
		t.Fatalf("revision after partial resolution = %d, want %d", p.revision, revision+1)
	}
	if got := p.arguments(); len(got) != 1 || !bytes.Equal(got[0], args2) {
		t.Fatalf("surviving arguments = %q, want the live second call", got)
	}
	_, state = p.snapshot("instance-1", "boot-9")
	if len(state.Calls) != 1 || state.Calls[0] != (appwire.PendingAskCall{TurnID: "turn-2", CallID: "call-2"}) || state.Revision != revision+1 {
		t.Fatalf("snapshot after partial resolution = %+v", state)
	}

	p.setAwaitingAnswer(true, "turn-await-2")
	revision = p.revision
	p.clearResolution(&schema.AskResolution{Calls: []appwire.PendingAskCall{{TurnID: "turn-missing", CallID: "call-missing"}}})
	if awaiting, _ := p.awaitingAnswerState(); awaiting {
		t.Fatal("nonmatching resolution left the awaiting answer pause")
	}
	if p.count() != 2 || p.revision != revision {
		t.Fatalf("nonmatching resolution changed pending set: count=%d revision=%d want revision=%d", p.count(), p.revision, revision)
	}
	if got := p.arguments(); len(got) != 1 || !bytes.Equal(got[0], args2) {
		t.Fatalf("nonmatching resolution changed live arguments: %q", got)
	}

	p.rebindCallID("call-2", "real-2")
	if p.revision != revision+1 {
		t.Fatalf("revision after rebind = %d, want %d", p.revision, revision+1)
	}
	_, state = p.snapshot("instance-1", "boot-9")
	if len(state.Calls) != 1 || state.Calls[0] != (appwire.PendingAskCall{TurnID: "turn-2", CallID: "real-2"}) {
		t.Fatalf("snapshot after rebind = %+v", state)
	}
	if got := p.arguments(); len(got) != 1 || !bytes.Equal(got[0], args2) {
		t.Fatalf("rebind changed live arguments: %q", got)
	}

	p.replace([]askQuestion{{TurnID: "restored", CallID: "restored-call", Question: "Restored?"}})
	if got := p.arguments(); len(got) != 0 {
		t.Fatalf("replace kept stale live arguments: %q", got)
	}
	_, state = p.snapshot("instance-1", "boot-9")
	if len(state.Calls) != 1 || state.Calls[0] != (appwire.PendingAskCall{TurnID: "restored", CallID: "restored-call"}) {
		t.Fatalf("snapshot after replace = %+v", state)
	}

	p.replace([]askQuestion{{Question: "legacy one"}, {Question: "legacy two"}})
	p.clearResolution(&schema.AskResolution{LegacyCount: 1})
	if got := p.count(); got != 1 {
		t.Fatalf("legacy resolution left %d questions, want 1", got)
	}
	p.clearResolution(nil)
	if p.count() != 0 || p.hasPendingAskOrAnswer() || len(p.arguments()) != 0 {
		t.Fatalf("nil resolution left count=%d holds=%t args=%q", p.count(), p.hasPendingAskOrAnswer(), p.arguments())
	}
}
