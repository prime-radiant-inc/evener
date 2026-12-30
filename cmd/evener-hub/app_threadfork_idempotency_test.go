package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
)

const editedForkMessage = "second task, but smaller"

// forkForm is one of the three shapes of thread/fork over the session
// buildRPCParentSession writes, with what its finished child must hold.
type forkForm struct {
	name          string
	params        appwire.ThreadForkParams
	entries       int
	originalInput string
}

func forkForms(parentRef string) []forkForm {
	key := transcriptindex.ItemKey("turn_3", appwire.ThreadItemPosition{Entry: 3, Item: 0})
	return []forkForm{
		{name: "aside", params: appwire.ThreadForkParams{Ref: parentRef, Aside: true}, entries: 3},
		{name: "deferInput", params: appwire.ThreadForkParams{Ref: parentRef, SourceItemKey: key, DeferInput: true}, entries: 2, originalInput: "second task"},
		{name: "editedInput", params: appwire.ThreadForkParams{Ref: parentRef, SourceItemKey: key, EditedInput: editedForkMessage}, entries: 3},
	}
}

// forkMachine is one machine's saved state, which outlives each hub run on it.
type forkMachine struct {
	root      string
	stateDir  string
	stateRoot string
	parentID  string
}

func newForkMachine(t *testing.T) forkMachine {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-fork-0000000000")
	return forkMachine{root: root, stateDir: stateDir, stateRoot: t.TempDir(), parentID: buildRPCParentSession(t, stateDir)}
}

func (m forkMachine) ref() string { return "local:" + m.parentID }
func (m forkMachine) journalPath() string {
	return filepath.Join(m.stateRoot, "creations", "state.json")
}

// start runs a hub over the machine's saved state.
func (m forkMachine) start(t *testing.T, edit ...func(*hubcore.WebConfig)) *appwire.Client {
	t.Helper()
	cfg := hubcore.WebConfig{
		HubStateRoot: m.stateRoot,
		Past:         newRebuiltPastIndex(t, filepath.Join(m.root, "projects", "*")),
	}
	for _, apply := range edit {
		apply(&cfg)
	}
	hub := newHubRPCTestServer(t, testWebConfig(t, cfg))
	t.Cleanup(hub.Close)
	return dialHubRPCInitialized(t, hub)
}

// children lists the saved sessions that are not the parent.
func (m forkMachine) children(t *testing.T) []string {
	t.Helper()
	metas, err := filepath.Glob(filepath.Join(m.stateDir, "sessions", "*"+schema.SessionMetaSuffix))
	if err != nil {
		t.Fatal(err)
	}
	var children []string
	for _, path := range metas {
		if id := strings.TrimSuffix(filepath.Base(path), schema.SessionMetaSuffix); id != m.parentID {
			children = append(children, id)
		}
	}
	return children
}

// requireOnlyChild fails unless the machine holds one fork, the one resp names,
// holding what the form asked for.
func (m forkMachine) requireOnlyChild(t *testing.T, form forkForm, resp appwire.ThreadForkResponse) {
	t.Helper()
	if children := m.children(t); len(children) != 1 || children[0] != resp.Thread.ID {
		t.Fatalf("saved forks = %v, want only the answered %q", children, resp.Thread.ID)
	}
	if resp.Thread.Evener.Ref != "local:"+resp.Thread.ID || resp.OriginalInput != form.originalInput {
		t.Fatalf("answer = ref %q input %q, want the child's ref and input %q", resp.Thread.Evener.Ref, resp.OriginalInput, form.originalInput)
	}
	path := schema.SessionTranscriptPath(m.stateDir, resp.Thread.ID)
	if got := countTranscriptEntries(t, path); got != form.entries {
		t.Fatalf("fork holds %d entries, want %d", got, form.entries)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(raw), form.params.EditedInput); form.params.EditedInput != "" && got != 1 {
		t.Fatalf("the edited message is in the fork %d times, want once", got)
	}
}

