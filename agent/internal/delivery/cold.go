package delivery

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

type AttentionWriterOpener func(string, string) (*transcript.Writer, []transcript.Entry, error)

func (open AttentionWriterOpener) OrDefault() AttentionWriterOpener {
	if open == nil {
		return transcript.OpenWriterForSession
	}
	return open
}

func DelegateTranscriptPathFromRef(stateDir, ref string) (string, string, error) {
	projectID, sessionID, err := transcriptsearch.DecodeRef(ref)
	if err != nil {
		return "", "", err
	}
	if projectID != "" {
		return "", "", fmt.Errorf("delegate transcript ref %q leaves controller state directory", ref)
	}
	return schema.SessionTranscriptPath(stateDir, sessionID), sessionID, nil
}

func AppendColdNotification(path, expectedSessionID, attentionID, content string, now time.Time, open AttentionWriterOpener) (appended bool, err error) {
	return AppendColdAttentionMessage(path, expectedSessionID, attentionID, llm.User(content), now, open)
}

func AppendColdAttentionMessage(path, expectedSessionID, attentionID string, message llm.Message, now time.Time, open AttentionWriterOpener) (appended bool, err error) {
	if expectedSessionID == "" || attentionID == "" {
		return false, errors.New("cold delegate attention identity is incomplete")
	}
	if message.Role != llm.RoleUser || len(message.Content) == 0 {
		return false, errors.New("cold delegate attention message is invalid")
	}
	if open == nil {
		return false, errors.New("cold delegate attention writer opener is nil")
	}
	writer, entries, err := open(path, expectedSessionID)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, writer.Close()) }()
	fold, err := attentionfold.FromEntries(entries)
	if err != nil {
		return false, err
	}
	if _, exists := fold.Content[attentionID]; exists {
		// The notice already in the transcript wins over the regenerated
		// body: an upgraded release can reword the notice replay rebuilds
		// under this same stable attention ID, and restore must fill the gap
		// a lost delivery event left rather than refuse to boot. Genuine
		// same-transcript corruption — two turns under one ID — still fails
		// in attentionfold.FromEntries above.
		if err := writer.EstablishDurability(); err != nil {
			return false, err
		}
		return false, nil
	}
	turn := AttentionTurn(attentionID, message, now)
	// The synced door is the durability owner's door: it records AND syncs,
	// or errors. A read-back would find a retained (recorded but unsynced)
	// line and wrongly call it durable, so this side of delegate attention asks
	// the writer rather than the file. A cold writer has no session, so the
	// entry is a delivery turn of its own.
	if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorSynced, Place: transcript.PlaceDelivery}); err != nil {
		return false, fmt.Errorf("attention %q was not durably appended: %w", attentionID, err)
	}
	verified, err := attentionfold.Read(path, expectedSessionID)
	if err != nil {
		return false, err
	}
	persisted, exists := verified.Content[attentionID]
	if !exists || !reflect.DeepEqual(persisted, message) {
		return false, fmt.Errorf("attention %q was not durably appended", attentionID)
	}
	return true, nil
}

// AttentionTurn is the steering turn an attention message appends
// as: a subagent's report or quiet watchdog, or a stable shell job's
// completion. It carries its attention identity and a fresh stable turn id,
// and no steering kind.
func AttentionTurn(attentionID string, message llm.Message, now time.Time) schema.Turn {
	turn := schema.NewTurn(schema.TurnSteering, message)
	turn.Timestamp = now.UTC()
	turn.AttentionID = attentionID
	turn.StableTurnID = NewQueueEntryID()
	return turn
}

// queueEntrySeq guarantees queue-entry id uniqueness by construction,
// a process-monotonic counter plus a random suffix.
var queueEntrySeq atomic.Uint64

// NewQueueEntryID mints a unique opaque handle for one queued input entry.
func NewQueueEntryID() string {
	seq := queueEntrySeq.Add(1)
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("q_%d_%s", seq, hex.EncodeToString(b[:]))
}
