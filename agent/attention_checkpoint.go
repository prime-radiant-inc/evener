package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/fsatomic"
)

const (
	attentionCheckpointVersion = 1
	// attentionCheckpointMinBytes is how much transcript a read must decode
	// before it leaves a checkpoint, so a short transcript costs no extra file
	// and a growing one is not rewritten on every read.
	attentionCheckpointMinBytes = 1 << 20
)

// attentionCheckpoint is what an attention fold needs of a transcript's first
// offset bytes: the header and the few entries the fold acts on, exactly as the
// transcript holds them. Refolding those lines gives the fold of the whole
// prefix, through the same decoder and the same checks.
//
// It is derived data beside the transcript. Any doubt about it, or about the
// transcript still being the one it describes, discards it, and the transcript
// is read from its start.
type attentionCheckpoint struct {
	offset int64
	lines  []byte
	fold   delegateAttentionFold
}

// attentionCheckpointHeader is the file's first line. The transcript lines
// follow it.
type attentionCheckpointHeader struct {
	Version   int       `json:"version"`
	SessionID string    `json:"session_id"`
	Offset    int64     `json:"offset"`
	Size      int64     `json:"size"`
	ModTime   time.Time `json:"mod_time"`
	Tail      []byte    `json:"tail"`
	LinesHash []byte    `json:"lines_hash"`
}

func attentionCheckpointPath(transcriptPath string) string {
	return transcriptPath + schema.SessionAttentionCheckpointSuffix
}

// readCheckpointedAttentionFold is readDelegateAttentionFoldConsuming for a
// transcript that may have a checkpoint: it decodes only what the checkpoint
// does not cover, and leaves a new one when that was a lot.
func readCheckpointedAttentionFold(path, sessionID string) (delegateAttentionFold, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return newDelegateAttentionFold(), 0, nil
		}
		return delegateAttentionFold{}, 0, fmt.Errorf("open delegate attention transcript: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return delegateAttentionFold{}, 0, fmt.Errorf("stat delegate attention transcript: %w", err)
	}
	if !info.Mode().IsRegular() {
		return extendDelegateAttentionFoldFrom(f, 0, newDelegateAttentionFold(), sessionID, nil)
	}
	checkpoint := loadAttentionCheckpoint(path, f, info, sessionID)
	if _, err := f.Seek(checkpoint.offset, io.SeekStart); err != nil {
		return delegateAttentionFold{}, 0, fmt.Errorf("seek delegate attention transcript: %w", err)
	}
	from, lines := checkpoint.offset, checkpoint.lines
	fold, consumed, err := extendDelegateAttentionFoldFrom(f, from, checkpoint.fold, sessionID, func(line []byte) {
		lines = append(append(lines, line...), '\n')
	})
	if err != nil {
		return delegateAttentionFold{}, 0, err
	}
	if consumed-from >= attentionCheckpointMinBytes {
		// Losing a checkpoint costs the next read its time and nothing else.
		_ = saveAttentionCheckpoint(path, f, info, sessionID, consumed, lines)
	}
	return fold, consumed, nil
}

// loadAttentionCheckpoint returns the checkpoint of the open transcript f, or
// the empty one, which covers nothing.
func loadAttentionCheckpoint(path string, f *os.File, info os.FileInfo, sessionID string) attentionCheckpoint {
	empty := attentionCheckpoint{fold: newDelegateAttentionFold()}
	checkpointPath := attentionCheckpointPath(path)
	if own, err := os.Lstat(checkpointPath); err != nil || !own.Mode().IsRegular() {
		return empty
	}
	content, err := os.ReadFile(checkpointPath)
	if err != nil {
		return empty
	}
	first, lines, found := bytes.Cut(content, []byte{'\n'})
	var header attentionCheckpointHeader
	if !found || json.Unmarshal(first, &header) != nil {
		return empty
	}
	hash := sha256.Sum256(lines)
	if header.Version != attentionCheckpointVersion || header.SessionID != sessionID || !bytes.Equal(header.LinesHash, hash[:]) {
		return empty
	}
	if !header.describes(f, info) {
		return empty
	}
	fold, consumed, err := extendDelegateAttentionFoldFrom(bytes.NewReader(lines), 0, newDelegateAttentionFold(), sessionID, nil)
	if err != nil || consumed != int64(len(lines)) {
		return empty
	}
	return attentionCheckpoint{offset: header.Offset, lines: lines, fold: fold}
}

// describes reports whether f is still the transcript the checkpoint was taken
// from, grown only by appends. Transcripts are append-only, so a file of the
// recorded length must not have been written since, and a longer one must still
// hold the recorded bytes where the checkpoint ends.
func (h attentionCheckpointHeader) describes(f *os.File, info os.FileInfo) bool {
	if h.Offset <= 0 || info.Size() < h.Offset || info.Size() < h.Size {
		return false
	}
	if info.Size() == h.Size && !info.ModTime().Equal(h.ModTime) {
		return false
	}
	tail, err := delegateAttentionFoldTail(f, h.Offset)
	return err == nil && bytes.Equal(tail, h.Tail)
}

func saveAttentionCheckpoint(path string, f *os.File, info os.FileInfo, sessionID string, offset int64, lines []byte) error {
	tail, err := delegateAttentionFoldTail(f, offset)
	if err != nil {
		return err
	}
	hash := sha256.Sum256(lines)
	header, err := json.Marshal(attentionCheckpointHeader{
		Version: attentionCheckpointVersion, SessionID: sessionID, Offset: offset,
		Size: info.Size(), ModTime: info.ModTime(), Tail: tail, LinesHash: hash[:],
	})
	if err != nil {
		return err
	}
	checkpointPath := attentionCheckpointPath(path)
	if err := fsatomic.WriteWithoutSync(checkpointPath, append(append(header, '\n'), lines...), 0o600); err != nil {
		return err
	}
	// A session deleted during the read must not get a file back.
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return os.Remove(checkpointPath)
	}
	return nil
}

// bearsAttention reports whether an attention fold acts on turn. The fold
// checks a resolution turn even when it names nothing.
func bearsAttention(turn schema.Turn) bool {
	return turn.AttentionID != "" || turn.AttentionResolution != nil || len(turn.DelegateDeliveryCommits) > 0 ||
		turn.Kind == schema.TurnAttentionResolution
}
