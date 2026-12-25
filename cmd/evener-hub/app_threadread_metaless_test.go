package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

// savedDelegates is one project whose root session owns a settled delegate and
// a settled delegate of that delegate.
type savedDelegates struct {
	root, stateDir              string
	rootID, childID, grandchild string
}

func seedSavedDelegates(t *testing.T) savedDelegates {
	t.Helper()
	root := t.TempDir()
	s := savedDelegates{
		root: root, stateDir: filepath.Join(root, "projects", "delegates-0000000000"),
		rootID: identifier.MustNewSessionID(), childID: identifier.MustNewSessionID(), grandchild: identifier.MustNewSessionID(),
	}
	buildRPCSessionWithWorkingDir(t, s.stateDir, s.rootID, t.TempDir())
	s.writeDelegate(t, s.stateDir, s.childID, s.rootID)
	s.writeDelegate(t, s.stateDir, s.grandchild, s.childID)
	s.writeJournal(t, s.childID, s.grandchild)
	return s
}

// writeDelegate records two plain turns, then the extra entries as given.
func (s savedDelegates) writeDelegate(t *testing.T, stateDir, id, parentID string, extra ...schema.Turn) {
	t.Helper()
	if err := os.MkdirAll(schema.SessionsDir(stateDir), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	writer, err := transcript.NewWriter(schema.SessionTranscriptPath(stateDir, id), transcript.Header{
		SessionID: id, ParentSessionID: parentID, CreatedAt: now, ProfileID: "openai", Model: "gpt-5", WorkingDir: s.root,
	})
	if err != nil {
		t.Fatal(err)
	}
	var entries []schema.Turn
	for _, turn := range []string{"t1", "t2"} {
		entries = append(
			entries,
			execution(turn, schema.NewTurn(schema.TurnUserInput, llm.User("ask-"+turn+id))),
			execution(turn, schema.NewTurn(schema.TurnAssistant, llm.Assistant("answer-"+turn+id))),
			completedExecution(turn),
		)
	}
	for _, entry := range append(entries, extra...) {
		if _, err := writer.Record(entry, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	indexPastTranscriptForTest(t, stateDir, id)
	s.saveMeta(t, stateDir, id, parentID)
}

func (s savedDelegates) saveMeta(t *testing.T, stateDir, id, parentID string) {
	t.Helper()
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID: id, ParentSessionID: parentID, JobTreeRootSessionID: s.rootID, IsSubagent: true,
		ProfileID: "openai", Model: "gpt-5", Name: "saved-" + id,
	}); err != nil {
		t.Fatal(err)
	}
}

// writeJournal records each named delegate as the child of the one before it.
func (s savedDelegates) writeJournal(t *testing.T, childIDs ...string) {
	t.Helper()
	events := make([]map[string]any, 0, len(childIDs))
	parent := ""
	for i, id := range childIDs {
		delegateID := "dlg_" + id
		events = append(events, map[string]any{"kind": "delegate_created", "seq": i + 1, "delegate_id": delegateID, "created": map[string]any{"descriptor": map[string]any{
			"child_session_id": id, "transcript_ref": localAppRef(id), "owner_session_id": s.rootID, "parent_delegate_id": parent,
			"task": "task-" + id, "agent_type": "explorer", "tool_name_ceiling": []string{"communicate"}, "resumable": true, "config": map[string]any{},
		}}})
		parent = delegateID
	}
	batch, err := json.Marshal(map[string]any{"events": events})
	if err != nil {
		t.Fatal(err)
	}
	path := schema.SessionDelegateJournalPath(s.stateDir, s.rootID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte("{\"version\":1}\n"), append(batch, '\n')...), 0o600); err != nil {
		t.Fatal(err)
	}
}

// metaDamage is every way a delegate's own metadata file can fail a read.
var metaDamage = map[string]func(path string) error{
	"missing": os.Remove,
	"empty":   func(path string) error { return os.WriteFile(path, nil, 0o600) },
	"garbled": func(path string) error { return os.WriteFile(path, []byte(`{"id":"`), 0o600) },
}

