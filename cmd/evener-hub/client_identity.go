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

// requireHubRPCClient admits ordinary hub bearer/query clients but not a
// per-session daemon ticket, which is scoped to its session.
func requireHubRPCClient(ctx context.Context) error {
	actor, ok := clientActorFrom(ctx)
	if !ok || actor.Kind == clientActorSession {
		return appwire.InvalidRequest("a hub-authenticated client is required")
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

// hasHubQueryToken reports the U4-authenticated query credential. The edge
// accepts it only on GET, which includes the WebSocket handshake.
func (s *WebServer) hasHubQueryToken(r *http.Request) bool {
	return r.Method == http.MethodGet && s.isHubBearer(r.URL.Query().Get("token"))
}

// admitRPCRequest classifies a request that already passed the hub edge. The
// derived cookie is only a human-presence signal: human requires the U4
// authenticated bearer or query credential alongside it.
func (s *WebServer) admitRPCRequest(r *http.Request) context.Context {
	ctx := r.Context()
	if _, admitted := clientActorFrom(ctx); admitted {
		return ctx
	}
	presented := bearerToken(r)
	if presented != "" && !s.isHubBearer(presented) {
		// A non-hub bearer (a session ticket, stale or unknown) is never a
		// human, even when another credential is present.
		return withClientActor(ctx, clientActor{Kind: clientActorBearer})
	}
	kind := clientActorBearer
	if (s.isHubBearer(presented) || s.hasHubQueryToken(r)) && s.hasValidCookie(r) {
		kind = clientActorHuman
	}
	return withClientActor(ctx, clientActor{Kind: kind})
}
