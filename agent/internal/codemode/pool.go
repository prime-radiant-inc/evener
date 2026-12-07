package codemode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/sandbox"
)

const (
	DefaultMaxActiveCPU     = 4
	DefaultMaxLiveWorkers   = 16
	DefaultIdleTTL          = 5 * time.Minute
	DefaultRSSCeilingBytes  = 512 << 20 // 512 MiB
	DefaultWatchdogInterval = 250 * time.Millisecond
	DefaultHandshakeTimeout = 5 * time.Second

	gracefulShutdownTimeout = 200 * time.Millisecond
	stderrTailLimitBytes    = 8 << 10 // 8 KiB
)

var (
	// ErrPoolClosed is returned when acquiring a worker or CPU permit from a closed pool.
	ErrPoolClosed = errors.New("codemode: worker pool closed")
	// ErrWorkerRSSExceeded is returned when the subtree RSS watchdog kills a worker.
	ErrWorkerRSSExceeded = errors.New("codemode: worker subtree RSS exceeded ceiling")
	// ErrDaemonRestartRequired is returned when a worker rejects init due to build or protocol mismatch.
	ErrDaemonRestartRequired = errors.New("codemode: daemon restart required due to build or protocol mismatch")
	// ErrWorkerHandshakeFailed is returned when a worker rejects or aborts the init handshake.
	ErrWorkerHandshakeFailed = errors.New("codemode: worker handshake failed")
	// ErrWorkerDead is returned when operating on a lease whose worker is no longer usable.
	ErrWorkerDead = errors.New("codemode: worker is closed")
	// ErrInvalidSessionID is returned when Acquire is called with an empty session ID.
	ErrInvalidSessionID = errors.New("codemode: session id must not be empty")
	// ErrSpawnNotConfigured is returned when Acquire needs to spawn a worker but SpawnFn is nil.
	ErrSpawnNotConfigured = errors.New("codemode: spawn function not configured")
)

// HandshakeError carries structured diagnostic metadata from a failed init->ready handshake.
type HandshakeError struct {
	Err            error
	Code           string
	HostBuildID    string
	WorkerBuildID  string
	WorkerProtocol int
	Detail         string
}

func (e *HandshakeError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("%s (%s): %s", e.Err.Error(), e.Code, e.Detail)
	}
	if e.Code != "" {
		return fmt.Sprintf("%s (%s)", e.Err.Error(), e.Code)
	}
	return e.Err.Error()
}

func (e *HandshakeError) Unwrap() error { return e.Err }

// InitOptions configures the init frame and optional blob stream sent to a cold worker.
type InitOptions struct {
	Payload codemodewire.InitPayload
	// StreamBlobs, when non-nil, streams spilled blob_chunk frames after FrameInit
	// and before reading FrameReady.
	StreamBlobs func(ctx context.Context, writeFrame func(codemodewire.Frame) error, epoch uint64) error
}

// PoolConfig configures a root-tree WorkerPool.
type PoolConfig struct {
	MaxActiveCPU     int
	MaxLiveWorkers   int
	IdleTTL          time.Duration
	RSSCeilingBytes  int64
	WatchdogInterval time.Duration
	HandshakeTimeout time.Duration
	SpawnFn          func(ctx context.Context) (*execenv.PipeHandle, error)
	BuildID          string

	// InitPayloadFn optionally supplies per-session init options when spawning
	// a cold worker. ProtocolVersion and BuildID are populated by the pool if zero.
	InitPayloadFn func(ctx context.Context, sessionID string) (InitOptions, error)

	// RSSProbe optionally overrides platform subtree RSS measurement. Nil uses
	// the OS-native subtree probe.
	RSSProbe func(pid int) (int64, error)

	// Clock optionally overrides time operations. Nil uses clock.Real().
	Clock clock.Clock
}

// NewWorkerSpawnFn builds a SpawnFn that wraps [exePath, "_code-worker"] with
// wrapper (which may be nil for unconfined host parity) and launches it via exec.
func NewWorkerSpawnFn(exec execenv.PipeArgvExecutor, wrapper *sandbox.CodeWorkerWrapper, exePath string, env []string) func(ctx context.Context) (*execenv.PipeHandle, error) {
	return NewWorkerCommandSpawnFn(exec, wrapper, []string{exePath, "_code-worker"}, env)
}

// NewWorkerCommandSpawnFn builds a SpawnFn that wraps an explicit worker argv
// slice with wrapper (which may be nil for unconfined host parity) and launches
// it via exec.
func NewWorkerCommandSpawnFn(exec execenv.PipeArgvExecutor, wrapper *sandbox.CodeWorkerWrapper, argv []string, env []string) func(ctx context.Context) (*execenv.PipeHandle, error) {
	cmdArgv := slices.Clone(argv)
	cmdEnv := slices.Clone(env)
	return func(ctx context.Context) (*execenv.PipeHandle, error) {
		if exec == nil || len(cmdArgv) == 0 {
			return nil, ErrSpawnNotConfigured
		}
		name, args, err := wrapper.Wrap(cmdArgv)
		if err != nil {
			return nil, err
		}
		return exec.SpawnPipeArgv(ctx, name, args, cmdEnv)
	}
}

