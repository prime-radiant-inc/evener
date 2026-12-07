package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/internal/testwait"
)

// fakeWorkerBehavior customizes how an in-process pipe worker responds to frames.
type fakeWorkerBehavior struct {
	buildID         string
	protocolVersion int
	readyErrCode    string
	readyOK         *bool
	manifest        []codemodewire.ManifestEntry
	stderrLine      string
	onEval          func(req codemodewire.Frame, write func(codemodewire.Frame) error)
	blockHandshake  chan struct{}
}

// fakePipeWorker simulates a _code-worker subprocess over io.Pipe pairs with
// atomic kill/exit counters so tests assert real lifecycle side effects.
type fakePipeWorker struct {
	id         int64
	pid        int
	killed     atomic.Bool
	exited     atomic.Bool
	shutdownRx atomic.Bool
	exitCh     chan struct{}
	closeOnce  sync.Once
	inReader   *io.PipeReader
	inWriter   *io.PipeWriter
	outReader  *io.PipeReader
	outWriter  *io.PipeWriter
	errReader  *io.PipeReader
	errWriter  *io.PipeWriter
}

func spawnFakePipeWorker(id int64, pid int, beh fakeWorkerBehavior) (*execenv.PipeHandle, *fakePipeWorker) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()

	fw := &fakePipeWorker{
		id:        id,
		pid:       pid,
		exitCh:    make(chan struct{}),
		inReader:  inR,
		inWriter:  inW,
		outReader: outR,
		outWriter: outW,
		errReader: errR,
		errWriter: errW,
	}

	stop := func() {
		fw.closeOnce.Do(func() {
			_ = inR.Close()
			_ = inW.Close()
			_ = outW.Close()
			_ = errW.Close()
		})
	}

	go func() {
		defer func() {
			stop()
			fw.exited.Store(true)
			close(fw.exitCh)
		}()

		if beh.stderrLine != "" {
			_, _ = io.WriteString(errW, beh.stderrLine)
		}

		fr := codemodewire.NewFrameReader(inR, codemodewire.MaxFrameBytes)
		write := func(f codemodewire.Frame) error {
			return codemodewire.WriteFrame(outW, f)
		}

		if beh.blockHandshake != nil {
			<-beh.blockHandshake
			return
		}

		initFrame, err := fr.ReadFrame()
		if err != nil {
			return
		}
		var initPayload codemodewire.InitPayload
		_ = codemodewire.DecodePayload(initFrame, &initPayload)

		proto := beh.protocolVersion
		if proto == 0 {
			proto = codemodewire.ProtocolVersion
		}
		buildID := beh.buildID
		if buildID == "" {
			buildID = initPayload.BuildID
		}
		ok := true
		if beh.readyOK != nil {
			ok = *beh.readyOK
		}
		errCode := beh.readyErrCode
		if errCode != "" {
			ok = false
		} else if initPayload.ProtocolVersion != proto {
			ok = false
			errCode = codemodewire.ErrCodeProtocolMismatch
		} else if initPayload.BuildID != "" && buildID != initPayload.BuildID {
			ok = false
			errCode = codemodewire.ErrCodeBuildMismatch
		}

		readyFrame, err := codemodewire.NewFrame(codemodewire.FrameReady, initFrame.WorkerEpoch, 0, initFrame.ReqID, codemodewire.ReadyPayload{
			OK:              ok,
			ProtocolVersion: proto,
			BuildID:         buildID,
			ErrorCode:       errCode,
			Manifest:        beh.manifest,
		})
		if err != nil {
			return
		}
		if err := write(readyFrame); err != nil {
			return
		}
		if !ok {
			return
		}

		for {
			f, err := fr.ReadFrame()
			if err != nil {
				return
			}
			switch f.Type {
			case codemodewire.FrameShutdown:
				fw.shutdownRx.Store(true)
				return
			case codemodewire.FrameEvalCell:
				if beh.onEval != nil {
					beh.onEval(f, write)
				} else {
					doneFrame, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, f.WorkerEpoch, f.CellGen, f.ReqID, codemodewire.CellDonePayload{
						OK:         true,
						Result:     nil,
						ResultText: "ok",
					})
					_ = write(doneFrame)
				}
			}
		}
	}()

	handle := &execenv.PipeHandle{
		Stdin:  inW,
		Stdout: outR,
		Stderr: errR,
		PID:    pid,
		Wait: func() (int, error) {
			<-fw.exitCh
			if fw.killed.Load() {
				return -1, nil
			}
			return 0, nil
		},
		Kill: func() {
			fw.killed.Store(true)
			stop()
		},
	}
	return handle, fw
}

