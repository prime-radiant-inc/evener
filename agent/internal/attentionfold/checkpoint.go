package attentionfold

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
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/internal/apptranscript"
)

const (
	attentionCheckpointVersion = 2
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
	fold   Fold
}

// attentionCheckpointHeader is the file's first line. The transcript lines
// follow it.
type attentionCheckpointHeader struct {
	Version   int       `json:"version"`
	Identity  string    `json:"identity"`
	Change    string    `json:"change"`
	Offset    int64     `json:"offset"`
	Size      int64     `json:"size"`
	ModTime   time.Time `json:"mod_time"`
	Tail      []byte    `json:"tail"`
	LinesHash []byte    `json:"lines_hash"`
}

func attentionCheckpointPath(transcriptPath string) string {
	return transcriptPath + schema.SessionAttentionCheckpointSuffix
}

// ReadCheckpointed decodes the suffix of the pinned transcript not covered by
// its checkpoint, replacing the checkpoint after a long read.
func ReadCheckpointed(f transcript.History, path, sessionID string) (Fold, int64, error) {
	info, err := f.Stat()
	if err != nil {
		return Fold{}, 0, fmt.Errorf("stat delegate attention transcript: %w", err)
	}
	if !info.Mode().IsRegular() {
		return extendFrom(f, 0, New(), sessionID, nil)
	}
	checkpoint := loadAttentionCheckpoint(path, f, info, sessionID)
	if _, err := f.Seek(checkpoint.offset, io.SeekStart); err != nil {
		return Fold{}, 0, fmt.Errorf("seek delegate attention transcript: %w", err)
	}
	from, lines := checkpoint.offset, checkpoint.lines
	fold, consumed, err := extendFrom(f, from, checkpoint.fold, sessionID, func(line []byte) {
		lines = append(append(lines, line...), '\n')
	})
	if err != nil {
		return Fold{}, 0, err
	}
	if consumed-from >= attentionCheckpointMinBytes {
		// Losing a checkpoint costs the next read its time and nothing else.
		_ = saveAttentionCheckpoint(path, f, info, consumed, lines)
	}
	return fold, consumed, nil
}

// loadAttentionCheckpoint returns the checkpoint of the open transcript f, or
// the empty one, which covers nothing.
func loadAttentionCheckpoint(path string, f io.ReaderAt, info os.FileInfo, sessionID string) attentionCheckpoint {
	empty := attentionCheckpoint{fold: New()}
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
	if header.Version != attentionCheckpointVersion || !bytes.Equal(header.LinesHash, hash[:]) {
		return empty
	}
	if !header.describes(f, info) {
		return empty
	}
	fold, consumed, err := extendFrom(bytes.NewReader(lines), 0, New(), sessionID, nil)
	if err != nil || consumed != int64(len(lines)) {
		return empty
	}
	return attentionCheckpoint{offset: header.Offset, lines: lines, fold: fold}
}

// describes reports whether f is still the transcript the checkpoint was taken
// from, grown only by appends. Transcripts are append-only, so a file of the
// recorded length must not have been written since, and a longer one must still
// hold the recorded bytes where the checkpoint ends.
func (h attentionCheckpointHeader) describes(f io.ReaderAt, info os.FileInfo) bool {
	if h.Offset <= 0 || info.Size() < h.Offset || info.Size() < h.Size {
		return false
	}
	if h.Identity == "" || h.Identity != apptranscript.HistoryIdentity(info) {
		return false
	}
	if info.Size() == h.Size && (!info.ModTime().Equal(h.ModTime) || h.Change == "" || h.Change != apptranscript.FileChangeIdentity(info)) {
		return false
	}
	tail, err := readTail(f, h.Offset)
	return err == nil && bytes.Equal(tail, h.Tail)
}

func saveAttentionCheckpoint(path string, f io.ReaderAt, info os.FileInfo, offset int64, lines []byte) error {
	tail, err := readTail(f, offset)
	if err != nil {
		return err
	}
	hash := sha256.Sum256(lines)
	identity, change := apptranscript.FileIdentity(info), apptranscript.FileChangeIdentity(info)
	header, err := json.Marshal(attentionCheckpointHeader{
		Version: attentionCheckpointVersion, Offset: offset,
		Identity: apptranscript.HistoryIdentity(info), Change: change,
		Size: info.Size(), ModTime: info.ModTime(), Tail: tail, LinesHash: hash[:],
	})
	if err != nil {
		return err
	}
	checkpointPath := attentionCheckpointPath(path)
	data := append(append(header, '\n'), lines...)
	current, err := os.Lstat(path)
	if err != nil || identity == "" || identity != apptranscript.FileIdentity(current) || change == "" || change != apptranscript.FileChangeIdentity(current) {
		return err
	}
	if err := fsatomic.WriteWithoutSync(checkpointPath, data, 0o600); err != nil {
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
