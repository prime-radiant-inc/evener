package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
)

const maxHTMLDebugBrowserPayload = 96 << 10

func htmlDebugStatus(code int) appwire.HTMLDebugBrowserResponse {
	return appwire.HTMLDebugBrowserResponse{Status: code}
}

type remoteHTMLDebugOwner interface {
	ExchangeHTMLDebug(context.Context, appwire.HTMLDebugBrowserParams) (appwire.HTMLDebugBrowserResponse, error)
}

// The owner does not route recursively or accept browser calls via the general
// RPC edge. Both HTTP and RPC admission require the opted-in broker.
func registerHTMLDebugBrowser(server *appserver.Server, b *htmlDebugBroker) {
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHTMLDebugBrowser, func(ctx context.Context, p appwire.HTMLDebugBrowserParams) (appwire.HTMLDebugBrowserResponse, error) {
		peer := appserver.SessionToolsPeerID(ctx)
		if hostRoutingOrigin(ctx) != hostRoutingOriginBridge || peer == "" || peer == "local" || !appwire.ValidRefPart(peer) {
			return appwire.HTMLDebugBrowserResponse{}, appwire.InvalidRequest("identified peer required")
		}
		if b == nil {
			return appwire.HTMLDebugBrowserResponse{}, appwire.ResourceNotFound("browser unavailable")
		}
		return b.exchange(ctx, p), nil
	})
}

func (s *WebServer) browserExchange(ctx context.Context, session string, p appwire.HTMLDebugBrowserParams) appwire.HTMLDebugBrowserResponse {
	if s.htmlDebug == nil {
		return htmlDebugStatus(404)
	}
	ref, remote := hostQualifiedRouteRef(session)
	if !remote {
		p.SessionID = session
		return s.htmlDebug.exchange(ctx, p)
	}
	if p.Action != "claim" && p.Action != "result" {
		return htmlDebugStatus(404)
	}
	if !json.Valid(p.Payload) {
		return htmlDebugStatus(400)
	}
	owner, ok := owningSourceAs[remoteHTMLDebugOwner](s.sources, ref)
	if !ok {
		return htmlDebugStatus(503)
	}
	p.SessionID = ref.ThreadID
	if identifier.ValidateSessionID(p.SessionID) != nil {
		return htmlDebugStatus(400)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := owner.ExchangeHTMLDebug(ctx, p)
	if err != nil {
		return htmlDebugStatus(sessionDocumentProxyStatus(err))
	}
	switch resp.Status {
	case 200:
		if p.Action != "claim" || resp.Claim == nil || !resp.Claim.Valid() {
			return htmlDebugStatus(502)
		}
	case 204, 400, 404, 409, 429:
		if resp.Claim != nil {
			return htmlDebugStatus(502)
		}
	default:
		return htmlDebugStatus(502)
	}
	return resp
}

func (b *htmlDebugBroker) exchange(ctx context.Context, p appwire.HTMLDebugBrowserParams) appwire.HTMLDebugBrowserResponse {
	if identifier.ValidateSessionID(p.SessionID) != nil || len(p.Payload) > maxHTMLDebugBrowserPayload {
		return htmlDebugStatus(400)
	}
	d := json.NewDecoder(bytes.NewReader(p.Payload))
	d.DisallowUnknownFields()
	decode := func(v any) bool { return d.Decode(v) == nil && d.Decode(&struct{}{}) == io.EOF }
	switch p.Action {
	case "claim":
		var data struct {
			ClientID string `json:"clientId"`
		}
		if !decode(&data) || !validDebugClientID(data.ClientID) {
			return htmlDebugStatus(400)
		}
		wait, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		q := &debugWaiter{p.SessionID, data.ClientID, make(chan htmlDebugClaim, 1), wait}
		b.mu.Lock()
		if len(b.waiters) >= 256 {
			b.mu.Unlock()
			return htmlDebugStatus(429)
		}
		b.waiters[q] = true
		b.mu.Unlock()
		defer func() { b.mu.Lock(); delete(b.waiters, q); b.mu.Unlock() }()
		select {
		case <-wait.Done():
			return htmlDebugStatus(204)
		case c := <-q.claim:
			return appwire.HTMLDebugBrowserResponse{Status: 200, Claim: &c}
		}
	case "result":
		var data htmlDebugReport
		if !decode(&data) {
			return htmlDebugStatus(400)
		}
		result, ok := data.observation()
		if !ok {
			return htmlDebugStatus(400)
		}
		if !b.complete(p.SessionID, data, result) {
			return htmlDebugStatus(409)
		}
		return htmlDebugStatus(204)
	default:
		return htmlDebugStatus(404)
	}
}
