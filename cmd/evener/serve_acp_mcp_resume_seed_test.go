//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// A resumed opted-in ACP root must serve the state the thread persisted before
// it stopped: the shared-notes whiteboards, the URL list, and the task-list
// progress. It must seed that state itself, because there is no native session
// for the envelope sampler to read, and it must do so without publishing a
// synthetic conversation start. The same seeding must establish the TaskStore
// publication cursor, so the task updates the surface emits afterwards are
// accepted and reach subscribed clients alongside the notes and URL updates.
//
// These tests observe the real serve process over the real wire; the surface
// mutations go through the same helper an opted-in harness launches. No
// assertion reads human-readable copy: notes, URLs, task counts and
// notification methods are wire data.

// resumeNotificationRecorder collects the notifications one wire client
// receives after it subscribes, so a test can look for a specific frame.
type resumeNotificationRecorder struct {
	mu     sync.Mutex
	frames []appwire.Notification
}

func recordResumeNotifications(client *appwire.Client) *resumeNotificationRecorder {
	r := &resumeNotificationRecorder{}
	go func() {
		for notification := range client.Notifications() {
			r.mu.Lock()
			r.frames = append(r.frames, notification)
			r.mu.Unlock()
		}
	}()
	return r
}

// rawFrames returns a copy of the frames received so far.
func (r *resumeNotificationRecorder) rawFrames() []appwire.Notification {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.frames)
}

// hasNotification reports whether any received frame of the method decodes into
// a params value the match accepts.
func hasNotification[T any](r *resumeNotificationRecorder, method string, match func(T) bool) bool {
	for _, notification := range r.rawFrames() {
		if notification.Method != method {
			continue
		}
		var params T
		if json.Unmarshal(notification.Params, &params) != nil {
			continue
		}
		if match(params) {
			return true
		}
	}
	return false
}

// startResumableOptedInRoot starts one opted-in root over a harness that
// supports session/resume, completes one turn so the binding is committed and
// its post-turn session meta settle has landed, and returns the fixture, the
// live client, and the root's registration. The caller closes the owner before
// seeding the saved state it wants the resumed root to serve.
func startResumableOptedInRoot(t *testing.T) (*acpMCPFixture, *appwire.Client, rendezvous.Entry, func()) {
	t.Helper()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") + "\n[mcp.fixture]\ntools = true\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	f.completeTurn(client, entry, "resume-seed")
	// The completed turn is observable before the worker's post-turn settle
	// updates the session meta. Wait for the settle's turn count before any
	// caller seeds the meta, so its load-modify-save cannot erase the seed.
	testwait.Until(t, "the worker's post-turn session meta settle", func() bool {
		meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
		return err == nil && meta.TurnCount >= 1
	})
	return f, client, entry, closeOwner
}

// resumeOptedInRoot resumes the given root under the still-opted-in overlay and
// returns the resumed client, registration and a once-only owner close.
func (f *acpMCPFixture) resumeOptedInRoot(t *testing.T, sessionID string) (*appwire.Client, rendezvous.Entry, func()) {
	t.Helper()
	f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") + "\n[mcp.fixture]\ntools = true\n")
	return f.boot("--resume", sessionID)
}