func (s savedDelegates) damage(t *testing.T, kind string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := metaDamage[kind](schema.SessionMetaPath(s.stateDir, id)); err != nil {
			t.Fatal(err)
		}
	}
}

func (s savedDelegates) config(t *testing.T) hubcore.WebConfig {
	t.Helper()
	return hubcore.WebConfig{
		Past: newRebuiltPastIndex(t, filepath.Join(s.root, "projects", "*")), StateDir: s.root,
		Roster: rosterOverRunDir(t, t.TempDir()),
	}
}

// liveRosterOf lists one compatible daemon that serves sessionID.
func liveRosterOf(t *testing.T, sessionID string) *hubcore.Roster {
	t.Helper()
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 1001, Protocol: appwire.ProtocolVersion, SourceID: appwire.LocalSourceID, ThreadID: sessionID, SessionID: sessionID, Endpoint: "ws://127.0.0.1:1/rpc"})
	roster := liveClaimRoster(runDir, fakeProber{sessionID: sessionID, status: "idle"})
	roster.Refresh()
	return roster
}

// incompatibleRosterOf lists one daemon of another protocol that claims
// sessionID.
func incompatibleRosterOf(t *testing.T, sessionID string) *hubcore.Roster {
	t.Helper()
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 1001, Protocol: "evener-appwire-v3", ThreadID: sessionID, SessionID: sessionID, Endpoint: protocolMismatchPeer(t)})
	roster := liveClaimRoster(runDir, &hubcore.StatusProber{})
	roster.Refresh()
	return roster
}

func recordedText(turns []appwire.Turn) string {
	var out strings.Builder
	for _, turn := range turns {
		for _, item := range turn.Items {
			out.WriteString(item.Text + "\n")
		}
	}
	return out.String()
}

// requireDelegateReadable reads one delegate through every door that serves its
// history and requires the recorded turns behind each.
func requireDelegateReadable(t *testing.T, client *appwire.Client, id, parentID string) {
	t.Helper()
	ref := localAppRef(id)
	subscribed, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true, IncludeTurns: true})
	if err != nil {
		t.Errorf("subscribed read: %v", err)
	} else {
		if got := recordedText(subscribed.Thread.Turns); !strings.Contains(got, "answer-t1"+id) || !strings.Contains(got, "answer-t2"+id) {
			t.Errorf("subscribed read misses recorded turns: %q", got)
		}
		thread := subscribed.Thread.Evener
		if thread.Ref != ref || thread.ParentRef != localAppRef(parentID) || thread.Kind != "subagent" {
			t.Errorf("subscribed read identity = %q under %q, kind %q", thread.Ref, thread.ParentRef, thread.Kind)
		}
	}
	plain, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: 2})
	if err != nil {
		t.Errorf("plain read: %v", err)
	} else if got := recordedText(plain.Thread.Turns); !strings.Contains(got, "answer-t2"+id) || strings.Contains(got, "t1"+id) {
		t.Errorf("plain read window = %q", got)
	}
	older, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{Ref: ref, Cursor: plain.OlderCursor, ItemLimit: 40})
	if err != nil {
		t.Errorf("older page: %v", err)
	} else if got := recordedText(older.Data); !strings.Contains(got, "answer-t1"+id) {
		t.Errorf("older page = %q", got)
	}
	outline, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline})
	if err != nil || outline.Snapshot == nil {
		t.Errorf("outline read: snapshot %+v, err %v", outline.Snapshot, err)
		return
	}
	if outline.FallbackReason != "" {
		t.Errorf("an archived delegate's outline is served as a fallback: %q", outline.FallbackReason)
	}
	fetched, err := client.ThreadHistoryItemsFetch(t.Context(), appwire.ThreadHistoryItemsFetchParams{
		Ref: ref, Incarnation: outline.Snapshot.Incarnation, Positions: outlineItemPositions(t, outline.Thread.Turns),
	})
	if err != nil {
		t.Errorf("items: %v", err)
	} else if got := recordedText([]appwire.Turn{{Items: fetched.Items}}); !strings.Contains(got, "answer-t1"+id) {
		t.Errorf("items = %q", got)
	}
}

