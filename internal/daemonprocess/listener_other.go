//go:build !linux && !darwin

package daemonprocess

import (
	"context"

	"primeradiant.com/evener/rendezvous"
)

// ListenerLifetime is a no-op off the supported platforms, where no listener
// dial lock is applied.
type ListenerLifetime struct{}

func PrepareListenerLifetime(string, string) (*ListenerLifetime, error) {
	return &ListenerLifetime{}, nil
}

func (l *ListenerLifetime) BeginShutdown() func() { return func() {} }

func PrepareListenerDialLock(string, string) error { return nil }

func AcquireListenerDial(context.Context, rendezvous.Entry) (func(), error) {
	return func() {}, nil
}

func BeginListenerShutdown(string, string) func() { return func() {} }
