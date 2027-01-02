package hubcore

import (
	"errors"

	"primeradiant.com/evener/execsupport/fsatomic"
)

// ErrWriteApplied marks a failure that happened after a write already
// landed: the file or config carries the new state, so only a step after it
// failed. A caller that announces applied writes to other clients must
// announce one of these too, or every other client stays on the pre-write
// state. KeybindingsPostRenameError answers the check for the keybindings
// store, and WriteApplied wraps a failure in this sentinel without changing the
// failure's own message or wire class, which WriteDidApply reads back with
// errors.Is. The hub's instance controller derives that wrap from the
// applied-write record the providers.toml write primitive sets and folds onto
// the mutation's error while its lock is held (appliedWrites in
// cmd/evener-hub/app_write_applied.go), and its auth controller derives it per
// call from credentialWrite's success, so a new error path cannot forget the
// marker. The remaining direct writes (the agents-doc save, launch's
// SetLayer/TrustRepo) wrap at their single post-write site.
var ErrWriteApplied = errors.New("the write landed before this failed")

// appliedError marks err as reporting a failure that followed a write which
// stands, without changing err's own message or wire class: Error() returns
// it verbatim, and Unwrap exposes both err (so appserver's router still
// resolves a wrapped WireError through errors.AsType) and ErrWriteApplied (so
// WriteDidApply's errors.Is finds it).
type appliedError struct{ err error }

func (e *appliedError) Error() string   { return e.err.Error() }
func (e *appliedError) Unwrap() []error { return []error{e.err, ErrWriteApplied} }

// WriteApplied marks err as reporting a failure that followed a write which
// stands.
func WriteApplied(err error) error {
	if err == nil {
		return nil
	}
	return &appliedError{err: err}
}

// WriteDidApply answers the handlers' one question: is there a change the
// other clients need to hear about? A nil error is the ordinary applied
// write; ErrWriteApplied marks one that landed before a later step failed.
func WriteDidApply(err error) bool {
	return err == nil || errors.Is(err, ErrWriteApplied)
}

// SavedWrite marks a failed fsatomic save whose rename landed (the new contents
// are on disk, only their durability is unconfirmed) as an applied write, so
// the other clients still hear about the change. Any other error passes
// through.
func SavedWrite(err error) error {
	if errors.Is(err, fsatomic.ErrPublished) {
		return WriteApplied(err)
	}
	return err
}