// TestServeACPMCPResumeFirstReadShowsPersistedState pins the first-read
// projection of a resumed opted-in root. The thread's shared-notes whiteboards,
// URL list and task-list progress are persisted before the root stops; the
// first thread/read after the resume must carry all of them. The notes and URL
// legs are expected to pass on the current code because the resume already
// records their carriers; the task leg is the red leg, since no resume seed
// samples the task store.
func TestServeACPMCPResumeFirstReadShowsPersistedState(t *testing.T) {
	f, _, entry, closeOwner := startResumableOptedInRoot(t)
	closeOwner()

	meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
	if err != nil {
		t.Fatalf("load session meta before resume: %v", err)
	}
	meta.HumanNote = "Resume human note.\nNext: read the first page."
	meta.AgentNote = "Resume agent note: the saved state survives."
	meta.SessionURLs = []schema.SessionURL{{ID: "resume-url", URL: "https://example.invalid/resume", Label: "resume"}}
	if err := schema.SaveSessionMeta(f.state, meta); err != nil {
		t.Fatalf("seed session meta before resume: %v", err)
	}
	saved, err := schema.LoadSessionMeta(f.state, entry.SessionID)
	if err != nil {
		t.Fatalf("reload seeded session meta: %v", err)
	}
	seeded := seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "resume task one", Prompt: "do one"},
		{Type: taskpkg.TaskTypeVerify, Description: "resume task two", Prompt: "do two"},
	}, 1)

	client, resumed, closeResumed := f.resumeOptedInRoot(t, entry.SessionID)
	defer closeResumed()
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: resumed.WorkspaceRef})
	if err != nil {
		t.Fatalf("first thread/read after resume: %v", err)
	}
	thread := read.Thread.Evener

	t.Run("human note", func(t *testing.T) {
		if thread.HumanNote != saved.HumanNote {
			t.Fatalf("first read HumanNote = %q, want the persisted %q", thread.HumanNote, saved.HumanNote)
		}
	})
	t.Run("agent note", func(t *testing.T) {
		if thread.AgentNote != saved.AgentNote {
			t.Fatalf("first read AgentNote = %q, want the persisted %q", thread.AgentNote, saved.AgentNote)
		}
	})
	t.Run("session urls", func(t *testing.T) {
		if len(thread.SessionURLs) != len(saved.SessionURLs) {
			t.Fatalf("first read carries %d URL(s) %v, want the persisted %d", len(thread.SessionURLs), thread.SessionURLs, len(saved.SessionURLs))
		}
		for i := range saved.SessionURLs {
			if thread.SessionURLs[i].ID != saved.SessionURLs[i].ID || thread.SessionURLs[i].URL != saved.SessionURLs[i].URL {
				t.Fatalf("first read URL %d = id %q url %q, want id %q url %q",
					i, thread.SessionURLs[i].ID, thread.SessionURLs[i].URL, saved.SessionURLs[i].ID, saved.SessionURLs[i].URL)
			}
		}
	})
	t.Run("tasks", func(t *testing.T) {
		if thread.Tasks == nil {
			t.Fatalf("first read Tasks = nil, want the persisted %d-task aggregate (task 1 in progress)", len(seeded))
		}
		if thread.Tasks.Total != len(seeded) || thread.Tasks.Done != 0 || thread.Tasks.Remaining != len(seeded) {
			t.Fatalf("first read Tasks = total %d done %d remaining %d, want total %d done 0 remaining %d",
				thread.Tasks.Total, thread.Tasks.Done, thread.Tasks.Remaining, len(seeded), len(seeded))
		}
		if thread.Tasks.Current == nil || thread.Tasks.Current.ID != 1 {
			t.Fatalf("first read Tasks.Current = %+v, want the seeded in-progress task 1", thread.Tasks.Current)
		}
	})
}

// TestServeACPMCPResumeAcceptsTaskUpdatePush pins the TaskStore publication
// cursor the resume seed must establish. After a resume, a task mutation that
// lands through the surface must reach a subscribed client as
// evener/task/updated: an update the event stream rejects for want of a seeded
// epoch/revision cursor never leaves the owner.
func TestServeACPMCPResumeAcceptsTaskUpdatePush(t *testing.T) {
	f, _, entry, closeOwner := startResumableOptedInRoot(t)
	closeOwner()
	seeded := seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "resume current task", Prompt: "work it"},
		{Type: taskpkg.TaskTypeVerify, Description: "resume waiting task", Prompt: "verify it"},
	}, 1)

	client, resumed, closeResumed := f.resumeOptedInRoot(t, entry.SessionID)
	defer closeResumed()
	recorder := recordResumeNotifications(client)
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: resumed.WorkspaceRef, Subscribe: true}); err != nil {
		t.Fatalf("subscribe to the resumed thread: %v", err)
	}
	session := launchMCPHelperAfterBinding(t, requireEvenerStdio(t, f.recordedServers("session-resume-mcp.json")))
	defer session.close()
	initializeMCPHelper(t, session)

	hold := f.startHeldTurn(client, resumed)
	// A failed bounded wait consumes the fixture context, so the interrupt
	// could only fail again on the way out; the owner close stops the worker.
	defer func() {
		if !t.Failed() {
			f.cancelHeldTurn(client, resumed, hold.Turn)
		}
	}()

	result, class, code := taskCall(t, session, 10, map[string]any{
		"update": []any{map[string]any{"id": 1, "status": "done"}},
	})
	if class != mcpReplyResult || result.IsError {
		t.Fatalf("task_list update after resume outcome = %q with code %d isError=%t, want a successful mutation",
			class, code, result.IsError)
	}

	testwait.UntilSeen(t, "the accepted task update push", func() (bool, string) {
		accepted := hasNotification(recorder, appwire.NotifyEvenerTaskUpdated, func(params appwire.TaskUpdatedParams) bool {
			return params.Ref == resumed.WorkspaceRef
		})
		return accepted, fmt.Sprintf("evener/task/updated=%t", accepted)
	})

	for _, notification := range recorder.rawFrames() {
		if notification.Method != appwire.NotifyEvenerTaskUpdated {
			continue
		}
		var params appwire.TaskUpdatedParams
		if json.Unmarshal(notification.Params, &params) != nil || params.Ref != resumed.WorkspaceRef {
			continue
		}
		if params.Total != len(seeded) || params.Done != 1 || params.Remaining != len(seeded)-1 {
			t.Fatalf("task update push = total %d done %d remaining %d, want total %d done 1 remaining %d",
				params.Total, params.Done, params.Remaining, len(seeded), len(seeded)-1)
		}
		return
	}
	t.Fatalf("no evener/task/updated push for the resumed thread reached the subscriber")
}

