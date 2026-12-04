package hub

import (
	"context"
	"sort"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// bootResumeCandidates returns the stored live-set rows whose daemon the
// roster now holds as crashed under the same PID: the sessions whose daemons
// died with the previous hub instance, and nothing else. A row whose session
// is absent from the listing (the daemon exited cleanly and removed its file,
// or a live replacement already took over) is not a candidate; a live row is
// not a candidate; a crashed row under a different PID is not one either.
func bootResumeCandidates(rows []hubcore.LiveSessionRow, listing []hubcore.LiveEntry) []hubcore.LiveSessionRow {
	bySession := make(map[string]hubcore.LiveEntry, len(listing))
	for _, entry := range listing {
		if entry.SessionID != "" {
			bySession[entry.SessionID] = entry
		}
	}
	var candidates []hubcore.LiveSessionRow
	for _, row := range rows {
		entry, ok := bySession[row.SessionID]
		if !ok || !entry.Crashed || entry.PID != row.PID {
			continue
		}
		candidates = append(candidates, row)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].SessionID < candidates[j].SessionID })
	return candidates
}

// resumeKilledBootSessions is the boot half of resume_killed_sessions_on_boot:
// it resumes, one by one, every candidate the previous hub instance's live-set
// names and this boot's roster holds crashed. The resume goes through the same
// automatic path a user mutation's exited == never-existed retry uses, so every
// fence that path enforces — deletion fences, interrupted-restore recovery
// fences, in-flight launch joins — governs these resumes too: a session that
// refuses stays crashed for an explicit resume, and the sweep continues to the
// next candidate. logf may be nil.
func resumeKilledBootSessions(
	ctx context.Context,
	cfg hubcore.WebConfig,
	sources *appsource.Registry,
	rows []hubcore.LiveSessionRow,
	logf func(string, ...any),
) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	candidates := bootResumeCandidates(rows, cfg.Roster.List())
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