func TestWorkerPool_IdleEvictionAndLRUDoesNotEvictActiveWorker(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var spawned []*fakePipeWorker
		var nextID atomic.Int64

		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   4,
			MaxLiveWorkers: 2,
			IdleTTL:        5 * time.Minute,
			BuildID:        "test-build-1",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				id := nextID.Add(1)
				h, fw := spawnFakePipeWorker(id, int(1000+id), fakeWorkerBehavior{buildID: "test-build-1"})
				mu.Lock()
				spawned = append(spawned, fw)
				mu.Unlock()
				return h, nil
			},
		})
		defer pool.Close()

		ctx := context.Background()

		// Acquire s1 and release it so s1 is idle at T=0.
		l1, err := pool.Acquire(ctx, "s1")
		if err != nil {
			t.Fatalf("Acquire(s1): %v", err)
		}
		epoch1 := l1.WorkerEpoch()
		l1.Release()

		time.Sleep(10 * time.Second)

		// Acquire s2 and KEEP IT ACTIVE while s1 sits idle.
		l2, err := pool.Acquire(ctx, "s2")
		if err != nil {
			t.Fatalf("Acquire(s2): %v", err)
		}
		epoch2 := l2.WorkerEpoch()

		// Acquire s3 at MaxLiveWorkers=2: MUST LRU-evict idle s1 and NEVER evict active s2.
		l3, err := pool.Acquire(ctx, "s3")
		if err != nil {
			t.Fatalf("Acquire(s3): %v", err)
		}

		mu.Lock()
		fw1, fw2, fw3 := spawned[0], spawned[1], spawned[2]
		mu.Unlock()

		if !fw1.exited.Load() {
			t.Fatal("expected idle s1 to be LRU-evicted and exited")
		}
		if fw2.exited.Load() || fw2.killed.Load() {
			t.Fatal("active worker s2 must never be evicted by LRU")
		}
		if fw3.exited.Load() {
			t.Fatal("newly acquired s3 must be alive")
		}

		// Now BOTH s2 and s3 are active (live == MaxLiveWorkers == 2).
		// A fourth session s4 MUST NOT evict either active worker; it must wait and honor ctx cancellation.
		cancelCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, err := pool.Acquire(cancelCtx, "s4"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Acquire(s4) while all workers active = %v, want context.DeadlineExceeded", err)
		}
		if fw2.exited.Load() || fw3.exited.Load() {
			t.Fatal("active workers s2/s3 were evicted when s4 waited")
		}

		// Advance past IdleTTL while s2 and s3 are ACTIVE: neither may be idle-evicted.
		time.Sleep(6 * time.Minute)
		synctest.Wait()
		if fw2.exited.Load() || fw3.exited.Load() {
			t.Fatal("active workers must not be evicted by IdleTTL")
		}

		// Start s4 waiting in background; releasing s2 (making it idle) lets s4 LRU-evict s2 and proceed.
		s4Done := make(chan *WorkerLease, 1)
		s4Err := make(chan error, 1)
		go func() {
			l, err := pool.Acquire(ctx, "s4")
			if err != nil {
				s4Err <- err
				return
			}
			s4Done <- l
		}()
		synctest.Wait()

		l2.Release()
		synctest.Wait()

		var l4 *WorkerLease
		select {
		case err := <-s4Err:
			t.Fatalf("Acquire(s4) after s2 release: %v", err)
		case l4 = <-s4Done:
		}
		if !fw2.exited.Load() {
			t.Fatal("expected newly idle s2 to be evicted for waiting s4")
		}
		if fw3.exited.Load() {
			t.Fatal("active s3 must remain alive")
		}

		// Release s3 at T, then advance 1m and release s4 at T+1m.
		// Re-acquiring s3 must reuse warm s3 (same epoch), bumping its recency past s4.
		epoch3 := l3.WorkerEpoch()
		l3.Release()
		time.Sleep(1 * time.Minute)
		l4.Release()

		time.Sleep(1 * time.Minute)
		l3Warm, err := pool.Acquire(ctx, "s3")
		if err != nil {
			t.Fatalf("warm Acquire(s3): %v", err)
		}
		if l3Warm.WorkerEpoch() != epoch3 {
			t.Fatalf("warm Acquire(s3) epoch = %d, want reused %d", l3Warm.WorkerEpoch(), epoch3)
		}
		l3Warm.Release()

		// Now s4 is older-idle than s3. Acquiring s1 must evict s4, keeping s3 warm.
		l1Respawn, err := pool.Acquire(ctx, "s1")
		if err != nil {
			t.Fatalf("respawn Acquire(s1): %v", err)
		}
		if l1Respawn.WorkerEpoch() <= epoch1 || l1Respawn.WorkerEpoch() <= epoch2 {
			t.Fatalf("respawned s1 epoch = %d, want strictly greater than %d and %d", l1Respawn.WorkerEpoch(), epoch1, epoch2)
		}
		mu.Lock()
		fw4 := spawned[3]
		mu.Unlock()
		if !fw4.exited.Load() {
			t.Fatal("expected oldest-idle s4 to be evicted")
		}
		if fw3.exited.Load() {
			t.Fatal("more-recently-used idle s3 must remain warm")
		}

		// Release s1 and let IdleTTL elapse: both remaining idle workers (s3 and s1) must be evicted.
		l1Respawn.Release()
		time.Sleep(5*time.Minute + time.Second)
		synctest.Wait()

		if got := pool.LiveWorkerCount(); got != 0 {
			t.Fatalf("LiveWorkerCount after IdleTTL = %d, want 0", got)
		}
		if !fw3.exited.Load() {
			t.Fatal("expected s3 to be evicted after IdleTTL")
		}
	})
}

