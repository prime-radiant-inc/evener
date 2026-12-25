package hub

import (
	"cmp"
	"context"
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
// died with accepted input still to run. Every start goes through the resume a
// waiting message uses, so that path's ownership, fences and pauses hold here
// too, and a message that arrives at the same time gets the same daemon.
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
func restartCrashedWhileAway(entries []rendezvous.Entry, daemonGone func(rendezvous.Entry) bool, restart func(gone hubcore.LiveEntry)) {
	for _, entry := range entries {
		if sessionID := cmp.Or(entry.SessionID, entry.ThreadID); sessionID != "" && daemonGone(entry) {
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

// restartUntilServed tries to start gone's session until a daemon serves it,
// nothing is left to start it for, or its tries are spent. The pause between
// tries is the one a waiting message keeps, and a daemon that died before it
// finished any input begins it like one that did not start.
func (r *crashRestarter) restartUntilServed(ctx context.Context, gone hubcore.LiveEntry) {
	log := hubLogFor(r.cfg).With("session", gone.SessionID)
	locks := r.cfg.ResumeLocks
	ref := appsource.LocalDaemonWorkspaceRef(appwire.LocalSourceID, gone.Entry, gone.SessionID)
	conversation := deletionThreadID(ref, "")
	for crashed := true; ; crashed = false {
		input := r.inputToRun(ctx, gone.SessionID)
		if len(input) == 0 {
			return
		}
		again, ok := locks.NextCrashRestart(gone.SessionID, input)
		if !ok {
			log.Warn("a crashed session finishes none of its messages; it stays stopped until somebody sends a message or resumes it")
			return
		}
		if again && crashed {
			locks.PauseResume(conversation, errDaemonDiedAgain)
		}
		if left := locks.ResumePauseLeft(conversation); left > 0 {
			for ; left > 0; left = locks.ResumePauseLeft(conversation) {
				select {
				case <-ctx.Done():
					return
				case <-time.After(left):
				}
			}
			if len(r.inputToRun(ctx, gone.SessionID)) == 0 {
				return
			}
		}
		err := r.start(ctx, ref)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			log.Info("restarted a crashed session that had messages to run")
			return
		}
		log.Warn("a crashed session could not be restarted", "error", err)
		if !resumeMayRecover(err) {
			return
		}
	}
}

func (r *crashRestarter) start(ctx context.Context, ref string) error {
	select {
	case r.starts <- struct{}{}:
		defer func() { <-r.starts }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return resumeForWaitingMessage(ctx, r.cfg, ref, "", func() error {
		_, err := hubThreadAutoResume(ctx, r.cfg, r.sources, appwire.ThreadResumeParams{Ref: ref})
		return err
	})
}

// inputToRun is the accepted input the hub may start sessionID for, by mutation
// ID, or none. A session that is served, that a person stopped, archived or
// cleared away, or whose input waits for its user is left as it is, and so is
// an ACP session, whose owner only a person may replace. Deleted and
// force-stopped sessions are refused by the resume's own fences.
func (r *crashRestarter) inputToRun(ctx context.Context, sessionID string) []string {
	cfg := r.cfg
	if cfg.Past == nil || cfg.ResumeLocks.CrashRestartHeld(sessionID) || sessionStillLive(cfg.Roster)(sessionID) {
		return nil
	}
	entry, known := cfg.Past.FindForRead(sessionID)
	if !known || cfg.Past.CurrentSession(sessionID) != sessionID {
		return nil
	}
	if harness, err := savedACPHarness(entry); harness != "" || err != nil {
		return nil
	}
	decisions, err := searchDecisions(cfg)
	if err != nil {
		return nil
	}
	// Only a decision archives here. The index may not know yet that the
	// message woke a session untouched for weeks.
	now := time.Now()
	projectID, _ := stateDirProjectID(entry.StateDir)
	if hubcore.SessionArchived(decisions, sessionID, projectID, "", now, now) {
		return nil
	}
	input, runs, err := agent.ReadPersistedUnfinishedInput(ctx, entry.StateDir, sessionID)
	if err != nil || !runs {
		return nil
	}
	return input
}

// holdCrashRestartAfterStop keeps a session a person stopped from being
// started again. A daemon that answered the Stop parked the input itself; when
// none did, only the hub knows of it, until the session is resumed.
func holdCrashRestartAfterStop(cfg hubcore.WebConfig, ref, threadID string, stopErr error) {
	unanswered := isSessionUnavailableError(stopErr) || isMutationOutcomeUnknownError(stopErr)
	if stopErr == nil || unanswered {
		cfg.ResumeLocks.HoldCrashRestart(currentSessionID(cfg, ref, threadID), unanswered)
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