func TestDelegateWithoutMetadataIsReadable(t *testing.T) {
	for kind := range metaDamage {
		for name, tc := range map[string]struct {
			damaged func(savedDelegates) []string
			roster  func(*testing.T, savedDelegates) *hubcore.Roster
		}{
			"no daemon": {},
			"another session's daemon runs": {
				roster: func(t *testing.T, _ savedDelegates) *hubcore.Roster {
					return liveRosterOf(t, identifier.MustNewSessionID())
				},
			},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				open := func(t *testing.T, damaged func(savedDelegates) []string) (savedDelegates, *appwire.Client) {
					s := seedSavedDelegates(t)
					s.damage(t, kind, damaged(s)...)
					cfg := s.config(t)
					if tc.roster != nil {
						cfg.Roster = tc.roster(t, s)
					}
					return s, dialHubRPCInitialized(t, newHubRPCTestServer(t, cfg))
				}
				t.Run("delegate of the root", func(t *testing.T) {
					s, client := open(t, func(s savedDelegates) []string { return []string{s.childID} })
					requireDelegateReadable(t, client, s.childID, s.rootID)
				})
				t.Run("delegate of a delegate", func(t *testing.T) {
					s, client := open(t, func(s savedDelegates) []string { return []string{s.grandchild} })
					requireDelegateReadable(t, client, s.grandchild, s.childID)
				})
				t.Run("delegate of a delegate that lacks its own", func(t *testing.T) {
					s, client := open(t, func(s savedDelegates) []string { return []string{s.childID, s.grandchild} })
					requireDelegateReadable(t, client, s.grandchild, s.childID)
				})
			})
		}
	}
}

// The daemon that owns the root owns its delegates, so the read reports the
// root's daemon although the delegate's own ancestry cannot be walked.
func TestDelegateWithoutMetadataIsReadableUnderItsLiveRoot(t *testing.T) {
	for kind := range metaDamage {
		for status, rosterOf := range map[string]func(*testing.T, string) *hubcore.Roster{
			appwire.ThreadStatusNotLoaded:       liveRosterOf,
			appwire.ThreadStatusRestartRequired: incompatibleRosterOf,
		} {
			t.Run(kind+"/"+status, func(t *testing.T) {
				s := seedSavedDelegates(t)
				s.damage(t, kind, s.childID)
				cfg := s.config(t)
				cfg.Roster = rosterOf(t, s.rootID)
				client := dialHubRPCInitialized(t, newHubRPCTestServer(t, cfg))
				for _, subscribe := range []bool{true, false} {
					read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: localAppRef(s.childID), Subscribe: subscribe, IncludeTurns: true})
					if err != nil {
						t.Errorf("read (subscribe %v): %v", subscribe, err)
						continue
					}
					if got := recordedText(read.Thread.Turns); !strings.Contains(got, "answer-t1"+s.childID) {
						t.Errorf("read (subscribe %v) = %q", subscribe, got)
					}
					if read.Thread.Status.Type != status {
						t.Errorf("read (subscribe %v) status = %q, want %q", subscribe, read.Thread.Status.Type, status)
					}
				}
			})
		}
	}
}

// What the surviving records do not hold is absent, and nothing that would act
// on the session is offered.
func TestDelegateWithoutMetadataOffersReadingOnly(t *testing.T) {
	s := seedSavedDelegates(t)
	s.damage(t, "missing", s.childID)
	client := dialHubRPCInitialized(t, newHubRPCTestServer(t, s.config(t)))
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: localAppRef(s.childID), IncludeTurns: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := (appwire.ThreadCapabilities{PageBefore: true, WindowRead: true}); read.Thread.Evener.Capabilities != want {
		t.Errorf("capabilities = %+v, want %+v", read.Thread.Evener.Capabilities, want)
	}
	if read.Thread.Evener.ResumeRequired {
		t.Error("read asks for a resume that is refused")
	}
	if read.Thread.Evener.Access != nil {
		t.Errorf("read claims an access policy no record holds: %+v", read.Thread.Evener.Access)
	}
	if read.Thread.Evener.Usage != nil || read.Thread.Evener.FailedToolCalls != nil {
		t.Errorf("read claims totals over a span no record holds: %+v, %v", read.Thread.Evener.Usage, read.Thread.Evener.FailedToolCalls)
	}
}

