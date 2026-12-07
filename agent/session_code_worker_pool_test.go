package agent

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/codemode"
)

type sessionFakeWorker struct {
	exited atomic.Bool
	killed atomic.Bool
	exitCh chan struct{}
	once   sync.Once
}

func newSessionCodeWorkerPoolForTest(t *testing.T) (*codemode.WorkerPool, func() []*sessionFakeWorker) {
	t.Helper()
	var mu sync.Mutex
	var workers []*sessionFakeWorker
	var nextPID atomic.Int32
	nextPID.Store(9000)

	pool := codemode.NewWorkerPool(codemode.PoolConfig{
		BuildID: "session-pool-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			errR, errW := io.Pipe()
			fw := &sessionFakeWorker{exitCh: make(chan struct{})}
			stop := func() {
				fw.once.Do(func() {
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
				fr := codemodewire.NewFrameReader(inR, codemodewire.MaxFrameBytes)
				initFrame, err := fr.ReadFrame()
				if err != nil {
					return
				}
				var payload codemodewire.InitPayload
				_ = codemodewire.DecodePayload(initFrame, &payload)
				ready, _ := codemodewire.NewFrame(codemodewire.FrameReady, initFrame.WorkerEpoch, 0, initFrame.ReqID, codemodewire.ReadyPayload{
					OK:              true,
					ProtocolVersion: codemodewire.ProtocolVersion,
					BuildID:         payload.BuildID,
				})
				if err := codemodewire.WriteFrame(outW, ready); err != nil {
					return
				}
				for {
					f, err := fr.ReadFrame()
					if err != nil || f.Type == codemodewire.FrameShutdown {
						return
					}
				}
			}()
			mu.Lock()
			workers = append(workers, fw)
			mu.Unlock()
			return &execenv.PipeHandle{
				Stdin:  inW,
				Stdout: outR,
				Stderr: errR,
				PID:    int(nextPID.Add(1)),
				Wait: func() (int, error) {
					<-fw.exitCh
					return 0, nil
				},
				Kill: func() {
					fw.killed.Store(true)
					stop()
				},
			}, nil
		},
	})
	t.Cleanup(pool.Close)
	return pool, func() []*sessionFakeWorker {
		mu.Lock()
		defer mu.Unlock()
		return append([]*sessionFakeWorker(nil), workers...)
	}
}

func TestWorkerPool_ClosedOnBothCloseTerminalAndReleaseForRetirement(t *testing.T) {
	t.Parallel()

	t.Run("closeTerminal", func(t *testing.T) {
		t.Parallel()
		pool, getWorkers := newSessionCodeWorkerPoolForTest(t)
		root, err := NewSession(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
			codeWorkerPool: pool,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		lease, err := root.codeWorkerPool.Acquire(context.Background(), root.ID())
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		lease.Release()
		if root.codeWorkerPool.LiveWorkerCount() != 1 {
			t.Fatalf("LiveWorkerCount before Close = %d, want 1", root.codeWorkerPool.LiveWorkerCount())
		}

		root.Close()

		if !pool.Closed() {
			t.Fatal("expected codeWorkerPool to be closed after Close()")
		}
		if pool.LiveWorkerCount() != 0 {
			t.Fatalf("LiveWorkerCount after Close = %d, want 0", pool.LiveWorkerCount())
		}
		for i, w := range getWorkers() {
			if !w.exited.Load() {
				t.Fatalf("worker %d did not exit on Close()", i)
			}
		}
	})

	t.Run("releaseForRetirement", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		pool, getWorkers := newSessionCodeWorkerPoolForTest(t)
		root := newQueuePersistTestSession(t, dir)
		if root.codeWorkerPool != nil {
			root.codeWorkerPool.Close()
		}
		root.codeWorkerPool = pool
		root.ownsCodeWorkerPool = true

		lease, err := root.codeWorkerPool.Acquire(context.Background(), root.ID())
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		lease.Release()

		c, err := NewRetirementController(0, clock.Real())
		if err != nil {
			t.Fatalf("NewRetirementController: %v", err)
		}
		if err := c.AttachRoot(root); err != nil {
			t.Fatalf("AttachRoot: %v", err)
		}
		claim, _, err := c.TryClaim(true)
		if err != nil || claim == nil {
			t.Fatalf("TryClaim: claim=%v err=%v", claim, err)
		}
		prepared, err := c.Prepare(context.Background(), claim)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if err := c.Commit(claim); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		if err := c.DrainReaders(context.Background()); err != nil {
			t.Fatalf("DrainReaders: %v", err)
		}
		if err := root.ReleaseForRetirement(context.Background(), prepared); err != nil {
			t.Fatalf("ReleaseForRetirement: %v", err)
		}

		if !pool.Closed() {
			t.Fatal("expected codeWorkerPool to be closed after ReleaseForRetirement()")
		}
		if pool.LiveWorkerCount() != 0 {
			t.Fatalf("LiveWorkerCount after ReleaseForRetirement = %d, want 0", pool.LiveWorkerCount())
		}
		for i, w := range getWorkers() {
			if !w.exited.Load() {
				t.Fatalf("worker %d did not exit on ReleaseForRetirement()", i)
			}
		}
	})
}

func TestCodeWorkerPool_SessionInheritanceAndChildClose(t *testing.T) {
	t.Parallel()

	pool, getWorkers := newSessionCodeWorkerPoolForTest(t)
	root, err := NewSession(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		codeWorkerPool:   pool,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(root.Close)

	childID := spawnRuntimeAgent(t, root, delegateArgs{Task: "child worker pool test"})
	child := root.getSub(childID)
	if child == nil || child.sess == nil {
		t.Fatal("child session not tracked")
	}

	if root.codeWorkerPool != child.sess.codeWorkerPool {
		t.Fatal("child session did not inherit root codeWorkerPool")
	}
	if !root.ownsCodeWorkerPool {
		t.Fatal("root session must own its codeWorkerPool")
	}
	if child.sess.ownsCodeWorkerPool {
		t.Fatal("child session must not own inherited codeWorkerPool")
	}

	// Acquire warm workers for both root and child.
	rootLease, err := root.codeWorkerPool.Acquire(context.Background(), root.ID())
	if err != nil {
		t.Fatalf("Acquire(root): %v", err)
	}
	rootLease.Release()
	childLease, err := child.sess.codeWorkerPool.Acquire(context.Background(), child.sess.ID())
	if err != nil {
		t.Fatalf("Acquire(child): %v", err)
	}
	childLease.Release()

	// Closing child must close only the child's worker, leaving the shared pool and root worker open.
	child.sess.Close()

	workers := getWorkers()
	if len(workers) != 2 {
		t.Fatalf("spawned worker count = %d, want 2", len(workers))
	}
	if pool.Closed() {
		t.Fatal("child close must not close root's shared codeWorkerPool")
	}
	if !workers[1].exited.Load() {
		t.Fatal("child close must close child's own warm worker")
	}
	if workers[0].exited.Load() {
		t.Fatal("child close must not close root's warm worker")
	}
	if pool.LiveWorkerCount() != 1 {
		t.Fatalf("LiveWorkerCount after child close = %d, want 1", pool.LiveWorkerCount())
	}

	// Closing root closes the entire shared pool and root's worker.
	root.Close()
	if !pool.Closed() || !workers[0].exited.Load() || pool.LiveWorkerCount() != 0 {
		t.Fatalf("after root close: closed=%v rootExited=%v live=%d", pool.Closed(), workers[0].exited.Load(), pool.LiveWorkerCount())
	}
}

func TestCodeWorkerPool_InitFailureClosesOwnedPool(t *testing.T) {
	t.Parallel()

	pool, _ := newSessionCodeWorkerPoolForTest(t)
	want := errors.New("init fault")
	_, err := NewSession(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		codeWorkerPool: pool,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sessionInitFault: func(point string) error {
				if point == "new_job_manager" {
					return want
				}
				return nil
			},
		},
	})
	if !errors.Is(err, want) {
		t.Fatalf("NewSession err = %v, want %v", err, want)
	}
	if !pool.Closed() {
		t.Fatal("owned codeWorkerPool was not closed when NewSession failed")
	}
}