// WorkerPool manages warm _code-worker subprocesses shared across a root
// session and its delegate tree, enforcing MaxActiveCPU (with VM-suspension
// permit release), MaxLiveWorkers (with idle-only LRU eviction), idle TTL
// eviction, and per-active-lease subtree RSS ceilings.
//
// A freshly created or empty WorkerPool holds zero background goroutines and
// zero timers.
type WorkerPool struct {
	maxActiveCPU     int
	maxLiveWorkers   int
	idleTTL          time.Duration
	rssCeilingBytes  int64
	watchdogInterval time.Duration
	handshakeTimeout time.Duration
	spawnFn          func(ctx context.Context) (*execenv.PipeHandle, error)
	buildID          string
	initPayloadFn    func(ctx context.Context, sessionID string) (InitOptions, error)
	rssProbe         func(pid int) (int64, error)
	clk              clock.Clock

	cpuSem    chan struct{}
	nextEpoch atomic.Uint64

	closedCh  chan struct{}
	closeDone chan struct{}
	reapWG    sync.WaitGroup
	spawnWG   sync.WaitGroup

	mu             sync.Mutex
	closed         bool
	workers        map[string]*workerEntry
	spawning       map[string]chan struct{}
	inFlightSpawns int
	reservedSlots  int
	namedReserved  map[string]int
	totalNamedRes  int
	slotNotify     chan struct{}
	idleSeq        uint64
	idleTimer      clock.Timer
	idleTimerGen   uint64
}

type workerEntry struct {
	sessionID string
	epoch     uint64
	pid       int
	handle    *execenv.PipeHandle
	cancel    context.CancelFunc
	reader    *codemodewire.FrameReader
	writeMu   sync.Mutex
	manifest  []codemodewire.ManifestEntry

	stderrTail *boundedTailBuffer
	stderrDone chan struct{}
	exitedCh   chan struct{}

	rssKilled   atomic.Bool
	rssObserved atomic.Int64

	// Guarded by pool.mu.
	active    bool
	idleSince time.Time
	idleSeq   uint64

	termOnce sync.Once
	termDone chan struct{}
}

// NewWorkerPool constructs a lazy, zero-goroutine WorkerPool with cfg defaults applied.
func NewWorkerPool(cfg PoolConfig) *WorkerPool {
	maxCPU := cfg.MaxActiveCPU
	if maxCPU <= 0 {
		maxCPU = DefaultMaxActiveCPU
	}
	maxLive := cfg.MaxLiveWorkers
	if maxLive <= 0 {
		maxLive = DefaultMaxLiveWorkers
	}
	idleTTL := cfg.IdleTTL
	if idleTTL == 0 {
		idleTTL = DefaultIdleTTL
	}
	rssCeiling := cfg.RSSCeilingBytes
	if rssCeiling == 0 {
		rssCeiling = DefaultRSSCeilingBytes
	}
	watchdogInterval := cfg.WatchdogInterval
	if watchdogInterval <= 0 {
		watchdogInterval = DefaultWatchdogInterval
	}
	handshakeTimeout := cfg.HandshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = DefaultHandshakeTimeout
	}
	rssProbe := cfg.RSSProbe
	if rssProbe == nil {
		rssProbe = measureSubtreeRSS
	}
	clk := cfg.Clock
	if clk == nil {
		clk = clock.Real()
	}

	return &WorkerPool{
		maxActiveCPU:     maxCPU,
		maxLiveWorkers:   maxLive,
		idleTTL:          idleTTL,
		rssCeilingBytes:  rssCeiling,
		watchdogInterval: watchdogInterval,
		handshakeTimeout: handshakeTimeout,
		spawnFn:          cfg.SpawnFn,
		buildID:          cfg.BuildID,
		initPayloadFn:    cfg.InitPayloadFn,
		rssProbe:         rssProbe,
		clk:              clk,
		cpuSem:           make(chan struct{}, maxCPU),
		closedCh:         make(chan struct{}),
		closeDone:        make(chan struct{}),
		workers:          make(map[string]*workerEntry),
		spawning:         make(map[string]chan struct{}),
		namedReserved:    make(map[string]int),
		slotNotify:       make(chan struct{}),
	}
}

// HasSpawnFn reports whether this pool is configured with a worker spawn function.
func (p *WorkerPool) HasSpawnFn() bool {
	return p != nil && p.spawnFn != nil
}

// Acquire returns an exclusive active WorkerLease for sessionID holding a CPU
// permit. Warm idle workers are reused; cold sessions spawn a new worker after
// LRU-evicting the oldest idle worker if at MaxLiveWorkers (active workers are
// never evicted).
func (p *WorkerPool) Acquire(ctx context.Context, sessionID string) (*WorkerLease, error) {
	return p.AcquireWithInit(ctx, sessionID, nil)
}

