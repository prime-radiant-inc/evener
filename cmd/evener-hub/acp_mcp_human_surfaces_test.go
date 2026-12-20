package hub

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// These tests pin the hub-side end-to-end contract of an opted-in ACP root's
// shared-notes surfaces. The worker is the real evener binary spawned by a
// real hub over a fixture ACP peer, so the notes/urls calls, their receipts,
// the persisted whiteboard and the thread read all cross the hub's own relay.
// The harness registry is the same [mcp.fixture] overlay the serve-side
// registration tests use; a root without it is the control.
//
// No assertion reads human-readable copy. A handler that does not answer a
// result is observed as a wire error, and a missing receipt is observed as an
// absent list entry.

const acpMCPHubHarness = "fixture"

// bootACPMPCHubStack starts a real hub over the built evener binary with one
// fixture ACP harness installed. The hub's HOME is isolated, so its
// acp-harnesses.toml is the fixture's own, and the worker it spawns resolves
// the same profile. It returns the stack, the host state root the worker
// writes its session metadata under, and the installed harness path (a test
// may rewrite the profile between a start and a resume).
func bootACPMPCHubStack(t *testing.T, optedIn bool, peerMode string) (hubStack, string, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the hub and a detached ACP worker")
	}
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	bin := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	peer := daemonRetirementHelperBinary(t)
	home := t.TempDir()
	state := filepath.Join(home, "state", "evener")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(home, "acp-fixture")
	if err := os.Symlink(peer, installed); err != nil {
		t.Fatal(err)
	}
	writeACPMPCHarnessProfile(t, state, installed, peerMode, optedIn)
	env := append(tutorialChildEnvironment(t, home), "PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR="+t.TempDir())
	stack := startHubStackWithOptions(t, "", "", bin, hubStackOptions{ChildEnv: env})
	return stack, state, installed
}

// writeACPMPCHarnessProfile rewrites the fixture profile. The opt-in is the
// [mcp.fixture] tools overlay the serve-side tests use; the peer mode decides
// whether the harness advertises session resume.
func writeACPMPCHarnessProfile(t *testing.T, stateDir, installed, peerMode string, optedIn bool) {
	t.Helper()
	body := fmt.Sprintf("[[harness]]\nid=%q\ncommand=%q\nargs=['-test.run=^TestServeACPWirePeer$','--',%q]\n", acpMCPHubHarness, installed, peerMode)
	if optedIn {
		body += "\n[mcp.fixture]\ntools = true\n"
	}
	if err := os.WriteFile(filepath.Join(stateDir, "acp-harnesses.toml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

// startACPMPCHubThread starts one ACP thread through the hub, completes one
// turn so the binding is committed and the worker is idle, and returns the
// thread's ref, owner instance, session id and the completed turn's id.
func startACPMPCHubThread(ctx context.Context, t *testing.T, client *appwire.Client, stack hubStack) (ref, owner, sessionID, turnID string) {
	t.Helper()
	const prompt = "acp-mcp-human-surfaces"
	params := appwire.ThreadStartParams{
		Harness:          acpMCPHubHarness,
		CWD:              stack.workDir,
		ClientMutationID: prompt,
		Input:            []appwire.InputItem{{Type: "text", Text: prompt}},
	}
	first, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, params)
	if err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	ref, owner = first.Thread.Evener.Ref, first.Thread.Evener.InstanceID
	parsed, err := appwire.ParseRef(ref)
	if err != nil {
		t.Fatalf("parse thread ref %q: %v", ref, err)
	}
	sessionID = parsed.ThreadID
	turnID = first.Turn.ID
	if owner == "" || sessionID == "" || turnID == "" {
		t.Fatalf("started ACP thread: ref=%q owner=%q session=%q turn=%q", ref, owner, sessionID, turnID)
	}
	awaitACPMPCHubEcho(ctx, t, client, ref, owner, turnID, prompt)
	return ref, owner, sessionID, turnID
}

// awaitACPMPCHubEcho waits until the owner's completed turn carries the
// fixture peer's echo, so the next assertion runs on a settled idle worker.
func awaitACPMPCHubEcho(ctx context.Context, t *testing.T, client *appwire.Client, ref, owner, turnID, prompt string) {
	t.Helper()
	testwait.Until(t, "completed ACP echo through the hub", func() bool {
		read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull)})
		if err != nil || read.Thread.Evener.InstanceID != owner {
			return false
		}
		for _, turn := range read.Thread.Turns {
			if turn.ID != turnID || turn.Status != "completed" {
				continue
			}
			for _, item := range turn.Items {
				if item.Text == "echo:"+prompt {
					return true
				}
			}
		}
		return false
	})
}

