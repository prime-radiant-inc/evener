package attentionfold

import (
	"errors"
	"fmt"
	"os"

	"primeradiant.com/evener/agent/internal/foldcache"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/apptranscript"
)

// Reader computes a fold and its consumed-through offset on a cache miss.
type Reader func(history transcript.History, path, expectedSessionID string) (Fold, int64, error)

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

var cache = foldcache.New[Fold](cacheEntries)

// Existing requires a pinned transcript for the expected session.
func (read Reader) Existing(path, expectedSessionID string) (Fold, error) {
	f, err := transcript.OpenHistory(path)
	if err != nil {
		return Fold{}, fmt.Errorf("open delegate attention transcript: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return Fold{}, fmt.Errorf("stat delegate attention transcript: %w", err)
	}
	identity, change := apptranscript.HistoryIdentity(info), apptranscript.FileChangeIdentity(info)
	var generation string
	if info.Mode().IsRegular() && identity != "" && change != "" {
		generation = fmt.Sprintf("%q:%s:%s:%d", expectedSessionID, identity, change, info.ModTime().UnixNano())
	}
	return cache.GetPinned(path, generation, f, info.Size(), func() (Fold, int64, error) {
		fold, consumed, err := read(f, path, expectedSessionID)
		if err != nil {
			return Fold{}, 0, err
		}
		// A removed history stays readable through its descriptor. This
		// projection requires the path to still exist after a fresh fold.
		if _, err := os.Stat(path); err != nil {
			return Fold{}, 0, fmt.Errorf("stat delegate attention transcript after read: %w", err)
		}
		return fold, consumed, nil
	})
}
