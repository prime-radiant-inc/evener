package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// meteredSession answers the daemon's samples of a session whose context use
// the test moves. The samples no event of the test asks for stay unanswered.
type meteredSession struct {
	daemonserver.ThreadEnvelopeSource
	used       int
	question   *appwire.PendingQuestion
	pendingAsk *appwire.PendingAskState
}

func (s *meteredSession) ContextStatus() (daemonserver.ContextMetrics, float64) {
	return daemonserver.ContextMetrics{Used: s.used, Window: 1000}, float64(s.used) / 1000
}

func (*meteredSession) WorkMetrics() (int64, *appwire.EvenerUsage, int64) { return 0, nil, 0 }

func (*meteredSession) SessionMeta() schema.SessionMeta { return schema.SessionMeta{} }

func (s *meteredSession) PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState) {
	state := s.pendingAsk
	if state == nil {
		state = &appwire.PendingAskState{Version: 1}
	}
	return s.question, state
}

func (*meteredSession) AwaitingAnswerState() (bool, string) { return false, "" }

// meteredWatch is a watch on a real daemon that serves a meteredSession.
type meteredWatch struct {
	daemon  *daemonserver.Server
	session *meteredSession
	// broadcast sends a frame from the hub to those who follow the session.
	broadcast func(method string, params any)
	// next answers what the watcher hears next.
	next func() appwire.SessionWatchUpdate
}

const (
	meteredWatchRef      = "local:manager-workspace"
	meteredWatchInstance = "manager-instance"
)

func watchMeteredSession(t *testing.T, session *meteredSession, selected ...string) meteredWatch {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	const ref, instance = meteredWatchRef, meteredWatchInstance
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	t.Cleanup(func() { daemon.Close() })
	identity, err := daemonserver.PrepareAppIdentityForRef("local", instance, ref, "")
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("7@manager"), nil)
	daemon.SetThreadEnvelopeSource(session)
	daemon.RefreshPendingAsk()
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(upstream.Close)
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: instance, SessionID: instance, WorkspaceRef: ref, InstanceID: instance, HubToken: "test-token"}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: instance, Manager: true}}
	}, upstream.Client())
	configureObservationTargetSessionTools(daemon, source)
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"})
	server := appserver.NewServer(appserver.ServerConfig{})
	owner := &sessionOperations{cfg: cfg, sources: sources, relays: newHubRelay(server, cfg, sources), server: server}
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, owner.Read)
	binding := &boundSessionOperations{owner: owner, local: source, binding: appwire.SessionBinding{Ref: ref, InstanceID: instance, HubID: "hub-test", BindingID: "binding"}}
	updates, err := binding.Watch(ctx, appwire.SessionWatchRequest{Ref: ref, Events: selected})
	if err != nil {
		t.Fatal(err)
	}
	next := func() appwire.SessionWatchUpdate {
		t.Helper()
		select {
		case update, open := <-updates:
			if !open {
				t.Fatal("the watch ended")
			}
			return update
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return appwire.SessionWatchUpdate{}
	}
	return meteredWatch{daemon: daemon, session: session, next: next, broadcast: func(method string, params any) { server.Broadcast(ref, method, params) }}
}

// nextSnapshot is the next reading the watcher gets, which must say whether a
// question waits.
func (w meteredWatch) nextSnapshot(t *testing.T, askPending bool) {
	t.Helper()
	update := w.next()
	if update.Snapshot == nil {
		t.Fatalf("update = %+v, want a snapshot", update)
	}
	if update.Snapshot.Thread.Evener.AskPending != askPending {
		t.Fatalf("the snapshot says a question waits: %t, want %t", update.Snapshot.Thread.Evener.AskPending, askPending)
	}
}

// moveFiguresAtRest compacts the session, which moves its context use to used.
func (w meteredWatch) moveFiguresAtRest(used int) {
	w.session.used = used
	daemonserver.BridgeEvent(w.daemon, events.SessionEvent{Kind: events.EventContextCompaction, SessionID: meteredWatchInstance, Data: events.ContextCompactionData{}}, nil)
}

// answerQuestion takes the question back without a status of its own.
func (w meteredWatch) answerQuestion() {
	w.session.question = nil
	revision := uint64(1)
	if w.session.pendingAsk != nil {
		revision = w.session.pendingAsk.Revision + 1
	}
	w.session.pendingAsk = &appwire.PendingAskState{Version: 1, Revision: revision}
	w.daemon.RefreshPendingAsk()
}