// waitACPMPCMetaSettled waits for the worker's post-turn settle. The settle is
// a load-modify-save over the same session metadata a test seeds, so seeding
// ahead of it can be overwritten.
func waitACPMPCMetaSettled(t *testing.T, projectStateDir, sessionID string) {
	t.Helper()
	testwait.Until(t, "the worker's post-turn session meta settle", func() bool {
		meta, err := schema.LoadSessionMeta(projectStateDir, sessionID)
		return err == nil && meta.TurnCount >= 1
	})
}

// acpSessionProjectDir finds the project state directory the hub's spawner
// gave the worker (it is the --state-dir the session metadata lives under).
// The spawner derives it from the isolated HOME rather than the test process's
// environment, so it is located by the session layout instead of re-deriving
// the project hash.
func acpSessionProjectDir(t *testing.T, stateRoot, sessionID string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(stateRoot, "projects", "*", "sessions", sessionID))
	if err != nil {
		t.Fatalf("locate the session's project state dir: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("session %s appears under %d project state dirs (%v), want one", sessionID, len(matches), matches)
	}
	return filepath.Dir(filepath.Dir(matches[0]))
}

// seedACPMPCMeta applies one mutation to a settled session's persisted
// metadata.
func seedACPMPCMeta(t *testing.T, projectStateDir, sessionID string, mutate func(*schema.SessionMeta)) {
	t.Helper()
	meta, err := schema.LoadSessionMeta(projectStateDir, sessionID)
	if err != nil {
		t.Fatalf("load session meta: %v", err)
	}
	mutate(&meta)
	if err := schema.SaveSessionMeta(projectStateDir, meta); err != nil {
		t.Fatalf("save session meta: %v", err)
	}
}

func sessionURLPresent(meta schema.SessionMeta, id string) bool {
	for _, entry := range meta.SessionURLs {
		if entry.ID == id {
			return true
		}
	}
	return false
}

