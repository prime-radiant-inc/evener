package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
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

// watchReads reports, for each call of the returned function, whether any of
// the directories was listed or had a file opened since the last one.
func watchReads(t *testing.T, dirs ...string) func() (listed, opened bool) {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	for _, dir := range dirs {
		if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_ACCESS|unix.IN_OPEN); err != nil {
			t.Fatal(err)
		}
	}
	return func() (listed, opened bool) {
		buf := make([]byte, 64<<10)
		for {
			n, err := unix.Read(fd, buf)
			if errors.Is(err, unix.EAGAIN) {
				return listed, opened
			}
			if err != nil {
				t.Fatal(err)
			}
			for at := 0; at < n; {
				// struct inotify_event: wd, mask, cookie and the name's length.
				mask := uint32(buf[at+4]) | uint32(buf[at+5])<<8 | uint32(buf[at+6])<<16 | uint32(buf[at+7])<<24
				size := int(buf[at+12]) | int(buf[at+13])<<8
				isDir := mask&unix.IN_ISDIR != 0
				listed = listed || isDir && mask&unix.IN_ACCESS != 0
				opened = opened || !isDir && mask&unix.IN_OPEN != 0
				at += unix.SizeofInotifyEvent + size
			}
		}
	}
}

func TestDerivedDelegateMissIsCheap(t *testing.T) {
	s := seedSavedDelegates(t)
	// A name that is no session id has every file a delegate would need.
	invalid := "not-a-session"
	s.writeDelegate(t, s.stateDir, invalid, s.rootID)
	s.damage(t, "missing", s.childID, invalid)
	s.writeJournal(t, s.childID, invalid)
	cfg := s.config(t)
	reads := watchReads(t, filepath.Join(s.root, "projects"), s.stateDir, schema.SessionsDir(s.stateDir))

	if _, err := os.ReadDir(schema.SessionsDir(s.stateDir)); err != nil {
		t.Fatal(err)
	}
	if listed, _ := reads(); !listed {
		t.Skip("this file system reports no directory reads")
	}
	unknown := identifier.MustNewSessionID()
	for range 3 {
		for _, id := range []string{unknown, invalid, "../" + s.childID} {
			if _, ok := derivedEntryForRead(t.Context(), cfg, appwire.ThreadReadParams{ThreadID: id}); ok {
				t.Errorf("%q was derived", id)
			}
			if listed, opened := reads(); listed || opened {
				t.Errorf("a miss for %q listed a folder (%v) or opened a file (%v)", id, listed, opened)
			}
		}
	}
	if _, ok := derivedEntryForRead(t.Context(), cfg, appwire.ThreadReadParams{ThreadID: s.childID}); !ok {
		t.Error("the delegate beside the misses was not derived")
	}
	if listed, opened := reads(); listed || !opened {
		t.Errorf("deriving the delegate listed a folder (%v), opened its files (%v)", listed, opened)
	}
}

// effortRegistry is pricingRegistry's shape for the reasoning facts: the
// curated openai-codex rows, offline, uncached, no user layer, so a past
// session's ProfileID/Model resolve gpt-6-luna's ladder at facts depth.
func effortRegistry(tb testing.TB) *hubcore.ProviderRegistry {
	tb.Helper()
	stateRoot := tb.TempDir()
	holder := hubcore.NewProviderRegistry(func(extra ...registry.Option) (*registry.Registry, *credentials.Store, error) {
		r, err := registry.Load(append([]registry.Option{
			registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
			registry.WithStateRoot(stateRoot),
			registry.WithEnv(func(string) (string, bool) { return "", false }),
			registry.WithInstances(map[string]registry.Provider{
				"openai-codex": {Base: "openai-codex", APIKey: "test"},
				// A custom-gateway row that states no reasoning verdict: it
				// resolves, but Caps.Reasoning stays nil.
				"gateway": {Base: "openai", APIKey: "test", Models: map[string]registry.Model{
					"house-model": {},
					// A row that states the effort it runs at when a
					// request carries none.
					"stated-model": {Caps: registry.Caps{
						Reasoning:     new(true),
						EffortValues:  []string{"low", "medium", "high"},
						DefaultEffort: new("High"),
					}},
					"chat-model": {Caps: registry.Caps{Reasoning: new(false)}},
					// A reasoning row whose ladder vouches for the medium
					// fallback, so a cold read can name the tier the daemon
					// would send.
					"laddered-model": {Caps: registry.Caps{
						Reasoning:    new(true),
						EffortValues: []string{"low", "medium", "high"},
					}},
				}},
			}),
		}, extra...)...)
		return r, nil, err
	})
	if err := holder.Reload(); err != nil {
		tb.Fatalf("registry: %v", err)
	}
	return holder
}

