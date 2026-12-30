package attentionfold

import (
	"fmt"
	"io"
	"os"

	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/apptranscript"
)

// tailBytes is how much of the folded prefix, ending at
// the cursor's offset, a resumed read re-reads and compares. One page costs
// the same read as a few bytes and covers the whole of most trailing records.
const tailBytes = 4096

// Cursor keeps a resident Session's attention fold of its
// own transcript, so the check-append-verify reads of every delivery and
// resolution decode only what was appended since the last read instead of the
// whole transcript (a long root's runs to ~100MB, and it is read about five
// times per delegate report). The zero value is an empty cursor, and the
// Session's attentionMu guards it.
//
// Every read still reads the file: a resumed read decodes the bytes past the
// offset, so the verify after an append sees the appended record on disk
// exactly as a full read would. What a resumed read trusts is the prefix, and
// it trusts it only while the file is provably the one that was folded, grown
// by appends: the same session, the same file (device and inode, so a
// replacement renamed over the path refolds), at least as long as the offset
// (a truncation refolds), and the recorded trailing bytes still at the offset
// (a truncation that regrew past it refolds). Any other outcome, and any
// error, folds from byte zero.
//
// Those checks cover every change the transcript's writers make. The resident
// writer appends, and rolls back only its own failed append, all under
// attentionMu — which every read here also holds, so a read never sees a record
// that is later taken back. A cold writer appends, and on open trims an
// unterminated tail, which a fold never consumes. An unchanged size additionally
// requires an unchanged modification time and change identity.
//
// The resident cursor must survive shared cache eviction during hub sweeps.
type Cursor struct {
	sessionID string
	file      os.FileInfo
	offset    int64
	tail      []byte
	fold      Fold
}

// Read returns the fold of the transcript at path, with the full reader's
// decisions: the same fold, the same errors, and the empty fold for a missing
// file. The cursor is left empty unless this read succeeds on a regular file.
// The returned fold is the one the next read resumes from, so callers must not
// change it.
func (c *Cursor) Read(path, sessionID string) (Fold, error) {
	previous := *c
	*c = Cursor{}
	f, err := transcript.OpenHistory(path)
	if err != nil {
		if os.IsNotExist(err) {
			return New(), nil
		}
		return Fold{}, fmt.Errorf("open delegate attention transcript: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return Fold{}, fmt.Errorf("stat delegate attention transcript: %w", err)
	}
	if !info.Mode().IsRegular() {
		// Only a regular file has offsets to resume from; anything else is
		// folded as a stream, from its start, every time.
		fold, _, err := extendFrom(f, 0, New(), sessionID, nil)
		return fold, err
	}
	from, prior := int64(0), New()
	if previous.resumes(f, info, sessionID) {
		from, prior = previous.offset, previous.fold
		if _, err := f.Seek(from, io.SeekStart); err != nil {
			return Fold{}, fmt.Errorf("seek delegate attention transcript: %w", err)
		}
	}
	fold, consumed, err := extendFrom(f, from, prior, sessionID, nil)
	if err != nil {
		return Fold{}, err
	}
	tail, err := readTail(f, consumed)
	if err != nil {
		return Fold{}, err
	}
	*c = Cursor{sessionID: sessionID, file: info, offset: consumed, tail: tail, fold: fold}
	return fold, nil
}

// NewCursor returns a cursor over the transcript at path
// whose first offset bytes fold to fold. A transcript that cannot be read back
// gets the empty cursor, whose next read folds from the start. The cursor holds
// its own copy of the fold, without the ranges restore attached to its turns,
// so it answers exactly as a read of the file would.
func NewCursor(path, sessionID string, offset int64, fold Fold) Cursor {
	f, err := transcript.OpenHistory(path)
	if err != nil {
		return Cursor{}
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return Cursor{}
	}
	tail, err := readTail(f, offset)
	if err != nil {
		return Cursor{}
	}
	fold = fold.clone()
	for id, turn := range fold.Turns {
		turn.Stored = nil
		fold.Turns[id] = turn
	}
	return Cursor{sessionID: sessionID, file: info, offset: offset, tail: tail, fold: fold}
}

// readTail reads the bytes before offset that a resumed read
// compares.
func readTail(f io.ReaderAt, offset int64) ([]byte, error) {
	tail := make([]byte, min(offset, tailBytes))
	if _, err := f.ReadAt(tail, offset-int64(len(tail))); err != nil {
		return nil, fmt.Errorf("read delegate attention transcript tail: %w", err)
	}
	return tail, nil
}

// resumes reports whether f is the file c folded, grown only by appends since.
func (c Cursor) resumes(f io.ReaderAt, info os.FileInfo, sessionID string) bool {
	if c.file == nil || c.sessionID != sessionID {
		return false
	}
	prefix := attentionCheckpointHeader{
		Identity: apptranscript.FileIdentity(c.file), Change: apptranscript.FileChangeIdentity(c.file),
		Size: c.file.Size(), ModTime: c.file.ModTime(), Offset: c.offset, Tail: c.tail,
	}
	return prefix.describes(f, info)
}