// interceptForks replaces every fork writer with fn, which receives the real one.
func interceptForks(t *testing.T, fn func(write func() (string, string, error)) (string, string, error)) {
	t.Helper()
	oldFork, oldAt, oldAside := hubForkSession, hubForkSessionAt, hubAsideSession
	t.Cleanup(func() { hubForkSession, hubForkSessionAt, hubAsideSession = oldFork, oldAt, oldAside })
	hubForkSession = func(stateDir, parentID string, turn int, edited, label string, opts ...agent.ForkOption) (string, error) {
		id, _, err := fn(func() (string, string, error) {
			id, err := oldFork(stateDir, parentID, turn, edited, label, opts...)
			return id, "", err
		})
		return id, err
	}
	hubForkSessionAt = func(stateDir, parentID string, turn int, label string, opts ...agent.ForkOption) (string, string, error) {
		return fn(func() (string, string, error) { return oldAt(stateDir, parentID, turn, label, opts...) })
	}
	hubAsideSession = func(stateDir, parentID string, opts ...agent.ForkOption) (string, error) {
		id, _, err := fn(func() (string, string, error) {
			id, err := oldAside(stateDir, parentID, opts...)
			return id, "", err
		})
		return id, err
	}
}

func fork(t *testing.T, client *appwire.Client, params appwire.ThreadForkParams) appwire.ThreadForkResponse {
	t.Helper()
	resp, err := appwiretest.ThreadFork(t.Context(), client, params)
	if err != nil {
		t.Fatalf("ThreadFork: %v", err)
	}
	return resp
}

func TestThreadForkAskedAgainAnswersWithTheSameFork(t *testing.T) {
	for _, form := range forkForms("") {
		t.Run(form.name, func(t *testing.T) {
			m := newForkMachine(t)
			form.params.Ref = m.ref()
			form.params.ClientMutationID = "fork-1"
			client := m.start(t)
			first := fork(t, client, form.params)
			m.requireOnlyChild(t, form, first)
			for _, again := range []*appwire.Client{client, m.start(t)} {
				if resp := fork(t, again, form.params); resp.Thread.ID != first.Thread.ID {
					t.Fatalf("asked again: got %q, want %q", resp.Thread.ID, first.Thread.ID)
				} else {
					m.requireOnlyChild(t, form, resp)
				}
			}
			// A new id is a new request, and so is a request without one.
			form.params.ClientMutationID = "fork-2"
			second := fork(t, client, form.params)
			form.params.ClientMutationID = ""
			third := fork(t, client, form.params)
			fourth := fork(t, client, form.params)
			if children := m.children(t); len(children) != 4 || third.Thread.ID == fourth.Thread.ID || second.Thread.ID == first.Thread.ID {
				t.Fatalf("deliberate forks = %v, want four sessions", children)
			}
		})
	}
}

// interruptedFork restores the journal as it stood just before the real writer
// ran. Cut the resulting transcript at the desired write boundary, keeping its
// original header, timestamps, inherited authorship and delivery IDs.
func (m forkMachine) interruptedFork(t *testing.T, form forkForm, published bool) (string, []byte) {
	t.Helper()
	var journal []byte
	var capture sync.Once
	interceptForks(t, func(write func() (string, string, error)) (string, string, error) {
		capture.Do(func() {
			var err error
			if journal, err = os.ReadFile(m.journalPath()); err != nil {
				t.Errorf("no durable record before the child's files: %v", err)
			}
		})
		return write()
	})
	id := fork(t, m.start(t), form.params).Thread.ID
	capture.Do(func() { t.Fatal("writer not reached") })
	if err := os.WriteFile(m.journalPath(), journal, 0o600); err != nil {
		t.Fatal(err)
	}
	if !published {
		if err := os.Remove(schema.SessionMetaPath(m.stateDir, id)); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(schema.SessionsDir(m.stateDir), id+schema.SessionMetaLockSuffix)); err != nil {
			t.Fatal(err)
		}
	}
	body, err := os.ReadFile(schema.SessionTranscriptPath(m.stateDir, id))
	if err != nil {
		t.Fatal(err)
	}
	return id, body
}