func TestWorkerPool_CPUPermitSuspensionAllowsRecursiveChildren(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var nextID atomic.Int64
		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   1,
			MaxLiveWorkers: 4,
			BuildID:        "cpu-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				id := nextID.Add(1)
				h, _ := spawnFakePipeWorker(id, int(2000+id), fakeWorkerBehavior{buildID: "cpu-test"})
				return h, nil
			},
		})
		defer pool.Close()

		ctx := context.Background()

		// Parent acquires worker + the sole CPU permit.
		parentLease, err := pool.Acquire(ctx, "parent")
		if err != nil {
			t.Fatalf("Acquire(parent): %v", err)
		}
		if !parentLease.HasCPUPermit() || pool.ActiveCPUCount() != 1 {
			t.Fatalf("parent CPU state: has=%v activeCPU=%d, want true/1", parentLease.HasCPUPermit(), pool.ActiveCPUCount())
		}

		// While parent holds the CPU permit, child Acquire must wait for CPU permit.
		childAcquired := make(chan *WorkerLease, 1)
		childErr := make(chan error, 1)
		go func() {
			l, err := pool.Acquire(ctx, "child")
			if err != nil {
				childErr <- err
				return
			}
			childAcquired <- l
		}()
		synctest.Wait()

		select {
		case <-childAcquired:
			t.Fatal("child acquired CPU permit while parent still held sole permit")
		default:
		}

		// Parent VM suspends (zero runnable jobs) -> releases CPU permit (idempotent).
		parentLease.ReleaseCPUPermit()
		parentLease.ReleaseCPUPermit()
		if parentLease.HasCPUPermit() {
			t.Fatal("parent still reports HasCPUPermit after ReleaseCPUPermit")
		}
		synctest.Wait()

		// Child now obtains the CPU permit without deadlock.
		var childLease *WorkerLease
		select {
		case err := <-childErr:
			t.Fatalf("child Acquire: %v", err)
		case childLease = <-childAcquired:
		}
		if !childLease.HasCPUPermit() || pool.ActiveCPUCount() != 1 {
			t.Fatalf("child CPU state: has=%v activeCPU=%d, want true/1", childLease.HasCPUPermit(), pool.ActiveCPUCount())
		}

		// Recursive grandchild while child suspends too!
		childLease.ReleaseCPUPermit()
		grandLease, err := pool.Acquire(ctx, "grandchild")
		if err != nil {
			t.Fatalf("Acquire(grandchild): %v", err)
		}
		if pool.LiveWorkerCount() != 3 {
			t.Fatalf("LiveWorkerCount = %d, want 3 (parent, child, grandchild)", pool.LiveWorkerCount())
		}

		// Grandchild finishes and releases CPU permit.
		grandLease.Release()

		// Child must reacquire CPU permit before pumping waking response.
		if err := childLease.AcquireCPUPermit(ctx); err != nil {
			t.Fatalf("child AcquireCPUPermit: %v", err)
		}
		// Calling AcquireCPUPermit again when already held is idempotent.
		if err := childLease.AcquireCPUPermit(ctx); err != nil {
			t.Fatalf("idempotent child AcquireCPUPermit: %v", err)
		}

		// While child holds CPU permit, parent's AcquireCPUPermit MUST block.
		parentWakeDone := make(chan error, 1)
		go func() {
			parentWakeDone <- parentLease.AcquireCPUPermit(ctx)
		}()
		synctest.Wait()

		select {
		case err := <-parentWakeDone:
			t.Fatalf("parent reacquired CPU permit prematurely while child held it: %v", err)
		default:
		}

		// Also verify AcquireCPUPermit honors context cancellation while contended.
		cancelCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
		defer cancel()
		if err := func() error {
			// Verify a third waiter with cancelled ctx returns DeadlineExceeded cleanly.
			_, err := pool.Acquire(cancelCtx, "contender")
			return err
		}(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("contender Acquire = %v, want context.DeadlineExceeded", err)
		}

		// Child finishes and releases CPU permit -> parent immediately reacquires CPU permit.
		childLease.Release()
		synctest.Wait()

		select {
		case err := <-parentWakeDone:
			if err != nil {
				t.Fatalf("parent AcquireCPUPermit: %v", err)
			}
		default:
			t.Fatal("parent did not unblock after child released CPU permit")
		}
		if !parentLease.HasCPUPermit() || pool.ActiveCPUCount() != 1 {
			t.Fatalf("parent wake CPU state: has=%v activeCPU=%d, want true/1", parentLease.HasCPUPermit(), pool.ActiveCPUCount())
		}

		parentLease.Release()
		if pool.ActiveCPUCount() != 0 {
			t.Fatalf("ActiveCPUCount after all released = %d, want 0", pool.ActiveCPUCount())
		}
	})
}

