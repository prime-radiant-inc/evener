package llm

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/llm/registry"
)

type stubProtocol struct{ id string }

func (s stubProtocol) ID() string            { return s.id }
func (stubProtocol) PrunablePaths() []string { return nil }
func (stubProtocol) BuildBody(Request, registry.Resolved) (map[string]any, error) {
	return map[string]any{}, nil
}
func (stubProtocol) Complete(context.Context, Request, registry.Resolved) (Response, error) {
	return Response{}, nil
}
func (stubProtocol) Stream(context.Context, Request, registry.Resolved) (Stream, error) {
	return nil, ErrStreamUnsupported
}
func (stubProtocol) ListModels(context.Context, registry.Resolved) ([]registry.Model, error) {
	return nil, ErrModelListingUnsupported
}
func (stubProtocol) CountTokens(context.Context, Request, registry.Resolved) (int, error) {
	return 0, ErrInputTokenCountUnsupported
}

var testRegistrations atomic.Uint64

// uniqueTestID returns an id no other registration in this process holds. The
// protocol and authenticator registries refuse a repeated id and never forget
// one, so a fixed id would fail the second run of a test under -count.
func uniqueTestID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, testRegistrations.Add(1))
}

// registerTestProtocol registers the protocol build makes around a stub that
// carries a fresh id, and returns that id.
func registerTestProtocol(build func(stubProtocol) Protocol) string {
	id := uniqueTestID("test-proto")
	RegisterProtocol(build(stubProtocol{id: id}))
	return id
}

type stubAuth struct{}

func (stubAuth) Apply(context.Context, *http.Request, registry.Resolved) error { return nil }

type stubPreparer struct{ stubAuth }

func (stubPreparer) PrepareRequest(context.Context, *http.Request, map[string]any, Request, registry.Resolved) error {
	return nil
}
func (stubPreparer) RequiresStreamingComplete() bool { return true }

func TestRegisterProtocolAndLookup(t *testing.T) {
	t.Parallel()
	id := registerTestProtocol(func(id stubProtocol) Protocol { return id })
	p, ok := ProtocolFor(id)
	if !ok || p.ID() != id {
		t.Fatalf("ProtocolFor = %v, %v", p, ok)
	}
	if _, ok := ProtocolFor("test-proto-missing"); ok {
		t.Fatal("unknown protocol must not resolve")
	}
}

func TestRegisterProtocolRejectsDuplicatesAndEmptyIDs(t *testing.T) {
	t.Parallel()
	id := registerTestProtocol(func(id stubProtocol) Protocol { return id })
	assertPanics(t, "duplicate", func() { RegisterProtocol(stubProtocol{id: id}) })
	assertPanics(t, "empty id", func() { RegisterProtocol(stubProtocol{}) })
}

func TestRegisterAuthenticatorAndPreparer(t *testing.T) {
	t.Parallel()
	plain, preparer := uniqueTestID("test-auth"), uniqueTestID("test-auth")
	RegisterAuthenticator(plain, stubAuth{})
	RegisterAuthenticator(preparer, stubPreparer{})
	if _, ok := AuthenticatorFor(plain); !ok {
		t.Fatal("plain authenticator not found")
	}
	if _, ok := RequestPreparerFor(plain); ok {
		t.Fatal("plain authenticator must not be a preparer")
	}
	prep, ok := RequestPreparerFor(preparer)
	if !ok || !prep.RequiresStreamingComplete() {
		t.Fatalf("preparer lookup = %v, %v", prep, ok)
	}
	if _, ok := AuthenticatorFor("test-auth-missing"); ok {
		t.Fatal("unknown scheme must not resolve")
	}
	assertPanics(t, "duplicate scheme", func() { RegisterAuthenticator(plain, stubAuth{}) })
	assertPanics(t, "empty scheme", func() { RegisterAuthenticator("", stubAuth{}) })
}

func assertPanics(t *testing.T, what string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s: expected panic", what)
		}
	}()
	fn()
}