func TestThreadForkFindsTheForkAHubThatDiedLeft(t *testing.T) {
	for _, form := range forkForms("") {
		for _, cut := range []string{"header", "one entry", "torn inherited entry", "all entries", "whole child"} {
			t.Run(form.name+"/"+cut, func(t *testing.T) {
				m := newForkMachine(t)
				form.params.Ref = m.ref()
				form.params.ClientMutationID = "fork-crash"
				id, body := m.interruptedFork(t, form, cut == "whole child")
				path := schema.SessionTranscriptPath(m.stateDir, id)
				created := readForkTranscriptHeader(t, path).CreatedAt
				lines := bytes.SplitAfter(body, []byte{'\n'})
				end := len(body)
				switch cut {
				case "header":
					end = len(lines[0])
				case "one entry":
					end = len(lines[0]) + len(lines[1])
				case "torn inherited entry":
					end = len(lines[0]) + len(lines[1]) + len(lines[2])/2
				}
				want := body
				if end < len(body) {
					if err := os.Truncate(path, int64(end)); err != nil {
						t.Fatal(err)
					}
					if form.params.EditedInput != "" {
						// A missing final delivery gets a fresh timestamp and ID.
						want = body[:len(body)-len(lines[3])]
					}
				}
				for attempt := range 2 {
					resp := fork(t, m.start(t), form.params)
					if resp.Thread.ID != id {
						t.Fatalf("answer = %q, want the original fork %q", resp.Thread.ID, id)
					}
					m.requireOnlyChild(t, form, resp)
					meta, err := schema.LoadSessionMeta(m.stateDir, id)
					if err != nil || !meta.CreatedAt.Equal(created) || meta.TurnCount != 1 || meta.AcceptedInputTurns != form.entries-1 || meta.Revision != 1 {
						t.Fatalf("recovered meta: created=%v turns=%d inputs=%d revision=%d: %v", meta.CreatedAt, meta.TurnCount, meta.AcceptedInputTurns, meta.Revision, err)
					}
					got, err := os.ReadFile(path)
					newDelivery := attempt == 0 && end < len(body) && form.params.EditedInput != ""
					if err != nil || !bytes.HasPrefix(got, want) || !newDelivery && len(got) != len(want) {
						t.Fatalf("changed recorded bytes after restart at %d/%d: %v", end, len(body), err)
					}
					want = got
				}
			})
		}
	}
}

func TestThreadForkRetainsKeyAfterUnpublishedWrite(t *testing.T) {
	m := newForkMachine(t)
	form := forkForms(m.ref())[2]
	form.params.ClientMutationID = "uncertain-fork"
	var first sync.Once
	var original string
	interceptForks(t, func(write func() (string, string, error)) (string, string, error) {
		id, input, err := write()
		first.Do(func() {
			original = id
			if err != nil || os.Remove(schema.SessionMetaPath(m.stateDir, id)) != nil {
				t.Errorf("could not interrupt child %s: %v", id, err)
			}
			err = os.ErrClosed
		})
		return id, input, err
	})
	_, err := appwiretest.ThreadFork(t.Context(), m.start(t), form.params)
	if _, data := wireErrorData(t, err); data.MutationOutcome != appwire.MutationOutcomeUnknown {
		t.Errorf("lost the creation record: %s", data.MutationOutcome)
	}
	got := fork(t, m.start(t), form.params)
	if got.Thread.ID != original {
		t.Fatalf("retried as %q instead of %q", got.Thread.ID, original)
	}
	m.requireOnlyChild(t, form, got)
}

func TestThreadForkRefusesConflictingPublication(t *testing.T) {
	for _, conflict := range []string{"unrelated root", "delegate", "different branch"} {
		t.Run(conflict, func(t *testing.T) {
			m := newForkMachine(t)
			form := forkForms(m.ref())[2]
			form.params.ClientMutationID = "fork-conflict"
			id, _ := m.interruptedFork(t, form, false)
			meta := schema.SessionMeta{ID: id}
			switch conflict {
			case "delegate":
				meta.ParentSessionID, meta.DivergenceTurn, meta.IsSubagent = m.parentID, 3, true
			case "different branch":
				meta.ParentSessionID, meta.DivergenceTurn = m.parentID, 1
			}
			if err := schema.SaveSessionMeta(m.stateDir, meta); err != nil {
				t.Fatal(err)
			}
			journal, err := os.ReadFile(m.journalPath())
			if err != nil {
				t.Fatal(err)
			}
			resp, err := appwiretest.ThreadFork(t.Context(), m.start(t), form.params)
			if err == nil {
				t.Errorf("accepted another publication as %s", resp.Thread.ID)
			} else if _, data := wireErrorData(t, err); data.MutationOutcome != appwire.MutationOutcomeUnknown || data.ClientMutationID != form.params.ClientMutationID {
				t.Errorf("lost uncertain fork: %+v", data)
			}
			if got, err := os.ReadFile(m.journalPath()); err != nil || !bytes.Equal(got, journal) {
				t.Fatalf("changed pending creation record: %v", err)
			}
		})
	}
}