func (w meteredWatch) assertHears(t *testing.T, statuses ...string) {
	t.Helper()
	for _, want := range statuses {
		update := w.next()
		var status appwire.ThreadStatusChangedParams
		if update.Event != "status" || update.Notification == nil {
			t.Fatalf("update = %+v, want a status", update)
		}
		if err := json.Unmarshal(update.Notification.Params, &status); err != nil {
			t.Fatal(err)
		}
		if status.Status.Type != want {
			t.Fatalf("the watcher heard %q, want %q", status.Status.Type, want)
		}
	}
}

// A watcher of a session's status hears its transitions. The daemon's repeat of
// a resting status, which carries figures that moved with no turn running, is
// not one.
func TestStatusWatchIgnoresARestingStatusRepeatedForItsFigures(t *testing.T) {
	watch := watchMeteredSession(t, &meteredSession{used: 100}, "status")
	watch.nextSnapshot(t, false)

	watch.daemon.SetProcessingTurn("t_one")
	watch.session.used = 200
	watch.daemon.SetProcessing(false)
	watch.moveFiguresAtRest(50)
	watch.daemon.SetProcessingTurn("t_two")

	watch.assertHears(t, appwire.ThreadStatusActive, appwire.ThreadStatusIdle, appwire.ThreadStatusActive)
}

// A snapshot tells the watcher the status and the question that waits, so a
// repeat of them for the figures is no news, whether it follows the watch's
// first snapshot or one read again after a gap.
func TestWatchIgnoresARepeatOfWhatItsSnapshotSaid(t *testing.T) {
	question := &appwire.PendingQuestion{Question: "Which one?", Count: 1}

	t.Run("the first snapshot", func(t *testing.T) {
		watch := watchMeteredSession(t, &meteredSession{used: 100, question: question}, "status", "question")
		watch.nextSnapshot(t, true)

		watch.moveFiguresAtRest(50)
		watch.answerQuestion()
		watch.daemon.SetProcessingTurn("t_one")

		watch.assertHears(t, appwire.ThreadStatusActive)
	})

	t.Run("a snapshot read again", func(t *testing.T) {
		watch := watchMeteredSession(t, &meteredSession{used: 100}, "status", "question")
		watch.nextSnapshot(t, false)

		// No frame announces this question, as when the hub lost one.
		watch.session.question = question
		watch.session.pendingAsk = &appwire.PendingAskState{Version: 1, Revision: 1}
		watch.daemon.RefreshPendingAsk()
		watch.broadcast(appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{Ref: meteredWatchRef, ThreadID: meteredWatchInstance})
		if update := watch.next(); update.Notification == nil || update.Notification.Method != appwire.NotifyEvenerThreadResync {
			t.Fatalf("update = %+v, want the resync", update)
		}
		watch.nextSnapshot(t, true)

		watch.moveFiguresAtRest(50)
		watch.answerQuestion()
		watch.daemon.SetProcessingTurn("t_one")

		watch.assertHears(t, appwire.ThreadStatusActive)
	})
}

// A live question observation must carry the same entry identity a snapshot
// reports for the same pending question. The status frame's stamped
// pendingQuestionId supplies it, so a dropped live question matches the
// snapshot that replays it on re-admission instead of counting as a new
// question.
func TestQuestionWatchLiveEntryMatchesSnapshotIdentity(t *testing.T) {
	question := &appwire.PendingQuestion{
		Question: "Which one?",
		Options:  []string{"A", "B"},
		Count:    2,
		TurnID:   "turn-ask",
		CallID:   "call-ask",
	}
	watch := watchMeteredSession(t, &meteredSession{used: 100}, "question")
	watch.nextSnapshot(t, false)

	watch.session.question = question
	watch.session.pendingAsk = &appwire.PendingAskState{Version: 1, Revision: 3}
	watch.daemon.RefreshPendingAskAndNotify()

	update := watch.next()
	if update.Event != "question" || update.Snapshot != nil || update.Notification == nil {
		t.Fatalf("update = %+v, want a live question", update)
	}
	want := appwire.QuestionObservationEntryID(appwire.EvenerThread{
		AskPending: true,
		PendingAsk: watch.session.pendingAsk,
	})
	if update.Metadata.EntryID != want {
		t.Fatalf("live question entry identity = %q, want snapshot identity %q", update.Metadata.EntryID, want)
	}
}