// TestPastEntryThread_CarriesReasoningFacts proves a cold session's read
// carries the live envelope's reasoning trio — current effort from the
// persisted Config, ladder and supportsReasoning from the registry row the
// session's own ProfileID/Model resolve to — so the web footer's effort
// control renders beside the model picker without a daemon. Mirrors
// server/appwire_runtime.go's TestAppThread_CarriesReasoningInfoFromLiveSessionState
// for the daemonless read path.
func TestPastEntryThread_CarriesReasoningFacts(t *testing.T) {
	entry := pastEntryWithMeta(t, schema.SessionMeta{
		ID:        "01EFFORT",
		ProfileID: "openai-codex",
		Model:     "gpt-6-luna",
		Config:    schema.ConfigSnapshot{ReasoningEffort: "high"},
	})

	thread := requirePastEntryThread(t, hubcore.WebConfig{Registry: effortRegistry(t)}, entry, false)

	if thread.Evener.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %q, want the persisted Config value high", thread.Evener.ReasoningEffort)
	}
	if !slices.Equal(thread.Evener.ReasoningEffortLevels, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("ReasoningEffortLevels = %v, want gpt-6-luna's curated ladder", thread.Evener.ReasoningEffortLevels)
	}
	if !thread.Evener.SupportsReasoning {
		t.Fatal("SupportsReasoning = false, want true for gpt-6-luna")
	}
}

// TestPastEntryThread_ReasoningFactsUnspecifiedModel pins a resolved row that
// states no reasoning verdict: the live profile answers SupportsReasoning with
// !Caps.ReasoningDisabled(), so a nil verdict is supported, not unsupported. A
// cold read that answered false would hide the effort picker the live session
// offers, and the model's empty ladder is what earns the web's fallback ladder.
func TestPastEntryThread_ReasoningFactsUnspecifiedModel(t *testing.T) {
	entry := pastEntryWithMeta(t, schema.SessionMeta{
		ID:        "01EFFORT",
		ProfileID: "gateway",
		Model:     "house-model",
		Config:    schema.ConfigSnapshot{ReasoningEffort: "high"},
	})

	thread := requirePastEntryThread(t, hubcore.WebConfig{Registry: effortRegistry(t)}, entry, false)

	if len(thread.Evener.ReasoningEffortLevels) != 0 {
		t.Fatalf("ReasoningEffortLevels = %v, want none: the row names no ladder", thread.Evener.ReasoningEffortLevels)
	}
	if !thread.Evener.SupportsReasoning {
		t.Fatal("SupportsReasoning = false for an unspecified row, want true: the live profile only disables reasoning on an explicit false")
	}
}

// TestPastEntryThread_ReasoningFactsHonestWithoutRegistry pins the
// no-registry read: an unresolvable row must not fabricate a ladder or claim
// support. The current effort still reports — it is the session's own
// persisted setting, a fact of the saved state, not a registry lookup.
func TestPastEntryThread_ReasoningFactsHonestWithoutRegistry(t *testing.T) {
	entry := pastEntryWithMeta(t, schema.SessionMeta{
		ID:     "01EFFORT",
		Config: schema.ConfigSnapshot{ReasoningEffort: "high"},
	})

	thread := requirePastEntryThread(t, hubcore.WebConfig{}, entry, false)

	if thread.Evener.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %q, want the persisted Config value even with no registry", thread.Evener.ReasoningEffort)
	}
	if len(thread.Evener.ReasoningEffortLevels) != 0 {
		t.Fatalf("ReasoningEffortLevels = %v, want none: no registry means no honest ladder", thread.Evener.ReasoningEffortLevels)
	}
	if thread.Evener.SupportsReasoning {
		t.Fatal("SupportsReasoning = true with no registry, want false: nothing resolves the claim")
	}
}

