package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"syscall"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
)

type transcriptKey struct {
	Project string `json:"project"`
	ID      string `json:"id"`
}

func compareTranscriptKeys(a, b transcriptKey) int {
	return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.ID, b.ID))
}

// One worker owns the pass. Catalog churn never restarts an unfinished pass.
type transcriptPass struct {
	keys       []transcriptKey
	generation uint64
	next       int // Only successful checkpoints advance the pass.
}

type transcriptBatch struct {
	preparing bool
	inspected int
	attempted int
	archived  int
	wrapped   bool
}

func transcriptStoragePressure(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) ||
		errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EROFS)
}

func (p *transcriptPass) start(past *hubcore.PastIndex, cursorPath string) {
	first := p.keys == nil
	entries, gen := past.Installed()
	if first || gen != p.generation {
		keys := make([]transcriptKey, len(entries))
		for i, entry := range entries {
			keys[i] = transcriptKey{entry.StateDir, entry.Row().ID}
		}
		slices.SortFunc(keys, compareTranscriptKeys)
		p.keys, p.generation = keys, gen
	}
	p.next = 0
	if !first {
		return
	}

	// Progress is a hint, never a path to open. Even a deleted key has a
	// well-defined successor in the new catalog.
	var last transcriptKey
	data, err := readTranscriptEvidence(cursorPath)
	if err != nil || json.Unmarshal(data, &last) != nil {
		return
	}
	if identifier.ValidateProjectID(filepath.Base(last.Project)) != nil || identifier.ValidateSessionID(last.ID) != nil {
		return
	}
	next := sort.Search(len(p.keys), func(i int) bool { return compareTranscriptKeys(p.keys[i], last) > 0 })
	if next < len(p.keys) {
		p.next = next
	}
}

func (p *transcriptPass) checkpoint(path string, next int) error {
	data, err := json.Marshal(p.keys[next-1])
	if err != nil {
		return err
	}
	if err := fsatomic.Write(path, data, 0o600); err != nil {
		return err
	}
	p.next = next
	return nil
}

// Every key costs an inspection. A refusal (false, nil) leaves both
// the remaining maintenance budget and the archive count unchanged.
// Only the caller can establish authority for the current history.
func (p *transcriptPass) run(ctx context.Context, past *hubcore.PastIndex, cursorPath string, batch transcriptBatch,
	inspect func(hubcore.PastEntry) bool, attempt func(hubcore.PastEntry) (bool, error),
) (transcriptBatch, error) {
	if err := ctx.Err(); err != nil {
		return batch, err
	}
	if p.next == len(p.keys) {
		p.start(past, cursorPath)
	}
	var failures error
	next := p.next
	for next < len(p.keys) && batch.inspected < 128 && batch.attempted < 2 {
		if ctx.Err() != nil {
			break
		}
		key := p.keys[next]
		batch.inspected++
		next++
		entry, ok := past.Lookup(key.ID)
		if !ok || entry.StateDir != key.Project || !inspect(entry) {
			continue
		}
		current, ok := past.Lookup(key.ID)
		if !ok || current.StateDir != key.Project || current.Row().Revision != entry.Row().Revision {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if err := p.checkpoint(cursorPath, next); err != nil {
			return batch, errors.Join(failures, err)
		}
		if ctx.Err() != nil {
			break
		}
		published, err := attempt(current)
		if !published && err == nil {
			continue
		}
		batch.attempted++
		if err == nil {
			batch.archived++
		}
		failures = errors.Join(failures, err)
		if transcriptStoragePressure(err) {
			break
		}
	}
	if next > p.next && ctx.Err() == nil {
		failures = errors.Join(failures, p.checkpoint(cursorPath, next))
	}
	batch.wrapped = p.next == len(p.keys)
	return batch, errors.Join(failures, ctx.Err())
}

func readTranscriptEvidence(path string) ([]byte, error) {
	file, err := identifier.OpenRegularNoFollow(path)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(file)
	return data, errors.Join(err, file.Close())
}