// TestServeACPMCPFreshSessionTaskUpdatePush pins the fresh-start half of the
// publication-cursor contract: a session that starts rather than resumes also
// has no session-start event to establish the shared task store's publication
// cursor, so the fresh path must seed it too. Without the seed the event
// stream's fence rejects every task update the surface publishes, and a
// subscribed client never sees the thread's task progress move.
func TestServeACPMCPFreshSessionTaskUpdatePush(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-fresh-task-push")
	recorder := recordResumeNotifications(client)
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: entry.WorkspaceRef, Subscribe: true}); err != nil {
		t.Fatalf("subscribe to the fresh thread: %v", err)
	}
	hold := f.startHeldTurn(client, entry)
	defer func() {
		if !t.Failed() {
			f.cancelHeldTurn(client, entry, hold.Turn)
		}
	}()

	result, class, code := taskCall(t, session, 10, map[string]any{
		"add": []any{map[string]any{"type": "implement", "description": "fresh session task", "prompt": "work it"}},
	})
	if class != mcpReplyResult || result.IsError {
		t.Fatalf("task_list add on a fresh opted-in root outcome = %q with code %d isError=%t, want a successful mutation",
			class, code, result.IsError)
	}

	testwait.UntilSeen(t, "the accepted task update push", func() (bool, string) {
		accepted := hasNotification(recorder, appwire.NotifyEvenerTaskUpdated, func(params appwire.TaskUpdatedParams) bool {
			return params.Ref == entry.WorkspaceRef
		})
		return accepted, fmt.Sprintf("evener/task/updated=%t", accepted)
	})
}

// TestServeACPMCPHistoryOnlyResumeServesHumanVerbs pins that a resumed opted-in
// root whose harness cannot be restored still serves its saved-state verbs: the
// persisted opt-in outlives the profile that recorded it, and notes/human/set
// reaches the saved whiteboard through the headless journal, not through the
// harness.
func TestServeACPMCPHistoryOnlyResumeServesHumanVerbs(t *testing.T) {
	f, _, entry, closeOwner := startResumableOptedInRoot(t)
	closeOwner()
	// A registry without the fixture harness makes the resume's profile
	// lookup fail before the MCP service could start, which is exactly the
	// history-only leg under test.
	f.writeHarnesses("")
	client, resumed, closeResumed := f.boot("--resume", entry.SessionID)
	defer closeResumed()

	const note = "edited from the history-only worker"
	response, err := client.NotesHumanSet(t.Context(), appwire.NotesHumanSetParams{
		Ref:                resumed.WorkspaceRef,
		ExpectedInstanceID: resumed.SessionID,
		ClientMutationID:   "mcp-history-only-notes",
		Note:               note,
	})
	if err != nil {
		t.Fatalf("notes/human/set on a history-only resumed root: %v", err)
	}
	if response.Note != note {
		t.Fatalf("notes/human/set answered note %q, want the submitted %q", response.Note, note)
	}
	canonical, present, err := agent.ReadCanonicalHumanNote(f.state, entry.SessionID)
	if err != nil {
		t.Fatalf("read canonical human note: %v", err)
	}
	if !present || canonical != note {
		t.Fatalf("saved canonical human note = %q (present=%t), want the submitted note persisted", canonical, present)
	}
}