func TestWorkerPool_HandshakeMismatchReturnsDaemonRestartRequired(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		behavior fakeWorkerBehavior
		wantCode string
	}{
		{
			name:     "build_mismatch",
			behavior: fakeWorkerBehavior{buildID: "worker-v2"},
			wantCode: codemodewire.ErrCodeBuildMismatch,
		},
		{
			name:     "protocol_mismatch",
			behavior: fakeWorkerBehavior{buildID: "host-v1", protocolVersion: codemodewire.ProtocolVersion + 1},
			wantCode: codemodewire.ErrCodeProtocolMismatch,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var spawned *fakePipeWorker
			pool := NewWorkerPool(PoolConfig{
				BuildID: "host-v1",
				SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
					h, fw := spawnFakePipeWorker(1, 3001, tc.behavior)
					spawned = fw
					return h, nil
				},
			})
			defer pool.Close()

			_, err := pool.Acquire(context.Background(), "s1")
			if !errors.Is(err, ErrDaemonRestartRequired) {
				t.Fatalf("Acquire err = %v, want ErrDaemonRestartRequired", err)
			}
			var hsErr *HandshakeError
			if !errors.As(err, &hsErr) {
				t.Fatalf("Acquire err type = %T, want *HandshakeError", err)
			}
			if hsErr.Code != tc.wantCode {
				t.Fatalf("HandshakeError.Code = %q, want %q", hsErr.Code, tc.wantCode)
			}
			if spawned == nil || !spawned.exited.Load() {
				t.Fatal("mismatched worker was not terminated and reaped")
			}
			if pool.LiveWorkerCount() != 0 || pool.ActiveCPUCount() != 0 {
				t.Fatalf("pool leaked resources after handshake failure: live=%d cpu=%d", pool.LiveWorkerCount(), pool.ActiveCPUCount())
			}
		})
	}
}

func TestWorkerPool_ReserveDescendantSlot(t *testing.T) {
	t.Parallel()

	var nextID atomic.Int64
	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   4,
		MaxLiveWorkers: 2,
		BuildID:        "res-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			id := nextID.Add(1)
			h, _ := spawnFakePipeWorker(id, int(4000+id), fakeWorkerBehavior{buildID: "res-test"})
			return h, nil
		},
	})
	defer pool.Close()

	ctx := context.Background()
	parent, err := pool.Acquire(ctx, "parent")
	if err != nil {
		t.Fatalf("Acquire(parent): %v", err)
	}
	defer parent.Release()

	// Active=1, MaxLiveWorkers=2 -> first reservation succeeds.
	rel1, ok := pool.ReserveDescendantSlotFor("")
	if !ok || rel1 == nil {
		t.Fatal("expected first ReserveDescendantSlot to succeed")
	}

	// Active=1 + Reserved=1 == MaxLiveWorkers -> second reservation fails.
	if rel2, ok := pool.ReserveDescendantSlotFor(""); ok || rel2 != nil {
		t.Fatal("expected second ReserveDescendantSlot to fail at cap")
	}

	// Child can still Acquire its worker without deadlock while parent holds rel1.
	child, err := pool.Acquire(ctx, "child-1")
	if err != nil {
		t.Fatalf("Acquire(child-1) while reservation held: %v", err)
	}
	child.Release()

	// Release is idempotent and frees headroom (evicting idle child-1 if needed).
	rel1()
	rel1()

	rel3, ok := pool.ReserveDescendantSlotFor("")
	if !ok || rel3 == nil {
		t.Fatal("expected ReserveDescendantSlot to succeed after release with idle worker evictable")
	}
	rel3()
}

func TestWorkerPool_ReserveDescendantSlotForProtectsHeadroom(t *testing.T) {
	t.Parallel()

	var nextID atomic.Int64
	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   4,
		MaxLiveWorkers: 2,
		BuildID:        "named-res-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			id := nextID.Add(1)
			h, _ := spawnFakePipeWorker(id, int(4100+id), fakeWorkerBehavior{buildID: "named-res-test"})
			return h, nil
		},
	})
	defer pool.Close()

	parent, err := pool.Acquire(context.Background(), "parent")
	if err != nil {
		t.Fatalf("Acquire(parent): %v", err)
	}
	defer parent.Release()

	rel, ok := pool.ReserveDescendantSlotFor("child-reserved")
	if !ok || rel == nil {
		t.Fatal("expected ReserveDescendantSlotFor to succeed")
	}

	// An unrelated cold session must not steal the reserved slot.
	otherCtx, otherCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer otherCancel()
	if _, err := pool.Acquire(otherCtx, "unrelated"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unrelated Acquire err = %v, want context.DeadlineExceeded while slot reserved", err)
	}

	// The reserved session itself acquires cleanly without deadlock.
	child, err := pool.Acquire(context.Background(), "child-reserved")
	if err != nil {
		t.Fatalf("Acquire(child-reserved): %v", err)
	}
	child.Release()
	rel()

	// After releasing both child and reservation, unrelated can now acquire (evicting idle child).
	other, err := pool.Acquire(context.Background(), "unrelated")
	if err != nil {
		t.Fatalf("Acquire(unrelated) after release: %v", err)
	}
	other.Release()
}

