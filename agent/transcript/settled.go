package transcript

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
)

// A compaction is recorded by one write (Writer.RecordCommit): its markers, the
// copies of the entries it keeps, and its steering. A resume anchors on the
// marker and drops every entry before it, so a marker without all its copies
// loses the entries they copy. A write the process or the machine died in can
// leave the first part of the commit in the file, ending in a torn line. Such a
// commit is no commit: every reader leaves its lines out, and a resume takes
// them out of the file before anything is appended behind them.

// SettledLength is the length of the recorded part of the first size bytes of
// the transcript r: its complete lines, without those of a compaction commit
// that a torn final line cut short.
func SettledLength(r io.ReaderAt, size int64) (int64, error) {
	settled, _, err := readSettledEnd(r, size)
	return settled, err
}

// SettledReader returns r, a whole transcript from its start, without the
// lines of a compaction commit that a torn final line cut short. The torn line
// itself stays, for the caller to report. An r that cannot be read from its end
// is returned as it is.
func SettledReader(r io.Reader) io.Reader {
	f, ok := r.(interface {
		io.ReaderAt
		io.Seeker
	})
	if !ok {
		return r
	}
	if at, err := f.Seek(0, io.SeekCurrent); err != nil || at != 0 {
		return r
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return r
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return r
	}
	settled, torn, err := readSettledEnd(f, size)
	if err != nil || settled == torn {
		return r // a failed read fails the caller's own read too
	}
	return io.MultiReader(io.NewSectionReader(f, 0, settled), io.NewSectionReader(f, torn, size-torn))
}

// readSettledEnd reads back from the end of the first size bytes of r, and no
// further than the last compaction commit's first line. settled is the end of
// the last record. torn is where the torn final line starts, or size. Between
// the two are the complete lines of a commit that was cut short.
func readSettledEnd(r io.ReaderAt, size int64) (settled, torn int64, err error) {
	torn, err = lineStart(r, size)
	if err != nil || torn == size {
		return torn, torn, err
	}
	settled = torn
	marker := int64(-1)
	for at := torn; at > 0; {
		start, err := lineStart(r, at-1)
		if err != nil {
			return 0, 0, err
		}
		line := make([]byte, at-start)
		if _, err := r.ReadAt(line, start); err != nil {
			return 0, 0, fmt.Errorf("read transcript line at %d: %w", start, err)
		}
		at = start
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		entry, ok := decodeCommitLine(line)
		if !ok {
			break
		}
		if marker >= 0 {
			// A commit always follows the entries it compacts. A marker with
			// none before it is all the file has of them.
			settled = marker
		}
		if entry.Turn.Kind.IsCompaction() {
			marker = start
		} else if marker >= 0 || !entry.followsMarker() {
			break
		}
	}
	return settled, torn, nil
}

// commitLine is what tells a compaction commit's own lines from others.
type commitLine struct {
	Kind string `json:"kind"`
	Turn struct {
		Kind            schema.TurnKind `json:"kind"`
		OriginalOrdinal *uint64         `json:"original_ordinal"`
		SteeringKind    string          `json:"steering_kind"`
	} `json:"turn"`
}

func decodeCommitLine(line []byte) (entry commitLine, ok bool) {
	err := json.Unmarshal(line, &entry)
	return entry, err == nil && entry.Kind == "entry"
}

// followsMarker reports whether a commit writes such a line behind its markers:
// a copy of an earlier entry, or the steering only a compaction writes.
func (l commitLine) followsMarker() bool {
	if l.Turn.OriginalOrdinal != nil {
		return true
	}
	if l.Turn.Kind != schema.TurnSteering {
		return false
	}
	switch l.Turn.SteeringKind {
	case events.SteeringKindPrecompactHook, events.SteeringKindNoteHandoff, events.SteeringKindGoalObjective:
		return true
	default:
		return false
	}
}

// lineStart is where the line that holds the byte before end starts, or end
// itself when that byte ends a line.
func lineStart(r io.ReaderAt, end int64) (int64, error) {
	for chunk := int64(4 << 10); end > 0; chunk *= 2 {
		buf := make([]byte, min(chunk, end))
		if _, err := r.ReadAt(buf, end-int64(len(buf))); err != nil {
			return 0, fmt.Errorf("read transcript before %d: %w", end, err)
		}
		if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
			return end - int64(len(buf)) + int64(i) + 1, nil
		}
		end -= int64(len(buf))
	}
	return 0, nil
}