// TestServeACPMCPHistoryOnlyResumeServesHumanVerbsForPi pins that a Pi root
// which opted in keeps its saved-state human verbs when resume cannot restore
// the harness, using the same persisted opt-in rule as any other profile.
func TestServeACPMCPHistoryOnlyResumeServesHumanVerbsForPi(t *testing.T) {
	f := newACPMCPFixture(t)
	f.installManagedPi("acp-wire-resumable-peer")
	f.writeHarnesses("[mcp.pi]\ntools = true\n")
	client, entry, closeOwner := f.boot("--acp-harness", "pi")
	f.completeTurn(client, entry, "pi-resume-seed")
	testwait.Until(t, "the worker's post-turn session meta settle", func() bool {
		meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
		return err == nil && meta.TurnCount >= 1
	})
	closeOwner()
	// Replace the resumable adapter with one that refuses session/resume, so
	// the resumed Pi root serves saved state without a harness session.
	f.installManagedPi("acp-wire-peer")
	resumedClient, resumed, closeResumed := f.boot("--resume", entry.SessionID)
	defer closeResumed()

	const note = "edited from the history-only pi worker"
	response, err := resumedClient.NotesHumanSet(t.Context(), appwire.NotesHumanSetParams{
		Ref:                resumed.WorkspaceRef,
		ExpectedInstanceID: resumed.SessionID,
		ClientMutationID:   "mcp-history-only-pi-notes",
		Note:               note,
	})
	if err != nil {
		t.Fatalf("notes/human/set on a history-only resumed pi root: %v", err)
	}
	if response.Note != note {
		t.Fatalf("notes/human/set answered note %q, want the submitted %q", response.Note, note)
	}
	canonical, present, err := agent.ReadCanonicalHumanNote(f.state, entry.SessionID)
	if err != nil {
		t.Fatalf("read canonical human note: %v", err)
	}
	if !present || canonical != note {
		t.Fatalf("saved canonical human note = %q (present=%t), want the submitted note persisted", canonical, present)
	}
}