func TestWorkerPool_CloseSessionWorkerAndClose(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		workers := map[int64]*fakePipeWorker{}
		var nextID atomic.Int64

		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   4,
			MaxLiveWorkers: 4,
			BuildID:        "close-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				id := nextID.Add(1)
				h, fw := spawnFakePipeWorker(id, int(5000+id), fakeWorkerBehavior{buildID: "close-test"})
				mu.Lock()
				workers[id] = fw
				mu.Unlock()
				return h, nil
			},
		})

		ctx := context.Background()
		lRoot, err := pool.Acquire(ctx, "root")
		if err != nil {
			t.Fatalf("Acquire(root): %v", err)
		}
		lChild, err := pool.Acquire(ctx, "child")
		if err != nil {
			t.Fatalf("Acquire(child): %v", err)
		}
		lRoot.Release()
		lChild.Release()

		// Closing child's session worker must leave root's warm worker intact.
		pool.CloseSessionWorker("child")
		if !workers[2].exited.Load() {
			t.Fatal("expected child worker to exit after CloseSessionWorker")
		}
		if workers[1].exited.Load() {
			t.Fatal("root worker must not be affected by child CloseSessionWorker")
		}
		if pool.LiveWorkerCount() != 1 {
			t.Fatalf("LiveWorkerCount = %d, want 1", pool.LiveWorkerCount())
		}

		// Close pool: kills remaining root worker and refuses subsequent Acquire.
		pool.Close()
		pool.Close() // idempotent
		if !workers[1].exited.Load() {
			t.Fatal("expected root worker to exit on pool.Close")
		}
		if !pool.Closed() || pool.LiveWorkerCount() != 0 {
			t.Fatalf("after Close: closed=%v live=%d", pool.Closed(), pool.LiveWorkerCount())
		}
		if _, err := pool.Acquire(ctx, "after-close"); !errors.Is(err, ErrPoolClosed) {
			t.Fatalf("Acquire after Close = %v, want ErrPoolClosed", err)
		}
		if _, ok := pool.ReserveDescendantSlotFor(""); ok {
			t.Fatal("ReserveDescendantSlot after Close must return false")
		}
	})
}

func TestWorkerPool_RSSWatchdogWithProbeSeam(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var rssBytes atomic.Int64
		rssBytes.Store(1 << 20)
		var nextID atomic.Int64
		var mu sync.Mutex
		var spawned []*fakePipeWorker

		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:     2,
			MaxLiveWorkers:   2,
			RSSCeilingBytes:  10 << 20,
			WatchdogInterval: 20 * time.Millisecond,
			BuildID:          "rss-seam",
			RSSProbe: func(pid int) (int64, error) {
				return rssBytes.Load(), nil
			},
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				id := nextID.Add(1)
				h, fw := spawnFakePipeWorker(id, int(6000+id), fakeWorkerBehavior{
					buildID:    "rss-seam",
					stderrLine: "diag-tail\n",
					onEval: func(req codemodewire.Frame, write func(codemodewire.Frame) error) {
						// Block until killed by watchdog.
						<-ctx.Done()
					},
				})
				mu.Lock()
				spawned = append(spawned, fw)
				mu.Unlock()
				return h, nil
			},
		})
		defer pool.Close()

		ctx := context.Background()
		lease, err := pool.Acquire(ctx, "s-rss")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		oldEpoch := lease.WorkerEpoch()

		// Bump observed RSS past ceiling and advance synctest clock.
		rssBytes.Store(20 << 20)
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()

		_, readErr := lease.ReadFrame()
		if !errors.Is(readErr, ErrWorkerRSSExceeded) {
			t.Fatalf("ReadFrame after RSS kill = %v, want ErrWorkerRSSExceeded", readErr)
		}
		if !lease.RSSKilled() {
			t.Fatal("expected lease.RSSKilled() == true")
		}
		lease.Release()

		mu.Lock()
		fw0 := spawned[0]
		mu.Unlock()
		if !fw0.killed.Load() || !fw0.exited.Load() {
			t.Fatal("expected RSS-exceeding worker to be killed and reaped")
		}

		// Lower RSS back under ceiling and verify clean respawn with higher epoch.
		rssBytes.Store(1 << 20)
		lease2, err := pool.Acquire(ctx, "s-rss")
		if err != nil {
			t.Fatalf("respawn Acquire: %v", err)
		}
		if lease2.WorkerEpoch() <= oldEpoch {
			t.Fatalf("respawn epoch = %d, want > %d", lease2.WorkerEpoch(), oldEpoch)
		}
		lease2.Release()
	})
}

