package hub

import (
	"cmp"
	"context"
	"errors"
	"syscall"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/rendezvous"
)

// maxCrashRestartsAtOnce bounds the daemons the hub starts together for crashed
// sessions: a machine that lost many of them at once has to load them all again.
const maxCrashRestartsAtOnce = 4

// crashRestarter starts a session again, without anyone acting, when its daemon
// died with unstarted accepted input still to run, or with an interrupted turn
// when ResumeKilledSessionsOnBoot is enabled. Every start goes through the
// resume a waiting message uses, so that path's ownership, fences and pauses
// hold here too, and a message that arrives at the same time gets the same
// daemon.
type crashRestarter struct {
	cfg     hubcore.WebConfig
	sources *appsource.Registry
	starts  chan struct{}
}

func newCrashRestarter(cfg hubcore.WebConfig, sources *appsource.Registry) *crashRestarter {
	return &crashRestarter{cfg: cfg, sources: sources, starts: make(chan struct{}, maxCrashRestartsAtOnce)}
}

// restartCrashedWhileAway reports every session whose daemon died while no hub
// watched. entries are the rendezvous files this hub found at its start: a
// daemon that shuts down removes its own, so one whose process is gone crashed.
func restartCrashedWhileAway(entries []rendezvous.Entry, restart func(gone hubcore.LiveEntry)) {
	for _, entry := range entries {
		if sessionID := cmp.Or(entry.SessionID, entry.ThreadID); sessionID != "" && bootDaemonGone(entry) {
			restart(hubcore.LiveEntry{Entry: entry, SessionID: sessionID, Crashed: true})
		}
	}
}

// restart starts the session of a daemon that has left for good again, for as
// long as it crashed with input to run. One caller works on a session at a
// time, and also answers for a crash reported in the meantime.
func (r *crashRestarter) restart(ctx context.Context, gone hubcore.LiveEntry) {
	if !gone.Crashed || !r.cfg.ResumeLocks.BeginCrashRestart(gone.SessionID) {
		return
	}
	for again := true; again; again = r.cfg.ResumeLocks.EndCrashRestart(gone.SessionID) {
		r.restartUntilServed(ctx, gone)
	}
}

var (
	// errNothingToRestart says that a session has no input the hub may start
	// it for.
	errNothingToRestart = errors.New("nothing to restart the session for")
	// errCrashesWithoutProgress says that a session had all its restarts.
	errCrashesWithoutProgress = errors.New("the session's daemons keep dying before they finish any of its messages")
)

// recordNotUnderstoodError is a saved record that was read and makes no sense.
// Reading it again changes nothing.
type recordNotUnderstoodError struct{ error }

// recordReadError tells a saved record that could not be read, which may pass,
// from one whose content cannot be understood.
func recordReadError(err error) error {
	if _, unread := errors.AsType[syscall.Errno](err); unread {
		return err
	}
	return recordNotUnderstoodError{err}
}

// restartUntilServed tries to start gone's session until a daemon serves it or
// nothing is left to start it for. The pause between tries is the one a waiting
// message keeps, and a daemon that died before it finished any input begins it
// like one that did not start. Only the number of such daemons is limited: a
// try that failed ran nothing, and goes on for as long as its cause may pass.
func (r *crashRestarter) restartUntilServed(ctx context.Context, gone hubcore.LiveEntry) {
	log := hubLogFor(r.cfg).With("session", gone.SessionID)
	locks := r.cfg.ResumeLocks
	ref := appsource.LocalDaemonWorkspaceRef(appwire.LocalSourceID, gone.Entry, gone.SessionID)
	conversation := deletionThreadID(ref, "")
	for failed := false; ; {
		for left := locks.ResumePauseLeft(conversation); left > 0; left = locks.ResumePauseLeft(conversation) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(left):
			}
		}
		err := r.start(ctx, ref, gone.SessionID)
		_, notUnderstood := errors.AsType[recordNotUnderstoodError](err)
		switch {
		case ctx.Err() != nil || errors.Is(err, errNothingToRestart):
			return
		case err == nil:
			log.Info("restarted a crashed session that had messages to run")
			return
		case errors.Is(err, errCrashesWithoutProgress) || notUnderstood || !resumeMayRecover(err):
			log.Warn("a crashed session stays stopped until somebody sends a message or resumes it", "error", err)
			return
		case !failed && !errors.Is(err, errDaemonDiedAgain):
			failed = true
			log.Warn("a crashed session could not be restarted; the hub goes on trying", "error", err)
		}
		if locks.ResumePauseLeft(conversation) <= 0 {
			locks.PauseResume(conversation, err)
		}
	}
}

