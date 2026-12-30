// Package attentionfold reconstructs delegate attention from stored transcript entries.
package attentionfold

import (
	"errors"
	"fmt"
	"iter"
	"maps"
	"reflect"
	"slices"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

type Resolution string

const (
	Consumed  Resolution = "consumed"
	Discarded Resolution = "discarded"
)

// Fold records attention in first-arrival order. Callers must treat folds
// returned by a Reader or Cursor as read-only: later reads can reuse them.
type Fold struct {
	Order             []string
	Content           map[string]llm.Message
	Turns             map[string]schema.Turn
	Resolutions       map[string]Resolution
	ResumeGenerations map[string]uint64
	DeliveryCommits   map[string]string
}

func FromEntries(entries []transcript.Entry) (Fold, error) {
	return Extend(New(), slices.All(entries))
}

// Extend continues the fold prior with entries. The fold is a
// strict left fold: each entry is checked and applied against the state the
// entries before it built, and nothing an entry does reaches back to change an
// earlier decision, so folding a transcript's prefix and then extending with
// the rest decides exactly what one fold over the whole transcript decides.
// prior is never modified; a caller may still hold it.
func Extend(prior Fold, entries iter.Seq2[int, transcript.Entry]) (Fold, error) {
	fold := prior.clone()
	for _, entry := range entries {
		if err := fold.apply(entry.Turn); err != nil {
			return Fold{}, err
		}
	}
	return fold, nil
}

// apply folds the transcript's next turn. A fold that returned an error is
// partly applied and must be discarded.
func (f *Fold) apply(turn schema.Turn) error {
	if err := foldDelegateDeliveryCommits(f, turn); err != nil {
		return err
	}
	if turn.AttentionID != "" {
		if turn.Kind != schema.TurnSteering || turn.AttentionResolution != nil {
			return fmt.Errorf("attention %q is not a steering turn", turn.AttentionID)
		}
		if previous, exists := f.Content[turn.AttentionID]; exists {
			if !reflect.DeepEqual(previous, turn.Message) {
				return fmt.Errorf("attention %q has conflicting content", turn.AttentionID)
			}
		} else {
			f.Content[turn.AttentionID] = turn.Message
			f.Turns[turn.AttentionID] = turn
			f.Order = append(f.Order, turn.AttentionID)
		}
	}
	resolution := turn.AttentionResolution
	if resolution == nil {
		if turn.Kind == schema.TurnAttentionResolution {
			return errors.New("attention resolution turn has no resolution")
		}
		return nil
	}
	if turn.Kind != schema.TurnAttentionResolution || turn.AttentionID != "" || resolution.AttentionID == "" {
		return errors.New("invalid attention resolution turn")
	}
	disposition := Resolution(resolution.Disposition)
	if disposition != Consumed && disposition != Discarded {
		return fmt.Errorf("attention %q has invalid resolution %q", resolution.AttentionID, resolution.Disposition)
	}
	if disposition == Discarded && resolution.ResumeGeneration != 0 {
		return fmt.Errorf("discarded attention %q has resume generation %d", resolution.AttentionID, resolution.ResumeGeneration)
	}
	if _, exists := f.Content[resolution.AttentionID]; !exists {
		return fmt.Errorf("attention %q resolved before it was appended", resolution.AttentionID)
	}
	if previous, exists := f.Resolutions[resolution.AttentionID]; exists {
		if previous != disposition || f.ResumeGenerations[resolution.AttentionID] != resolution.ResumeGeneration {
			return fmt.Errorf("attention %q has conflicting resolutions", resolution.AttentionID)
		}
		return nil
	}
	if previousID, conflict := f.resumeClaimConflict(resolution.AttentionID, resolution.ResumeGeneration); conflict {
		return fmt.Errorf("resume generation %d claims attention %q and %q", resolution.ResumeGeneration, previousID, resolution.AttentionID)
	}
	f.Resolutions[resolution.AttentionID] = disposition
	f.ResumeGenerations[resolution.AttentionID] = resolution.ResumeGeneration
	return nil
}

// ValidateResolutions checks a proposed append without changing the fold.
// A retry of a recorded resolution succeeds before checking for pending content.
func (f Fold) ValidateResolutions(ids []string, disposition Resolution, resumeGeneration uint64) error {
	if disposition != Consumed && disposition != Discarded {
		return fmt.Errorf("invalid attention resolution %q", disposition)
	}
	if resumeGeneration != 0 && (disposition != Consumed || len(ids) != 1) {
		return errors.New("resume generation requires one consumed attention ID")
	}
	for _, attentionID := range ids {
		if attentionID == "" {
			return errors.New("attention resolution ID is empty")
		}
		if previous, resolved := f.Resolutions[attentionID]; resolved {
			if previous != disposition || f.ResumeGenerations[attentionID] != resumeGeneration {
				return fmt.Errorf("attention %q has conflicting resolution %q", attentionID, previous)
			}
			continue
		}
		if _, pending := f.Content[attentionID]; !pending {
			return fmt.Errorf("attention %q is not pending", attentionID)
		}
		if previousID, conflict := f.resumeClaimConflict(attentionID, resumeGeneration); conflict {
			return fmt.Errorf("resume generation %d already claims attention %q", resumeGeneration, previousID)
		}
	}
	return nil
}

// resumeClaimConflict scans the fold's resume claims for a
// live claim on the same generation by an id other than attentionID. One
// generation presents one report, so two ids cannot both claim it. A claim
// is live until its own reopen row exists: the failed start re-delivered
// the same report under the fresh identity, so the claim it left binds
// nothing and any pending row may take the generation over — the same
// liveness the restore read applies to owed starts, so the two cannot
// disagree about which claims still bind. Map order cannot change the
// verdict: the scan visits every claim and conflicts on the first live one.
func (f Fold) resumeClaimConflict(attentionID string, generation uint64) (string, bool) {
	if generation == 0 {
		return "", false
	}
	for previousID, claimed := range f.ResumeGenerations {
		if claimed != generation || previousID == attentionID {
			continue
		}
		if _, superseded := f.Content[conversation.ReopenID(previousID, claimed)]; superseded {
			continue
		}
		return previousID, true
	}
	return "", false
}

func foldDelegateDeliveryCommits(fold *Fold, turn schema.Turn) error {
	if len(turn.DelegateDeliveryCommits) == 0 {
		return nil
	}
	if turn.Kind != schema.TurnToolResults {
		return errors.New("delegate delivery commits require a tool-results turn")
	}
	resultIDs := make(map[string]struct{})
	for _, part := range turn.Message.Content {
		if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID != "" {
			resultIDs[part.ToolResult.ToolCallID] = struct{}{}
		}
	}
	// A tool call may commit several deliveries, all in its own turn (a
	// delegate_send wait carries earlier results ahead of its own, #3906); a
	// call an earlier turn committed takes no more.
	earlierCalls := make(map[string]struct{}, len(fold.DeliveryCommits))
	for _, toolCallID := range fold.DeliveryCommits {
		earlierCalls[toolCallID] = struct{}{}
	}
	for _, commit := range turn.DelegateDeliveryCommits {
		if commit.ToolCallID == "" || commit.DeliveryID == "" {
			return errors.New("delegate delivery commit identity is incomplete")
		}
		if _, exists := resultIDs[commit.ToolCallID]; !exists {
			return fmt.Errorf("delegate delivery %q references absent tool call %q", commit.DeliveryID, commit.ToolCallID)
		}
		previous, exists := fold.DeliveryCommits[commit.DeliveryID]
		if exists && previous != commit.ToolCallID {
			return fmt.Errorf("delegate delivery %q has conflicting tool calls", commit.DeliveryID)
		}
		if _, committed := earlierCalls[commit.ToolCallID]; committed && !exists {
			return fmt.Errorf("delegate tool call %q has conflicting deliveries", commit.ToolCallID)
		}
		fold.DeliveryCommits[commit.DeliveryID] = commit.ToolCallID
	}
	return nil
}

func New() Fold {
	return Fold{
		Content:           make(map[string]llm.Message),
		Turns:             make(map[string]schema.Turn),
		Resolutions:       make(map[string]Resolution),
		ResumeGenerations: make(map[string]uint64),
		DeliveryCommits:   make(map[string]string),
	}
}

func (f Fold) clone() Fold {
	return Fold{
		Order:             slices.Clone(f.Order),
		Content:           maps.Clone(f.Content),
		Turns:             maps.Clone(f.Turns),
		Resolutions:       maps.Clone(f.Resolutions),
		ResumeGenerations: maps.Clone(f.ResumeGenerations),
		DeliveryCommits:   maps.Clone(f.DeliveryCommits),
	}
}

func (f Fold) PendingIDs() []string {
	pending := make([]string, 0, len(f.Order))
	for _, attentionID := range f.Order {
		if _, resolved := f.Resolutions[attentionID]; !resolved {
			pending = append(pending, attentionID)
		}
	}
	return pending
}

// PendingTurns returns the durable model-visible turn behind every pending
// attention item, and behind the resolved item keep names, in arrival order.
func (f Fold) PendingTurns(keep string) []schema.Turn {
	var turns []schema.Turn
	for _, attentionID := range f.Order {
		_, resolved := f.Resolutions[attentionID]
		if resolved && attentionID != keep {
			continue
		}
		if turn, ok := f.Turns[attentionID]; ok {
			turns = append(turns, turn)
		}
	}
	return turns
}

// TurnsForArriving returns the durable model-visible turn behind each of ids in
// transcript arrival order, so an earlier update precedes a later delivery even
// though the delivery's id sorts first. An identity the transcript never
// carried is skipped.
func (f Fold) TurnsForArriving(ids []string) []schema.Turn {
	if len(ids) == 0 {
		return nil
	}
	allowed := make(map[string]struct{}, len(ids))
	for _, attentionID := range ids {
		allowed[attentionID] = struct{}{}
	}
	turns := make([]schema.Turn, 0, len(ids))
	for _, attentionID := range f.Order {
		if _, ok := allowed[attentionID]; !ok {
			continue
		}
		if turn, ok := f.Turns[attentionID]; ok {
			turns = append(turns, turn)
		}
	}
	return turns
}