// TestWorkerPool_SubtreeRSSWatchdogKillsInnerAllocatingChild verifies on Linux
// that the real /proc/<pid>/task/*/children subtree RSS probe detects memory
// allocated by a grandchild process while the outer wrapper PID stays small,
// kills the entire process group (both wrapper and grandchild), surfaces
// ErrWorkerRSSExceeded, and respawns cleanly on the next Acquire.
func TestWorkerPool_SubtreeRSSWatchdogKillsInnerAllocatingChild(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("Linux /proc/<pid>/task/*/children subtree RSS test")
	}

	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())

	// Measure our own test binary's baseline RSS so the ceiling works reliably
	// under both normal builds and -race builds (which have larger TSan RSS).
	selfRSS, err := measureSubtreeRSS(os.Getpid())
	if err != nil || selfRSS <= 0 {
		t.Fatalf("measureSubtreeRSS(self): rss=%d err=%v", selfRSS, err)
	}
	// Grandchild allocates allocBytes (> ceiling) and touches every page while
	// the parent wrapper stays at baseline (~selfRSS, well below ceiling). Leave
	// room for both helper processes' baseline Go/-race runtime overhead.
	const allocBytes = 64 << 20
	ceiling := 2*selfRSS + (24 << 20)

	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:     2,
		MaxLiveWorkers:   2,
		RSSCeilingBytes:  ceiling,
		WatchdogInterval: 25 * time.Millisecond,
		BuildID:          "rss-real-linux",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return env.SpawnPipeArgv(
				ctx,
				exePath,
				[]string{"-test.run=^TestHelperRSSSubtreeWorker$"},
				[]string{
					"GO_WANT_HELPER_RSS_WORKER=parent",
					"RSS_HELPER_ALLOC_BYTES=" + strconv.Itoa(allocBytes),
				},
			)
		},
	})
	defer pool.Close()

	ctx := context.Background()
	lease, err := pool.Acquire(ctx, "rss-session")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	oldEpoch := lease.WorkerEpoch()
	wrapperPID := lease.PID()

	// Confirm the wrapper alone stays under the RSS ceiling.
	wrapperRSS, err := measureSubtreeRSS(wrapperPID)
	if err != nil {
		t.Fatalf("measureSubtreeRSS(wrapper): %v", err)
	}
	if wrapperRSS > ceiling {
		t.Fatalf("wrapper baseline RSS %d already exceeds ceiling %d", wrapperRSS, ceiling)
	}

	// Step 1: Instruct the wrapper to spawn an idle grandchild and report its PID.
	spawnFrame, err := codemodewire.NewFrame(codemodewire.FrameEvalCell, lease.WorkerEpoch(), 1, "req-1", codemodewire.EvalCellPayload{
		Code: "spawn_grandchild",
	})
	if err != nil {
		t.Fatalf("NewFrame: %v", err)
	}
	if err := lease.WriteFrame(spawnFrame); err != nil {
		t.Fatalf("WriteFrame(spawn): %v", err)
	}

	// Wrapper reports the grandchild PID before the grandchild allocates so the
	// watchdog cannot race ahead of reporting the PID.
	outFrame, err := lease.ReadFrame()
	if err != nil {
		t.Fatalf("ReadFrame(grandchild pid): %v", err)
	}
	if outFrame.Type != codemodewire.FrameCellOutput {
		t.Fatalf("expected FrameCellOutput with grandchild pid, got %q", outFrame.Type)
	}
	var outPayload codemodewire.CellOutputPayload
	if err := codemodewire.DecodePayload(outFrame, &outPayload); err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	grandchildPID, err := strconv.Atoi(strings.TrimSpace(outPayload.Data))
	if err != nil || grandchildPID <= 0 {
		t.Fatalf("invalid grandchild PID %q: %v", outPayload.Data, err)
	}

	// Step 2: Tell the wrapper to trigger the grandchild's allocation while the
	// wrapper itself allocates nothing.
	allocFrame, err := codemodewire.NewFrame(codemodewire.FrameEvalCell, lease.WorkerEpoch(), 2, "req-2", codemodewire.EvalCellPayload{
		Code: "allocate_grandchild",
	})
	if err != nil {
		t.Fatalf("NewFrame(alloc): %v", err)
	}
	if err := lease.WriteFrame(allocFrame); err != nil {
		t.Fatalf("WriteFrame(alloc): %v", err)
	}

	// Next ReadFrame blocks until the RSS watchdog detects the grandchild's RSS
	// and kills the process group.
	_, err = lease.ReadFrame()
	if !errors.Is(err, ErrWorkerRSSExceeded) {
		t.Fatalf("ReadFrame after grandchild allocation = %v, want ErrWorkerRSSExceeded", err)
	}
	if !lease.RSSKilled() {
		t.Fatal("expected lease.RSSKilled() == true")
	}
	lease.Release()

	// Verify BOTH the wrapper and the inner allocating grandchild are gone.
	testwait.Until(t, "wrapper and grandchild processes to terminate", func() bool {
		return procExitedOnLinux(wrapperPID) && procExitedOnLinux(grandchildPID)
	})

	// Next Acquire must respawn cleanly with a new WorkerEpoch and handle a normal cell.
	lease2, err := pool.Acquire(ctx, "rss-session")
	if err != nil {
		t.Fatalf("respawn Acquire: %v", err)
	}
	defer lease2.Release()
	if lease2.WorkerEpoch() <= oldEpoch {
		t.Fatalf("respawned WorkerEpoch = %d, want > %d", lease2.WorkerEpoch(), oldEpoch)
	}
	pingFrame, err := codemodewire.NewFrame(codemodewire.FrameEvalCell, lease2.WorkerEpoch(), 1, "req-2", codemodewire.EvalCellPayload{
		Code: "ping",
	})
	if err != nil {
		t.Fatalf("NewFrame(ping): %v", err)
	}
	if err := lease2.WriteFrame(pingFrame); err != nil {
		t.Fatalf("WriteFrame(ping): %v", err)
	}
	doneFrame, err := lease2.ReadFrame()
	if err != nil {
		t.Fatalf("ReadFrame(ping): %v", err)
	}
	if doneFrame.Type != codemodewire.FrameCellDone {
		t.Fatalf("respawn cell frame = %q, want %q", doneFrame.Type, codemodewire.FrameCellDone)
	}
}

