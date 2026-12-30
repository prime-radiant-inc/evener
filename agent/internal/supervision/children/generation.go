package children

import "primeradiant.com/evener/agent/internal/delegatestore"

type lease interface {
	comparable
	DelegateRun() (string, uint64)
}

// Generation binds a single open run to a runtime. The controller serializes
// transitions with the durable run and the tree-wide claim index.
type Generation[L lease, R comparable] struct {
	lease      L
	runtime    R
	ready      bool
	inputClaim uint64
}

func Bind[L lease, R comparable](lease L, runtime R, ready bool) Generation[L, R] {
	return Generation[L, R]{lease: lease, runtime: runtime, ready: ready}
}

type LeaseStatus uint8

const (
	Expired LeaseStatus = iota
	Unbound
	Exact
)

// Check distinguishes a closed or superseded run from a missing local binding.
func (g *Generation[L, R]) Check(lease L, run *delegatestore.Aggregate) LeaseStatus {
	_, generation := lease.DelegateRun()
	if run == nil || !run.CurrentRunOpen || run.Generation != generation {
		return Expired
	}
	if g == nil || g.lease != lease {
		return Unbound
	}
	return Exact
}

func (g *Generation[L, R]) Lease() L    { return g.lease }
func (g *Generation[L, R]) Runtime() R  { return g.runtime }
func (g *Generation[L, R]) Ready() bool { return g.ready }

func (g *Generation[L, R]) Attach(runtime R) bool {
	var zero R
	if runtime == zero || g.runtime != zero && g.runtime != runtime {
		return false
	}
	g.runtime = runtime
	return true
}

func (g *Generation[L, R]) Detach(runtime R) {
	if g.runtime == runtime {
		var zero R
		g.runtime = zero
	}
}

func (g *Generation[L, R]) RevokeReady() { g.ready = false }

// InputClaims fences retirement and subtree reclamation while input is in flight.
type InputClaims[L lease] struct {
	byToken map[uint64]L
}

func (c *InputClaims[L]) Len() int { return len(c.byToken) }

func (c *InputClaims[L]) Holds(token uint64, lease L) bool {
	bound, ok := c.byToken[token]
	return token != 0 && ok && bound == lease
}

func (c *InputClaims[L]) Intersects(members map[string]struct{}) bool {
	for _, lease := range c.byToken {
		id, _ := lease.DelegateRun()
		if _, ok := members[id]; id != "" && ok {
			return true
		}
	}
	return false
}

func (g *Generation[L, R]) ClaimInput(claims *InputClaims[L], token uint64) bool {
	var zero R
	if g.ready || g.runtime == zero || g.inputClaim != 0 || token == 0 {
		return false
	}
	if claims.byToken == nil {
		claims.byToken = make(map[uint64]L)
	}
	claims.byToken[token] = g.lease
	g.inputClaim = token
	return true
}

type InputResult uint8

const (
	StaleInput InputResult = iota
	InputUnavailable
	InputAccepted
)

// CompleteInput consumes the exact claim even when a stop, failed start or
// detached runtime prevents the controller from publishing readiness.
func (g *Generation[L, R]) CompleteInput(claims *InputClaims[L], token uint64, publish bool) InputResult {
	if g.inputClaim != token || !claims.Holds(token, g.lease) {
		return StaleInput
	}
	g.AbandonInput(claims)
	var zero R
	if g.ready || g.runtime == zero {
		return InputUnavailable
	}
	g.ready = publish
	return InputAccepted
}

func (g *Generation[L, R]) AbandonInput(claims *InputClaims[L]) {
	delete(claims.byToken, g.inputClaim)
	g.inputClaim = 0
}

// Finalization holds a finished generation until its runtime reports quiescence
// or loses residency. Sends wait on Released even after the run has closed.
type Finalization[L, R comparable] struct {
	lease    L
	runtime  R
	released chan struct{}
}

func NewFinalization[L, R comparable](lease L, runtime R) *Finalization[L, R] {
	return &Finalization[L, R]{lease: lease, runtime: runtime, released: make(chan struct{})}
}

func (f *Finalization[L, R]) On(runtime R) bool { return f != nil && f.runtime == runtime }
func (f *Finalization[L, R]) Matches(lease L, runtime R) bool {
	return f.On(runtime) && f.lease == lease
}
func (f *Finalization[L, R]) Released() <-chan struct{} { return f.released }

func (f *Finalization[L, R]) Release() L {
	close(f.released)
	return f.lease
}