func TestThreadForkRetryProtectsAnotherOwner(t *testing.T) {
	for _, owner := range []string{"other child", "other parent", "other prompt", "other inherited input", "other edit", "joined writer", "active writer", "metadata writer"} {
		t.Run(owner, func(t *testing.T) {
			m := newForkMachine(t)
			form := forkForms(m.ref())[2]
			form.params.ClientMutationID = "fork-owner"
			id, body := m.interruptedFork(t, form, false)
			path := schema.SessionTranscriptPath(m.stateDir, id)
			var release func()
			switch owner {
			case "metadata writer":
				body = body[:bytes.IndexByte(body, '\n')+1]
				unlock, err := schema.LockFile(filepath.Join(schema.SessionsDir(m.stateDir), id+schema.SessionMetaLockSuffix))
				if err != nil {
					t.Fatal(err)
				}
				release = sync.OnceFunc(unlock)
				defer release()
			case "other child", "other parent", "other prompt":
				h := readForkTranscriptHeader(t, path)
				switch owner {
				case "other child":
					h.SessionID = m.parentID
				case "other parent":
					h.ParentSessionID = id
				case "other prompt":
					h.SystemPrompt = "another owner's prompt"
				}
				var err error
				body, err = json.Marshal(h)
				if err != nil {
					t.Fatal(err)
				}
				body = append(body, '\n')
			case "other inherited input":
				body = bytes.Replace(body, []byte("first task"), []byte("other task"), 1)
			case "other edit":
				body = bytes.Replace(body, []byte(form.params.EditedInput), []byte("other edit"), 1)
			}
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if owner == "active writer" || owner == "joined writer" {
				w, _, err := transcript.OpenWriterForSession(path, id)
				if err != nil {
					t.Fatal(err)
				}
				defer w.Close()
				if owner == "active writer" {
					release = func() {
						if err := w.Close(); err != nil {
							t.Fatal(err)
						}
					}
				} else {
					if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("after the fork")), transcript.RecordOptions{Door: transcript.DoorSynced}); err != nil {
						t.Fatal(err)
					}
					if err := w.Close(); err != nil {
						t.Fatal(err)
					}
					if body, err = os.ReadFile(path); err != nil {
						t.Fatal(err)
					}
				}
			}
			for range 2 {
				resp, err := appwiretest.ThreadFork(t.Context(), m.start(t), form.params)
				if err == nil {
					t.Errorf("adopted or duplicated an owned child as %q", resp.Thread.ID)
				} else if _, data := wireErrorData(t, err); data.MutationOutcome != appwire.MutationOutcomeUnknown || data.ClientMutationID != form.params.ClientMutationID {
					t.Errorf("retry lost the key or claimed no child: %+v", data)
				}
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) || len(m.children(t)) != 0 {
					t.Fatalf("owner's transcript or publication changed: %v, children %v", err, m.children(t))
				}
			}
			if release != nil {
				release()
				if got := fork(t, m.start(t), form.params); got.Thread.ID != id {
					t.Fatalf("after release got %q, want %q", got.Thread.ID, id)
				} else {
					m.requireOnlyChild(t, form, got)
				}
			}
		})
	}
}

// TestThreadForkFailingAfterTheForkIsWholeStillAnswersIt covers a step after
// the child's meta failing: the session exists, so it is the answer.
func TestThreadForkFailingAfterTheForkIsWholeStillAnswersIt(t *testing.T) {
	m := newForkMachine(t)
	form := forkForms(m.ref())[1]
	form.params.ClientMutationID = "fork-late-failure"
	interceptForks(t, func(write func() (string, string, error)) (string, string, error) {
		if _, _, err := write(); err != nil {
			t.Errorf("write fork: %v", err)
		}
		return "", "", errors.New("label could not be saved")
	})
	m.requireOnlyChild(t, form, fork(t, m.start(t), form.params))
}

func TestThreadForkTwiceAtOnceMakesOneFork(t *testing.T) {
	for _, form := range forkForms("") {
		t.Run(form.name, func(t *testing.T) {
			m := newForkMachine(t)
			form.params.Ref = m.ref()
			form.params.ClientMutationID = "fork-twice"
			waiting := make(chan struct{})
			store, err := hubcore.NewCreationStoreForTest(m.stateRoot, sync.OnceFunc(func() { close(waiting) }))
			if err != nil {
				t.Fatal(err)
			}
			writing := make(chan struct{})
			interceptForks(t, func(write func() (string, string, error)) (string, string, error) {
				close(writing) // a second write would close it again and panic
				select {
				case <-waiting:
				case <-time.After(10 * time.Second):
					t.Error("the second request never waited for the first")
				}
				return write()
			})
			hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{
				HubStateRoot:  m.stateRoot,
				CreationStore: store,
				Past:          newRebuiltPastIndex(t, filepath.Join(m.root, "projects", "*")),
			}))
			defer hub.Close()
			// One connection answers its requests in order; two pressing at once are two.
			client, other := dialHubRPCInitialized(t, hub), dialHubRPCInitialized(t, hub)
			type outcome struct {
				resp appwire.ThreadForkResponse
				err  error
			}
			first := make(chan outcome, 1)
			go func() {
				resp, err := appwiretest.ThreadFork(context.Background(), other, form.params)
				first <- outcome{resp, err}
			}()
			<-writing
			second := fork(t, client, form.params)
			got := <-first
			if got.err != nil || got.resp.Thread.ID != second.Thread.ID {
				t.Fatalf("answers = %q, %v and %q, want the same fork", got.resp.Thread.ID, got.err, second.Thread.ID)
			}
			m.requireOnlyChild(t, form, second)
			m.requireOnlyChild(t, form, got.resp)
		})
	}
}

