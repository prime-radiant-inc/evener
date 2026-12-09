package hub

import (
	"context"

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
	if err != nil {
		return appwire.Unavailable(err.Error())
	}
	if profile != "" {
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

func requireArchiveResume(thread *appwire.Thread) {
	thread.Evener.Capabilities = savedACPCapabilities()
	thread.Evener.ResumeRequired = true
	thread.Evener.ResumeOnlyFoldable = false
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
	return hubcore.ResumeRequest{ACPHarness: profile, SessionID: id, StateDir: entry.StateDir, WorkingDir: entry.Row().WorkingDir}, nil
}