func procExitedOnLinux(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return os.IsNotExist(err)
	}
	// Format: "<pid> (<comm>) <state> ..."; state 'Z' (zombie) or 'X' (dead) means exited.
	idx := strings.LastIndexByte(string(data), ')')
	if idx < 0 || idx+2 >= len(data) {
		return false
	}
	state := data[idx+2]
	return state == 'Z' || state == 'X'
}

// TestHelperRSSSubtreeWorker is a self-reexec helper process used exclusively
// by TestWorkerPool_SubtreeRSSWatchdogKillsInnerAllocatingChild.
func TestHelperRSSSubtreeWorker(t *testing.T) {
	role := os.Getenv("GO_WANT_HELPER_RSS_WORKER")
	if role == "" {
		return
	}

	switch role {
	case "grandchild":
		// Wait for parent signal before allocating so parent reports our PID first.
		var goBuf [1]byte
		if _, err := os.Stdin.Read(goBuf[:]); err != nil {
			os.Exit(0)
		}
		n, _ := strconv.Atoi(os.Getenv("RSS_HELPER_ALLOC_BYTES"))
		if n <= 0 {
			n = 64 << 20
		}
		buf := make([]byte, n)
		for i := 0; i < len(buf); i += 4096 {
			buf[i] = byte(i)
		}
		// Hold memory until killed by process-group SIGKILL (or stdin closes).
		_, _ = io.Copy(io.Discard, os.Stdin)
		runtime.KeepAlive(buf)
		os.Exit(0)

	case "parent":
		fr := codemodewire.NewFrameReader(os.Stdin, codemodewire.MaxFrameBytes)
		initFrame, err := fr.ReadFrame()
		if err != nil {
			os.Exit(2)
		}
		var initPayload codemodewire.InitPayload
		_ = codemodewire.DecodePayload(initFrame, &initPayload)
		readyFrame, _ := codemodewire.NewFrame(codemodewire.FrameReady, initFrame.WorkerEpoch, 0, initFrame.ReqID, codemodewire.ReadyPayload{
			OK:              true,
			ProtocolVersion: codemodewire.ProtocolVersion,
			BuildID:         initPayload.BuildID,
		})
		if err := codemodewire.WriteFrame(os.Stdout, readyFrame); err != nil {
			os.Exit(2)
		}

		exePath, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		var grandchildProc *os.Process
		var grandchildIn *os.File
		for {
			f, err := fr.ReadFrame()
			if err != nil {
				os.Exit(0)
			}
			switch f.Type {
			case codemodewire.FrameShutdown:
				os.Exit(0)
			case codemodewire.FrameEvalCell:
				var payload codemodewire.EvalCellPayload
				_ = codemodewire.DecodePayload(f, &payload)
				if payload.Code == "ping" {
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, f.WorkerEpoch, f.CellGen, f.ReqID, codemodewire.CellDonePayload{
						OK:         true,
						Result:     json.RawMessage(`"pong"`),
						ResultText: "pong",
					})
					_ = codemodewire.WriteFrame(os.Stdout, done)
					continue
				}
				switch payload.Code {
				case "spawn_grandchild":
					// Spawn grandchild in the SAME process group (no Setpgid) so the
					// host's process-group Kill kills both parent and grandchild.
					rIn, wIn, err := os.Pipe()
					if err != nil {
						os.Exit(3)
					}
					proc, err := os.StartProcess(
						exePath,
						[]string{exePath, "-test.run=^TestHelperRSSSubtreeWorker$"},
						&os.ProcAttr{
							Env: []string{
								"GO_WANT_HELPER_RSS_WORKER=grandchild",
								"RSS_HELPER_ALLOC_BYTES=" + os.Getenv("RSS_HELPER_ALLOC_BYTES"),
							},
							Files: []*os.File{rIn, os.Stderr, os.Stderr},
						},
					)
					if err != nil {
						os.Exit(4)
					}
					_ = rIn.Close()
					grandchildProc = proc
					grandchildIn = wIn

					outFrame, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, f.WorkerEpoch, f.CellGen, f.ReqID, codemodewire.CellOutputPayload{
						Channel: "stdout",
						Data:    strconv.Itoa(proc.Pid),
					})
					_ = codemodewire.WriteFrame(os.Stdout, outFrame)
				case "allocate_grandchild":
					if grandchildIn != nil {
						_, _ = grandchildIn.WriteString("g")
					}
					// Keep parent alive and small until watchdog kills process group.
					if grandchildProc != nil {
						_, _ = grandchildProc.Wait()
					}
					if grandchildIn != nil {
						_ = grandchildIn.Close()
					}
					os.Exit(0)
				}
			}
		}
	}
}