// AcquireWithInit behaves like Acquire and, when spawning a cold worker, uses
// initFn (if non-nil) to supply the session's InitOptions (bootstrap JS,
// active workspace snapshot, and blob stream) instead of PoolConfig.InitPayloadFn.
func (p *WorkerPool) AcquireWithInit(ctx context.Context, sessionID string, initFn func(ctx context.Context) (InitOptions, error)) (*WorkerLease, error) {
	if sessionID == "" {
		return nil, ErrInvalidSessionID
	}
	if ctx == nil {
		ctx = context.Background()
	}

	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, ErrPoolClosed
		}
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, err
		}

		// Wait if another goroutine is already spawning a worker for this session.
		if waitCh, ok := p.spawning[sessionID]; ok {
			p.mu.Unlock()
			if err := p.waitOn(ctx, waitCh); err != nil {
				return nil, err
			}
			continue
		}

		// Existing worker for this session.
		if existing, ok := p.workers[sessionID]; ok {
			if existing.active {
				waitCh := p.slotNotify
				p.mu.Unlock()
				if err := p.waitOn(ctx, waitCh); err != nil {
					return nil, err
				}
				continue
			}
			// Drop dead idle workers cleanly before respawning.
			if existing.isExited() || existing.rssKilled.Load() {
				delete(p.workers, sessionID)
				p.rescheduleIdleTimerLocked()
				p.notifyWaitersLocked()
				p.reapWG.Add(1)
				p.mu.Unlock()
				p.reapWorker(existing, false)
				continue
			}
			// Claim healthy warm worker as active before releasing lock.
			existing.active = true
			p.rescheduleIdleTimerLocked()
			p.mu.Unlock()

			lease, retry, err := p.finishClaim(ctx, sessionID, existing)
			if err != nil {
				return nil, err
			}
			if retry {
				continue
			}
			return lease, nil
		}

		// Cold path: ensure live worker headroom (evicting oldest idle if needed).
		otherNamed := p.totalNamedRes
		if p.namedReserved[sessionID] > 0 {
			otherNamed--
		}
		var victim *workerEntry
		if len(p.workers)+p.inFlightSpawns+otherNamed >= p.maxLiveWorkers {
			victim = p.oldestIdleWorkerLocked()
			if victim == nil {
				waitCh := p.slotNotify
				p.mu.Unlock()
				if err := p.waitOn(ctx, waitCh); err != nil {
					return nil, err
				}
				continue
			}
			delete(p.workers, victim.sessionID)
			p.rescheduleIdleTimerLocked()
			p.notifyWaitersLocked()
			p.reapWG.Add(1)
		} else if p.reservedSlots > 0 && len(p.workers)+p.inFlightSpawns+otherNamed+p.reservedSlots >= p.maxLiveWorkers {
			// Proactively evict an idle worker to keep anonymous descendant
			// reservation headroom clear without blocking the reserved child itself.
			victim = p.oldestIdleWorkerLocked()
			if victim != nil {
				delete(p.workers, victim.sessionID)
				p.rescheduleIdleTimerLocked()
				p.notifyWaitersLocked()
				p.reapWG.Add(1)
			}
		}

		// Reserve the spawn slot atomically before unlocking.
		spawnCh := make(chan struct{})
		p.inFlightSpawns++
		p.spawning[sessionID] = spawnCh
		p.spawnWG.Add(1)
		p.mu.Unlock()

		if victim != nil {
			p.reapWorker(victim, true)
		}

		w, err := p.spawnAndHandshake(ctx, sessionID, initFn)

		p.mu.Lock()
		p.inFlightSpawns--
		delete(p.spawning, sessionID)
		close(spawnCh)
		if err != nil {
			p.notifyWaitersLocked()
			p.mu.Unlock()
			p.spawnWG.Done()
			return nil, err
		}
		if p.closed {
			p.notifyWaitersLocked()
			p.mu.Unlock()
			w.terminate(p.clk, false)
			p.spawnWG.Done()
			return nil, ErrPoolClosed
		}
		w.active = true
		p.workers[sessionID] = w
		p.notifyWaitersLocked()
		p.mu.Unlock()
		p.spawnWG.Done()

		lease, retry, err := p.finishClaim(ctx, sessionID, w)
		if err != nil {
			return nil, err
		}
		if retry {
			continue
		}
		return lease, nil
	}
}

// finishClaim acquires a CPU permit for an already-claimed active worker w and
// returns a live WorkerLease with its subtree RSS watchdog running.
func (p *WorkerPool) finishClaim(ctx context.Context, sessionID string, w *workerEntry) (*WorkerLease, bool, error) {
	if err := p.acquireCPUPermit(ctx); err != nil {
		p.returnUnleasedWorker(sessionID, w)
		return nil, false, err
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		p.releaseCPUPermit()
		return nil, false, ErrPoolClosed
	}
	if p.workers[sessionID] != w || w.isExited() || w.rssKilled.Load() {
		// Worker was closed or died while waiting for the CPU permit; release
		// the permit and clean up any dead unleased entry before retrying.
		p.mu.Unlock()
		p.releaseCPUPermit()
		p.returnUnleasedWorker(sessionID, w)
		return nil, true, nil
	}
	p.mu.Unlock()

	lease := &WorkerLease{
		pool:         p,
		worker:       w,
		hasCPUPermit: true,
	}
	lease.startWatchdog()
	return lease, false, nil
}

