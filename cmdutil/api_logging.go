package cmdutil

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// AttachAPILogger installs the standard Evener API logger on client. Entries
// route per session to <stateDir>/sessions/<session_id>.api.jsonl, sibling to
// the session transcript. The returned function must be called during shutdown.
func AttachAPILogger(client *llm.Client, stateDir string, warnings io.Writer, resumedSessionID ...string) (func() error, error) {
	if len(resumedSessionID) > 1 {
		return nil, errors.New("attach API logger accepts at most one resumed session ID")
	}
	reserveSession, closeLog, err := AttachSessionAPILogger(context.Background(), client, stateDir, warnings, true)
	if err != nil {
		return nil, err
	}
	if len(resumedSessionID) == 1 {
		sessionID := resumedSessionID[0]
		if err := reserveSession(sessionID); err != nil {
			_ = closeLog()
			return nil, err
		}
	}
	return closeLog, nil
}

// AttachSessionAPILogger installs the standard Evener API logger and returns the
// ownership boundary that fresh-session creation must call as soon as it mints
// an ID. Reserving before session persistence prevents a concurrent resume
// from acquiring the same session while its original process is still idle.
// Canceling ctx interrupts pending reservations without releasing held ones.
// recordAttempts selects durable canonical recording; false attaches the
// ownership-only logger, which keeps the per-session lock but discards records
// (the default, since API-request logging is opt-in).
func AttachSessionAPILogger(ctx context.Context, client *llm.Client, stateDir string, warnings io.Writer, recordAttempts bool) (func(string) error, func() error, error) {
	var apiLog *llm.APILogger
	var err error
	if recordAttempts {
		apiLog, err = llm.NewSessionAPILogger(stateDir)
	} else {
		apiLog, err = llm.NewSessionOwnershipAPILogger(stateDir)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("initialize canonical API log: %w", err)
	}

	if warnings != nil {
		apiLog.SetFailureObserver(func(failure llm.APILogFailure) {
			_, _ = fmt.Fprintf(warnings, "warning: canonical API log %s failed (session=%s group=%s attempt=%s): %v\n",
				failure.Operation, failure.SessionID, failure.AttemptGroupID, failure.AttemptID, failure.Err)
		})
	}
	logger := &sessionAPILogger{APILogger: apiLog, admissions: make(map[string]func())}
	if recordAttempts {
		client.Use(logger)
	} else {
		// A wrapped attempt sink looks persistent to the client. Let the
		// underlying middleware bind its own discarding sink instead.
		type owner interface {
			llm.Middleware
			ReleaseSession(string) error
		}
		client.Use(struct{ owner }{logger})
	}
	ctx, cancel := context.WithCancel(ctx)
	reserveSession := func(sessionID string) error {
		if err := logger.reserve(ctx, stateDir, sessionID); err != nil {
			if errors.Is(err, llm.ErrAPILogTargetLocked) {
				return fmt.Errorf("session %s is already running; send work to the live session or fork it: %w", sessionID, err)
			}
			return fmt.Errorf("reserve canonical API log for session %s: %w", sessionID, err)
		}
		return nil
	}
	closeLog := func() error {
		cancel()
		logger.mu.Lock()
		defer logger.mu.Unlock()
		err := apiLog.Close()
		for _, release := range logger.admissions {
			release()
		}
		clear(logger.admissions)
		return err
	}
	return reserveSession, closeLog, nil
}

type sessionAPILogger struct {
	*llm.APILogger
	mu         sync.Mutex
	admissions map[string]func()
}

func (l *sessionAPILogger) reserve(ctx context.Context, dir, id string) error {
	if dir == "" {
		return l.ReserveSession(id)
	}
	// Wait outside the lock so one publication cannot delay unrelated
	// owners or shutdown. ReserveSession opens the current named path.
	release, _, err := schema.AdmitTranscript(ctx, dir, id)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.ReserveSession(id); err != nil || l.admissions[id] != nil {
		release()
		return err
	}
	l.admissions[id] = release
	return nil
}

func (l *sessionAPILogger) ReleaseSession(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.APILogger.ReleaseSession(id)
	if release := l.admissions[id]; release != nil {
		release()
		delete(l.admissions, id)
	}
	return err
}
