package attentionfold

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"primeradiant.com/evener/agent/transcript"
)

// Read folds a transcript that may never have been written:
// a missing file is an empty fold, and so is one without a complete header line,
// which a daemon leaves when it dies between creating the file and its first
// record.
func Read(path, expectedSessionID string) (Fold, error) {
	fold, _, err := readConsuming(path, expectedSessionID)
	if errors.Is(err, transcript.ErrMissingHeader) {
		return New(), nil
	}
	return fold, err
}

// readConsuming is Read reporting the
// byte offset through the last complete line the reader consumed. That count
// is the foldcache Extend contract's consumed-through offset: it excludes the
// unterminated trailing line ReadLine drains and discards, and it counts only
// bytes the reader actually saw, so an append or a repair truncation moving
// EOF mid-read is reflected exactly. A missing transcript reports the empty
// fold at offset 0, the same missing-as-empty semantics as
// Read.
func readConsuming(path, expectedSessionID string) (Fold, int64, error) {
	f, err := transcript.OpenHistory(path)
	if err != nil {
		if os.IsNotExist(err) {
			return New(), 0, nil
		}
		return Fold{}, 0, fmt.Errorf("open delegate attention transcript: %w", err)
	}
	defer func() { _ = f.Close() }()
	return extendFrom(f, 0, New(), expectedSessionID, nil)
}

// extendFrom folds the complete lines r yields onto
// prior, where r is positioned at byte offset from of the transcript. From
// byte zero it reads and checks the header first; from anywhere else the
// header was checked by the read that produced prior. It reports the offset
// through the last complete line, the contract readConsuming
// documents. keep, when set, is shown the header line and every line the fold
// acts on.
func extendFrom(r io.Reader, from int64, prior Fold, expectedSessionID string, keep func(line []byte)) (Fold, int64, error) {
	reader := bufio.NewReaderSize(r, 64*1024)
	headerRead := from > 0
	consumed := from
	fold := prior
	extended := false
	for {
		line, complete, read, readErr := transcript.ReadLine(reader, transcript.DefaultMaxLineBytes)
		if readErr != nil {
			return Fold{}, 0, readErr
		}
		if !complete {
			// The drained unterminated tail is not consumed: a torn line that
			// completes later grows the file, and the next read refolds.
			break
		}
		consumed += read
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if !headerRead {
			header, err := transcript.DecodeHeader(line)
			if err != nil {
				return Fold{}, 0, err
			}
			if header.SessionID != expectedSessionID {
				return Fold{}, 0, fmt.Errorf("delegate attention transcript session %q, want %q", header.SessionID, expectedSessionID)
			}
			headerRead = true
			if keep != nil {
				keep(line)
			}
			continue
		}
		entry, err := transcript.DecodeEntry(line)
		if err != nil {
			return Fold{}, 0, err
		}
		// Folded as it is read, so the read holds one entry at a time however
		// long the transcript is.
		if !extended {
			fold, extended = prior.clone(), true
		}
		if err := fold.apply(entry.Turn); err != nil {
			return Fold{}, 0, err
		}
		if keep != nil && bearsAttention(entry.Turn) {
			keep(line)
		}
	}
	if !headerRead {
		return Fold{}, 0, fmt.Errorf("delegate attention transcript: %w", transcript.ErrMissingHeader)
	}
	return fold, consumed, nil
}
