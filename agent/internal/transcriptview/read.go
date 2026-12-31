// Package transcriptview reads and renders stored transcripts without a live session.
package transcriptview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/transcript"
)

// OpenTranscriptFile opens a transcript beneath root without following
// symlinks. It is a variable so callers and tests can substitute the open.
var OpenTranscriptFile = func(path, root string) (io.ReadCloser, error) {
	// When root is provided, OpenRegularBeneathRoot walks every intermediate
	// component relative to root via openat(O_NOFOLLOW), refusing symlinks at
	// any level — not just the leaf. This closes the intermediate-component
	// TOCTOU window that OpenRegularNoFollow alone leaves open: filecheck.SymlinkErrorDeep
	// pre-checks each component with Lstat, but a directory swapped for a
	// symlink between the pre-walk and the open is refused (ELOOP from openat)
	// rather than followed. When root is empty (test-only path), the open
	// falls back to OpenRegularNoFollow, which protects only the leaf.
	if root != "" {
		return transcript.OpenHistoryFile(execenv.OpenRegularBeneathRoot(path, root))
	}
	return transcript.OpenHistoryFile(execenv.OpenRegularNoFollow(path))
}

// OpenTranscriptFileAt is OpenTranscriptFile positioned at offset.
func OpenTranscriptFileAt(path, root string, offset int64) (io.ReadCloser, error) {
	f, err := OpenTranscriptFile(path, root)
	if err != nil {
		return nil, fmt.Errorf("open transcript: %w", err)
	}
	if offset > 0 {
		// The confined open hands back a regular file, so the read starts at
		// offset instead of streaming and discarding everything before it. A
		// seam-held reader that cannot seek still lands there.
		if seeker, ok := f.(io.Seeker); ok {
			_, err = seeker.Seek(offset, io.SeekStart)
		} else {
			_, err = io.CopyN(io.Discard, f, offset)
		}
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("seek to transcript entry at %d: %w", offset, err)
		}
	}
	return f, nil
}

// ReadTranscriptEntryAt decodes the single entry line occupying
// [offset, offset+length) in a transcript file. A recorded line is immutable,
// so this is the one read a stubbed turn needs to restore its payloads.
func ReadTranscriptEntryAt(ctx context.Context, path, root string, offset, length int64) (transcript.Entry, error) {
	if err := ctx.Err(); err != nil {
		return transcript.Entry{}, err
	}
	if offset < 0 || length <= 0 {
		return transcript.Entry{}, fmt.Errorf("read transcript entry: invalid range offset=%d length=%d", offset, length)
	}
	f, err := OpenTranscriptFileAt(path, root, offset)
	if err != nil {
		return transcript.Entry{}, err
	}
	defer func() { _ = f.Close() }()
	line := make([]byte, length)
	if _, err := io.ReadFull(f, line); err != nil {
		return transcript.Entry{}, fmt.Errorf("read transcript entry at %d: %w", offset, err)
	}
	return transcript.DecodeEntry(bytes.TrimSpace(line))
}

// ReadTranscript reads a semantic transcript-v2 JSONL file. Only an incomplete
// final line is skipped; corrupt complete lines and unsupported record kinds
// reject the whole file.
func ReadTranscript(ctx context.Context, path, root string) (transcript.Header, []transcript.Entry, int, error) {
	data, err := ReadTranscriptFull(ctx, path, root)
	return data.Header, data.Entries, data.Skipped, err
}

// Data holds all parsed content from a transcript JSONL file.
type Data struct {
	Header     transcript.Header
	Entries    []transcript.Entry
	EntryLines [][]byte
	Skipped    int
}

var (
	// ErrStrictChildTranscriptCorrupt marks a corrupt strict child transcript.
	ErrStrictChildTranscriptCorrupt = errors.New("corrupt_child_transcript")
	// ErrStrictChildTranscriptSessionMismatch marks a header session mismatch.
	ErrStrictChildTranscriptSessionMismatch = errors.New("transcript_session_mismatch")
)

// ReadTranscriptFull reads the full semantic transcript-v2 file.
func ReadTranscriptFull(ctx context.Context, path, root string) (Data, error) {
	return readSemanticTranscript(ctx, path, root, transcript.DefaultMaxLineBytes, true, false, nil)
}