func (p *WorkerPool) returnUnleasedWorker(sessionID string, w *workerEntry) {
	p.mu.Lock()
	if p.closed || p.workers[sessionID] != w {
		p.mu.Unlock()
		return
	}
	if w.isExited() || w.rssKilled.Load() {
		w.active = false
		delete(p.workers, sessionID)
		p.rescheduleIdleTimerLocked()
		p.notifyWaitersLocked()
		p.reapWG.Add(1)
		p.mu.Unlock()
		p.reapWorker(w, false)
		return
	}
	w.active = false
	w.idleSince = p.clk.Now()
	p.idleSeq++
	w.idleSeq = p.idleSeq
	p.rescheduleIdleTimerLocked()
	p.notifyWaitersLocked()
	p.mu.Unlock()
}

// ReserveDescendantSlot atomically reserves worker headroom before spawning a
// child delegate that carries run_code. It returns an idempotent release
// closure and ok=true when active + in-flight + reserved slots remain below
// MaxLiveWorkers (evicting an oldest idle worker if needed to maintain
// headroom).
func (p *WorkerPool) ReserveDescendantSlot() (release func(), ok bool) {
	return p.reserveDescendantSlot("")
}

// ReserveDescendantSlotFor atomically reserves worker headroom specifically
// for descendant sessionID. While held, cold Acquire calls for other sessions
// cannot consume the reserved slot, while sessionID itself can Acquire cleanly.
func (p *WorkerPool) ReserveDescendantSlotFor(sessionID string) (release func(), ok bool) {
	return p.reserveDescendantSlot(sessionID)
}

func (p *WorkerPool) reserveDescendantSlot(sessionID string) (release func(), ok bool) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, false
	}

	activeCount := 0
	for _, w := range p.workers {
		if w.active {
			activeCount++
		}
	}
	totalReserved := p.reservedSlots + p.totalNamedRes
	if activeCount+p.inFlightSpawns+totalReserved >= p.maxLiveWorkers {
		p.mu.Unlock()
		return nil, false
	}

	var victim *workerEntry
	if len(p.workers)+p.inFlightSpawns+totalReserved >= p.maxLiveWorkers {
		victim = p.oldestIdleWorkerLocked()
		if victim != nil {
			delete(p.workers, victim.sessionID)
			p.rescheduleIdleTimerLocked()
			p.notifyWaitersLocked()
			p.reapWG.Add(1)
		}
	}
	if sessionID == "" {
		p.reservedSlots++
	} else {
		p.namedReserved[sessionID]++
		p.totalNamedRes++
	}
	p.mu.Unlock()

	if victim != nil {
		p.reapWorker(victim, true)
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			if sessionID == "" {
				if p.reservedSlots > 0 {
					p.reservedSlots--
				}
			} else if n := p.namedReserved[sessionID]; n > 0 {
				if n == 1 {
					delete(p.namedReserved, sessionID)
				} else {
					p.namedReserved[sessionID] = n - 1
				}
				if p.totalNamedRes > 0 {
					p.totalNamedRes--
				}
			}
			p.notifyWaitersLocked()
			p.mu.Unlock()
		})
	}, true
}

// CloseSessionWorker closes and removes only sessionID's worker without
// affecting the pool or sibling sessions. Safe to call when no worker exists
// or after Close.
func (p *WorkerPool) CloseSessionWorker(sessionID string) {
	if p == nil || sessionID == "" {
		return
	}
	p.mu.Lock()
	w, ok := p.workers[sessionID]
	if !ok {
		p.mu.Unlock()
		return
	}
	graceful := !w.active
	delete(p.workers, sessionID)
	p.rescheduleIdleTimerLocked()
	p.notifyWaitersLocked()
	p.reapWG.Add(1)
	p.mu.Unlock()

	p.reapWorker(w, graceful)
}

// Close shuts down the pool, stops idle eviction, wakes all blocked callers
// with ErrPoolClosed, and kills and reaps every live worker. Idempotent.
func (p *WorkerPool) Close() {
	if p == nil {
		return
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.closeDone
		return
	}
	p.closed = true
	close(p.closedCh)
	p.stopIdleTimerLocked()

	type closeTarget struct {
		w        *workerEntry
		graceful bool
	}
	toClose := make([]closeTarget, 0, len(p.workers))
	for id, w := range p.workers {
		toClose = append(toClose, closeTarget{w: w, graceful: !w.active})
		delete(p.workers, id)
	}
	p.notifyWaitersLocked()
	p.mu.Unlock()

	var wg sync.WaitGroup
	for _, w := range toClose {
		wg.Go(func() {
			w.w.terminate(p.clk, w.graceful)
		})
	}
	wg.Wait()
	p.spawnWG.Wait()
	p.reapWG.Wait()
	close(p.closeDone)
}