// TestPastEntryThread_DefaultReasoningEffort pins the cold read's unset-effort
// default to the rule the live envelope applies (agent.DefaultReasoningEffort):
// the row's stated default, normalized, else the medium fallback when the row's
// ladder vouches for it; nothing for a row that does not reason, for one whose
// dialect would drop the fallback (an empty ladder on a level-name dialect), or
// that no registry resolves. A session left at "(default)" reads the same tier
// whether or not its daemon is running.
func TestPastEntryThread_DefaultReasoningEffort(t *testing.T) {
	cases := []struct {
		name     string
		registry bool
		model    string
		want     string
	}{
		{name: "the row's stated default", registry: true, model: "stated-model", want: "high"},
		{name: "the medium fallback the ladder vouches for", registry: true, model: "laddered-model", want: "medium"},
		{name: "nothing for a row whose dialect drops an unvouched fallback", registry: true, model: "house-model", want: ""},
		{name: "nothing for a row that does not reason", registry: true, model: "chat-model", want: ""},
		{name: "nothing without a registry", registry: false, model: "stated-model", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entry := pastEntryWithMeta(t, schema.SessionMeta{
				ID:        "01EFFORT",
				ProfileID: "gateway",
				Model:     tc.model,
			})
			cfg := hubcore.WebConfig{}
			if tc.registry {
				cfg.Registry = effortRegistry(t)
			}

			thread := requirePastEntryThread(t, cfg, entry, false)

			if thread.Evener.ReasoningEffort != "" {
				t.Fatalf("ReasoningEffort = %q, want unset", thread.Evener.ReasoningEffort)
			}
			if thread.Evener.DefaultReasoningEffort != tc.want {
				t.Fatalf("DefaultReasoningEffort = %q, want %q", thread.Evener.DefaultReasoningEffort, tc.want)
			}
		})
	}
}

// A past session's read carries the sandbox mode and network setting its meta
// persisted (S15), so the Session sheet's Access section reads the same after
// the session ends as while it ran.
func TestPastThreadReadCarriesThePersistedAccess(t *testing.T) {
	cfg, sessionID, _ := seedPastSessionWithTasks(t, nil)
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}
	networkOff := false
	updatePastDetail(t, entry, func(meta *schema.SessionMeta) {
		meta.Config.Sandbox = "restricted"
		meta.Config.SandboxNet = &networkOff
	})

	thread := requirePastEntryThread(t, cfg, entry, false)
	want := appwire.ThreadAccess{Sandbox: "restricted", Network: false}
	if got := thread.Evener.Access; got == nil || *got != want {
		t.Fatalf("past access = %+v, want %+v", got, want)
	}

	updatePastDetail(t, entry, func(meta *schema.SessionMeta) {
		meta.Config.Sandbox = ""
		meta.Config.SandboxNet = nil
	})
	thread = requirePastEntryThread(t, cfg, entry, false)
	if got := thread.Evener.Access; got == nil || *got != (appwire.ThreadAccess{Sandbox: "off", Network: true}) {
		t.Fatalf("unsandboxed past access = %+v, want off with the network on", got)
	}
}

// A live read projects a past entry only to fill fields the daemon did not
// send, and mergePastThreadForRead never copies ProjectID/ProjectPath. Resolving
// the past CWD's project identity there is work whose answer is discarded
// (#4692), so only the complete pastEntryThread wrapper annotates.
func TestLiveMergeDoesNotResolveDiscardedProjectIdentity(t *testing.T) {
	root := t.TempDir()
	workingDir := filepath.Join(root, "project")
	if err := os.MkdirAll(workingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionID := "02wMz5Txv5aIxgf9yVdd0N"
	cfg := seedPastProjectSession(t, root, workingDir, "project-live-merge-0000000000", sessionID)
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}

	var resolved []string
	oldResolve := resolveThreadProject
	resolveThreadProject = func(path string) (identifier.Project, error) {
		resolved = append(resolved, path)
		return oldResolve(path)
	}
	t.Cleanup(func() { resolveThreadProject = oldResolve })

	live, err := mergePastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + sessionID}, appwire.Thread{
		ID:          sessionID,
		SessionID:   sessionID,
		CWD:         workingDir,
		ProjectID:   "live-project",
		ProjectPath: "/live/project",
	}, false)
	if err != nil {
		t.Fatalf("mergePastThreadForRead: %v", err)
	}
	if len(resolved) != 0 {
		t.Fatalf("live merge resolved project identity %d times (%v); the merged thread cannot carry it", len(resolved), resolved)
	}
	if live.ProjectID != "live-project" || live.ProjectPath != "/live/project" {
		t.Fatalf("merged project identity = %q %q, want the live thread's own", live.ProjectID, live.ProjectPath)
	}

	archived, err := pastEntryThread(context.Background(), cfg, entry, pastThreadMeta(t, entry), false)
	if err != nil {
		t.Fatalf("pastEntryThread: %v", err)
	}
	if len(resolved) != 1 || resolved[0] != workingDir {
		t.Fatalf("archived read resolved %v, want one resolution of %q", resolved, workingDir)
	}
	wantProject, err := identifier.ResolveProject(workingDir)
	if err != nil {
		t.Fatalf("ResolveProject: %v", err)
	}
	if archived.ProjectID != wantProject.ID || archived.ProjectPath != wantProject.CanonicalPath {
		t.Fatalf("archived project identity = %q %q, want %q %q", archived.ProjectID, archived.ProjectPath, wantProject.ID, wantProject.CanonicalPath)
	}
}

