package appwire

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
)

// QuestionObservationEntryID is the stable observation entry identity for the
// pending question the thread reports. A live status notification carries no
// question identity of its own, so the server stamps the same identity on the
// status frame that the watcher derives from a snapshot; both call this
// function so the same pending question deduplicates across live and snapshot
// observations. When the thread reports its pending-ask state, its revision is
// the native identity: it moves with every pending-set change and stays
// stable across an active-to-settled transition. Snapshots without that state
// retain the question's prior snapshot identity.
func QuestionObservationEntryID(evener EvenerThread) string {
	pending := evener.PendingQuestion
	if state := evener.PendingAsk; state != nil {
		return "question:revision:" + strconv.FormatUint(state.Revision, 10)
	}
	turnID := evener.ActiveTurnID
	if turnID == "" && pending != nil {
		turnID = pending.TurnID
	}
	entryID := "question:" + turnID
	if pending != nil {
		identity := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d", pending.Question, pending.Count)))
		entryID += ":" + hex.EncodeToString(identity[:])
	}
	return entryID
}
