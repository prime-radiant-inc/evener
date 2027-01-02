package children

import (
	"context"

	"primeradiant.com/evener/agent/schema"
)

type runDiagnosticsKey struct{}

// RunDiagnostics is the evidence one delegate run collects for a silent
// ended_without_report finish. It travels in the run's context: the round
// response owner records each final provider attempt and the run records the
// runtime reminder, so no later generation can inherit it. Older packets and
// every other outcome omit it.
type RunDiagnostics struct {
	LastModelAttempt            *LastModelAttempt `json:"last_model_attempt,omitempty"`
	ReminderDelivered           bool              `json:"reminder_delivered"`
	PriorTurnHitEmptyRetryLimit bool              `json:"prior_turn_hit_empty_retry_limit"`
}

// LastModelAttempt is the last provider response the run accepted: its
// normalized finish reason, whether it had no text and no tool calls, and that
// attempt's own lossy token snapshot (not the run's cumulative usage).
type LastModelAttempt struct {
	FinishReason string                 `json:"finish_reason,omitempty"`
	EmptyContent bool                   `json:"empty_content"`
	AttemptUsage schema.CumulativeUsage `json:"attempt_usage,omitzero"`
}

// WithRunDiagnostics attaches fresh run evidence to ctx and returns it with
// the context that carries it.
func WithRunDiagnostics(ctx context.Context) (context.Context, *RunDiagnostics) {
	diagnostics := &RunDiagnostics{}
	return context.WithValue(ctx, runDiagnosticsKey{}, diagnostics), diagnostics
}

// RunDiagnosticsFromContext returns the run evidence attached by the current
// generation, or nil outside a delegate run.
func RunDiagnosticsFromContext(ctx context.Context) *RunDiagnostics {
	diagnostics, _ := ctx.Value(runDiagnosticsKey{}).(*RunDiagnostics)
	return diagnostics
}

// RecordAttempt replaces the run's final provider attempt with the attempt
// the round owner just accepted.
func (d *RunDiagnostics) RecordAttempt(finishReason string, emptyContent bool, attemptUsage schema.CumulativeUsage) {
	if d.LastModelAttempt == nil {
		d.LastModelAttempt = &LastModelAttempt{}
	}
	d.LastModelAttempt.FinishReason = finishReason
	d.LastModelAttempt.EmptyContent = emptyContent
	d.LastModelAttempt.AttemptUsage = attemptUsage
}

// MarkReminderDelivered records the runtime's one missing-report reminder and
// whether the turn it replied to had already hit the in-turn empty-response
// retry limit (an error the reminder's recovery turn masks).
func (d *RunDiagnostics) MarkReminderDelivered(priorTurnHitEmptyRetryLimit bool) {
	d.ReminderDelivered = true
	if priorTurnHitEmptyRetryLimit {
		d.PriorTurnHitEmptyRetryLimit = true
	}
}