// Closed reports whether Close has been initiated on this pool.
func (p *WorkerPool) Closed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// LiveWorkerCount returns the number of currently tracked live workers.
func (p *WorkerPool) LiveWorkerCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.workers)
}

// ActiveCPUCount returns the number of currently held CPU permits.
func (p *WorkerPool) ActiveCPUCount() int {
	return len(p.cpuSem)
}

func (p *WorkerPool) acquireCPUPermit(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-p.closedCh:
		return ErrPoolClosed
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	select {
	case p.cpuSem <- struct{}{}:
		select {
		case <-p.closedCh:
			<-p.cpuSem
			return ErrPoolClosed
		default:
			return nil
		}
	case <-p.closedCh:
		return ErrPoolClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *WorkerPool) releaseCPUPermit() {
	<-p.cpuSem
}

func (p *WorkerPool) waitOn(ctx context.Context, ch <-chan struct{}) error {
	select {
	case <-ch:
		return nil
	case <-p.closedCh:
		return ErrPoolClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *WorkerPool) notifyWaitersLocked() {
	close(p.slotNotify)
	p.slotNotify = make(chan struct{})
}

func (p *WorkerPool) oldestIdleWorkerLocked() *workerEntry {
	var victim *workerEntry
	for _, w := range p.workers {
		if w.active {
			continue
		}
		if victim == nil || w.idleSince.Before(victim.idleSince) || (w.idleSince.Equal(victim.idleSince) && w.idleSeq < victim.idleSeq) {
			victim = w
		}
	}
	return victim
}

func (p *WorkerPool) stopIdleTimerLocked() {
	p.idleTimerGen++
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
}

func (p *WorkerPool) rescheduleIdleTimerLocked() {
	p.stopIdleTimerLocked()
	if p.closed || p.idleTTL <= 0 {
		return
	}
	oldest := p.oldestIdleWorkerLocked()
	if oldest == nil {
		return
	}
	delay := max(oldest.idleSince.Add(p.idleTTL).Sub(p.clk.Now()), 0)
	gen := p.idleTimerGen
	p.idleTimer = p.clk.AfterFunc(delay, func() {
		p.onIdleTimer(gen)
	})
}

func (p *WorkerPool) onIdleTimer(gen uint64) {
	p.mu.Lock()
	if p.closed || p.idleTimerGen != gen {
		p.mu.Unlock()
		return
	}
	now := p.clk.Now()
	var expired []*workerEntry
	for id, w := range p.workers {
		if !w.active && !now.Before(w.idleSince.Add(p.idleTTL)) {
			expired = append(expired, w)
			delete(p.workers, id)
		}
	}
	if len(expired) > 0 {
		p.notifyWaitersLocked()
		p.reapWG.Add(len(expired))
	}
	p.rescheduleIdleTimerLocked()
	p.mu.Unlock()

	for _, w := range expired {
		p.reapWorker(w, true)
	}
}

func (p *WorkerPool) reapWorker(w *workerEntry, graceful bool) {
	defer p.reapWG.Done()
	w.terminate(p.clk, graceful)
}

func (p *WorkerPool) spawnAndHandshake(ctx context.Context, sessionID string, initFn func(ctx context.Context) (InitOptions, error)) (*workerEntry, error) {
	if p.spawnFn == nil {
		return nil, ErrSpawnNotConfigured
	}

	// Give the subprocess a pool-owned lifetime context rather than Acquire's
	// per-call context so a warm worker survives after the caller's turn ctx ends.
	workerCtx, workerCancel := context.WithCancel(context.Background())

	// Guard spawn itself against Acquire cancellation / pool close.
	spawnDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-spawnDone:
		case <-p.closedCh:
			workerCancel()
		case <-ctx.Done():
			workerCancel()
		}
	}()

	handle, err := p.spawnFn(workerCtx)
	close(spawnDone)
	<-watchDone
	if err != nil {
		workerCancel()
		if p.Closed() {
			return nil, ErrPoolClosed
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	if handle == nil || handle.Stdin == nil || handle.Stdout == nil {
		workerCancel()
		if handle != nil && handle.Kill != nil {
			handle.Kill()
		}
		return nil, fmt.Errorf("%w: incomplete pipe handle", ErrWorkerHandshakeFailed)
	}

	epoch := p.nextEpoch.Add(1)
	w := &workerEntry{
		sessionID:  sessionID,
		epoch:      epoch,
		pid:        handle.PID,
		handle:     handle,
		cancel:     workerCancel,
		reader:     codemodewire.NewFrameReader(handle.Stdout, codemodewire.MaxFrameBytes),
		stderrTail: newBoundedTailBuffer(stderrTailLimitBytes),
		stderrDone: make(chan struct{}),
		exitedCh:   make(chan struct{}),
		termDone:   make(chan struct{}),
	}

	if handle.Stderr != nil {
		go func() {
			defer close(w.stderrDone)
			_, _ = io.Copy(w.stderrTail, handle.Stderr)
		}()
	} else {
		close(w.stderrDone)
	}

	go func() {
		defer close(w.exitedCh)
		if handle.Wait != nil {
			_, _ = handle.Wait()
		}
	}()

	hsCtx, hsCancel := context.WithCancel(ctx)
	var hsTimer clock.Timer
	if p.handshakeTimeout > 0 {
		hsTimer = p.clk.AfterFunc(p.handshakeTimeout, hsCancel)
	}
	defer func() {
		if hsTimer != nil {
			hsTimer.Stop()
		}
		hsCancel()
	}()

	hsErr := p.performHandshake(hsCtx, w, initFn)
	if hsErr != nil {
		w.terminate(p.clk, false)
		return nil, hsErr
	}
	return w, nil
}

func (p *WorkerPool) performHandshake(ctx context.Context, w *workerEntry, initFn func(ctx context.Context) (InitOptions, error)) error {
	var opts InitOptions
	if initFn != nil {
		var err error
		opts, err = initFn(ctx)
		if err != nil {
			return err
		}
	} else if p.initPayloadFn != nil {
		var err error
		opts, err = p.initPayloadFn(ctx, w.sessionID)
		if err != nil {
			return err
		}
	}
	opts.Payload.ProtocolVersion = codemodewire.ProtocolVersion
	if opts.Payload.BuildID == "" {
		opts.Payload.BuildID = p.buildID
	}

	// Kill the worker if ctx expires or pool closes while blocked on pipe I/O.
	done := make(chan struct{})
	watcherDone := make(chan struct{})
	var timedOut atomic.Bool
	go func() {
		defer close(watcherDone)
		select {
		case <-done:
		case <-p.closedCh:
			w.killProcess()
		case <-ctx.Done():
			timedOut.Store(true)
			w.killProcess()
		}
	}()
	defer func() {
		close(done)
		<-watcherDone
	}()

	reqID := fmt.Sprintf("init-%d", w.epoch)
	initFrame, err := codemodewire.NewFrame(codemodewire.FrameInit, w.epoch, 0, reqID, opts.Payload)
	if err != nil {
		return err
	}
	if err := w.writeFrame(initFrame); err != nil {
		if p.Closed() {
			return ErrPoolClosed
		}
		if timedOut.Load() && ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: write init: %w", ErrWorkerHandshakeFailed, err)
	}

	if opts.StreamBlobs != nil {
		if err := opts.StreamBlobs(ctx, w.writeFrame, w.epoch); err != nil {
			if p.Closed() {
				return ErrPoolClosed
			}
			if timedOut.Load() && ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%w: stream init blobs: %w", ErrWorkerHandshakeFailed, err)
		}
	}

	resp, err := w.reader.ReadFrame()
	if err != nil {
		if p.Closed() {
			return ErrPoolClosed
		}
		if timedOut.Load() && ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: read ready: %w", ErrWorkerHandshakeFailed, err)
	}
	if resp.Type != codemodewire.FrameReady {
		return &HandshakeError{
			Err:    ErrWorkerHandshakeFailed,
			Code:   codemodewire.ErrCodeProtocolMismatch,
			Detail: fmt.Sprintf("unexpected frame type %q during handshake", resp.Type),
		}
	}

	var ready codemodewire.ReadyPayload
	if err := codemodewire.DecodePayload(resp, &ready); err != nil {
		return fmt.Errorf("%w: decode ready: %w", ErrWorkerHandshakeFailed, err)
	}

	if ready.ErrorCode == codemodewire.ErrCodeBuildMismatch || ready.ErrorCode == codemodewire.ErrCodeProtocolMismatch {
		return &HandshakeError{
			Err:            ErrDaemonRestartRequired,
			Code:           ready.ErrorCode,
			HostBuildID:    opts.Payload.BuildID,
			WorkerBuildID:  ready.BuildID,
			WorkerProtocol: ready.ProtocolVersion,
			Detail:         ready.Error,
		}
	}
	if !ready.OK {
		return &HandshakeError{
			Err:            ErrWorkerHandshakeFailed,
			Code:           ready.ErrorCode,
			HostBuildID:    opts.Payload.BuildID,
			WorkerBuildID:  ready.BuildID,
			WorkerProtocol: ready.ProtocolVersion,
			Detail:         ready.Error,
		}
	}
	if ready.ProtocolVersion != codemodewire.ProtocolVersion {
		return &HandshakeError{
			Err:            ErrDaemonRestartRequired,
			Code:           codemodewire.ErrCodeProtocolMismatch,
			HostBuildID:    opts.Payload.BuildID,
			WorkerBuildID:  ready.BuildID,
			WorkerProtocol: ready.ProtocolVersion,
		}
	}
	if opts.Payload.BuildID != "" && ready.BuildID != opts.Payload.BuildID {
		return &HandshakeError{
			Err:            ErrDaemonRestartRequired,
			Code:           codemodewire.ErrCodeBuildMismatch,
			HostBuildID:    opts.Payload.BuildID,
			WorkerBuildID:  ready.BuildID,
			WorkerProtocol: ready.ProtocolVersion,
		}
	}

	w.manifest = slices.Clone(ready.Manifest)
	return nil
}

func (w *workerEntry) isExited() bool {
	select {
	case <-w.exitedCh:
		return true
	default:
		return false
	}
}

func (w *workerEntry) writeFrame(f codemodewire.Frame) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	return codemodewire.WriteFrame(w.handle.Stdin, f)
}

func (w *workerEntry) killProcess() {
	if w.handle != nil {
		if w.handle.Kill != nil {
			w.handle.Kill()
		}
		if w.handle.Stdin != nil {
			_ = w.handle.Stdin.Close()
		}
		if w.handle.Stdout != nil {
			_ = w.handle.Stdout.Close()
		}
		if w.handle.Stderr != nil {
			_ = w.handle.Stderr.Close()
		}
	}
	if w.cancel != nil {
		w.cancel()
	}
}

func (w *workerEntry) terminate(clk clock.Clock, graceful bool) {
	w.termOnce.Do(func() {
		defer close(w.termDone)
		if graceful && !w.isExited() {
			if shutdownFrame, err := codemodewire.NewFrame(codemodewire.FrameShutdown, w.epoch, 0, "", codemodewire.ShutdownPayload{Reason: "pool_evict"}); err == nil {
				_ = w.writeFrame(shutdownFrame)
			}
			if w.handle.Stdin != nil {
				_ = w.handle.Stdin.Close()
			}
			timer := clk.NewTimer(gracefulShutdownTimeout)
			select {
			case <-w.exitedCh:
				timer.Stop()
			case <-timer.C():
				w.killProcess()
				<-w.exitedCh
			}
		} else {
			w.killProcess()
			<-w.exitedCh
		}
		if w.handle.Stdin != nil {
			_ = w.handle.Stdin.Close()
		}
		if w.handle.Stdout != nil {
			_ = w.handle.Stdout.Close()
		}
		if w.handle.Stderr != nil {
			_ = w.handle.Stderr.Close()
		}
		if w.cancel != nil {
			w.cancel()
		}
		<-w.stderrDone
	})
	<-w.termDone
}

// WorkerLease represents exclusive active ownership of a session's worker.
// While held, the worker cannot be evicted by idle TTL or LRU pressure, and
// the subtree RSS watchdog monitors its process tree.
type WorkerLease struct {
	pool   *WorkerPool
	worker *workerEntry

	mu           sync.Mutex
	hasCPUPermit bool
	closed       bool

	watchdogStop     chan struct{}
	watchdogDone     chan struct{}
	watchdogStopOnce sync.Once
}

// SessionID returns the owning session ID for this lease.
func (l *WorkerLease) SessionID() string { return l.worker.sessionID }

// WorkerEpoch returns the monotonic epoch assigned to this worker process.
func (l *WorkerLease) WorkerEpoch() uint64 { return l.worker.epoch }

// PID returns the OS process ID of the spawned worker (or wrapper).
func (l *WorkerLease) PID() int { return l.worker.pid }

// Manifest returns a copy of the initial workspace manifest returned by ready.
func (l *WorkerLease) Manifest() []codemodewire.ManifestEntry {
	return slices.Clone(l.worker.manifest)
}

// StderrTail returns the bounded tail of stderr captured from the worker.
func (l *WorkerLease) StderrTail() string { return l.worker.stderrTail.String() }

// RSSKilled reports whether the subtree RSS watchdog killed this worker.
func (l *WorkerLease) RSSKilled() bool { return l.worker.rssKilled.Load() }

// HasCPUPermit reports whether this lease currently holds a CPU permit.
func (l *WorkerLease) HasCPUPermit() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.hasCPUPermit
}