// TestServeACPMCPResumeSurfaceUpdatesReachSubscriber pins that the notes and
// URL mutations which land through an opted-in ACP root's surface are published
// to subscribed clients. Both writer paths are covered: the helper's
// notes_agent_set and urls_add tools, and the owner wire verbs notes/human/set
// and urls/remove. The task arm is pinned by
// TestServeACPMCPResumeAcceptsTaskUpdatePush.
func TestServeACPMCPResumeSurfaceUpdatesReachSubscriber(t *testing.T) {
	f, _, entry, closeOwner := startResumableOptedInRoot(t)
	closeOwner()

	meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
	if err != nil {
		t.Fatalf("load session meta before resume: %v", err)
	}
	meta.HumanNote = "Resume human note before an edit."
	meta.AgentNote = "Resume agent note before an edit."
	meta.SessionURLs = []schema.SessionURL{{ID: "resume-update-url", URL: "https://example.invalid/resume-update"}}
	if err := schema.SaveSessionMeta(f.state, meta); err != nil {
		t.Fatalf("seed session meta before resume: %v", err)
	}

	client, resumed, closeResumed := f.resumeOptedInRoot(t, entry.SessionID)
	defer closeResumed()
	recorder := recordResumeNotifications(client)
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: resumed.WorkspaceRef, Subscribe: true}); err != nil {
		t.Fatalf("subscribe to the resumed thread: %v", err)
	}
	session := launchMCPHelperAfterBinding(t, requireEvenerStdio(t, f.recordedServers("session-resume-mcp.json")))
	defer session.close()
	initializeMCPHelper(t, session)

	hold := f.startHeldTurn(client, resumed)
	defer func() {
		if !t.Failed() {
			f.cancelHeldTurn(client, resumed, hold.Turn)
		}
	}()

	const (
		agentSurfaceNote = "Agent note set through the surface."
		humanWireNote    = "Human note set through the owner verb."
		addedSurfaceURL  = "https://example.invalid/surface-added"
	)
	if result, class, code := callNotesTool(t, session, 10, "notes_agent_set", map[string]any{"note": agentSurfaceNote}); class != mcpReplyResult || result.IsError {
		t.Fatalf("notes_agent_set after resume outcome = %q with code %d isError=%t, want a successful mutation",
			class, code, result.IsError)
	}
	if result, class, code := callNotesTool(t, session, 11, "urls_add", map[string]any{"url": addedSurfaceURL, "label": "surface"}); class != mcpReplyResult || result.IsError {
		t.Fatalf("urls_add after resume outcome = %q with code %d isError=%t, want a successful mutation",
			class, code, result.IsError)
	}
	if _, err := client.NotesHumanSet(t.Context(), appwire.NotesHumanSetParams{
		Ref:                resumed.WorkspaceRef,
		ExpectedInstanceID: resumed.SessionID,
		ClientMutationID:   "resume-human-note",
		Note:               humanWireNote,
	}); err != nil {
		t.Fatalf("notes/human/set after resume: %v", err)
	}
	if _, err := client.UrlsRemove(t.Context(), appwire.UrlsRemoveParams{
		Ref:                resumed.WorkspaceRef,
		ExpectedInstanceID: resumed.SessionID,
		ClientMutationID:   "resume-url-remove",
		ID:                 "resume-update-url",
	}); err != nil {
		t.Fatalf("urls/remove after resume: %v", err)
	}

	testwait.UntilSeen(t, "the surface update notifications", func() (bool, string) {
		agentNote := hasNotification(recorder, appwire.NotifyEvenerNotesUpdated, func(params appwire.NotesUpdatedParams) bool {
			return params.Ref == resumed.WorkspaceRef && params.AgentNote == agentSurfaceNote
		})
		humanNote := hasNotification(recorder, appwire.NotifyEvenerNotesUpdated, func(params appwire.NotesUpdatedParams) bool {
			return params.Ref == resumed.WorkspaceRef && params.HumanNote == humanWireNote
		})
		addedURL := hasNotification(recorder, appwire.NotifyEvenerUrlsUpdated, func(params appwire.UrlsUpdatedParams) bool {
			if params.Ref != resumed.WorkspaceRef {
				return false
			}
			for _, entry := range params.URLs {
				if entry.URL == addedSurfaceURL {
					return true
				}
			}
			return false
		})
		removedURL := hasNotification(recorder, appwire.NotifyEvenerUrlsUpdated, func(params appwire.UrlsUpdatedParams) bool {
			if params.Ref != resumed.WorkspaceRef {
				return false
			}
			for _, entry := range params.URLs {
				if entry.ID == "resume-update-url" {
					return false
				}
			}
			return true
		})
		return agentNote && humanNote && addedURL && removedURL,
			fmt.Sprintf("agent-note=%t human-note=%t added-url=%t removed-url=%t", agentNote, humanNote, addedURL, removedURL)
	})
}

