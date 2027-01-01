package contextmgr

import (
	"reflect"
	"slices"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/schema"
)

// FoldMarkers collects the compaction marker turns (checkpoint or summary) a
// fold creates, paired one-for-one against the compaction turns its source
// history already carried. One instance belongs to a single fold attempt: a
// losing attempt's markers are discarded with it, and a winning publication
// attaches its receipt and coverage to the markers assembled here.
type FoldMarkers struct {
	existing []schema.Turn
	pending  []schema.Turn
}

// NewFoldMarkers snapshots the compaction turns in history in source order.
// Callers pass the history snapshot the fold started from, before any layer
// runs. Every source artifact is consumed at most once by Observe.
func NewFoldMarkers(history []schema.Turn) *FoldMarkers {
	var existing []schema.Turn
	for _, turn := range history {
		if turn.Kind.IsCompaction() {
			existing = append(existing, turn)
		}
	}
	return &FoldMarkers{existing: existing}
}

// Observe records one turn reported by the fold, preserving callback order.
// It reports whether the turn is a compaction marker whose exact value was
// not already present in the source history; non-compaction turns are
// recorded without consuming a source artifact.
func (m *FoldMarkers) Observe(turn schema.Turn) bool {
	m.pending = append(m.pending, turn)
	if !turn.Kind.IsCompaction() {
		return false
	}
	if consumeMatchingCompactionArtifact(&m.existing, turn) {
		return false
	}
	return true
}

// HasPending reports whether the fold has reported any marker turns.
func (m *FoldMarkers) HasPending() bool {
	return len(m.pending) > 0
}

// AssembleTranscript returns the fold's pending markers and the compact
// summary reported for the fold: the last summary turn's text, else the last
// checkpoint's text, else empty. When receipt is non-nil, every pending turn
// receives its own cloned skill state and receipt copy, and each receipt's
// reload selection names are cloned so no two markers or the caller's receipt
// share mutable state.
func (m *FoldMarkers) AssembleTranscript(receipt *schema.SkillCompactionReceipt) (artifacts []schema.Turn, summary string) {
	summary = lastCompactionTurnText(m.pending)
	if receipt != nil {
		for i := range m.pending {
			state := m.pending[i].SkillState.Clone()
			if state == nil {
				state = &schema.SkillTurnState{}
			}
			attached := *receipt
			attached.Operation.Selection.Names = slices.Clone(receipt.Operation.Selection.Names)
			state.Compaction = &attached
			m.pending[i].SkillState = state
		}
	}
	return m.pending, summary
}

// PrepareCoverage records the frontier a fold minted and the coverage
// reference on the final pending marker, then copies the coverage reference
// onto every published turn with that marker's kind and text. Only the
// coverage reference is copied to published turns; the marker keeps the
// frontier node. A fold with no pending markers leaves published untouched.
func (m *FoldMarkers) PrepareCoverage(frontier *schema.ConversationFrontier, ref string, published []schema.Turn) {
	if len(m.pending) == 0 {
		return
	}
	last := len(m.pending) - 1
	m.pending[last].ConversationFrontier = frontier
	m.pending[last].ConversationCoverageRef = ref
	marker := m.pending[last]
	for i := range published {
		if published[i].Kind == marker.Kind && published[i].Message.Text() == marker.Message.Text() {
			published[i].ConversationCoverageRef = ref
		}
	}
}

// PrepareVoicePresentation copies latest's recorded voice presentation
// association to the last pending marker and the last published turn carrying
// that marker's kind and text. It leaves the fold untouched when latest has no
// presentation evidence or published still carries a turn with that input's
// presentation (the owning input or an earlier marker survived).
func (m *FoldMarkers) PrepareVoicePresentation(latest schema.Turn, published []schema.Turn) {
	if len(m.pending) == 0 || latest.VoicePresentation == nil {
		return
	}
	for _, turn := range published {
		if turn.VoicePresentation != nil && turn.VoicePresentationInputID == latest.VoicePresentationInputID {
			return
		}
	}
	marker := &m.pending[len(m.pending)-1]
	conversation.CopyVoicePresentationAssociation(marker, latest)
	for i := len(published) - 1; i >= 0; i-- {
		if published[i].Kind == marker.Kind && published[i].Message.Text() == marker.Message.Text() {
			conversation.CopyVoicePresentationAssociation(&published[i], latest)
			break
		}
	}
}

func consumeMatchingCompactionArtifact(existing *[]schema.Turn, turn schema.Turn) bool {
	for i, candidate := range *existing {
		if reflect.DeepEqual(candidate, turn) {
			*existing = append((*existing)[:i], (*existing)[i+1:]...)
			return true
		}
	}
	return false
}

// lastCompactionTurnText is the compact_summary PostCompact reports: the text of
// the fold's last summary turn, else its last checkpoint turn, else empty. Kind
// outranks position: any summary wins over any checkpoint, even one that
// arrives later, because the summarize layer runs after the checkpoint layer
// and a fold that reports both still reports the summary as its result.
func lastCompactionTurnText(turns []schema.Turn) string {
	for _, want := range []schema.TurnKind{schema.TurnSummary, schema.TurnCheckpoint} {
		for _, turn := range slices.Backward(turns) {
			if turn.Kind == want {
				return turn.Message.Text()
			}
		}
	}
	return ""
}
