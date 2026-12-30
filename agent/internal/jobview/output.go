package jobview

import (
	"fmt"
	"os"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/runetrim"
)

// A finished job's log must agree with its record. A longer physical file
// contains an append outside the store, beyond the bytes it checksummed.
func checkOutputTotalForRecord(rec *jobstore.JobRecord, fileBytes, total int64) error {
	if rec == nil || !rec.Status.IsTerminal() {
		return nil
	}
	if rec.OutputBytes != total {
		return fmt.Errorf("jobstore: output metadata total %d does not match job record total %d", total, rec.OutputBytes)
	}
	if fileBytes > total {
		return fmt.Errorf("jobstore: output file holds %d bytes but its record vouches for %d", fileBytes, total)
	}
	return nil
}

// ReadClosedOutput reads a head or tail window and its metadata from one
// opened file. A terminal record also pins the expected lifetime total.
func ReadClosedOutput(path string, rec *jobstore.JobRecord, maxBytes int, fromHead bool) (jobstore.OutputSnapshot, error) {
	snapshot, err := readOpenedJobOutput(path, func(f *os.File) (jobstore.OutputSnapshot, error) {
		return jobstore.ReadOutputSnapshotFromFile(path, f, maxBytes, fromHead)
	})
	if err != nil {
		return jobstore.OutputSnapshot{}, err
	}
	if err := checkOutputTotalForRecord(rec, snapshot.FileBytes, snapshot.TotalBytes); err != nil {
		return jobstore.OutputSnapshot{}, err
	}
	return snapshot, nil
}

// ReadOutputWindow reads a raw forward window at a lifetime byte offset.
func ReadOutputWindow(path string, offset int64, maxBytes int) (jobstore.OutputWindowSnapshot, error) {
	return readOpenedJobOutput(path, func(f *os.File) (jobstore.OutputWindowSnapshot, error) {
		return jobstore.ReadOutputWindowSnapshotFromFile(path, f, offset, maxBytes)
	})
}

// OutputExcerpt holds the visible output in Head when it fits inline, or
// the two edges of a longer log. Byte counts include pruned output.
type OutputExcerpt struct {
	Head          string
	Tail          string
	TotalBytes    int64
	RetainedStart int64
	Truncated     bool
}

// ReadClosedExcerpt validates each edge against the same record.
func ReadClosedExcerpt(path string, rec *jobstore.JobRecord, inlineMaxBytes, headBytes, tailBytes int) (OutputExcerpt, error) {
	readEdge := func(maxBytes int, fromHead bool) (jobstore.OutputSnapshot, error) {
		return ReadClosedOutput(path, rec, maxBytes, fromHead)
	}
	return readOutputExcerpt(readEdge, inlineMaxBytes, headBytes, tailBytes)
}

// ReadLiveExcerpt takes each edge from the running job's output store.
func ReadLiveExcerpt(output *jobstore.OutputStore, inlineMaxBytes, headBytes, tailBytes int) (OutputExcerpt, error) {
	readEdge := func(maxBytes int, fromHead bool) (jobstore.OutputSnapshot, error) {
		read := output.Tail
		if fromHead {
			read = output.Head
		}
		content, total, truncated, err := read(maxBytes)
		if err != nil {
			return jobstore.OutputSnapshot{}, err
		}
		return jobstore.OutputSnapshot{Content: content, TotalBytes: total, RetainedStart: output.RetainedStart(), Truncated: truncated}, nil
	}
	return readOutputExcerpt(readEdge, inlineMaxBytes, headBytes, tailBytes)
}

func readOutputExcerpt(readEdge func(int, bool) (jobstore.OutputSnapshot, error), inlineMaxBytes, headBytes, tailBytes int) (OutputExcerpt, error) {
	tail, err := readEdge(inlineMaxBytes, false)
	if err != nil {
		return OutputExcerpt{}, err
	}
	if tail.TotalBytes-tail.RetainedStart <= int64(inlineMaxBytes) {
		return OutputExcerpt{Head: string(tail.Content), TotalBytes: tail.TotalBytes, RetainedStart: tail.RetainedStart, Truncated: tail.Truncated}, nil
	}
	head, err := readEdge(headBytes, true)
	if err != nil {
		return OutputExcerpt{}, err
	}
	switch {
	case tailBytes == 0:
		tail.Content = nil
	case tailBytes > 0 && tailBytes <= inlineMaxBytes && len(tail.Content) >= tailBytes:
		tail.Content = runetrim.TrimLeadingPartial(tail.Content[len(tail.Content)-tailBytes:])
	default:
		tail, err = readEdge(tailBytes, false)
		if err != nil {
			return OutputExcerpt{}, err
		}
	}
	return OutputExcerpt{
		Head:          string(head.Content),
		Tail:          string(tail.Content),
		TotalBytes:    max(head.TotalBytes, tail.TotalBytes),
		RetainedStart: tail.RetainedStart,
		Truncated:     true,
	}, nil
}