func TestThreadForkRefusesTheSameIDWithOtherParameters(t *testing.T) {
	m := newForkMachine(t)
	client := m.start(t)
	forms := forkForms(m.ref())
	forms[0].params.ClientMutationID = "fork-reused"
	first := fork(t, client, forms[0].params)
	for _, form := range forms[1:] {
		form.params.ClientMutationID = "fork-reused"
		_, err := appwiretest.ThreadFork(t.Context(), client, form.params)
		wire, data := wireErrorData(t, err)
		if wire.Code != appwire.CodeConflict || data.EvenerErrorInfo != appwire.ErrorConflictingMutationID || data.MutationOutcome != appwire.MutationOutcomeNotAccepted || data.ClientMutationID != "fork-reused" {
			t.Fatalf("%s: wire=%+v data=%+v, want a refused conflict", form.name, wire, data)
		}
	}
	_, err := appwiretest.ThreadStart(t.Context(), client, appwire.ThreadStartParams{ClientMutationID: "fork-reused", Model: "openai/gpt-5", CWD: t.TempDir()})
	if wire, _ := wireErrorData(t, err); wire.Code != appwire.CodeConflict {
		t.Fatalf("a start under a fork's id: %+v, want a conflict", wire)
	}
	if children := m.children(t); len(children) != 1 || children[0] != first.Thread.ID {
		t.Fatalf("saved forks = %v, want only the first", children)
	}
}