// start starts sessionID for the input it still has to run, as soon as fewer
// than maxCrashRestartsAtOnce others are starting. That can take minutes, so
// what a person did to the session until then counts.
func (r *crashRestarter) start(ctx context.Context, ref, sessionID string) error {
	select {
	case r.starts <- struct{}{}:
		defer func() { <-r.starts }()
	case <-ctx.Done():
		return ctx.Err()
	}
	input, err := r.inputToRun(ctx, sessionID)
	if err != nil {
		return err
	}
	if len(input) == 0 {
		return errNothingToRestart
	}
	died, ok := r.cfg.ResumeLocks.NextCrashRestart(sessionID, input)
	if !ok {
		return errCrashesWithoutProgress
	}
	if died {
		return errDaemonDiedAgain
	}
	if err := resumeForWaitingMessage(ctx, r.cfg, ref, "", func() error {
		_, err := hubThreadAutoResume(ctx, r.cfg, r.sources, appwire.ThreadResumeParams{Ref: ref})
		return err
	}); err != nil {
		return err
	}
	r.cfg.ResumeLocks.NoteCrashRestarted(sessionID)
	return nil
}

// inputToRun is the accepted input the hub may start sessionID for, by mutation
// ID, or none. A session that is served, that a person stopped, archived or
// cleared away, or whose input waits for its user is left as it is, and so is
// an ACP session, whose owner only a person may replace. A deleted session is
// refused by the resume's own fence.
func (r *crashRestarter) inputToRun(ctx context.Context, sessionID string) ([]string, error) {
	cfg := r.cfg
	if cfg.Past == nil || cfg.ResumeLocks.CrashRestartHeld(sessionID) || sessionStillLive(cfg.Roster)(sessionID) {
		return nil, nil
	}
	// A daemon that a person ended by force leaves the roster like a crashed one.
	if recovery := cfg.ResumeLocks.RecoveryState(sessionID); recovery.Stopping > 0 || recovery.ResumeRequired {
		return nil, nil
	}
	entry, known := cfg.Past.FindForRead(sessionID)
	if !known || cfg.Past.CurrentSession(sessionID) != sessionID {
		return nil, nil
	}
	harness, err := savedACPHarness(entry)
	if harness != "" {
		return nil, nil
	}
	if err != nil {
		return nil, recordReadError(err)
	}
	decisions, err := searchDecisions(cfg)
	if err != nil {
		return nil, err
	}
	// Only a decision archives here. The index may not know yet that the
	// message woke a session untouched for weeks.
	now := time.Now()
	projectID, _ := stateDirProjectID(entry.StateDir)
	decisionID := hubcore.SessionDecisionID(decisions, sessionID, entry.Row().Ref().String())
	if hubcore.SessionArchived(decisions, decisionID, projectID, "", now, now) {
		return nil, nil
	}
	readUnfinished := agent.ReadPersistedUnstartedInput
	if cfg.ResumeKilledSessionsOnBoot {
		readUnfinished = agent.ReadPersistedUnfinishedInput
	}
	input, runs, err := readUnfinished(ctx, entry.StateDir, sessionID)
	if err != nil {
		return nil, recordReadError(err)
	}
	if !runs {
		return nil, nil
	}
	return input, nil
}

// holdCrashRestartAfterStop keeps a session a person stopped from being
// started again. A daemon that answered the Stop parked the input itself; when
// none did, only the hub knows of it, until the session is resumed or takes a
// later message.
func holdCrashRestartAfterStop(cfg hubcore.WebConfig, ref, threadID string, stopErr error) {
	unanswered := isSessionUnavailableError(stopErr) || isMutationOutcomeUnknownError(stopErr)
	if stopErr == nil || unanswered {
		cfg.ResumeLocks.HoldCrashRestart(currentSessionID(cfg, ref, threadID), unanswered)
	}
}

// endCrashRestartHoldAfterMessage lets go of a session a person stopped, once a
// daemon took a later message from a person: nobody has to have resumed the
// session through this hub for that.
func endCrashRestartHoldAfterMessage(cfg hubcore.WebConfig, ref, threadID string, messageErr error) {
	if messageErr == nil {
		cfg.ResumeLocks.HoldCrashRestart(currentSessionID(cfg, ref, threadID), false)
	}
}

// currentSessionID names the session that answers for a request's conversation
// on this machine, or "" when it is another machine's.
func currentSessionID(cfg hubcore.WebConfig, ref, threadID string) string {
	id := deletionThreadID(ref, threadID)
	if id == "" || cfg.Past == nil {
		return id
	}
	return cfg.Past.CurrentSession(id)
}