func readTranscriptFullWithEntryLines(ctx context.Context, path, root string) (Data, error) {
	return readSemanticTranscript(ctx, path, root, transcript.DefaultMaxLineBytes, true, true, nil)
}

func ReadStrictChildTranscript(path, root, expectedSessionID string, maxLineBytes int) (Data, error) {
	return readStrictChildTranscriptWithOptions(path, root, expectedSessionID, true, maxLineBytes)
}

// ValidateStrictChildTranscript checks the strict child transcript header.
func ValidateStrictChildTranscript(path, root, expectedSessionID string, maxLineBytes int) (transcript.Header, error) {
	data, err := readStrictChildTranscriptWithOptions(path, root, expectedSessionID, false, maxLineBytes)
	return data.Header, err
}

func readStrictChildTranscriptWithOptions(path, root, expectedSessionID string, retainLines bool, maxLineBytes int) (Data, error) {
	data, err := readSemanticTranscript(context.Background(), path, root, maxLineBytes, retainLines, false, ErrStrictChildTranscriptCorrupt)
	if err != nil {
		return Data{}, err
	}
	if data.Header.SessionID != expectedSessionID {
		return Data{}, fmt.Errorf("%w: header session %q does not match %q", ErrStrictChildTranscriptSessionMismatch, data.Header.SessionID, expectedSessionID)
	}
	return data, nil
}

// ScanTranscript streams a semantic transcript-v2 JSONL file one entry at a
// time without retaining all entries in memory. It enforces the same
// confinement, format, corrupt-line, and torn-tail rules as ReadTranscript.
// visit receives each entry's 0-based entry ordinal (header excluded).
func ScanTranscript(ctx context.Context, path, root string, visit func(ordinal uint64, entry transcript.Entry) error) (transcript.Header, int, error) {
	var wrapped func(line []byte, entry transcript.Entry) error
	if visit != nil {
		var ordinal uint64
		wrapped = func(_ []byte, entry transcript.Entry) error {
			err := visit(ordinal, entry)
			ordinal++
			return err
		}
	}
	data, err := scanSemanticTranscript(ctx, path, root, transcript.DefaultMaxLineBytes, nil, wrapped)
	return data.Header, data.Skipped, err
}

func readSemanticTranscript(ctx context.Context, path string, root string, maxLineBytes int, retainEntries, retainEntryLines bool, corruptSentinel error) (Data, error) {
	var entries []transcript.Entry
	var entryLines [][]byte
	data, err := scanSemanticTranscript(ctx, path, root, maxLineBytes, corruptSentinel, func(line []byte, entry transcript.Entry) error {
		if retainEntries {
			entries = append(entries, entry)
		}
		if retainEntryLines {
			entryLines = append(entryLines, line)
		}
		return nil
	})
	if err != nil {
		return Data{}, err
	}
	data.Entries = entries
	data.EntryLines = entryLines
	return data, nil
}

func scanSemanticTranscript(ctx context.Context, path string, root string, maxLineBytes int, corruptSentinel error, visit func(line []byte, entry transcript.Entry) error) (Data, error) {
	f, err := OpenTranscriptFile(path, root)
	if err != nil {
		// The storage probe rejects missing or malformed prefixes. A valid
		// JSON header with an unsupported version reaches Scan below.
		if errors.Is(err, transcript.ErrUnsupportedFormat) || errors.Is(err, transcript.ErrArchiveRead) {
			return Data{}, wrapTranscriptCorrupt(corruptSentinel, err)
		}
		return Data{}, fmt.Errorf("open transcript: %w", err)
	}
	defer func() { _ = f.Close() }()

	var data Data
	result, err := transcript.Scan(ctx, f, maxLineBytes, visit)
	if err != nil {
		// A file in another format is not corrupt: callers tell the two apart.
		// A file with no header at all is corrupt.
		if errors.Is(err, transcript.ErrUnsupportedFormat) && !errors.Is(err, transcript.ErrMissingHeader) {
			return Data{}, err
		}
		return Data{}, wrapTranscriptCorrupt(corruptSentinel, err)
	}
	data.Header = result.Header
	if result.TornTail {
		data.Skipped++
	}
	return data, nil
}

func wrapTranscriptCorrupt(sentinel error, err error) error {
	if sentinel != nil {
		return fmt.Errorf("%w: %w", sentinel, err)
	}
	return err
}
