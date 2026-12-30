package attentionfold

import (
	"context"
	"errors"
	"fmt"
	"os"

	"primeradiant.com/evener/agent/internal/foldcache"
	"primeradiant.com/evener/agent/transcript"
)

// Reader computes a fold and its consumed-through offset on a cache miss.
type Reader func(path, expectedSessionID string) (Fold, int64, error)

// Pending lists the attention a receiver's transcript still owes. A missing
// transcript or one without a complete header has no recorded attention.
func (read Reader) Pending(path, expectedSessionID string) ([]string, error) {
	fold, err := read.Existing(path, expectedSessionID)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, transcript.ErrMissingHeader) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return fold.PendingIDs(), nil
}

// Each entry holds just one child's attention traffic, so the cache budget
// counts distinct transcripts rather than transcript bytes.
const cacheEntries = 512

// memo is one cached fold's payload. The session id rides
// in the payload because foldcache keys by path alone: a transcript path reused
// across sessions must never serve another session's fold, so
// Existing checks it after a hit.
type memo struct {
	sessionID string
	fold      Fold
}

// The cache keeps status sweeps from decoding every eligible delegate child's
// transcript on each thread read.
var cache = foldcache.New[memo](cacheEntries)

// extend ignores the cache's offset and prior fold. A changed transcript
// resumes from its checkpoint when it has one. foldcache.Get detaches the
// read from caller cancellation.
func (read Reader) extend(expectedSessionID string) foldcache.Extend[memo] {
	return func(_ context.Context, path string, _ int64, _ memo) (memo, int64, bool, error) {
		// toOffset is the byte count the reader itself consumed, through the
		// last complete line — never a size stat'd against the file from the
		// outside. A stat can only bound the fold from beyond the reader: an
		// append racing the read moves EOF forward underneath it and a repair
		// truncation moves it back, and no stat before or after can say which
		// bytes the fold actually saw. The consumed count is exact by
		// construction (see readConsuming): it excludes
		// the drained unterminated tail and includes only bytes read, so the
		// recorded offset can never claim content the fold did not fold. The
		// append race would otherwise serve a turn-less fold as an
		// unchanged-transcript hit indefinitely
		// (TestReadExistingDelegateAttentionFoldRacingAppendStaysVisible),
		// and the repair race would probe past the truncated file and fail
		// the read
		// (TestReadExistingDelegateAttentionFoldRepairRacingTheFoldSucceeds).
		fold, consumed, err := read(path, expectedSessionID)
		if err != nil {
			return memo{}, 0, false, err
		}
		// Read is missing-as-empty for historical
		// callers; this boundary is strict, including a removal racing the
		// fold, so a transcript that vanished between the size stat above and
		// the fold's open errors here instead of serving (and caching) an
		// empty fold. The bypass in Existing carries the
		// same check for the sessions it serves directly.
		if _, err := os.Stat(path); err != nil {
			return memo{}, 0, false, fmt.Errorf("stat delegate attention transcript after read: %w", err)
		}
		return memo{sessionID: expectedSessionID, fold: fold}, consumed, false, nil
	}
}

// Existing requires a transcript for the expected session. An unchanged
// regular file can share its cached, read-only fold across callers.
func (read Reader) Existing(path, expectedSessionID string) (Fold, error) {
	// The pre-stat is this boundary's strict shape: a transcript missing here
	// is an error, where Read keeps missing-as-empty for
	// its historical callers, and foldcache reports a missing path as an
	// ordinary absent result rather than an error.
	info, err := os.Stat(path)
	if err != nil {
		return Fold{}, fmt.Errorf("stat delegate attention transcript: %w", err)
	}
	if !info.Mode().IsRegular() {
		// Only a regular file can be recognized as unchanged; anything else is
		// folded as a stream every time.
		fold, _, err := read(path, expectedSessionID)
		return fold, err
	}
	// A cache hit skips the post-read stat: the same bytes have already
	// been folded in this process. A retirement flush changes the identity,
	// so flushed-but-unread bytes still recompute.
	result, err := cache.Get(context.Background(), path, read.extend(expectedSessionID))
	if err != nil {
		return Fold{}, err
	}
	// The memo is keyed to the expected session id as well as the path: a hit
	// computed for a different session (a transcript path reused across
	// sessions) or an absent result (the transcript removed between the
	// pre-stat and the cache's stat) must not serve the cached fold. Both
	// bypass the cache: read, fold, and post-read stat exactly like the
	// uncached path, leaving the memo untouched.
	if result.Value.sessionID != expectedSessionID {
		fold, _, err := read(path, expectedSessionID)
		if err != nil {
			return Fold{}, err
		}
		// Read retains missing-as-empty semantics for historical
		// callers. This projection boundary is strict, including a removal racing the
		// fold above.
		if _, err := os.Stat(path); err != nil {
			return Fold{}, fmt.Errorf("stat delegate attention transcript after read: %w", err)
		}
		return fold, nil
	}
	return result.Value.fold, nil
}
