package hub

import (
	"context"
	"errors"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/acpbridge"
)

func savedACPHarness(entry hubcore.PastEntry) (string, error) {
	return savedACPHarnessForRow(entry.Row(), entry)
}

func savedACPHarnessForRow(row hubcore.PastRow, entry hubcore.PastEntry) (string, error) {
	if entry.StateDir == "" {
		return "", nil
	}
	return acpbridge.ProfileForSession(entry.StateDir, row.Meta())
}

func listedACPHarness(entry hubcore.PastEntry) (string, error) {
	return listedACPHarnessForRow(entry.Row(), entry)
}

// listedACPHarnessForRow is listedACPHarness for a caller that already
// derived the entry's resident row, so a harness-labeled row does not pay a
// second row projection.
func listedACPHarnessForRow(row hubcore.PastRow, entry hubcore.PastEntry) (string, error) {
	// The indexed owner is sufficient to label a read-only row. Without it,
	// check the journal: even a damaged marker distinguishes a foreign archive.
	if row.ACPHarness != "" {
		return row.ACPHarness, nil
	}
	return savedACPHarnessForRow(row, entry)
}

func refuseACPArchiveMutation(entry hubcore.PastEntry) error {
	profile, err := savedACPHarness(entry)
	if err != nil && profile == "" {
		return appwire.Unavailable(err.Error())
	}
	if profile != "" {
		if err != nil {
			wire := appwire.Unavailable("saved ACP history is read-only because its owner journal is missing or unreadable; inspect the saved history or start a new thread if the owner cannot restore this one")
			if data, ok := appwire.ErrorDataOf(wire.Data); ok {
				data.Cause = err.Error()
				wire.Data = data
			}
			return wire
		}
		return appwire.Unavailable("saved ACP history is read-only; explicitly resume the owning harness to continue")
	}
	return nil
}

// archiveSharedNotes is the shared advertisement key for a saved root's notes
// surface: the root opted in to the MCP tools and the thread is not closed.
// Every site that mints an archived capability set reads it from the thread's
// own state rather than from a package default.
func archiveSharedNotes(mcpToolsEnabled, closed bool) bool {
	return mcpToolsEnabled && !closed
}

func archivedCapabilities(foreignOwner bool) appwire.ThreadCapabilities {
	if foreignOwner {
		return savedACPCapabilities()
	}
	return pastThreadCapabilities()
}

func savedACPCapabilities() appwire.ThreadCapabilities {
	return appwire.ThreadCapabilities{PageBefore: true}
}

// archiveOwnedByLiveChild reports whether a live root still runs this delegated
// child. Such a row is the live alias its owner serves, not an archive whose
// history needs a resume.
func archiveOwnedByLiveChild(cfg hubcore.WebConfig, sessionID string) bool {
	if cfg.Roster == nil || sessionID == "" {
		return false
	}
	_, owned := cfg.Roster.SubagentOwner(sessionID)
	return owned
}

func requireArchiveResume(thread *appwire.Thread, subagent bool) {
	thread.Evener.Capabilities = savedACPCapabilities()
	// A delegated child has no vendor session of its own to restore: the hub
	// serves its saved history and leaves resuming to the owning root.
	thread.Evener.ResumeRequired = !subagent
	thread.Evener.ResumeOnlyFoldable = false
}

// archiveResumeRefusal keeps a refusal the archive gate already typed; only an
// untagged error is re-wrapped for the launch path that answers it.
func archiveResumeRefusal(err error, wrap func(string) appwire.WireError) error {
	if _, ok := errors.AsType[appwire.WireError](err); ok {
		return err
	}
	return wrap(err.Error())
}

// An ACP archive remains a readable thread before the past index catches up.
func savedEntryForRead(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams) (hubcore.PastEntry, bool) {
	if entry, ok := pastEntryForRead(cfg, params); ok {
		return entry, true
	}
	id, ok := localPastThreadID(params)
	if !ok {
		return hubcore.PastEntry{}, false
	}
	entry, ok, _ := unindexedEntry(ctx, cfg, id)
	if !ok {
		return hubcore.PastEntry{}, false
	}
	harness, err := savedACPHarness(entry)
	return entry, harness != "" || err != nil
}

func savedACPResume(ctx context.Context, cfg hubcore.WebConfig, id string) (hubcore.ResumeRequest, error) {
	entry, ok, err := persistedEntry(ctx, cfg, id)
	if !ok || err != nil {
		return hubcore.ResumeRequest{}, err
	}
	profile, err := savedACPHarness(entry)
	if profile == "" || err != nil {
		return hubcore.ResumeRequest{}, err
	}
	if entry.Row().IsSubagent {
		// The child's vendor session belongs to the root that spawned it, so
		// no native launch can restore it.
		return hubcore.ResumeRequest{}, sessionRecoveryAdmissionError{appwire.InvalidParams("a delegated ACP child has no vendor session of its own; resume its owning root")}
	}
	return hubcore.ResumeRequest{ACPHarness: profile, SessionID: id, StateDir: entry.StateDir, WorkingDir: entry.Row().WorkingDir}, nil
}
