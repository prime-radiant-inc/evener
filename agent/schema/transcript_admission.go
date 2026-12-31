package schema

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"primeradiant.com/evener/identifier"
)

// AdmitTranscript shares the session with other foreground users. A caller
// that waited for publication must re-resolve any precomputed target set
// before taking owner reservations. The sessions directory must exist.
func AdmitTranscript(ctx context.Context, dir, id string) (release func(), waited bool, err error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, waited, err
		}
		release, err = tryTranscriptAdmission(dir, id, false)
		if !errors.Is(err, ErrTranscriptBusy) {
			return release, waited, err
		}
		waited = true
		select {
		case <-ctx.Done():
			return nil, true, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// ErrTranscriptBusy tells a background publisher to yield to a foreground user.
var ErrTranscriptBusy = errors.New("transcript in use")

// TryPublishTranscript takes one exclusive claim without waiting. A publisher
// needs every claim in the family before it may try any owner reservation.
func TryPublishTranscript(dir, id string) (func(), error) {
	return tryTranscriptAdmission(dir, id, true)
}

func tryTranscriptAdmission(dir, id string, exclusive bool) (func(), error) {
	if err := ValidateSessionID(id); err != nil {
		return nil, err
	}
	return tryHistoryLock(SessionTranscriptPath(dir, id), admissionByte, exclusive)
}

const (
	admissionByte = iota
	nameByte
)

// TryTranscriptName excludes creation and removal even when the body is
// absent. A foreground deleter or offline upgrade already holds admission.
// The returned function releases only the name, not that admission.
func TryTranscriptName(path string) (func(), error) {
	return tryHistoryLock(path, nameByte, true)
}

// TryWithSessionMetaWriteLock uses both of the normal metadata writer's
// locks. Maintenance yields immediately if either is busy and must never
// create the metadata lock or its directory.
func TryWithSessionMetaWriteLock(dir, id string, fn func() error) (bool, error) {
	if err := ValidateSessionID(id); err != nil {
		return false, err
	}
	stripe := sessionMetaWriteLock(id)
	if !stripe.TryLock() {
		return false, nil
	}
	defer stripe.Unlock()
	f, err := identifier.OpenRegularNoFollow(filepath.Join(SessionsDir(dir), id+SessionMetaLockSuffix))
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	return tryWithTranscriptLock(f, fn)
}

// WithUnpublishedFork serializes recovery and rollback with the first metadata
// save. Yield rather than wait for a publisher that may need a transcript claim.
func WithUnpublishedFork(dir, id string, fn func() error) error {
	if err := ValidateSessionID(id); err != nil {
		return err
	}
	// A crash before the first metadata save can leave no lock file yet.
	path := filepath.Join(SessionsDir(dir), id+SessionMetaLockSuffix)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err == nil {
		if err := f.Close(); err != nil {
			return err
		}
	} else if !os.IsExist(err) {
		return err
	}
	locked, err := TryWithSessionMetaWriteLock(dir, id, func() error {
		if _, err := os.Lstat(SessionMetaPath(dir, id)); err == nil {
			return os.ErrExist
		} else if !os.IsNotExist(err) {
			return err
		}
		return fn()
	})
	if err == nil && !locked {
		return ErrTranscriptBusy
	}
	return err
}

// RecoverForkMeta finishes an unpublished fork under both metadata writer
// locks. Keyed creation and retry hold exclusive transcript admission; a
// fresh CLI launch holds shared admission and API-log ownership. Creation
// pins the new body through publication; retry guards the existing body.
func RecoverForkMeta(dir, id string, prepare func() (SessionMeta, error)) error {
	return WithUnpublishedFork(dir, id, func() error {
		meta, err := prepare()
		if err != nil {
			return err
		}
		if meta.ID != id {
			return os.ErrInvalid
		}
		return writeSessionMetaLocked(sessionMetaFS, dir, meta)
	})
}