// snapshotTree records every file below dir but the transcript indexes, which
// are derived data every saved read keeps.
func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.Contains(d.Name(), ".index") {
				return filepath.SkipDir
			}
			return nil
		}
		data, err := os.ReadFile(path)
		files[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func requireSameTree(t *testing.T, before, after map[string]string) {
	t.Helper()
	for path, data := range after {
		if old, ok := before[path]; !ok || old != data {
			t.Errorf("%s was written", path)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			t.Errorf("%s was removed", path)
		}
	}
}

func TestDelegateWithoutMetadataIsNotActedOn(t *testing.T) {
	for kind := range metaDamage {
		t.Run(kind, func(t *testing.T) {
			s := seedSavedDelegates(t)
			s.damage(t, kind, s.childID)
			cfg := s.config(t)
			var launches atomic.Int32
			cfg.Spawner = &fakeRPCSpawner{
				spawn: func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
					launches.Add(1)
					return rendezvous.Entry{}, errors.New("launched")
				},
				resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
					launches.Add(1)
					return rendezvous.Entry{}, errors.New("launched")
				},
			}
			indexed := cfg.Past.Len()
			before := snapshotTree(t, s.root)
			server, web := newHubRPCTestServerWithWeb(t, cfg)
			client := dialHubRPCInitialized(t, server)
			ref := localAppRef(s.childID)
			if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true, IncludeTurns: true}); err != nil {
				t.Errorf("read before acting: %v", err)
			}
			input := []appwire.InputItem{{Type: "text", Text: "go on"}}
			for _, call := range []struct {
				method string
				params any
			}{
				{appwire.MethodThreadFork, appwire.ThreadForkParams{Ref: ref, Aside: true}},
				{appwire.MethodThreadClear, appwire.ThreadClearParams{Ref: ref}},
				{appwire.MethodThreadModelSet, appwire.ThreadModelSetParams{Ref: ref, Model: "gpt-5"}},
				{appwire.MethodEvenerThreadNameSet, appwire.ThreadNameSetParams{Ref: ref, Name: "renamed"}},
				{appwire.MethodThreadReasoningEffortSet, appwire.ThreadReasoningEffortSetParams{Ref: ref}},
				{appwire.MethodThreadCompactStart, appwire.ThreadCompactStartParams{Ref: ref}},
				{appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}},
				{appwire.MethodTurnStart, appwire.TurnStartParams{Ref: ref, Input: input}},
				{appwire.MethodTurnSteer, appwire.TurnSteerParams{Ref: ref, Input: input}},
				{appwire.MethodTurnQueue, appwire.TurnQueueParams{Ref: ref, Input: input}},
				{appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{Ref: ref}},
				{appwire.MethodGoalSet, appwire.GoalSetParams{Ref: ref, Objective: "finish"}},
			} {
				if err := client.Request(t.Context(), call.method, call.params, nil); err == nil {
					t.Errorf("%s was accepted", call.method)
				}
				if launches.Load() != 0 {
					t.Errorf("%s launched a daemon for a delegate without metadata", call.method)
				}
			}
			if err := client.Request(t.Context(), appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: ref}, nil); err == nil {
				t.Error("resume was accepted")
			}
			if cfg.Past.Len() != indexed {
				t.Errorf("index holds %d sessions, want %d", cfg.Past.Len(), indexed)
			}
			if _, ok := pastEntryForRead(cfg, appwire.ThreadReadParams{Ref: ref}); ok {
				t.Error("the lookup acting callers use found the delegate")
			}
			if _, _, found, err := (&hubScheduleAdapter{cfg: cfg}).pollSavedTurn(t.Context(), ref, "", "t1"); found || err != nil {
				t.Errorf("a schedule found the delegate as its target: %v, %v", found, err)
			}
			requireSameTree(t, before, snapshotTree(t, s.root))
			// Deleting a session the index does not hold removes nothing.
			_, _ = web.sessionDelete(t.Context(), appwire.SessionDeleteParams{Ref: ref})
			if _, err := os.Stat(schema.SessionTranscriptPath(s.stateDir, s.childID)); err != nil {
				t.Errorf("transcript after a delete: %v", err)
			}
		})
	}
}