// TestServeACPMCPResumePrefersCanonicalJournalHumanNoteOverStaleMeta pins that
// a resumed opted-in ACP root reads its human note from the canonical
// client-mutation journal rather than an older note left in session metadata,
// serving that canonical note on both thread/read and MCP notes_read.
func TestServeACPMCPResumePrefersCanonicalJournalHumanNoteOverStaleMeta(t *testing.T) {
	f, _, entry, closeOwner := startResumableOptedInRoot(t)
	closeOwner()

	// Write a stale human note in meta.json, then commit a newer canonical note
	// solely in the client-mutation journal.
	meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
	if err != nil {
		t.Fatalf("load session meta: %v", err)
	}
	meta.HumanNote = "stale meta human note"
	if err := schema.SaveSessionMeta(f.state, meta); err != nil {
		t.Fatalf("save stale meta: %v", err)
	}
	headless, err := agent.NewHeadlessClientMutationStore(f.state, entry.SessionID, agent.HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatalf("open headless mutation store: %v", err)
	}
	const wantCanonical = "canonical journal human note"
	if _, err := headless.SetHumanNote("canonical-note-1", wantCanonical); err != nil {
		t.Fatalf("commit canonical journal human note: %v", err)
	}

	client, resumed, closeResumed := f.resumeOptedInRoot(t, entry.SessionID)
	defer closeResumed()
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: resumed.WorkspaceRef})
	if err != nil {
		t.Fatalf("first thread/read after resume: %v", err)
	}
	if read.Thread.Evener.HumanNote != wantCanonical {
		t.Fatalf("resumed thread/read HumanNote = %q, want canonical journal note %q", read.Thread.Evener.HumanNote, wantCanonical)
	}

	session := launchMCPHelperAfterBinding(t, requireEvenerStdio(t, f.recordedServers("session-resume-mcp.json")))
	defer session.close()
	initializeMCPHelper(t, session)
	result, class, code := callNotesTool(t, session, 1, "notes_read", map[string]any{})
	if class != mcpReplyResult || result.IsError {
		t.Fatalf("notes_read outcome = %q code=%d isError=%t, want result", class, code, result.IsError)
	}
	var snapshot acpMCPNotesSnapshot
	if err := json.Unmarshal(result.StructuredContent, &snapshot); err != nil {
		t.Fatalf("decode notes_read snapshot: %v", err)
	}
	if snapshot.HumanNote != wantCanonical {
		t.Fatalf("notes_read HumanNote = %q, want canonical journal note %q", snapshot.HumanNote, wantCanonical)
	}
}

// TestServeACPMCPResumeSurvivesUnreadableNotesJournalAndRecovers pins that a
// corrupt shared-notes client-mutation journal does not abort resuming an
// opted-in ACP thread: the worker still registers and serves thread/read and
// evener/tasks/list, returns the storage error on notes/human/set, and
// recovers editing on the next call once the journal file is repaired without
// restarting the harness.
func TestServeACPMCPResumeSurvivesUnreadableNotesJournalAndRecovers(t *testing.T) {
	f, _, entry, closeOwner := startResumableOptedInRoot(t)
	closeOwner()

	seeded := seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "survive corrupt notes journal", Prompt: "keep tasks working"},
	}, 1)

	mutPath := filepath.Join(f.state, "mutations", entry.SessionID+".json")
	if err := os.MkdirAll(filepath.Dir(mutPath), 0o755); err != nil {
		t.Fatalf("create mutations dir: %v", err)
	}
	if err := os.WriteFile(mutPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt notes journal: %v", err)
	}

	client, resumed, closeResumed := f.resumeOptedInRoot(t, entry.SessionID)
	defer closeResumed()

	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: resumed.WorkspaceRef}); err != nil {
		t.Fatalf("thread/read on resumed ACP root with corrupt notes journal: %v", err)
	}
	tasksResp, err := client.TasksList(t.Context(), appwire.TaskListParams{Ref: resumed.WorkspaceRef})
	if err != nil {
		t.Fatalf("evener/tasks/list on resumed ACP root with corrupt notes journal: %v", err)
	}
	if len(tasksResp.Data) != len(seeded) {
		t.Fatalf("evener/tasks/list returned %d task(s), want %d", len(tasksResp.Data), len(seeded))
	}

	if _, err := client.NotesHumanSet(t.Context(), appwire.NotesHumanSetParams{
		Ref:                resumed.WorkspaceRef,
		ExpectedInstanceID: resumed.SessionID,
		ClientMutationID:   "corrupt-note-1",
		Note:               "blocked while corrupt",
	}); err == nil {
		t.Fatal("notes/human/set against corrupt notes journal succeeded, want storage error")
	}

	// Repair the journal by removing the corrupt file; the next edit must
	// recover on the same live worker without restarting the harness.
	if err := os.Remove(mutPath); err != nil {
		t.Fatalf("remove corrupt notes journal: %v", err)
	}
	const recoveredNote = "recovered after repair"
	resp, err := client.NotesHumanSet(t.Context(), appwire.NotesHumanSetParams{
		Ref:                resumed.WorkspaceRef,
		ExpectedInstanceID: resumed.SessionID,
		ClientMutationID:   "recovered-note-1",
		Note:               recoveredNote,
	})
	if err != nil {
		t.Fatalf("notes/human/set after repairing notes journal: %v", err)
	}
	if resp.Note != recoveredNote {
		t.Fatalf("recovered note = %q, want %q", resp.Note, recoveredNote)
	}
}