// ReadFrame reads the next NDJSON-RPC frame from the worker. If the worker was
// killed by the subtree RSS watchdog, it returns an error matching ErrWorkerRSSExceeded.
func (l *WorkerLease) ReadFrame() (codemodewire.Frame, error) {
	f, err := l.worker.reader.ReadFrame()
	if err != nil {
		if l.worker.rssKilled.Load() {
			return codemodewire.Frame{}, fmt.Errorf("%w: observed %d bytes > ceiling %d bytes", ErrWorkerRSSExceeded, l.worker.rssObserved.Load(), l.pool.rssCeilingBytes)
		}
		return codemodewire.Frame{}, err
	}
	return f, nil
}

// WriteFrame writes one NDJSON-RPC frame to the worker. If the worker was
// killed by the subtree RSS watchdog, it returns an error matching ErrWorkerRSSExceeded.
func (l *WorkerLease) WriteFrame(f codemodewire.Frame) error {
	err := l.worker.writeFrame(f)
	if err != nil {
		if l.worker.rssKilled.Load() {
			return fmt.Errorf("%w: observed %d bytes > ceiling %d bytes", ErrWorkerRSSExceeded, l.worker.rssObserved.Load(), l.pool.rssCeilingBytes)
		}
		return err
	}
	return nil
}