// TestThreadForkDeletedSinceIsNotBroughtBack deletes the fork after the hub
// recorded it as finished and, separately, before it could.
func TestThreadForkDeletedSinceIsNotBroughtBack(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		for _, fenced := range []bool{true, false} {
			if !recorded && !fenced {
				continue // Files gone with no deletion record are an unfinished fork's.
			}
			m := newForkMachine(t)
			form := forkForms(m.ref())[1]
			form.params.ClientMutationID = "fork-deleted"
			var journal []byte
			interceptForks(t, func(write func() (string, string, error)) (string, string, error) {
				journal, _ = os.ReadFile(m.journalPath())
				return write()
			})
			first := fork(t, m.start(t), form.params)
			if !recorded {
				if err := os.WriteFile(m.journalPath(), journal, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			deletions, err := hubcore.NewDeletionStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if fenced {
				if _, err := deletions.Begin("project-fork-0000000000", []hubcore.DeletionTarget{{Ref: first.Thread.Evener.Ref, ThreadID: first.Thread.ID}}); err != nil {
					t.Fatal(err)
				}
			}
			// Remove the files without manufacturing a deletion record in the unfenced case.
			release, err := transcript.GuardRemoval(schema.SessionTranscriptPath(m.stateDir, first.Thread.ID))
			if err != nil {
				t.Fatal(err)
			}
			err = removeFlatProjectSessionArtifacts(schema.SessionsDir(m.stateDir), first.Thread.ID)
			release()
			if err != nil {
				t.Fatal(err)
			}
			_, err = appwiretest.ThreadFork(t.Context(), m.start(t, func(cfg *hubcore.WebConfig) { cfg.DeletionStore = deletions }), form.params)
			if _, data := wireErrorData(t, err); data.MutationOutcome != appwire.MutationOutcomeTargetDeleted || data.ClientMutationID != "fork-deleted" {
				t.Fatalf("recorded=%v fenced=%v: %+v, want targetDeleted", recorded, fenced, data)
			}
			if children := m.children(t); len(children) != 0 {
				t.Fatalf("deleted fork came back as %v", children)
			}
		}
	}
}

// TestThreadForkRefusalLeavesTheIDFree: a refused fork made nothing, so once
// the reason is gone the same request makes the fork.
func TestThreadForkRefusalLeavesTheIDFree(t *testing.T) {
	m := newForkMachine(t)
	form := forkForms(m.ref())[2]
	form.params.ClientMutationID = "fork-refused"
	refuse := true
	interceptForks(t, func(write func() (string, string, error)) (string, string, error) {
		if refuse {
			return "", "", agent.ErrDivergencePositionOutOfRange
		}
		return write()
	})
	client := m.start(t)
	_, err := appwiretest.ThreadFork(t.Context(), client, form.params)
	wire, data := wireErrorData(t, err)
	if wire.Code != appwire.CodeInvalidParams || data.MutationOutcome != appwire.MutationOutcomeNotAccepted || data.ClientMutationID != "fork-refused" {
		t.Fatalf("wire=%+v data=%+v, want a refusal that was not accepted", wire, data)
	}
	refuse = false
	m.requireOnlyChild(t, form, fork(t, client, form.params))
}

func TestThreadForkIDReachesOnlyARemoteHubThatAnnouncesIt(t *testing.T) {
	for _, capable := range []bool{true, false} {
		m := newForkMachine(t)
		form := forkForms("remote-a:" + m.parentID)[1]
		form.params.ClientMutationID = "fork-remote"

		var far *appwire.Client
		var seen []string
		if capable {
			far = m.start(t)
		} else {
			older := appserver.NewServer(appserver.ServerConfig{ServerName: "older", SourceID: "local", Features: appwire.FeatureSet{ForkFromTurn: true}})
			appserver.HandleTyped(older.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: m.parentID, SessionID: m.parentID, Source: "local", Evener: appwire.EvenerThread{Ref: params.Ref, Capabilities: appwire.ThreadCapabilities{ForkFromTurn: true}}}}, nil
			})
			appserver.HandleTyped(older.Router(), appwire.MethodThreadFork, func(_ context.Context, params appwire.ThreadForkParams) (appwire.ThreadForkResponse, error) {
				raw, _ := json.Marshal(params)
				seen = append(seen, string(raw))
				return forkThreadResponse("child", "second task"), nil
			})
			server := httptest.NewServer(http.HandlerFunc(older.ServeWebSocket))
			t.Cleanup(server.Close)
			far = dialHubRPCInitialized(t, server)
		}
		near := newForkMachine(t).start(t, func(cfg *hubcore.WebConfig) {
			cfg.RemoteHosts = []hostreg.Host{{Name: "remote-a", SSH: "remote-a.example"}}
			cfg.RemoteHostClient = func(context.Context, string) (*appwire.Client, error) { return far, nil }
			cfg.RemoteHostClientIfAttached = func(string) (*appwire.Client, bool) { return far, true }
		})
		first, second := fork(t, near, form.params), fork(t, near, form.params)
		if first.Thread.Evener.Ref != second.Thread.Evener.Ref || !strings.HasPrefix(first.Thread.Evener.Ref, "remote-a:") {
			t.Fatalf("capable=%v: refs %q and %q", capable, first.Thread.Evener.Ref, second.Thread.Evener.Ref)
		}
		if capable {
			if children := m.children(t); len(children) != 1 || "remote-a:"+children[0] != first.Thread.Evener.Ref {
				t.Fatalf("far machine's forks = %v, want one", children)
			}
			continue
		}
		if len(seen) != 2 || strings.Contains(strings.Join(seen, ""), "clientMutationId") {
			t.Fatalf("an older far hub was sent %v", seen)
		}
	}
}

func TestThreadForkIdempotencyIsAnnouncedWithItsStore(t *testing.T) {
	m := newForkMachine(t)
	params := forkForms(m.ref())[0].params
	params.ClientMutationID = "fork-no-store"
	if err := os.MkdirAll(filepath.Dir(m.journalPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if !m.start(t).Features().ThreadForkIdempotency {
		t.Fatal("a hub with a creation store does not announce the feature")
	}
	if err := os.WriteFile(m.journalPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := m.start(t)
	if client.Features().ThreadForkIdempotency {
		t.Fatal("a hub without a usable creation store announces the feature")
	}
	_, err := appwiretest.ThreadFork(t.Context(), client, params)
	if _, data := wireErrorData(t, err); data.MutationOutcome != appwire.MutationOutcomeUnknown || len(m.children(t)) != 0 {
		t.Fatalf("data=%+v children=%v, want an unknown outcome and no fork", data, m.children(t))
	}
	params.ClientMutationID = ""
	fork(t, client, params)
}
