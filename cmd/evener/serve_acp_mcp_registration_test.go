//go:build unix

package main

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// An opted-in ACP root serves the same shared-notes and task verbs a native
// session does. Before the surface wiring, the ACP path returns from
// cmd/evener/serve.go before bindServerCallbacks installs any of them, so a
// client reaches an owner whose handlers answer Unavailable (notes/urls) or an
// absent shape (tasks). These tests pin the handler answers at the owner
// boundary: notes/human/set and urls/remove must answer a real result, and
// evener/tasks/list must read the session's own task store. A root that did not
// opt in keeps today's behavior.
//
// No assertion reads human-readable copy. A handler that does not answer a
// result is observed as an error or as an absent list, both wire shapes.

// bootACPMCPSurfaceRoot starts one ACP root through the real serve process,
// opted in only when asked, and completes one turn so the binding is committed
// and the parent is idle. The harness is the shared wire peer; the opt-in is
// the shared [mcp.fixture] overlay.
func bootACPMCPSurfaceRoot(t *testing.T, optedIn bool) (*acpMCPFixture, *appwire.Client, rendezvous.Entry) {
	t.Helper()
	f := newACPMCPFixture(t)
	harnesses := f.wireHarness("acp-wire-peer")
	if optedIn {
		harnesses += "\n[mcp.fixture]\ntools = true\n"
	}
	f.writeHarnesses(harnesses)
	client, entry, _ := f.boot("--acp-harness", "fixture")
	f.completeTurn(client, entry, "mcp-surface-registration")
	return f, client, entry
}

// TestServeACPMCPNotesHumanSetRegisteredOnOptIn pins that notes/human/set
// answers a real result on an opted-in ACP root: the stored, canonical note and
// its acceptance receipt. An unwired owner answers Unavailable instead.
func TestServeACPMCPNotesHumanSetRegisteredOnOptIn(t *testing.T) {
	_, client, entry := bootACPMCPSurfaceRoot(t, true)
	const note = "Now: surfaces are wired.\nNext: check the URL list."
	response, err := client.NotesHumanSet(t.Context(), appwire.NotesHumanSetParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "mcp-registration-notes",
		Note:               note,
	})
	if err != nil {
		t.Fatalf("notes/human/set on an opted-in ACP root: %v", err)
	}
	if response.Note != note {
		t.Fatalf("notes/human/set answered note %q, want the submitted %q", response.Note, note)
	}
}

// TestServeACPMCPUrlsRemoveRegisteredOnOptIn pins that urls/remove answers on
// an opted-in ACP root and removes the named entry from the session's own URL
// list. An unwired owner answers Unavailable instead.
func TestServeACPMCPUrlsRemoveRegisteredOnOptIn(t *testing.T) {
	f, client, entry := bootACPMCPSurfaceRoot(t, true)
	// The completed turn is observable before the worker's post-turn settle
	// updates the same session meta, and that update's load-modify-save can
	// erase an entry seeded ahead of it. Seed only once the settle's turn
	// count has landed, so the list urls/remove reads holds the entry.
	testwait.Until(t, "the worker's post-turn session meta settle", func() bool {
		meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
		return err == nil && meta.TurnCount >= 1
	})
	meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
	if err != nil {
		t.Fatalf("load session meta: %v", err)
	}
	meta.SessionURLs = append(meta.SessionURLs, schema.SessionURL{ID: "surface-url", URL: "https://example.invalid/surface"})
	if err := schema.SaveSessionMeta(f.state, meta); err != nil {
		t.Fatalf("seed session URL: %v", err)
	}
	if _, err := client.UrlsRemove(t.Context(), appwire.UrlsRemoveParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "mcp-registration-urls",
		ID:                 "surface-url",
	}); err != nil {
		t.Fatalf("urls/remove on an opted-in ACP root: %v", err)
	}
	testwait.Until(t, "the seeded URL entry to leave the session meta", func() bool {
		meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
		if err != nil {
			return false
		}
		for _, candidate := range meta.SessionURLs {
			if candidate.ID == "surface-url" {
				return false
			}
		}
		return true
	})
}

// TestServeACPMCPTasksListRegisteredOnOptIn pins that evener/tasks/list answers
// the session's task store on an opted-in ACP root. An unwired owner answers an
// authoritative empty list instead.
func TestServeACPMCPTasksListRegisteredOnOptIn(t *testing.T) {
	f, client, entry := bootACPMCPSurfaceRoot(t, true)
	seeded := seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "wire the surface", Prompt: "wire it"},
		{Type: taskpkg.TaskTypeVerify, Description: "check the surface", Prompt: "check it"},
	}, 1)
	response, err := client.TasksList(t.Context(), appwire.TaskListParams{Ref: entry.WorkspaceRef})
	if err != nil {
		t.Fatalf("evener/tasks/list on an opted-in ACP root: %v", err)
	}
	if len(response.Data) != len(seeded) {
		t.Fatalf("evener/tasks/list answered %d task(s), want the store's %d", len(response.Data), len(seeded))
	}
	for i := range seeded {
		if response.Data[i].ID != seeded[i].ID || response.Data[i].Description != seeded[i].Description {
			t.Fatalf("task %d = id %d %q, want id %d %q", i, response.Data[i].ID, response.Data[i].Description, seeded[i].ID, seeded[i].Description)
		}
	}
}