// ReleaseCPUPermit releases this lease's CPU permit while the QuickJS VM is
// fully suspended (zero runnable jobs). Safe and idempotent.
func (l *WorkerLease) ReleaseCPUPermit() {
	l.mu.Lock()
	if !l.hasCPUPermit {
		l.mu.Unlock()
		return
	}
	l.hasCPUPermit = false
	l.mu.Unlock()
	l.pool.releaseCPUPermit()
}

// AcquireCPUPermit reacquires a CPU permit before pumping a waking host_response
// into the suspended VM. Safe and idempotent; respects ctx cancellation and pool Close.
func (l *WorkerLease) AcquireCPUPermit(ctx context.Context) error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return ErrWorkerDead
	}
	if l.hasCPUPermit {
		l.mu.Unlock()
		return nil
	}
	l.mu.Unlock()

	if err := l.pool.acquireCPUPermit(ctx); err != nil {
		return err
	}

	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		l.pool.releaseCPUPermit()
		return ErrWorkerDead
	}
	if l.hasCPUPermit {
		// Another goroutine concurrently reacquired for the same lease.
		l.mu.Unlock()
		l.pool.releaseCPUPermit()
		return nil
	}
	l.hasCPUPermit = true
	l.mu.Unlock()
	return nil
}

// Release ends the active lease, stopping the RSS watchdog and releasing any
// held CPU permit. A healthy worker returns to the warm idle pool; an exited
// or RSS-killed worker is evicted and reaped. Idempotent.
func (l *WorkerLease) Release() {
	l.finish(false)
}

