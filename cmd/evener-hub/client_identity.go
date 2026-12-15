package hub

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
)

type clientActorKind uint8

const (
	clientActorHuman clientActorKind = iota + 1
	clientActorSession
	clientActorBearer
)

// clientActor is the server-derived identity of an admitted connection.
type clientActor struct {
	Kind       clientActorKind
	SessionRef string
}
type clientActorKey struct{}

func withClientActor(ctx context.Context, actor clientActor) context.Context {
	return context.WithValue(ctx, clientActorKey{}, actor)
}
func withHumanClient(ctx context.Context) context.Context {
	return withClientActor(ctx, clientActor{Kind: clientActorHuman})
}
func clientActorFrom(ctx context.Context) (clientActor, bool) {
	actor, ok := ctx.Value(clientActorKey{}).(clientActor)
	return actor, ok
}

// isHumanClient requires positive human admission.
func isHumanClient(ctx context.Context) bool {
	actor, ok := clientActorFrom(ctx)
	return ok && actor.Kind == clientActorHuman
}
func requireHumanClient(ctx context.Context) error {
	if !isHumanClient(ctx) {
		return appwire.InvalidRequest("an admitted human client is required")
	}
	return nil
}
func bearerToken(r *http.Request) string {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(token)
}

// sessionForBearer admits the per-session daemon token.
func (s *WebServer) sessionForBearer(r *http.Request) (string, bool) {
	token := bearerToken(r)
	if token == "" || s.sources == nil {
		return "", false
	}
	return s.sources.SessionForToken(token)
}
func (s *WebServer) isHubBearer(token string) bool {
	return s.cfg.AuthToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.AuthToken)) == 1
}

func (s *WebServer) hasValidCookie(r *http.Request) bool {
	if s.cfg.AuthToken == "" {
		return false
	}
	for _, cookie := range r.Cookies() {
		if hubedge.CookieCredentialValid(cookie.Value, s.cfg.AuthToken) {
			return true
		}
	}
	return false
}

// admitRPCRequest classifies a request that already passed the hub edge.
func (s *WebServer) admitRPCRequest(r *http.Request) context.Context {
	ctx := r.Context()
	if _, admitted := clientActorFrom(ctx); admitted {
		return ctx
	}
	if s.cfg.AuthToken == "" {
		// The hub edge's documented test-only escape hatch admits the caller.
		return withHumanClient(ctx)
	}
	kind := clientActorBearer
	if s.hasValidCookie(r) {
		kind = clientActorHuman
	}
	return withClientActor(ctx, clientActor{Kind: kind})
}