// TestServeACPMCPTasksListPropagatesLoadErrorAndKeepsMissingEmpty pins that
// evener/tasks/list on an opted-in ACP root returns an empty slice when no
// task file exists yet, and propagates an RPC error when the durable task file
// fails to load or decode rather than answering success with null data.
func TestServeACPMCPTasksListPropagatesLoadErrorAndKeepsMissingEmpty(t *testing.T) {
	f, client, entry := bootACPMCPSurfaceRoot(t, true)

	emptyResp, err := client.TasksList(t.Context(), appwire.TaskListParams{Ref: entry.WorkspaceRef})
	if err != nil {
		t.Fatalf("evener/tasks/list with missing task file: %v", err)
	}
	if emptyResp.Data == nil || len(emptyResp.Data) != 0 {
		t.Fatalf("evener/tasks/list with missing task file = %#v, want non-nil empty slice", emptyResp.Data)
	}

	taskPath := filepath.Join(f.state, "tasks", entry.SessionID+".json")
	if err := os.MkdirAll(filepath.Dir(taskPath), 0o700); err != nil {
		t.Fatalf("create tasks dir: %v", err)
	}
	if err := os.WriteFile(taskPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt task file: %v", err)
	}
	if resp, err := client.TasksList(t.Context(), appwire.TaskListParams{Ref: entry.WorkspaceRef}); err == nil {
		t.Fatalf("evener/tasks/list against corrupt task file succeeded with %#v, want an RPC error", resp.Data)
	}
}

// TestServeACPMCPHumanVerbReceiptAnsweredOverDirectWire pins the live
// mutation-status answer an opted-in ACP root serves its own direct owner:
// the receipt notes/human/set journaled through the headless store must be
// answered by the same client's mutation-status call. The hub merges the two
// journals for its clients; a direct owner reads only the worker's callback,
// so the same merge must run there.
func TestServeACPMCPHumanVerbReceiptAnsweredOverDirectWire(t *testing.T) {
	_, client, entry := bootACPMCPSurfaceRoot(t, true)
	if _, err := client.NotesHumanSet(t.Context(), appwire.NotesHumanSetParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "mcp-direct-receipt-notes",
		Note:               "Now: the direct owner sees the receipt.",
	}); err != nil {
		t.Fatalf("notes/human/set on an opted-in ACP root: %v", err)
	}
	var response appwire.MutationStatusResponse
	if err := client.Request(t.Context(), appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{
		Ref:               entry.WorkspaceRef,
		ClientMutationIDs: []string{"mcp-direct-receipt-notes"},
	}, &response); err != nil {
		t.Fatalf("mutation/status on an opted-in ACP root: %v", err)
	}
	if len(response.Receipts) != 1 || response.Receipts[0].ClientMutationID != "mcp-direct-receipt-notes" {
		t.Fatalf("mutation/status answered receipts %+v, want the notes/human/set receipt", response.Receipts)
	}
}

// TestServeACPMCPSurfacesAbsentWithoutOptIn is the control: a root that did not
// opt in keeps today's behavior, where none of the three verbs is registered
// on the owner it serves.
func TestServeACPMCPSurfacesAbsentWithoutOptIn(t *testing.T) {
	_, client, entry := bootACPMCPSurfaceRoot(t, false)
	if _, err := client.NotesHumanSet(t.Context(), appwire.NotesHumanSetParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "mcp-registration-notes-control",
		Note:               "must not land",
	}); err == nil {
		t.Fatal("notes/human/set succeeded on a root that did not opt in")
	}
	if _, err := client.UrlsRemove(t.Context(), appwire.UrlsRemoveParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "mcp-registration-urls-control",
		ID:                 "absent",
	}); err == nil {
		t.Fatal("urls/remove succeeded on a root that did not opt in")
	}
	if _, err := client.TasksList(t.Context(), appwire.TaskListParams{Ref: entry.WorkspaceRef}); err == nil {
		t.Fatal("evener/tasks/list succeeded on a root that did not opt in")
	}
}

// TestServeACPMCPInitializeAdvertisesTasksFeature pins the server's Tasks
// feature at initialize: an opted-in ACP root serves the task surface, so it
// must advertise it; a root that did not opt in keeps the native-only answer.
func TestServeACPMCPInitializeAdvertisesTasksFeature(t *testing.T) {
	for _, optedIn := range []bool{true, false} {
		t.Run(map[bool]string{true: "opted in", false: "not opted in"}[optedIn], func(t *testing.T) {
			_, client, _ := bootACPMCPSurfaceRoot(t, optedIn)
			if got := client.Features().Tasks; got != optedIn {
				t.Fatalf("initialize Tasks feature = %t, want %t", got, optedIn)
			}
		})
	}
}

// TestServeACPMCPThreadReadAdvertisesSharedNotes pins the thread's
// SharedNotes capability on every read of an opted-in ACP root, and its
// absence on a root that did not opt in.
func TestServeACPMCPThreadReadAdvertisesSharedNotes(t *testing.T) {
	for _, optedIn := range []bool{true, false} {
		t.Run(map[bool]string{true: "opted in", false: "not opted in"}[optedIn], func(t *testing.T) {
			_, client, entry := bootACPMCPSurfaceRoot(t, optedIn)
			read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: entry.WorkspaceRef})
			if err != nil {
				t.Fatalf("thread/read: %v", err)
			}
			if got := read.Thread.Evener.Capabilities.SharedNotes; got != optedIn {
				t.Fatalf("thread/read SharedNotes = %t, want %t", got, optedIn)
			}
		})
	}
}