// TestHubACPMCPLiveHumanSurfacesReflect pins a live opted-in ACP root's human
// verbs through the hub: notes/human/set and urls/remove answer, the
// persisted whiteboard is the canonical note the reply reports, the removed
// URL is gone, and evener/mutation/status answers both receipts with a
// reflected projection once the note steering has been consumed at a turn
// boundary.
func TestHubACPMCPLiveHumanSurfacesReflect(t *testing.T) {
	stack, state, _ := bootACPMPCHubStack(t, true, "acp-wire-resumable-peer")
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	client := stack.dialRPC(ctx, t)
	ref, owner, sessionID, _ := startACPMPCHubThread(ctx, t, client, stack)
	projectStateDir := acpSessionProjectDir(t, state, sessionID)
	waitACPMPCMetaSettled(t, projectStateDir, sessionID)

	const urlID = "hub-live-url"
	seedACPMPCMeta(t, projectStateDir, sessionID, func(meta *schema.SessionMeta) {
		meta.SessionURLs = append(meta.SessionURLs, schema.SessionURL{ID: urlID, URL: "https://example.invalid/hub-live"})
	})

	const noteID = "hub-live-human-note"
	// The canonical form is the native whiteboard's: control characters
	// stripped, line endings normalized, runs of spaces collapsed, outer blank
	// lines dropped.
	const noteInput = "  Fixing  the importer.\r\n\n\nNow: check the hub.\nNext: report back.  \n"
	const wantNote = "Fixing the importer.\n\nNow: check the hub.\nNext: report back."

	note, err := client.NotesHumanSet(ctx, appwire.NotesHumanSetParams{
		Ref:                ref,
		ExpectedInstanceID: owner,
		ClientMutationID:   noteID,
		Note:               noteInput,
	})
	if err != nil {
		t.Fatalf("notes/human/set through the hub on a live opted-in ACP root: %v", err)
	}
	if note.Note != wantNote {
		t.Fatalf("notes/human/set answered note %q, want the canonical %q", note.Note, wantNote)
	}
	if _, err := client.UrlsRemove(ctx, appwire.UrlsRemoveParams{
		Ref:                ref,
		ExpectedInstanceID: owner,
		ClientMutationID:   "hub-live-urls-remove",
		ID:                 urlID,
	}); err != nil {
		t.Fatalf("urls/remove through the hub on a live opted-in ACP root: %v", err)
	}

	meta, err := schema.LoadSessionMeta(projectStateDir, sessionID)
	if err != nil {
		t.Fatalf("load persisted session meta: %v", err)
	}
	canonicalNote, present, err := agent.ReadCanonicalHumanNote(projectStateDir, sessionID)
	if err != nil || !present || canonicalNote != wantNote {
		t.Errorf("persisted canonical HumanNote = %q (present=%t, err=%v), want %q", canonicalNote, present, err, wantNote)
	}
	if sessionURLPresent(meta, urlID) {
		t.Errorf("persisted SessionURLs still holds %q after urls/remove: %+v", urlID, meta.SessionURLs)
	}

	status, err := clientRequest[appwire.MutationStatusResponse](ctx, client, appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{
		Ref:               ref,
		ClientMutationIDs: []string{noteID, "hub-live-urls-remove"},
	})
	if err != nil {
		t.Fatalf("evener/mutation/status through the hub: %v", err)
	}
	receiptsByID := func() map[string]appwire.MutationReceipt {
		byID := make(map[string]appwire.MutationReceipt, len(status.Receipts))
		for _, receipt := range status.Receipts {
			byID[receipt.ClientMutationID] = receipt
		}
		return byID
	}
	testwait.Until(t, "human-note steering consumed at a turn boundary", func() bool {
		byID := receiptsByID()
		receipt, ok := byID[noteID]
		return ok && receipt.ProjectionState == appwire.MutationProjectionReflected
	})
	byID := receiptsByID()
	for _, id := range []string{noteID, "hub-live-urls-remove"} {
		receipt, ok := byID[id]
		if !ok {
			t.Errorf("evener/mutation/status omits the live human receipt %q: %+v", id, status.Receipts)
			continue
		}
		if receipt.ProjectionState != appwire.MutationProjectionReflected {
			t.Errorf("receipt %q projection = %q, want reflected", id, receipt.ProjectionState)
		}
		if receipt.Disposition != appwire.MutationDispositionReplayed {
			t.Errorf("receipt %q disposition = %q, want replayed", id, receipt.Disposition)
		}
	}
}