// Discard ends the active lease, stopping the RSS watchdog, releasing any held
// CPU permit, and killing and evicting the worker from the pool. Idempotent.
func (l *WorkerLease) Discard() {
	l.finish(true)
}

func (l *WorkerLease) finish(discard bool) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	hadPermit := l.hasCPUPermit
	l.hasCPUPermit = false
	l.mu.Unlock()

	l.stopWatchdog()
	if hadPermit {
		l.pool.releaseCPUPermit()
	}

	p := l.pool
	w := l.worker

	p.mu.Lock()
	inPool := p.workers[w.sessionID] == w
	if discard || p.closed || !inPool || w.isExited() || w.rssKilled.Load() {
		if inPool {
			delete(p.workers, w.sessionID)
			p.rescheduleIdleTimerLocked()
			p.notifyWaitersLocked()
		}
		p.reapWG.Add(1)
		p.mu.Unlock()
		p.reapWorker(w, false)
		return
	}

	w.active = false
	w.idleSince = p.clk.Now()
	p.idleSeq++
	w.idleSeq = p.idleSeq
	p.rescheduleIdleTimerLocked()
	p.notifyWaitersLocked()
	p.mu.Unlock()
}

func (l *WorkerLease) startWatchdog() {
	if l.pool.rssCeilingBytes <= 0 || l.worker.pid <= 0 {
		return
	}
	l.watchdogStop = make(chan struct{})
	l.watchdogDone = make(chan struct{})
	go l.runWatchdog()
}

func (l *WorkerLease) stopWatchdog() {
	if l.watchdogStop == nil {
		return
	}
	l.watchdogStopOnce.Do(func() {
		close(l.watchdogStop)
	})
	<-l.watchdogDone
}

func (l *WorkerLease) runWatchdog() {
	defer close(l.watchdogDone)
	ticker := l.pool.clk.NewTicker(l.pool.watchdogInterval)
	defer ticker.Stop()

	for {
		select {
		case <-l.watchdogStop:
			return
		case <-l.pool.closedCh:
			return
		case <-l.worker.exitedCh:
			return
		case <-ticker.C():
			rss, err := l.pool.rssProbe(l.worker.pid)
			if err != nil || rss <= l.pool.rssCeilingBytes {
				continue
			}
			l.worker.rssObserved.Store(rss)
			l.worker.rssKilled.Store(true)
			l.worker.killProcess()

			// Evict from pool so next Acquire respawns a fresh worker.
			l.pool.mu.Lock()
			removed := false
			if l.pool.workers[l.worker.sessionID] == l.worker {
				delete(l.pool.workers, l.worker.sessionID)
				l.pool.rescheduleIdleTimerLocked()
				l.pool.notifyWaitersLocked()
				l.pool.reapWG.Add(1)
				removed = true
			}
			l.pool.mu.Unlock()
			if removed {
				l.pool.reapWorker(l.worker, false)
			}
			return
		}
	}
}

type boundedTailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newBoundedTailBuffer(maxBytes int) *boundedTailBuffer {
	return &boundedTailBuffer{max: maxBytes}
}

func (b *boundedTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		return len(p), nil
	}
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	if over := len(b.buf) + len(p) - b.max; over > 0 {
		copy(b.buf, b.buf[over:])
		b.buf = b.buf[:len(b.buf)-over]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *boundedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
