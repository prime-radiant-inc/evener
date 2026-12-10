package hub

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// An opted-in ACP root advertises the shared-notes surface wherever the hub is
// the one answering: a saved read, a saved list row, the two list-merges that
// stamp an archived owner, and the relay's daemon-gone status frames. The
// opt-in is the session's persisted MCPToolsEnabled marker; the roots these
// tests build are the same saved ACP threads the archive suites use, with the
// marker added. A root without the marker keeps today's false, and a closed
// thread never advertises the surface.
//
// Only capability bits are asserted; no assertion reads human-readable copy.

// savedACPMCPThread builds one saved ACP thread through the shared archive
// fixture, sets its persisted opt-in marker, and rebuilds the past index so the
// entry the index hands out carries the marker it was saved with.
func savedACPMCPThread(t *testing.T, optedIn bool) (hubcore.WebConfig, string) {
	t.Helper()
	cfg, id, _ := savedACPThread(t)
	entry, ok := cfg.Past.Find(id)
	if !ok {
		t.Fatalf("saved ACP fixture is not indexed")
	}
	meta, err := schema.LoadSessionMeta(entry.StateDir, id)
	if err != nil {
		t.Fatalf("load saved ACP meta: %v", err)
	}
	meta.MCPToolsEnabled = optedIn
	if err := schema.SaveSessionMeta(entry.StateDir, meta); err != nil {
		t.Fatalf("save saved ACP meta: %v", err)
	}
	cfg.Past = newRebuiltPastIndex(t, filepath.Join(cfg.StateDir, "projects", "*"))
	return cfg, id
}

// TestSavedACPMCPReadAdvertisesSharedNotes pins the saved-read path: an
// archived ACP root that opted in answers SharedNotes on its read, and one that
// did not keeps the read-only set it has today.
func TestSavedACPMCPReadAdvertisesSharedNotes(t *testing.T) {
	for _, optedIn := range []bool{true, false} {
		t.Run(map[bool]string{true: "opted in", false: "not opted in"}[optedIn], func(t *testing.T) {
			cfg, id := savedACPMCPThread(t, optedIn)
			entry, ok := cfg.Past.Find(id)
			if !ok {
				t.Fatalf("saved ACP fixture is not indexed")
			}
			thread, err := pastEntryThread(t.Context(), cfg, entry, pastThreadMeta(t, entry), false)
			if err != nil {
				t.Fatalf("saved ACP read: %v", err)
			}
			if !thread.Evener.ResumeRequired || !thread.Evener.Capabilities.PageBefore {
				t.Fatalf("saved ACP read lost its archive shape: %+v", thread.Evener)
			}
			if got := thread.Evener.Capabilities.SharedNotes; got != optedIn {
				t.Fatalf("saved ACP read SharedNotes = %t, want %t", got, optedIn)
			}
		})
	}
}

// TestCrashedACPMCPListRowAdvertisesSharedNotes pins the list-merge path that
// stamps an unprobed archived owner: the entry's marker decides the row's
// SharedNotes, so an opted-in root's crashed row still offers the surface the
// resume will wire.
func TestCrashedACPMCPListRowAdvertisesSharedNotes(t *testing.T) {
	for _, optedIn := range []bool{true, false} {
		t.Run(map[bool]string{true: "opted in", false: "not opted in"}[optedIn], func(t *testing.T) {
			cfg, id := savedACPMCPThread(t, optedIn)
			live := appwire.Thread{
				ID:        id,
				SessionID: id,
				Source:    "local",
				Evener: appwire.EvenerThread{
					Ref: appwire.LocalRef(id).String(),
				},
			}
			merged, err := mergePastMetadataForList(t.Context(), cfg, "local", live)
			if err != nil {
				t.Fatalf("merge past metadata for list: %v", err)
			}
			if !merged.Evener.ResumeRequired || !merged.Evener.Capabilities.PageBefore {
				t.Fatalf("merged ACP row lost its archive shape: %+v", merged.Evener)
			}
			if got := merged.Evener.Capabilities.SharedNotes; got != optedIn {
				t.Fatalf("merged ACP row SharedNotes = %t, want %t", got, optedIn)
			}
		})
	}
}

