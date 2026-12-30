package children

import "primeradiant.com/evener/agent/internal/delegatestore"

type Requirement uint8

const (
	AttentionOnly Requirement = iota
	ReportRequired
)

type Outcome uint8

const (
	NoOutcome Outcome = iota
	AttentionNoAction
)

type CompletionDecision uint8

const (
	UseExistingTerminal CompletionDecision = iota
	FinishNoAction
	NeedsNudge
)

// Facts is a snapshot of a run's completion evidence, independent of delivery.
type Facts struct {
	Requirement  Requirement
	Outcome      Outcome
	TerminalSeen bool
}

func (f Facts) CanRecordNoAction() bool { return f.Requirement == AttentionOnly && !f.TerminalSeen }

func (f Facts) Decision() CompletionDecision {
	if f.TerminalSeen {
		return UseExistingTerminal
	}
	if f.Requirement == AttentionOnly && f.Outcome == AttentionNoAction {
		return FinishNoAction
	}
	return NeedsNudge
}

// Evidence retains a private fallback for a stop that supersedes an authorized
// no-action finish. Its payload belongs to the caller on both sides of the API.
type Evidence[F interface{ Clone() F }] struct {
	facts    Facts
	fallback *F
}

func NewEvidence[F interface{ Clone() F }](trigger delegatestore.RunTrigger) *Evidence[F] {
	requirement := ReportRequired
	if trigger == delegatestore.TriggerAttention {
		requirement = AttentionOnly
	}
	return &Evidence[F]{facts: Facts{Requirement: requirement, Outcome: NoOutcome}}
}

func (e *Evidence[F]) Facts() Facts { return e.facts }

func (e *Evidence[F]) RequireReport() bool {
	if e == nil || e.facts.Requirement == ReportRequired {
		return false
	}
	e.facts.Requirement = ReportRequired
	return true
}

func (e *Evidence[F]) RecordNoAction() bool {
	if !e.facts.CanRecordNoAction() {
		return false
	}
	e.facts.Outcome = AttentionNoAction
	return true
}

func (e *Evidence[F]) RecordTerminal() bool {
	if e.facts.TerminalSeen {
		return false
	}
	e.facts.TerminalSeen = true
	return true
}

func (e *Evidence[F]) RetainFallback(finish F) {
	clone := finish.Clone()
	e.fallback = &clone
}

func (e *Evidence[F]) Fallback() *F {
	if e.fallback == nil {
		return nil
	}
	clone := (*e.fallback).Clone()
	return &clone
}
