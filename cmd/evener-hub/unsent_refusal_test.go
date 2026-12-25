package hub

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
)

const unsentMutation = "unsent-mutation-1"

var unsentSession = identifier.MustNewSessionID()

// stoppedThenResumedSource stands for one session's daemon: unreachable until
// the hub resumes it, then answering reads with thread, or with readErr once
// the resume has confirmed it. sent names every mutation that reached it.
type stoppedThenResumedSource struct {
	appsource.Source

	running   bool
	thread    appwire.Thread
	reads     int
	readErr   error
	answer    error
	sent      []string
	afterSent func()
}

func (s *stoppedThenResumedSource) ID() string { return appwire.LocalSourceID }

func (s *stoppedThenResumedSource) ReadThread(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if !s.running {
		return appwire.ThreadReadResponse{}, appwire.SessionUnavailable("no daemon")
	}
	s.reads++
	if s.readErr != nil && s.reads > 1 {
		return appwire.ThreadReadResponse{}, s.readErr
	}
	return appwire.ThreadReadResponse{Thread: s.thread}, nil
}

func (s *stoppedThenResumedSource) SubscribeThread(ctx context.Context, _ appwire.ThreadReadParams) (<-chan appwire.Notification, error) {
	frames := make(chan appwire.Notification)
	context.AfterFunc(ctx, func() { close(frames) })
	return frames, nil
}

func (s *stoppedThenResumedSource) take(method string) error {
	s.sent = append(s.sent, method)
	if s.afterSent != nil {
		s.afterSent()
	}
	return s.answer
}

func (s *stoppedThenResumedSource) ClearThread(context.Context, appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
	return appwire.ThreadClearResponse{}, s.take(appwire.MethodThreadClear)
}

func (s *stoppedThenResumedSource) NotesHumanSet(context.Context, appwire.NotesHumanSetParams) (appwire.NotesHumanSetResponse, error) {
	return appwire.NotesHumanSetResponse{}, s.take(appwire.MethodNotesHumanSet)
}

func (s *stoppedThenResumedSource) UrlsRemove(context.Context, appwire.UrlsRemoveParams) (appwire.UrlsRemoveResponse, error) {
	return appwire.UrlsRemoveResponse{}, s.take(appwire.MethodUrlsRemove)
}

func (s *stoppedThenResumedSource) StartTurn(context.Context, appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	return appwire.TurnStartResponse{}, s.take(appwire.MethodTurnStart)
}

func (s *stoppedThenResumedSource) SteerTurn(context.Context, appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
	return appwire.TurnSteerResponse{}, s.take(appwire.MethodTurnSteer)
}

func (s *stoppedThenResumedSource) QueueTurn(context.Context, appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
	return appwire.TurnQueueResponse{}, s.take(appwire.MethodTurnQueue)
}

func (s *stoppedThenResumedSource) CompactThread(context.Context, appwire.ThreadCompactStartParams) error {
	return s.take(appwire.MethodThreadCompactStart)
}

type startsTheDaemon struct{ source *stoppedThenResumedSource }

func (s startsTheDaemon) Spawn(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
	return rendezvous.Entry{}, errors.New("unexpected spawn")
}

func (s startsTheDaemon) Resume(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
	s.source.running = true
	s.source.reads = 0
	return rendezvous.Entry{SessionID: unsentSession, ThreadID: unsentSession}, nil
}