// TestAmbiguousACPMCPListRowKeepsThreadSharedNotes pins the other list-merge
// stamp, the one taken when the ownership walk cannot name a single entry: the
// live row's own answer is what the daemon probed, so the hub must not flatten
// an opted-in root's SharedNotes away just because the archive lookup failed.
func TestAmbiguousACPMCPListRowKeepsThreadSharedNotes(t *testing.T) {
	for _, optedIn := range []bool{true, false} {
		t.Run(map[bool]string{true: "opted in", false: "not opted in"}[optedIn], func(t *testing.T) {
			cfg, id := savedACPMCPThread(t, optedIn)
			entry, ok := cfg.Past.Find(id)
			if !ok {
				t.Fatalf("saved ACP fixture is not indexed")
			}
			// Force the unindexed ownership walk, then make it refuse a single
			// owner by giving the same session a second project root.
			cfg.Past = hubcore.NewPastIndex("")
			second := filepath.Join(cfg.StateDir, "projects", "project-second-0000000000")
			entryMeta, err := entry.MetaFor()
			if err != nil {
				t.Fatalf("load the saved fixture's meta: %v", err)
			}
			if err := schema.SaveSessionMeta(second, entryMeta); err != nil {
				t.Fatalf("save the second owner's meta: %v", err)
			}
			live := appwire.Thread{
				ID:        id,
				SessionID: id,
				Source:    "local",
				Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusSystemError},
				Evener: appwire.EvenerThread{
					Ref:          appwire.LocalRef(id).String(),
					Crashed:      true,
					Capabilities: appwire.ThreadCapabilities{SharedNotes: optedIn},
				},
			}
			merged, err := mergePastMetadataForList(t.Context(), cfg, "local", live)
			if err != nil {
				t.Fatalf("merge past metadata for list: %v", err)
			}
			if !merged.Evener.ResumeRequired || !merged.Evener.Capabilities.PageBefore {
				t.Fatalf("ambiguous ACP row lost its archive shape: %+v", merged.Evener)
			}
			if got := merged.Evener.Capabilities.SharedNotes; got != optedIn {
				t.Fatalf("ambiguous ACP row SharedNotes = %t, want the thread's %t", got, optedIn)
			}
		})
	}
}

// TestRelayGaveUpCapabilitiesKeepACPSharedNotes pins the daemon-gone relay
// path: the synthesized idle set must carry the action the thread itself
// advertised, so an opted-in ACP root's relay does not lose its notes surface
// when the daemon stops answering.
func TestRelayGaveUpCapabilitiesKeepACPSharedNotes(t *testing.T) {
	const relayKey = "local:th_mcp_advertise"
	for _, optedIn := range []bool{true, false} {
		t.Run(map[bool]string{true: "opted in", false: "not opted in"}[optedIn], func(t *testing.T) {
			thread := appwire.Thread{Evener: appwire.EvenerThread{
				Ref:          relayKey,
				Harness:      "fixture",
				Capabilities: appwire.ThreadCapabilities{SharedNotes: optedIn},
			}}
			caps := relayGaveUpCapabilities(hubcore.WebConfig{}, relayKey, thread)
			if caps == nil {
				t.Fatalf("relay gave-up set is absent for a local ACP thread")
			}
			if !caps.PageBefore {
				t.Fatalf("relay gave-up set lost the hub's page capability: %+v", *caps)
			}
			if caps.SharedNotes != optedIn {
				t.Fatalf("relay gave-up SharedNotes = %t, want the thread's %t", caps.SharedNotes, optedIn)
			}
		})
	}
}

// TestClosedStatusStampWithholdsSharedNotes pins the closed relay path: the hub
// mints the action set a close frame carries, and a closed root advertises no
// notes surface even when its root opted in. This is a verification pin, not a
// red: today's saved set is already false, and the guard keeps it false when
// the opted-in set is threaded through the relay.
func TestClosedStatusStampWithholdsSharedNotes(t *testing.T) {
	stamped := stampStatusCapabilities(appwire.Notification{
		Method: appwire.NotifyThreadStatusChanged,
		Params: testRawJSON(t, appwire.ThreadStatusChangedParams{
			ThreadID: "th_mcp_closed",
			Ref:      "local:th_mcp_closed",
			Status:   appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
		}),
	}, relayCapabilityAnswers{foreignOwner: true, pageBefore: true})
	var changed appwire.ThreadStatusChangedParams
	if err := json.Unmarshal(stamped.Params, &changed); err != nil {
		t.Fatalf("unmarshal stamped close frame: %v", err)
	}
	if changed.Capabilities == nil {
		t.Fatal("closed status frame carries no capabilities")
	}
	if changed.Capabilities.SharedNotes {
		t.Fatalf("closed status frame advertises SharedNotes: %+v", *changed.Capabilities)
	}
	if !changed.Capabilities.PageBefore {
		t.Fatalf("closed status frame lost the hub's page capability: %+v", *changed.Capabilities)
	}
}