// listedAndReadGitInfo returns the git info the hub serves for one past session
// on its thread/list row and on its thread/read detail.
func listedAndReadGitInfo(t *testing.T, cfg hubcore.WebConfig, sessionID string) (listed, read *appwire.GitInfo) {
	t.Helper()
	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 {
		t.Fatalf("thread list = %+v, want the one past row", response.Data)
	}
	detail, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + sessionID})
	if err != nil || !ok {
		t.Fatalf("pastThreadForRead = (%t, %v), want the past detail", ok, err)
	}
	return response.Data[0].GitInfo, detail.GitInfo
}

func requireGitInfo(t *testing.T, row string, info *appwire.GitInfo, want appwire.GitInfo) {
	t.Helper()
	if info == nil || *info != want {
		t.Fatalf("%s row git info = %+v, want %+v", row, info, want)
	}
}

// A thread row carries the repository identity of the hub that owns the
// session, derived from the origin that hub recorded, so a hub relaying the
// row never derives one from a foreign origin itself. A row whose session
// recorded no origin carries none.
func TestThreadRowCarriesOwnerNormalizedRepository(t *testing.T) {
	cfg, meta := seedPastGitOrigin(t, "main", "git@github.com:owner/evener.git")
	listed, read := listedAndReadGitInfo(t, cfg, meta.ID)
	want := appwire.GitInfo{Branch: "main", OriginURL: "git@github.com:owner/evener.git", Repository: "github.com/owner/evener"}
	requireGitInfo(t, "listed", listed, want)
	requireGitInfo(t, "read", read, want)

	cfg, meta = seedPastGitOrigin(t, "work/no-origin", "")
	listed, read = listedAndReadGitInfo(t, cfg, meta.ID)
	want = appwire.GitInfo{Branch: "work/no-origin"}
	requireGitInfo(t, "listed", listed, want)
	requireGitInfo(t, "read", read, want)

	// A userless scp-like origin whose path could hold a credential carries no
	// identity: the sanitizer omits its URL, and the repository never publishes
	// the same path on its own.
	cfg, meta = seedPastGitOrigin(t, "work/ambiguous-origin", "github.com:token@host/owner/repo.git")
	listed, read = listedAndReadGitInfo(t, cfg, meta.ID)
	want = appwire.GitInfo{Branch: "work/ambiguous-origin"}
	requireGitInfo(t, "listed", listed, want)
	requireGitInfo(t, "read", read, want)

	// An external transport remote runs a helper command whose arguments can
	// hold a credential, so it names no repository: the sanitizer omits its
	// URL for the same reason.
	cfg, meta = seedPastGitOrigin(t, "work/helper-origin", `ext::sh -c "git-upload-pack /srv/git/tool" --token SECRET`)
	listed, read = listedAndReadGitInfo(t, cfg, meta.ID)
	want = appwire.GitInfo{Branch: "work/helper-origin"}
	requireGitInfo(t, "listed", listed, want)
	requireGitInfo(t, "read", read, want)
}

// A short-host origin the sanitizer cannot turn into a link still names a
// repository, so a branchless session keeps its git info on the wire: the
// origin URL is empty and the repository carries the identity.
func TestShortHostRemoteKeepsRepositoryOnTheWire(t *testing.T) {
	cfg, meta := seedPastGitOrigin(t, "", "gitbox:repos/tool.git")
	listed, read := listedAndReadGitInfo(t, cfg, meta.ID)
	want := appwire.GitInfo{Repository: "gitbox/~/repos/tool"}
	requireGitInfo(t, "listed", listed, want)
	requireGitInfo(t, "read", read, want)
}
