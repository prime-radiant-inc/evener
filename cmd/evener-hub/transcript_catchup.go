//go:build linux || darwin

package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	agentsandbox "primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/identifier"
)

const transcriptPrepRest = 100 * time.Millisecond

// One resident worker serializes prep, recovery and conversion. These are hints
// and retained process handles, never authority to mutate a catalog entry.
type transcriptCatchup struct {
	pass     transcriptPass
	families *transcriptFamilyLookup
	owners   transcriptOwners
	reaper   transcriptStageReaper
}

func runTranscriptCatchup(ctx context.Context, web *WebServer) {
	var worker transcriptCatchup
	defer worker.close()
	log := componentlog.New("hub")
	timer := time.NewTimer(0)
	defer timer.Stop()
	delay := time.Minute
	var lastProgress time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		batch, err := worker.step(ctx, web)
		if ctx.Err() != nil {
			return
		}
		// Yield between read-only slices of the same wake. Even one stage
		// recovery requires the full rest before another maintenance attempt.
		if err == nil && batch.preparing && batch.attempted == 0 {
			timer.Reset(transcriptPrepRest)
			continue
		}
		if batch.archived != 0 {
			lastProgress = time.Now().UTC()
		}
		if err != nil {
			delay = min(2*delay, time.Hour)
			// Errors can include paths, IDs or bytes from a malformed record.
			reason := "storage"
			switch {
			case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
				reason = "space"
			case errors.Is(err, unix.EROFS):
				reason = "read-only"
			case errors.Is(err, errTranscriptFamilyUncertain):
				reason = "family"
			case errors.Is(err, transcript.ErrArchiveRead):
				reason = "verification"
			case worker.owners.legacy == nil && worker.families != nil:
				reason = "census"
			}
			log.Warn("transcript catch-up deferred", "reason", reason, "retry", delay, "last_progress", lastProgress)
		} else {
			delay = time.Minute
			if batch.archived != 0 || batch.wrapped {
				log.Info("transcript catch-up", "inspected", batch.inspected, "attempted", batch.attempted,
					"archived", batch.archived, "wrapped", batch.wrapped, "last_progress", lastProgress)
			}
		}
		// Rest starts after the last attempt, even if it took longer than the delay.
		timer.Reset(delay)
	}
}

func (w *transcriptCatchup) close() {
	w.owners.close()
	w.resetScan()
}

// An install or catalog pause can outlast a server's registration. Keep the
// observed claims until their process exits or this hub shuts down.
func (w *transcriptCatchup) resetScan() {
	w.reaper.close()
	if w.families != nil {
		w.families.close()
		w.families = nil
	}
}

func (w *transcriptCatchup) step(ctx context.Context, web *WebServer) (transcriptBatch, error) {
	var batch transcriptBatch
	if err := ctx.Err(); err != nil {
		return batch, err
	}
	if web == nil || web.cfg.Past == nil {
		return batch, nil
	}
	past := web.cfg.Past
	entries, gen := past.Installed()
	// A continuation only advances the read-only family scan. Check the
	// installation at the start of a wake and again before acting on it.
	continuing := w.families != nil && !w.families.prep.ready && len(entries) > 0
	if gen == 0 || (!continuing && !transcriptInstallReady(web)) {
		w.resetScan()
		return batch, nil
	}
	glob, err := DefaultStateGlob()
	if err != nil || past.StateGlob() != glob {
		return batch, err
	}
	projects := filepath.Dir(glob)
	hubRoot := web.cfg.HubStateRoot
	if !physicalTranscriptDir(filepath.Dir(projects)) || !physicalTranscriptDir(hubRoot) {
		return batch, nil
	}
	if !continuing {
		tried, err := w.reaper.step(ctx, projects, 128)
		if tried {
			batch.attempted++
		}
		if err != nil {
			return batch, err
		}
	}
	if len(entries) == 0 {
		return batch, nil
	}
	if w.families == nil {
		w.families = newTranscriptFamilyLookup(entries)
		w.families.deletions = web.cfg.DeletionStore
	}
	ready, err := w.families.prepare(ctx, 128)
	if err != nil {
		w.families.close()
		w.families = nil
		return batch, err
	}
	if !ready {
		batch.preparing = true
		return batch, nil
	}
	if continuing && !transcriptInstallReady(web) {
		w.resetScan()
		return batch, nil
	}
	if ok, err := w.owners.refresh(ctx, past, w.families, web.cfg.RunDir); !ok || err != nil {
		if errors.Is(err, errTranscriptFamilyUncertain) {
			w.families.close()
			w.families = nil
		}
		return batch, err
	}

	before := time.Now().Add(-time.Hour)
	var failures error
	inspect := func(entry hubcore.PastEntry) bool {
		if !canonicalTranscriptEntry(projects, entry) {
			return false
		}
		ok, err := transcript.IdleCandidate(pastTranscriptPath(entry), before)
		failures = errors.Join(failures, transcriptAttemptError(err))
		return ok && err == nil
	}
	archived := 0
	var codec transcript.IdleBatch
	attempt := func(entry hubcore.PastEntry) error {
		published, err := w.archive(ctx, web, entry, before, &codec)
		if published && err == nil {
			archived++
		}
		return transcriptAttemptError(err)
	}
	cursor := filepath.Join(hubRoot, "transcript-catchup.json")
	batch, err = w.pass.run(ctx, past, cursor, batch, inspect, attempt)
	batch.archived = archived
	if batch.wrapped {
		w.families.close()
		w.families = nil
	}
	return batch, errors.Join(failures, err)
}