func TestDelegateWithoutMetadataNeedsItsProof(t *testing.T) {
	for name, break_ := range map[string]func(*testing.T, savedDelegates){
		"no journal": func(t *testing.T, s savedDelegates) {
			if err := os.Remove(schema.SessionDelegateJournalPath(s.stateDir, s.rootID)); err != nil {
				t.Fatal(err)
			}
		},
		"journal names another": func(t *testing.T, s savedDelegates) { s.writeJournal(t, identifier.MustNewSessionID()) },
		"unreadable transcript": func(t *testing.T, s savedDelegates) {
			if err := os.WriteFile(schema.SessionTranscriptPath(s.stateDir, s.childID), []byte("{\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"root without metadata": func(t *testing.T, s savedDelegates) { s.damage(t, "missing", s.rootID) },
		"claimed by two projects": func(t *testing.T, s savedDelegates) {
			other := filepath.Join(s.root, "projects", "second-0000000000")
			s.writeDelegate(t, other, s.childID, s.rootID)
			if err := os.Remove(schema.SessionMetaPath(other, s.childID)); err != nil {
				t.Fatal(err)
			}
			buildRPCSessionWithWorkingDir(t, other, identifier.MustNewSessionID(), t.TempDir())
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := seedSavedDelegates(t)
			s.damage(t, "missing", s.childID)
			break_(t, s)
			// A second session keeps the project known to the hub.
			buildRPCSessionWithWorkingDir(t, s.stateDir, identifier.MustNewSessionID(), t.TempDir())
			client := dialHubRPCInitialized(t, newHubRPCTestServer(t, s.config(t)))
			for _, subscribe := range []bool{true, false} {
				_, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: localAppRef(s.childID), Subscribe: subscribe, IncludeTurns: true})
				wire := requireWireError(t, err, appwire.CodeUnavailable)
				if data, ok := appwire.DecodedErrorData(wire.Data); !ok || data.EvenerErrorInfo != appwire.ErrorSessionUnavailable {
					t.Errorf("refusal (subscribe %v) = %+v", subscribe, wire)
				}
			}
		})
	}
}

func TestRestoredMetadataAnswersTheNextRead(t *testing.T) {
	for kind := range metaDamage {
		t.Run(kind, func(t *testing.T) {
			s := seedSavedDelegates(t)
			s.damage(t, kind, s.childID)
			client := dialHubRPCInitialized(t, newHubRPCTestServer(t, s.config(t)))
			params := appwire.ThreadReadParams{Ref: localAppRef(s.childID), Subscribe: true, IncludeTurns: true}
			if _, err := client.ThreadRead(t.Context(), params); err != nil {
				t.Errorf("read without metadata: %v", err)
			}
			if err := os.Remove(schema.SessionMetaPath(s.stateDir, s.childID)); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			s.saveMeta(t, s.stateDir, s.childID, s.rootID)
			read, err := client.ThreadRead(t.Context(), params)
			if err != nil {
				t.Fatal(err)
			}
			if read.Thread.Name != "saved-"+s.childID || !read.Thread.Evener.Capabilities.Send {
				t.Errorf("restored read = %q, send %v", read.Thread.Name, read.Thread.Evener.Capabilities.Send)
			}
		})
	}
}

func TestDelegateWithoutMetadataHasItsPlaceUnderTheRoot(t *testing.T) {
	s := seedSavedDelegates(t)
	s.damage(t, "missing", s.childID, s.grandchild)
	_, web := newHubRPCTestServerWithWeb(t, s.config(t))
	for id, want := range map[string]string{s.childID: s.rootID, s.grandchild: s.childID, identifier.MustNewSessionID(): ""} {
		parent, _, err := web.navigationSubagentParent(t.Context(), localAppRef(id))
		if err != nil || parent != want {
			t.Errorf("parent of %s = %q, %v; want %q", id, parent, err, want)
		}
	}
}