type stubPipeArgvExecutor struct {
	gotName string
	gotArgs []string
	gotEnv  []string
	handle  *execenv.PipeHandle
}

func (s *stubPipeArgvExecutor) SpawnPipeArgv(ctx context.Context, name string, args []string, env []string) (*execenv.PipeHandle, error) {
	s.gotName = name
	s.gotArgs = append([]string(nil), args...)
	s.gotEnv = append([]string(nil), env...)
	return s.handle, nil
}

func TestWorkerPool_NewWorkerSpawnFnConsumesWrapperAndExecutor(t *testing.T) {
	t.Parallel()

	exe := filepath.Join(t.TempDir(), "evener")
	h, fw := spawnFakePipeWorker(1, 7001, fakeWorkerBehavior{buildID: "wrap-test"})
	execStub := &stubPipeArgvExecutor{handle: h}

	var nilWrapper *sandbox.CodeWorkerWrapper
	spawnFn := NewWorkerCommandSpawnFn(execStub, nilWrapper, []string{exe, "_code-worker"}, []string{"FOO=bar"})

	pool := NewWorkerPool(PoolConfig{
		BuildID: "wrap-test",
		SpawnFn: spawnFn,
	})
	defer pool.Close()

	lease, err := pool.Acquire(context.Background(), "s-wrap")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if execStub.gotName != exe {
		t.Fatalf("spawned name = %q, want %q", execStub.gotName, exe)
	}
	if len(execStub.gotArgs) != 1 || execStub.gotArgs[0] != "_code-worker" {
		t.Fatalf("spawned args = %v, want [_code-worker]", execStub.gotArgs)
	}
	if len(execStub.gotEnv) != 1 || execStub.gotEnv[0] != "FOO=bar" {
		t.Fatalf("spawned env = %v, want [FOO=bar]", execStub.gotEnv)
	}
	lease.Release()
	pool.Close()
	if !fw.exited.Load() {
		t.Fatal("expected worker to exit on pool.Close")
	}
}

func (p *WorkerPool) ActiveCPUCount() int {
	return len(p.cpuSem)
}

func TestWorkerPool_DeadWorkerDuringCPUPermitWaitRespawnsWithoutWedging(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var handles []*execenv.PipeHandle
		var workers []*fakePipeWorker
		var nextID atomic.Int64

		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   1,
			MaxLiveWorkers: 4,
			BuildID:        "dead-wait-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				id := nextID.Add(1)
				h, fw := spawnFakePipeWorker(id, int(8000+id), fakeWorkerBehavior{buildID: "dead-wait-test"})
				mu.Lock()
				handles = append(handles, h)
				workers = append(workers, fw)
				mu.Unlock()
				return h, nil
			},
		})
		defer pool.Close()

		ctx := context.Background()

		// Warm up sessionB and return it to the idle pool.
		warmB, err := pool.Acquire(ctx, "sessionB")
		if err != nil {
			t.Fatalf("warm Acquire(sessionB): %v", err)
		}
		oldEpochB := warmB.WorkerEpoch()
		warmB.Release()

		// Saturate the sole CPU permit with sessionA.
		leaseA, err := pool.Acquire(ctx, "sessionA")
		if err != nil {
			t.Fatalf("Acquire(sessionA): %v", err)
		}

		// Start Acquire(sessionB) which claims the warm worker (active=true)
		// and blocks in acquireCPUPermit.
		bCtx, cancelB := context.WithTimeout(ctx, 10*time.Second)
		defer cancelB()
		bLeaseCh := make(chan *WorkerLease, 1)
		bErrCh := make(chan error, 1)
		go func() {
			l, err := pool.Acquire(bCtx, "sessionB")
			if err != nil {
				bErrCh <- err
				return
			}
			bLeaseCh <- l
		}()
		synctest.Wait()

		// Kill sessionB's claimed worker while sessionB is still waiting for the CPU permit.
		mu.Lock()
		handleB := handles[0]
		fwB := workers[0]
		mu.Unlock()
		handleB.Kill()
		synctest.Wait()
		if !fwB.exited.Load() {
			t.Fatal("expected killed sessionB worker to exit")
		}

		// Release sessionA's CPU permit so sessionB's Acquire wakes up, detects
		// the dead worker, cleans it up, and respawns cleanly instead of wedging.
		leaseA.Release()
		synctest.Wait()

		select {
		case err := <-bErrCh:
			t.Fatalf("Acquire(sessionB) after worker death during CPU wait: %v", err)
		case leaseB := <-bLeaseCh:
			if leaseB.WorkerEpoch() <= oldEpochB {
				t.Fatalf("respawned sessionB epoch = %d, want > %d", leaseB.WorkerEpoch(), oldEpochB)
			}
			leaseB.Release()
		default:
			// Advance virtual clock past bCtx timeout to expose a wedge deterministically.
			time.Sleep(11 * time.Second)
			synctest.Wait()
			select {
			case err := <-bErrCh:
				t.Fatalf("Acquire(sessionB) wedged until timeout: %v", err)
			default:
				t.Fatal("Acquire(sessionB) wedged")
			}
		}
	})
}