func physicalTranscriptDir(dir string) bool {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return false
	}
	fd, err := agentsandbox.OpenNoSymlinks(dir, agentsandbox.DirOpenFlags, 0)
	return err == nil && unix.Close(fd) == nil
}

func canonicalTranscriptEntry(projects string, entry hubcore.PastEntry) bool {
	return !entry.Derived() && filepath.Dir(entry.StateDir) == projects &&
		identifier.ValidateProjectID(filepath.Base(entry.StateDir)) == nil &&
		identifier.ValidateSessionID(entry.Row().ID) == nil && physicalTranscriptDir(schema.SessionsDir(entry.StateDir))
}

// Contention, deletion and eligibility refusals affect one key.
// Keep unexpected I/O and verification failures.
func transcriptAttemptError(err error) error {
	// A local refusal can share a wrapped join with a failed cleanup.
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		for _, cause := range joined.Unwrap() {
			if transcriptAttemptError(cause) != nil {
				return err
			}
		}
		return nil
	}
	if errors.Is(err, errTranscriptOwner) || errors.Is(err, errTranscriptFamilyUncertain) ||
		errors.Is(err, schema.ErrTranscriptBusy) || errors.Is(err, schema.ErrSessionDeleted) ||
		errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.EWOULDBLOCK) ||
		errors.Is(err, transcript.ErrIdleSourceMetadata) {
		return nil
	}
	return err
}

func (w *transcriptCatchup) archive(ctx context.Context, web *WebServer, entry hubcore.PastEntry, before time.Time, codec *transcript.IdleBatch) (bool, error) {
	members, versions, err := w.families.observe(ctx, entry)
	if err != nil || w.owners.protects(members, versions.unlaunched) {
		return false, err
	}
	projects := filepath.Dir(web.cfg.Past.StateGlob())
	for _, member := range members {
		if !canonicalTranscriptEntry(projects, member) {
			return false, nil
		}
	}
	path := pastTranscriptPath(entry)
	pin, err := identifier.OpenRegularNoFollow(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = pin.Close() }()
	source, err := pin.Stat()
	if err != nil {
		return false, err
	}
	// APFS counts even an idle history reader as another open. Forget
	// leaves borrowed indexes alone so active readers still defer the swap.
	pastTranscriptIndexes.Forget(path)
	if handlesClear, err := checkLegacyTranscriptHandles(pin); err != nil || !handlesClear {
		return false, err
	}

	// Hold neither family nor metadata claims while scanning, compressing or
	// verifying the stage. Reacquire every claim around only the final swap.
	admit := func(publish func() error) error {
		if publish != nil && !transcriptInstallReady(web) {
			return nil
		}
		release, err := tryTranscriptReservations(ctx, web, members, versions.unlaunched)
		if err != nil {
			return err
		}
		defer release()
		return schema.WithTranscriptMetaLock(entry.StateDir, entry.Row().ID, func() error {
			current, err := w.families.revalidate(ctx, entry, versions)
			if err != nil {
				return err
			}
			if w.owners.protects(current, versions.unlaunched) ||
				!web.cfg.Past.TryCurrentTranscriptFamily(current) {
				return errTranscriptOwner
			}
			for _, member := range current {
				if !canonicalTranscriptEntry(projects, member) {
					return errTranscriptOwner
				}
			}
			named, err := os.Lstat(path)
			if err != nil {
				return err
			}
			if !os.SameFile(source, named) {
				return errTranscriptOwner
			}
			if publish == nil {
				return ctx.Err()
			}
			return publish()
		})
	}
	if err := admit(nil); err != nil {
		return false, err
	}
	return codec.ArchiveIdle(ctx, path, entry.Row().ID, before, admit)
}