// stoppedSessionHub is a hub that knows one saved session whose daemon exited,
// and the source its resumed daemon answers through.
func stoppedSessionHub(t *testing.T) (hubcore.WebConfig, *appsource.Registry, *stoppedThenResumedSource) {
	t.Helper()
	source := &stoppedThenResumedSource{thread: appwire.Thread{
		ID: unsentSession, SessionID: unsentSession,
		Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		Evener: appwire.EvenerThread{Ref: localAppRef(unsentSession), InstanceID: unsentSession, ActiveTurnID: "turn-1"},
	}}
	sources := appsource.NewRegistry()
	sources.Add(source)
	root := t.TempDir()
	project := filepath.Join(root, "project-abcdefghij")
	if err := schema.SaveSessionMeta(project, schema.SessionMeta{
		ID: unsentSession, EnvInfo: schema.EnvironmentInfo{WorkingDir: t.TempDir()}, ProfileID: "test", Model: "model",
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	past := hubcore.NewPastIndex(filepath.Join(root, "*"))
	t.Cleanup(func() { _ = past.Close() })
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	return hubcore.WebConfig{
		Past: past, ResumeLocks: hubcore.NewResumeLocks(), Spawner: startsTheDaemon{source},
	}, sources, source
}

func wantUnsentRefusal(t *testing.T, err error, source *stoppedThenResumedSource) appwire.WireError {
	t.Helper()
	wire := wantOutcome(t, err, appwire.MutationOutcomeNotAccepted, appwire.RetryDispositionNone)
	if source != nil {
		if !source.running {
			t.Error("the session was not resumed")
		}
		if len(source.sent) != 0 {
			t.Errorf("sent to the daemon: %v", source.sent)
		}
	}
	return wire
}

func wantOutcome(t *testing.T, err error, outcome appwire.MutationOutcome, retry appwire.RetryDisposition) appwire.WireError {
	t.Helper()
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		t.Fatalf("error = %v, want a wire error", err)
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	if data.ClientMutationID != unsentMutation || data.MutationOutcome != outcome || data.RetryDisposition != retry {
		t.Fatalf("error data = %+v, want mutation %s, outcome %s, retry %s", data, unsentMutation, outcome, retry)
	}
	return wire
}

func clearStoppedSession(t *testing.T, cfg hubcore.WebConfig, sources *appsource.Registry) error {
	t.Helper()
	_, err := clearThreadControl(t.Context(), cfg, sources, appwire.ThreadClearParams{
		Ref: localAppRef(unsentSession), ClientMutationID: unsentMutation, ExpectedInstanceID: unsentSession,
	})
	return err
}

func TestClearRefusedAfterResumeForUnfinishedWork(t *testing.T) {
	for name, block := range map[string]func(*appwire.Thread){
		"turn":  func(*appwire.Thread) {},
		"queue": func(thread *appwire.Thread) { *thread = restingThread(*thread); thread.Evener.Queue.Depth = 1 },
		"pending input": func(thread *appwire.Thread) {
			*thread = restingThread(*thread)
			thread.Evener.PendingMutations = []appwire.PendingMutation{{}}
		},
		"question": func(thread *appwire.Thread) {
			*thread = restingThread(*thread)
			thread.Evener.PendingQuestion = &appwire.PendingQuestion{}
		},
		"approval": func(thread *appwire.Thread) {
			*thread = restingThread(*thread)
			thread.Evener.PendingEscalations = []appwire.SandboxEscalationRequested{{}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, sources, source := stoppedSessionHub(t)
			block(&source.thread)
			wire := wantUnsentRefusal(t, clearStoppedSession(t, cfg, sources), source)
			// The daemon's own refusal of a Clear that meets unfinished work.
			if data, _ := appwire.DecodedErrorData(wire.Data); wire.Code != appwire.CodeConflict || data.EvenerErrorInfo != appwire.ErrorConflict {
				t.Errorf("code %d, info %s", wire.Code, data.EvenerErrorInfo)
			}
		})
	}
}

func restingThread(thread appwire.Thread) appwire.Thread {
	thread.Status.Type = appwire.ThreadStatusIdle
	thread.Evener.ActiveTurnID = ""
	return thread
}

func TestClearRefusedAfterResumeWhenUnsupported(t *testing.T) {
	cfg, sources, source := stoppedSessionHub(t)
	source.thread = restingThread(source.thread)
	wire := wantUnsentRefusal(t, clearStoppedSession(t, cfg, sources), source)
	if wire.Code != appwire.CodeUnavailable {
		t.Errorf("code = %d", wire.Code)
	}
}

func TestClearRefusedAfterResumeWhenTheSessionCannotBeRead(t *testing.T) {
	cfg, sources, source := stoppedSessionHub(t)
	source.readErr = appwire.InternalError("read failed")
	wantUnsentRefusal(t, clearStoppedSession(t, cfg, sources), source)
}

func TestClearFailureBehindTheSendStaysUnknown(t *testing.T) {
	for name, answer := range map[string]error{
		"daemon answers unavailable": appwire.Unavailable("clear is unavailable"),
		"answer without wire data":   errors.New("connection lost"),
	} {
		t.Run(name, func(t *testing.T) {
			cfg, sources, source := stoppedSessionHub(t)
			source.thread.Evener.Capabilities.Clear = true
			source.answer = answer
			wantOutcome(t, clearStoppedSession(t, cfg, sources), appwire.MutationOutcomeUnknown, appwire.RetryDispositionBlocked)
			if len(source.sent) != 1 {
				t.Errorf("sent = %v", source.sent)
			}
		})
	}
}

// A daemon can carry a Clear out and be gone before its answer arrives. The
// second offer reaches the journal, and a client that never offers it again
// still learns that the session was cleared.
func TestClearWhoseAnswerWasLostIsOfferedOnceMore(t *testing.T) {
	cfg, sources, source := stoppedSessionHub(t)
	source.running = true
	source.thread.Evener.Capabilities.Clear = true
	source.answer = lostAnswer()
	source.afterSent = func() {
		source.running = false
		source.thread.Evener.InstanceID = "replacement"
		source.thread.Evener.Capabilities.Clear = false
		source.afterSent = func() { source.answer = nil }
	}
	if err := clearStoppedSession(t, cfg, sources); err != nil {
		t.Fatal(err)
	}
	if len(source.sent) != 2 {
		t.Errorf("sent = %v, want the Clear twice", source.sent)
	}
}

// Whatever stops the second offer says nothing about the first.
func TestClearWhoseAnswerWasLostStaysUnknownWhenTheSecondOfferFails(t *testing.T) {
	for name, stop := range map[string]func(*appsource.Registry, *stoppedThenResumedSource){
		"answer lost again": func(*appsource.Registry, *stoppedThenResumedSource) {},
		"clear is withheld": func(_ *appsource.Registry, source *stoppedThenResumedSource) {
			source.thread.Evener.Capabilities.Clear = false
		},
		"the read is refused": func(_ *appsource.Registry, source *stoppedThenResumedSource) {
			source.readErr = appwire.ResourceNotFound("no such session")
		},
		"the source is gone": func(sources *appsource.Registry, _ *stoppedThenResumedSource) {
			sources.Remove(appwire.LocalSourceID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, sources, source := stoppedSessionHub(t)
			source.running = true
			source.thread.Evener.Capabilities.Clear = true
			source.answer = lostAnswer()
			source.afterSent = func() { stop(sources, source) }
			wantOutcome(t, clearStoppedSession(t, cfg, sources), appwire.MutationOutcomeUnknown, appwire.RetryDispositionAutomatic)
		})
	}
}

// lostAnswer is what a source reports for a mutation that it sent without
// getting an answer.
func lostAnswer() error {
	return appwire.WireError{Code: appwire.CodeInternalError, Message: "response lost", Data: appwire.ErrorData{
		EvenerErrorInfo:  appwire.ErrorMutationOutcomeUnknown,
		ClientMutationID: unsentMutation,
		MutationOutcome:  appwire.MutationOutcomeUnknown,
		RetryDisposition: appwire.RetryDispositionAutomatic,
	}}
}

// A daemon on its way out refuses every read. The next offer resumes the
// session, so the Clear is not refused for good.
func TestClearThatMeetsADepartingDaemonIsLeftToBeSentAgain(t *testing.T) {
	for name, running := range map[string]bool{"at once": true, "after a resume": false} {
		t.Run(name, func(t *testing.T) {
			cfg, sources, source := stoppedSessionHub(t)
			source.running = running
			if running {
				source.reads = 1 // the next read is refused
			}
			source.readErr = asReceived(t, appwire.LifecycleUnavailable("retiring"))
			wantOutcome(t, clearStoppedSession(t, cfg, sources), appwire.MutationOutcomeNotAccepted, appwire.RetryDispositionAutomatic)
			if len(source.sent) != 0 {
				t.Errorf("sent = %v", source.sent)
			}
		})
	}
}

// asReceived is wire as a client decodes it.
func asReceived(t *testing.T, wire appwire.WireError) appwire.WireError {
	t.Helper()
	encoded, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	var received appwire.WireError
	if err := json.Unmarshal(encoded, &received); err != nil {
		t.Fatal(err)
	}
	return received
}

// unreadMutations sends each message, note and link mutation whose gate reads
// the session first.
func unreadMutations(cfg hubcore.WebConfig, sources *appsource.Registry) map[string]func(context.Context) error {
	revision := uint64(1)
	input := []appwire.InputItem{{Type: "text", Text: "hello"}}
	ref := localAppRef(unsentSession)
	return map[string]func(context.Context) error{
		"start": func(ctx context.Context) error {
			_, err := unsentOperations(cfg, sources).Start(ctx, appwire.TurnStartParams{Ref: ref, ClientMutationID: unsentMutation, Input: input})
			return err
		},
		"queue": func(ctx context.Context) error {
			_, err := unsentOperations(cfg, sources).Queue(ctx, appwire.TurnQueueParams{Ref: ref, ClientMutationID: unsentMutation, Input: input, ExpectedAskRevision: &revision, ExpectedAskBootGeneration: "boot"})
			return err
		},
		"note": func(ctx context.Context) error {
			_, err := setNotesHumanWithResume(ctx, cfg, sources, appwire.NotesHumanSetParams{Ref: ref, ClientMutationID: unsentMutation, ExpectedInstanceID: unsentSession})
			return err
		},
		"link": func(ctx context.Context) error {
			_, err := removeURLWithResume(ctx, cfg, sources, appwire.UrlsRemoveParams{Ref: ref, ClientMutationID: unsentMutation, ExpectedInstanceID: unsentSession})
			return err
		},
	}
}

// A read that broke off decided nothing about the request, so the client keeps
// it and sends it again.
func TestUnreadSessionAfterResumeLeavesTheMutationToBeSentAgain(t *testing.T) {
	for name, readErr := range map[string]error{
		"wire":  appwire.InternalError("read failed"),
		"plain": errors.New("read broke off"),
	} {
		for method := range unreadMutations(hubcore.WebConfig{}, nil) {
			t.Run(name+"/"+method, func(t *testing.T) {
				cfg, sources, source := stoppedSessionHub(t)
				source.readErr = readErr
				err := unreadMutations(cfg, sources)[method](t.Context())
				wantOutcome(t, err, appwire.MutationOutcomeNotAccepted, appwire.RetryDispositionAutomatic)
				if len(source.sent) != 0 {
					t.Errorf("sent = %v", source.sent)
				}
			})
		}
	}
}

// A read that was answered with a definite no would get it again.
func TestDefiniteReadAnswerIsNotSentAgain(t *testing.T) {
	for method := range unreadMutations(hubcore.WebConfig{}, nil) {
		t.Run(method, func(t *testing.T) {
			cfg, sources, source := stoppedSessionHub(t)
			source.readErr = appwire.ResourceNotFound("no such session")
			wantUnsentRefusal(t, unreadMutations(cfg, sources)[method](t.Context()), source)
		})
	}
}

func unsentOperations(cfg hubcore.WebConfig, sources *appsource.Registry) *sessionOperations {
	return &sessionOperations{cfg: cfg, sources: sources, relays: newHubRelay(appserver.NewServer(appserver.ServerConfig{}), cfg, sources)}
}

func TestInputRefusedAfterResumeWithoutAskFencing(t *testing.T) {
	revision := uint64(1)
	input := []appwire.InputItem{{Type: "text", Text: "hello"}}
	ref := localAppRef(unsentSession)
	for name, send := range map[string]func(context.Context, *sessionOperations) error{
		"start": func(ctx context.Context, o *sessionOperations) error {
			_, err := o.Start(ctx, appwire.TurnStartParams{Ref: ref, ClientMutationID: unsentMutation, Input: input, ExpectedAskRevision: &revision, ExpectedAskBootGeneration: "boot"})
			return err
		},
		"steer": func(ctx context.Context, o *sessionOperations) error {
			_, err := o.Steer(ctx, appwire.TurnSteerParams{Ref: ref, ClientMutationID: unsentMutation, Input: input, ExpectedAskRevision: &revision, ExpectedAskBootGeneration: "boot"})
			return err
		},
		"queue": func(ctx context.Context, o *sessionOperations) error {
			_, err := o.Queue(ctx, appwire.TurnQueueParams{Ref: ref, ClientMutationID: unsentMutation, Input: input, ExpectedAskRevision: &revision, ExpectedAskBootGeneration: "boot"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, sources, source := stoppedSessionHub(t)
			source.running = name == "steer" // a steer resumes nothing
			wire := wantUnsentRefusal(t, send(t.Context(), unsentOperations(cfg, sources)), source)
			if data, _ := appwire.DecodedErrorData(wire.Data); data.EvenerErrorInfo != appwire.ErrorAskFenceUnsupportedOnDaemon {
				t.Errorf("info = %s", data.EvenerErrorInfo)
			}
		})
	}
}

func TestSessionMessageWithoutASourceIsNotAccepted(t *testing.T) {
	cfg, _, _ := stoppedSessionHub(t)
	cfg.PeerMessaging = true
	cfg.Roster = hubcore.NewRosterWithEntries()
	operations := unsentOperations(cfg, appsource.NewRegistry())
	operations.resolve = func(context.Context, string) (pinSession, error) { return pinSession{}, nil }
	ctx := context.WithValue(t.Context(), sessionBindingContextKey{}, appwire.SessionBinding{BindingID: "binding", Ref: "local:sender"})
	_, err := operations.message(ctx, appwire.ManagerView{Ref: "local:sender"}, appwire.SessionMessageRequest{
		Ref: localAppRef(unsentSession), ClientMutationID: unsentMutation, Text: "hello",
	})
	wantUnsentRefusal(t, err, nil)
}