// TestHubACPMCPHumanSurfacesAnswerOnFailedResume pins the history-only resume:
// an opted-in ACP root whose harness cannot restore its session still serves
// its saved whiteboard through the hub read, and its note and URL handlers
// still answer so the saved notes stay human-editable.
func TestHubACPMCPHumanSurfacesAnswerOnFailedResume(t *testing.T) {
	stack, state, installed := bootACPMPCHubStack(t, true, "acp-wire-resumable-peer")
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	client := stack.dialRPC(ctx, t)
	ref, _, sessionID, _ := startACPMPCHubThread(ctx, t, client, stack)
	projectStateDir := acpSessionProjectDir(t, state, sessionID)
	waitACPMPCMetaSettled(t, projectStateDir, sessionID)

	if _, err := clientRequest[appwire.EmptyResponse](ctx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
		t.Fatalf("shut down the live ACP owner: %v", err)
	}
	testwait.Until(t, "the live ACP owner retired", func() bool {
		entries, err := rendezvous.ListStrict(filepath.Join(stack.home, "state", "evener", "run"))
		return err == nil && len(entries) == 0
	})

	// With no owner running, seed the saved whiteboard a live human edit would
	// have left in the session metadata.
	const savedNote = "Saved: keep this.\nNext: edit after resume."
	const savedURLID = "hub-resume-url"
	seedACPMPCMeta(t, projectStateDir, sessionID, func(meta *schema.SessionMeta) {
		meta.HumanNote = savedNote
		meta.SessionURLs = append(meta.SessionURLs, schema.SessionURL{ID: savedURLID, URL: "https://example.invalid/hub-resume"})
	})
	// A harness that advertises no session resume makes the worker's resume
	// fail after it has bound the surfaces; the owner keeps serving history.
	writeACPMPCHarnessProfile(t, state, installed, "acp-wire-peer", true)
	resumed, err := clientRequest[appwire.ThreadResumeResponse](ctx, client, appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: ref})
	if err != nil {
		t.Fatalf("resume the opted-in ACP root through the hub: %v", err)
	}
	if resumed.Thread.Evener.Failure == nil {
		t.Fatalf("resumed thread carries no harness failure envelope: %+v", resumed.Thread.Evener)
	}

	read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true})
	if err != nil {
		t.Errorf("thread/read on the history-only resume: %v", err)
	} else if read.Thread.Evener.HumanNote != savedNote {
		t.Errorf("thread/read HumanNote = %q, want the persisted %q", read.Thread.Evener.HumanNote, savedNote)
	}

	note, err := client.NotesHumanSet(ctx, appwire.NotesHumanSetParams{
		Ref:                ref,
		ExpectedInstanceID: sessionID,
		ClientMutationID:   "hub-resume-note",
		Note:               "Edited after resume.",
	})
	if err != nil {
		t.Errorf("notes/human/set on the history-only resume: %v", err)
	} else if note.Note != "Edited after resume." {
		t.Errorf("notes/human/set answered %q, want the submitted %q", note.Note, "Edited after resume.")
	}
	if _, err := client.UrlsRemove(ctx, appwire.UrlsRemoveParams{
		Ref:                ref,
		ExpectedInstanceID: sessionID,
		ClientMutationID:   "hub-resume-urls-remove",
		ID:                 savedURLID,
	}); err != nil {
		t.Errorf("urls/remove on the history-only resume: %v", err)
	}
}

// TestHubACPMCPHumanSurfacesAbsentWithoutOptIn is the control: a live ACP
// root whose profile did not opt in keeps today's behavior, where the hub's
// shared-notes relay has no surface to reach.
func TestHubACPMCPHumanSurfacesAbsentWithoutOptIn(t *testing.T) {
	stack, _, _ := bootACPMPCHubStack(t, false, "acp-wire-peer")
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	client := stack.dialRPC(ctx, t)
	ref, owner, _, _ := startACPMPCHubThread(ctx, t, client, stack)

	if _, err := client.NotesHumanSet(ctx, appwire.NotesHumanSetParams{
		Ref:                ref,
		ExpectedInstanceID: owner,
		ClientMutationID:   "hub-control-note",
		Note:               "must not land",
	}); err == nil {
		t.Error("notes/human/set succeeded on a live ACP root that did not opt in")
	}
	if _, err := client.UrlsRemove(ctx, appwire.UrlsRemoveParams{
		Ref:                ref,
		ExpectedInstanceID: owner,
		ClientMutationID:   "hub-control-urls-remove",
		ID:                 "absent",
	}); err == nil {
		t.Error("urls/remove succeeded on a live ACP root that did not opt in")
	}
}
