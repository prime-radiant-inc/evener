package conversation

import (
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// VerifiedAttention borrows the validated ledger for the duration of Resume.
// Only consumed rows can have nonzero resume generations. An unreadable
// ledger supplies the zero value: no row can safely be suppressed.
type VerifiedAttention struct {
	Generations map[string]uint64
	Messages    map[string]llm.Message
}

const reopenMarker = "/reopened/"

// ReopenID names the replacement for a consumed report whose presentation
// failed before it ran. Replaying the same failure names the same row.
func ReopenID(sourceID string, generation uint64) string {
	return sourceID + reopenMarker + strconv.FormatUint(generation, 10)
}

// StripReopenSegments returns the identity that started a chain of reopens.
func StripReopenSegments(id string) string {
	for {
		base, segment, found := strings.CutLast(id, reopenMarker)
		if !found {
			return id
		}
		if _, err := strconv.ParseUint(segment, 10, 64); err != nil {
			return id
		}
		id = base
	}
}

// Recovery keeps a history and its coordinate system together. Turns owns
// its slice; the coordinate mappers borrow the original transcript until the
// caller finishes projecting that history. Neither changes durable entries.
type Recovery struct {
	Turns      []schema.Turn
	entries    *transcript.Entries
	start      int
	superseded map[string]bool
	insertions []int
}

// RetainedFrom is the first entry resume keeps: the last compaction turn,
// or zero if the transcript never compacted.
func RetainedFrom(entries *transcript.Entries) int {
	for i, entry := range entries.Backward() {
		if entry.Turn.Kind.IsCompaction() {
			return i
		}
	}
	return 0
}

// A reopened report carries the same content as its consumed source.
// Both rows stay in the ledger, but only the replacement enters history.
func (a VerifiedAttention) superseded() map[string]bool {
	if len(a.Generations) == 0 {
		return nil
	}
	superseded := make(map[string]bool, len(a.Generations))
	for id, generation := range a.Generations {
		if generation == 0 {
			continue
		}
		if _, reopened := a.Messages[ReopenID(id, generation)]; reopened {
			superseded[id] = true
		}
	}
	return superseded
}

// Resume reconstructs the retained history and repairs interrupted tool
// rounds. A readable transcript always produces a non-nil history.
func Resume(entries *transcript.Entries, attention VerifiedAttention) Recovery {
	r := Recovery{entries: entries, start: RetainedFrom(entries), superseded: attention.superseded()}
	turns := make([]schema.Turn, 0, entries.Len()-r.start)
	for _, e := range entries.From(r.start) {
		if r.keeps(&e.Turn) {
			turns = append(turns, e.Turn)
		}
	}
	r.Turns, _, r.insertions = RepairOrphanedToolResults(turns)
	return r
}

func (r Recovery) keeps(turn *schema.Turn) bool {
	return !turn.Kind.TranscriptOnly() && !r.superseded[turn.AttentionID]
}

// Divergence maps a full-transcript fork boundary into the resumed history.
// An insertion at the boundary completes the preceding inherited call, so
// it too belongs to the parent. Insertions ascend in post-repair coordinates.
func (r Recovery) Divergence(divergence int) int {
	divergence = r.historyIndex(divergence) - r.historyIndex(r.start)
	for _, idx := range r.insertions {
		if idx <= divergence-1 {
			divergence++
		}
	}
	return divergence
}

// Only the scanned prefix clamps to the transcript length. A one-based
// tip divergence (length+1) must stay one past every kept turn.
func (r Recovery) historyIndex(i int) int {
	kept := i
	for at, e := range r.entries.All() {
		if at >= i {
			break
		}
		if !r.keeps(&e.Turn) {
			kept--
		}
	}
	return kept
}

// InheritedTurns counts the parent-owned prefix of a history. A child can
// reuse a parent's mutation ID, so its journal applies only after this prefix.
func InheritedTurns(divergenceTurn, historyLen int) int {
	return min(max(divergenceTurn-1, 0), historyLen)
}

// PublicOrdinals maps each recovered turn to its zero-based position in
// the public transcript. A fold copy refers to the original entry; repair
// insertions and hidden markers have no public position and map to -1.
func (r Recovery) PublicOrdinals() []int {
	entryPubSeq := make([]int, r.entries.Len())
	pubCount := 0
	for i, entry := range r.entries.All() {
		if entry.Turn.InPublicTranscript() {
			entryPubSeq[i] = pubCount
			pubCount++
		} else {
			entryPubSeq[i] = -1
		}
	}
	for i, entry := range r.entries.All() {
		if entry.Turn.OriginalOrdinal != nil {
			orig := int(*entry.Turn.OriginalOrdinal)
			if orig >= 0 && orig < len(entryPubSeq) {
				entryPubSeq[i] = entryPubSeq[orig]
			}
		}
	}

	preRepair := make([]int, 0, r.entries.Len()-r.start)
	for i, entry := range r.entries.From(r.start) {
		if r.keeps(&entry.Turn) {
			preRepair = append(preRepair, entryPubSeq[i])
		}
	}
	if len(preRepair)+len(r.insertions) != len(r.Turns) {
		return nil
	}
	if len(r.insertions) == 0 {
		return preRepair
	}
	ordinals := make([]int, len(r.Turns))
	inserted := 0
	for i := range ordinals {
		if inserted < len(r.insertions) && r.insertions[inserted] == i {
			ordinals[i] = -1
			inserted++
		} else {
			ordinals[i] = preRepair[i-inserted]
		}
	}
	return ordinals
}
