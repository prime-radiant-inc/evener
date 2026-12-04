package hub

import (
	"context"
	"sort"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

// bootDaemonGone reports whether the process behind a rendezvous entry is
// positively not the daemon that wrote it, using the same verifier the roster
// and force-stop bind to. Anything the verifier cannot vouch against (a busy
// daemon, a host that cannot inspect processes, a reused PID that still
// plausibly answers) reads as alive, so the sweep errs toward leaving a
// session alone.
func bootDaemonGone(entry rendezvous.Entry) bool {
	return daemonprocess.IdentifyEntry(entry) == daemonprocess.IdentityNotOwner
}

// bootResumeCandidates returns the stored live-set rows whose daemon this boot
// finds gone: the sessions whose daemons died with the previous hub instance.
// The live-set is the source of truth; the rendezvous entries and the roster
// listing only say whether that belief still stands.
//
// A row resumes when its daemon is provably gone, which comes in two shapes:
// a leftover rendezvous file whose process the verifier says is not the
// daemon (SIGKILL, machine freeze, power loss — including files old enough
// that the roster's crash retention would reclaim them, which is why the
// entries are captured before the first refresh), or no leftover at all with
// the session absent from the listing (a supervised restart SIGTERMs every
// daemon in the cgroup, and a daemon that tears down cleanly removes its own
// file — the knob's primary scenario). A session a live daemon already serves
// never resumes, and a leftover whose process the verifier vouches for never
// resumes, so a surviving daemon (evener hub restart, kill -TERM) is left
// alone. Sessions that stopped while a hub was watching are not in the
// live-set to begin with: roster observation removes their rows, and the
// resume's own fences refuse the rest.
func bootResumeCandidates(
	rows []hubcore.LiveSessionRow,
	entries []rendezvous.Entry,
	listing []hubcore.LiveEntry,
	daemonGone func(rendezvous.Entry) bool,
) []hubcore.LiveSessionRow {
	bySession := make(map[string]hubcore.LiveEntry, len(listing))
	for _, entry := range listing {
		if entry.SessionID != "" {
			bySession[entry.SessionID] = entry
		}
	}
	byPID := make(map[int]rendezvous.Entry, len(entries))
	for _, entry := range entries {
		byPID[entry.PID] = entry
	}
	var candidates []hubcore.LiveSessionRow
	for _, row := range rows {
		if live, listed := bySession[row.SessionID]; listed && !live.Crashed {
			continue
		}
		entry, ok := byPID[row.PID]
		ownEntry := ok && (entry.SessionID == row.SessionID || entry.ThreadID == row.SessionID)
		if ownEntry {
			// The file survived the daemon, so only the verifier can
			// say whether the process behind it is really gone. A nil
			// probe reads as vouched-for: never resume on no evidence.
			if daemonGone == nil || !daemonGone(entry) {
				continue
			}
			candidates = append(candidates, row)
			continue
		}
		// No leftover file names this row's daemon: it either exited
		// cleanly while a hub watched (and observation should have
		// removed the row) or exited cleanly while the hub died with
		// it. Resume only when no row at all remains to explain it.
		if _, listed := bySession[row.SessionID]; !listed {
			candidates = append(candidates, row)
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].SessionID < candidates[j].SessionID })
	return candidates
}

// resumeKilledBootSessions is the boot half of resume_killed_sessions_on_boot:
// it resumes, one by one, every candidate the previous hub instance's live-set
// names and this boot finds gone. The resume goes through the same automatic
// path a user mutation's exited == never-existed retry uses, so every fence
// that path enforces — deletion fences, force-stop recovery fences that
// persist across hub restarts, interrupted-restore recovery fences, in-flight
// launch joins — governs these resumes too: a session that refuses stays as
// it is for an explicit resume, and the sweep continues to the next candidate.
// logf may be nil.
func resumeKilledBootSessions(
	ctx context.Context,
	cfg hubcore.WebConfig,
	sources *appsource.Registry,
	rows []hubcore.LiveSessionRow,
	entries []rendezvous.Entry,
	daemonGone func(rendezvous.Entry) bool,
	logf func(string, ...any),
) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	candidates := bootResumeCandidates(rows, entries, cfg.Roster.List(), daemonGone)
	if len(candidates) == 0 {
		return
	}
	logf("resuming %d session(s) whose daemons died with the previous hub instance", len(candidates))
	for _, row := range candidates {
		if _, err := hubThreadAutoResume(ctx, cfg, sources, appwire.ThreadResumeParams{Session: row.SessionID}); err != nil {
			logf("boot resume of session %s did not complete: %v", row.SessionID, err)
			continue
		}
		logf("boot resume of session %s resumed", row.SessionID)
	}
}
