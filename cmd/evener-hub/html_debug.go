package hub

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

type htmlDebugClaim struct {
	RunID       string                    `json:"runId"`
	ClaimToken  string                    `json:"claimToken"`
	SnapshotRef string                    `json:"snapshotRef"`
	Javascript  string                    `json:"javascript"`
	Viewport    appwire.HTMLDebugViewport `json:"viewport"`
	DeadlineMS  int64                     `json:"deadlineMs"`
}
type debugWaiter struct {
	session, client string
	claim           chan htmlDebugClaim
	ctx             context.Context
}
type debugCallKey struct{ session, instance, call string }
type htmlDebugRun struct {
	key     debugCallKey
	req     appwire.HTMLDebugRequest
	claim   htmlDebugClaim
	client  string
	started time.Time
	done    chan struct{}
	result  *appwire.HTMLDebugResult
}
type htmlDebugBroker struct {
	mu      sync.Mutex
	waiters map[*debugWaiter]bool
	calls   map[debugCallKey]*htmlDebugRun
	active  map[string]*htmlDebugRun
}

func newHTMLDebugBroker() *htmlDebugBroker {
	return &htmlDebugBroker{waiters: make(map[*debugWaiter]bool), calls: make(map[debugCallKey]*htmlDebugRun), active: make(map[string]*htmlDebugRun)}
}
func (b *htmlDebugBroker) run(ctx context.Context, session, instance string, p appwire.HTMLDebugRequest) appwire.HTMLDebugResult {
	fail := func(reason string) appwire.HTMLDebugResult {
		return appwire.HTMLDebugResult{SnapshotRef: p.SnapshotRef, Reason: reason}
	}
	if ctx.Err() != nil {
		return fail("cancelled")
	}
	if b == nil {
		return fail("browser_unavailable")
	}
	key := debugCallKey{session, instance, p.CallID}
	b.mu.Lock()
	now := time.Now()
	for k, r := range b.calls {
		if r.result != nil && now.Sub(r.started) > 2*time.Minute {
			delete(b.calls, k)
		}
	}
	if previous := b.calls[key]; previous != nil {
		b.mu.Unlock()
		// A transport retry can carry a refreshed caller-side timeout, but cannot change the original task.
		p.DeadlineMS = previous.req.DeadlineMS
		if previous.req != p {
			return fail("interrupted")
		}
		select {
		case <-ctx.Done():
			return fail("cancelled")
		case <-previous.done:
			return *previous.result
		}
	}
	remaining := time.Until(time.UnixMilli(p.DeadlineMS))
	if remaining <= 0 || remaining > time.Minute {
		b.mu.Unlock()
		return fail("timeout")
	}
	if len(b.calls) >= 512 {
		b.mu.Unlock()
		return fail("browser_unavailable")
	}
	var waiter *debugWaiter
	for w := range b.waiters {
		if w.session == session && w.ctx.Err() == nil {
			waiter = w
			break
		}
	}
	if waiter == nil {
		b.mu.Unlock()
		return fail("browser_unavailable")
	}
	delete(b.waiters, waiter)
	c := htmlDebugClaim{rand.Text(), rand.Text(), p.SnapshotRef, p.Javascript, p.Viewport, p.DeadlineMS}
	run := &htmlDebugRun{key: key, req: p, claim: c, client: waiter.client, started: now, done: make(chan struct{})}
	b.calls[key] = run
	b.active[c.RunID] = run
	waiter.claim <- c
	b.mu.Unlock()
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	reason := ""
	select {
	case <-timer.C:
		reason = "timeout"
	case <-ctx.Done():
		reason = "cancelled"
	case <-run.done:
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if run.result == nil {
		b.finish(run, fail(reason))
	}
	return *run.result
}

// finish settles a run exactly once while holding the broker lock.
func (b *htmlDebugBroker) finish(r *htmlDebugRun, result appwire.HTMLDebugResult) {
	result.ElapsedMS = time.Since(r.started).Milliseconds()
	result.SnapshotRef = r.req.SnapshotRef
	r.result = &result
	delete(b.active, r.claim.RunID)
	close(r.done)
}

type htmlDebugReport struct {
	ClientID   string          `json:"clientId"`
	RunID      string          `json:"runId"`
	ClaimToken string          `json:"claimToken"`
	OK         *bool           `json:"ok"`
	Value      json.RawMessage `json:"value"`
	Reason     string          `json:"reason"`
	Console    []string        `json:"console"`
	Errors     []string        `json:"errors"`
	Truncated  bool            `json:"truncated"`
}

func (p htmlDebugReport) observation() (appwire.HTMLDebugResult, bool) {
	r := appwire.HTMLDebugResult{Value: p.Value, Reason: p.Reason, Truncated: p.Truncated}
	if p.OK == nil {
		return r, false
	}
	r.OK = *p.OK
	if r.OK {
		if r.Reason != "" || len(r.Value) == 0 {
			return r, false
		}
		if len(r.Value) > 32768 {
			r.Value = nil
			r.OK = false
			r.Reason = "result_too_large"
			r.Truncated = true
		}
	} else {
		switch r.Reason {
		case "app_exception", "script_exception", "unserializable_result", "timeout", "cancelled", "interrupted", "snapshot_unavailable", "browser_unavailable", "result_too_large":
		default:
			return r, false
		}
		r.Value = nil
	}
	capEvents := func(events []string, max int) []string {
		if len(events) > max {
			events = events[:max]
			r.Truncated = true
		}
		for i, s := range events {
			if len(s) > 1024 {
				s = s[:1024]
				for !utf8.ValidString(s) {
					s = s[:len(s)-1]
				}
				events[i] = s
				r.Truncated = true
			}
		}
		return events
	}
	r.Console = capEvents(p.Console, 100)
	r.Errors = capEvents(p.Errors, 50)
	// Keep the serialized owner result within budget even after JSON escaping.
	budget := 60 << 10
	v, _ := json.Marshal(r.Value)
	if len(v) > budget {
		r.Value = nil
		r.OK = false
		r.Reason = "result_too_large"
		r.Truncated = true
	} else {
		budget -= len(v)
	}
	fit := func(events []string) []string {
		for i, s := range events {
			e, _ := json.Marshal(s)
			budget -= len(e) + 1
			if budget < 0 {
				r.Truncated = true
				return events[:i]
			}
		}
		return events
	}
	r.Errors = fit(r.Errors)
	r.Console = fit(r.Console)
	return r, true
}
func (b *htmlDebugBroker) complete(session string, p htmlDebugReport, r appwire.HTMLDebugResult) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	run := b.active[p.RunID]
	if run == nil || run.key.session != session || run.client != p.ClientID || run.claim.ClaimToken != p.ClaimToken || time.Now().UnixMilli() >= run.req.DeadlineMS {
		return false
	}
	b.finish(run, r)
	return true
}
func (s *WebServer) handleHTMLDebug(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	session := canonicalRouteID(r.PathValue("session"))
	b := s.htmlDebug
	if b == nil || identifier.ValidateSessionID(session) != nil {
		http.NotFound(w, r)
		return
	}
	if err := http.NewCrossOriginProtection().Check(r); err != nil || r.Header.Get("Origin") == "null" {
		w.WriteHeader(403)
		return
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct != "application/json" {
		w.WriteHeader(415)
		return
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 96<<10))
	d.DisallowUnknownFields()
	decode := func(v any) bool { return d.Decode(v) == nil && d.Decode(&struct{}{}) == io.EOF }
	switch r.PathValue("action") {
	case "claim":
		var p struct {
			ClientID string `json:"clientId"`
		}
		if !decode(&p) || !validDebugClientID(p.ClientID) {
			w.WriteHeader(400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
		defer cancel()
		q := &debugWaiter{session, p.ClientID, make(chan htmlDebugClaim, 1), ctx}
		b.mu.Lock()
		if len(b.waiters) >= 256 {
			b.mu.Unlock()
			w.WriteHeader(429)
			return
		}
		b.waiters[q] = true
		b.mu.Unlock()
		defer func() { b.mu.Lock(); delete(b.waiters, q); b.mu.Unlock() }()
		select {
		case <-ctx.Done():
			w.WriteHeader(204)
		case c := <-q.claim:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(c)
		}
	case "result":
		var p htmlDebugReport
		if !decode(&p) {
			w.WriteHeader(400)
			return
		}
		result, ok := p.observation()
		if !ok {
			w.WriteHeader(400)
			return
		}
		if !b.complete(session, p, result) {
			w.WriteHeader(409)
			return
		}
		w.WriteHeader(204)
	default:
		http.NotFound(w, r)
	}
}
func validDebugClientID(s string) bool {
	return len(s) >= 16 && len(s) <= 128 && strings.Trim(s, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_") == ""
}
