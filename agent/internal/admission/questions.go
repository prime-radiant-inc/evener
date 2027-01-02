package admission

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/tool/askargs"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// AskQuestion holds the text and labels needed for the pending set
// and the first-question preview. The result's versioned tool state
// retains the full options. See docs/product/session-questions.md.
type AskQuestion struct {
	TurnID   string
	CallID   string
	Header   string
	Question string
	// Options are the question's option labels, in the order the call
	// listed them.
	Options   []string
	Complete  *bool
	Truncated *bool
}

// SteeringAnswersAsk reports whether steering carrying this source and
// provenance answers a pending ask_user question the way a plain user reply
// would. SteeringSourceUser marks steering as user-sourced in general, but a
// human-note update is also user-sourced without addressing the question —
// saving a note while a question is pending must not clear it (RoboRev
// #1806 member-0 Medium) — so origin.IsHumanNoteSteer excludes it.
// textEvidence is the turn's text where the caller has it (turnResolvesAskBoundary's
// restore scan) and "" where it does not (a journal-only lookup): exactly
// where IsHumanNoteSteer's last-resort write-path-shape check has nothing to
// read anyway, since a journal record that reached this far already decided
// by kind or method. One predicate for the live mid-round clear
// (clearAskPendingForResolvingSteer), the carrier-claim check
// (steeringCarrierClaimAnswersAsk), and the restore boundary scan
// (turnResolvesAskBoundary) so the three cannot independently drift on which
// kinds count as an answer.
func SteeringAnswersAsk(source string, origin conversation.SteeringOrigin, textEvidence string) bool {
	return source == events.SteeringSourceUser && !origin.IsHumanNoteSteer(textEvidence)
}

// ParseAskQuestions extracts the askQuestions from an ask_user call's parsed
// arguments. Schema-level shape (question/option counts, required fields) is
// already enforced by the registry's JSON-Schema
// validation before the live Exec below ever runs (spec §5.1) — this checks
// only the two semantic rules the schema cannot express: option labels
// unique within a question, and at most one recommended option per
// question. Both are all-or-nothing per call: on either violation nothing
// from that call is returned.
//
// Shared verbatim by the live Exec path below and by restore's pending-set
// rebuild (deriveRestoredAskPending / QuestionsFromAskCalls, ask-attention-
// tiering spec §2) so the two paths can never drift apart. The two callers
// treat a returned error differently — Exec aborts the whole tool call, so
// nothing is posted; restore treats it as "unparseable arguments" and skips
// just that one call, never failing the restore.
func ParseAskQuestions(args map[string]any) ([]AskQuestion, error) {
	raw, _ := args["questions"].([]any)
	parsed := make([]AskQuestion, 0, len(raw))
	for _, r := range raw {
		qm, _ := r.(map[string]any)
		labelsSeen := map[string]bool{}
		recommendedCount := 0
		opts, _ := qm["options"].([]any)
		labels := make([]string, 0, len(opts))
		for _, o := range opts {
			om, _ := o.(map[string]any)
			label := fmt.Sprint(om["label"])
			if labelsSeen[label] {
				errorMsg := "ask_user: option labels must be unique within a question. Minimal example:\n" + askargs.MinimalExampleQuestionsArray()
				return nil, errors.New(errorMsg)
			}
			labelsSeen[label] = true
			labels = append(labels, label)
			if rec, _ := om["recommended"].(bool); rec {
				recommendedCount++
			}
		}
		if recommendedCount > 1 {
			errorMsg := "ask_user: at most one option may be recommended. Minimal example:\n" + askargs.MinimalExampleQuestionsArray()
			return nil, errors.New(errorMsg)
		}
		header, _ := qm["header"].(string)
		parsed = append(parsed, AskQuestion{
			Header:   header,
			Question: fmt.Sprint(qm["question"]),
			Options:  labels,
		})
	}
	return parsed, nil
}

// ParseAskUserCallArguments normalizes and validates an ask_user call before
// projecting its questions with full option descriptions.
func ParseAskUserCallArguments(argsJSON []byte) ([]schema.AskUserQuestion, error) {
	var args map[string]any
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return nil, fmt.Errorf("ask_user arguments: %w", err)
	}
	normalized, err := askargs.NormalizeAskUserArgs(args)
	if err != nil {
		return nil, err
	}
	parsed, err := ParseAskQuestions(normalized)
	if err != nil {
		return nil, err
	}
	return ProjectAskUserQuestions(normalized, parsed), nil
}

func ProjectAskUserQuestions(normalized map[string]any, parsed []AskQuestion) []schema.AskUserQuestion {
	// ParseAskQuestions checked semantics and carries header, question, and
	// labels; the optional fields (description, recommended, multi_select, why,
	// if_unanswered) are read from the same normalized call.
	raw, _ := normalized["questions"].([]any)
	out := make([]schema.AskUserQuestion, 0, len(parsed))
	for i, q := range parsed {
		var qm map[string]any
		if i < len(raw) {
			qm, _ = raw[i].(map[string]any)
		}
		rawOpts, _ := qm["options"].([]any)
		options := make([]schema.AskUserOption, 0, len(q.Options))
		for j, label := range q.Options {
			var om map[string]any
			if j < len(rawOpts) {
				om, _ = rawOpts[j].(map[string]any)
			}
			// Options recorded before the 2026-12-04 rename carry the old `detail`
			// key; the canonical `description` wins whenever it is a string.
			description, hasDescription := om["description"].(string)
			if !hasDescription {
				description, _ = om["detail"].(string)
			}
			recommended, _ := om["recommended"].(bool)
			options = append(options, schema.AskUserOption{Label: label, Description: description, Recommended: recommended})
		}
		multiSelect, _ := qm["multi_select"].(bool)
		why, _ := qm["why"].(string)
		ifUnanswered, _ := qm["if_unanswered"].(string)
		out = append(out, schema.AskUserQuestion{
			Header:       q.Header,
			Question:     q.Question,
			MultiSelect:  multiSelect,
			Why:          why,
			IfUnanswered: ifUnanswered,
			Options:      options,
		})
	}
	return out
}

// CaptureAskFence validates an optional expected ask-revision fence against the
// sampled pending ask snapshot and returns the durable capture recorded on the
// client mutation precondition.
func CaptureAskFence(question *appwire.PendingQuestion, state *appwire.PendingAskState, expected *uint64, generation string) (mutationstore.AskCapture, error) {
	if err := appwire.ValidateAskFence(expected, generation); err != nil {
		return mutationstore.AskCapture{}, err
	}
	if expected == nil {
		return mutationstore.AskCapture{}, nil
	}
	if question == nil || state == nil || state.BootGeneration != generation || state.Revision != *expected || (len(state.Calls) == 0 && state.CalllessCount == 0) {
		return mutationstore.AskCapture{}, appwire.WireError{Code: appwire.CodeConflict, Message: "pending question set changed", Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorAskFenceMismatch}}
	}
	return mutationstore.AskCapture{
		BootGeneration: state.BootGeneration,
		Revision:       state.Revision,
		Resolution:     schema.AskResolution{Calls: slices.Clone(state.Calls), LegacyCount: state.CalllessCount},
	}, nil
}

// AskResolutionTurnIDs collects the distinct turn IDs referenced by resolution,
// excluding exclude.
func AskResolutionTurnIDs(resolution *schema.AskResolution, exclude string) []string {
	var ids []string
	for _, call := range resolution.Calls {
		if call.TurnID != exclude {
			ids = AppendAnswerTurnIDs(ids, call.TurnID)
		}
	}
	return ids
}
