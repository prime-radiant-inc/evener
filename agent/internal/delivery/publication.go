package delivery

import (
	"context"
	"time"
)

// NoBound is the explicit "no caller supplied a stall budget" value for the
// publication path. It is a real context rather than nil so callers with no
// bound name that fact; SuppliedCallerBound still treats nil and NoBound as
// absent.
type NoBound struct{}

func (NoBound) Deadline() (time.Time, bool) { return time.Time{}, false }
func (NoBound) Done() <-chan struct{}       { return nil }
func (NoBound) Err() error                  { return nil }
func (NoBound) Value(key any) any           { return nil }

// SuppliedCallerBound reports whether bound is anything other than one of the
// two encodings of "no bound": a nil context and NoBound. Every real context,
// including context.Background() and contexts without a deadline, is supplied.
func SuppliedCallerBound(bound context.Context) bool {
	if bound == nil {
		return false
	}
	_, absent := bound.(NoBound)
	return !absent
}
