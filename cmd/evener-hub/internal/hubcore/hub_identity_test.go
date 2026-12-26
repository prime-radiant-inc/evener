package hubcore

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// openLockDriverName registers a driver that fails its first N opens with the
// injected error, then delegates to the real sqlite driver. With a real
// SQLITE_BUSY it reproduces the concurrent-first-open failure
// deterministically: the WAL transition the shared DSN performs on every new
// connection needs index.db's exclusive lock, and a racing opener gets
// SQLITE_BUSY back in milliseconds rather than waiting out busy_timeout.
const openLockDriverName = "sqlite-hub-identity-open-lock-test"

var (
	openLockFailures    atomic.Int64
	errOpenLockInjected error
	// openLockMu serializes the tests that configure the shared driver. Its
	// failure count and injected error are process-global, so two of them
	// running at once would spend each other's injected failures.
	openLockMu sync.Mutex
)

// hubIdentityStoreWithFailingOpen returns a store whose connections are opened
// through a driver that fails the next n opens with injectErr.
func hubIdentityStoreWithFailingOpen(t *testing.T, dbPath string, n int, injectErr error) *HubIdentityStore {
	t.Helper()
	openLockMu.Lock()
	t.Cleanup(openLockMu.Unlock)
	registerTestSQLDriver(openLockDriverName, testSQLHooks{
		openBefore: func(string) error {
			if n := openLockFailures.Add(-1); n >= 0 {
				return errOpenLockInjected
			}
			openLockFailures.Add(1)
			return nil
		},
	})
	errOpenLockInjected = injectErr
	openLockFailures.Store(int64(n))
	store := NewHubIdentityStore(dbPath)
	store.openDB = func(_, dataSourceName string) (*sql.DB, error) {
		return sql.Open(openLockDriverName, dataSourceName)
	}
	return store
}

// openWaitClock stands in for the wall clock in the identity open retry so a
// test can charge each open the wait it spent — the abnormal-holder case, where
// SQLite consults busy_timeout and the open blocks for seconds — without
// spending those seconds. waited() is the total virtual wait the store spent,
// which is what a bug in the retry arithmetic multiplies.
type openWaitClock struct {
	mu    sync.Mutex
	now   time.Time
	total time.Duration
}

func newOpenWaitClock() *openWaitClock {
	return &openWaitClock{now: time.Unix(1_700_000_000, 0)}
}

func (c *openWaitClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *openWaitClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.total += d
}

func (c *openWaitClock) waited() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

// chargeOpens makes every connection open cost d on the store's clock, which
// models an open that spent d inside SQLite's busy handler before failing.
func chargeOpens(t *testing.T, store *HubIdentityStore, clock *openWaitClock, d time.Duration) {
	t.Helper()
	inner := store.openDB
	store.now = clock.Now
	store.openDB = func(driverName, dataSourceName string) (*sql.DB, error) {
		clock.advance(d)
		return inner(driverName, dataSourceName)
	}
}

// Opening index.db retries fast SQLITE_BUSY conflicts within one retry budget
// but reports a waited-out expiry or a non-lock error without further opens.
func TestHubIdentityOpenLockRetryTable(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failures      int
		nonLock       bool
		charge        *time.Duration
		wantErr       bool
		wantRemaining int64
		check         func(*testing.T, *openWaitClock, error)
	}{
		{
			name:          "retries lock conflict on open",
			failures:      2,
			wantRemaining: 0,
			check: func(t *testing.T, _ *openWaitClock, err error) {
				if err != nil {
					t.Fatalf("HubID with two busy opens = %v", err)
				}
			},
		},
		{
			name:          "fast lock conflict keeps full retry budget",
			failures:      hubIdentityOpenAttempts - 1,
			charge:        new(time.Duration(0)),
			wantRemaining: 0,
			check: func(t *testing.T, clock *openWaitClock, err error) {
				if err != nil {
					t.Fatalf("HubID after %d fast busy opens = %v", hubIdentityOpenAttempts-1, err)
				}
				if waited := clock.waited(); waited != 0 {
					t.Fatalf("virtual wait on fast lock conflicts = %v, want 0", waited)
				}
			},
		},
		{
			name:          "waited-out lock conflict is not retried",
			failures:      hubIdentityOpenAttempts,
			charge:        new(hubIdentityOpenBudget),
			wantErr:       true,
			wantRemaining: hubIdentityOpenAttempts - 1,
			check: func(t *testing.T, clock *openWaitClock, err error) {
				if waited := clock.waited(); waited > hubIdentityOpenBudget {
					t.Fatalf("total wait on lock conflicts = %v, want at most one busy_timeout window (%v)", waited, hubIdentityOpenBudget)
				}
			},
		},
		{
			name:          "expiry just under the window is not retried",
			failures:      hubIdentityOpenAttempts,
			charge:        new(4200 * time.Millisecond),
			wantErr:       true,
			wantRemaining: hubIdentityOpenAttempts - 1,
		},
		{
			name:          "open lock conflict is bounded",
			failures:      hubIdentityOpenAttempts + 5,
			wantErr:       true,
			wantRemaining: 5,
		},
		{
			name:          "non-lock open error is not retried",
			failures:      1,
			nonLock:       true,
			wantErr:       true,
			wantRemaining: 0,
			check: func(t *testing.T, _ *openWaitClock, err error) {
				if !errors.Is(err, errOpenLockInjected) {
					t.Fatalf("HubID error = %v, want injected non-lock error", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index.db")
			injectErr := realBusyError(t)
			if tc.nonLock {
				injectErr = realNonLockError(t)
			}
			store := hubIdentityStoreWithFailingOpen(t, path, tc.failures, injectErr)
			clock := newOpenWaitClock()
			if tc.charge != nil {
				chargeOpens(t, store, clock, *tc.charge)
			}
			id, err := store.HubID()
			if tc.wantErr {
				if err == nil {
					t.Fatal("HubID succeeded while every open returned an error")
				}
			} else {
				if err != nil || id == "" {
					t.Fatalf("HubID = %q, %v", id, err)
				}
			}
			if left := openLockFailures.Load(); left != tc.wantRemaining {
				t.Fatalf("injected opens remaining = %d, want %d", left, tc.wantRemaining)
			}
			if tc.check != nil {
				tc.check(t, clock, err)
			}
		})
	}
}

func TestHubIdentityPersistsAcrossReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "index.db")
	id, err := NewHubIdentityStore(path).HubID()
	if err != nil || id == "" {
		t.Fatalf("HubID = %q, %v", id, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("new durable index mode = %#o, want 0600", mode)
	}
	got, err := NewHubIdentityStore(path).HubID()
	if err != nil || got != id {
		t.Fatalf("reopened ID = %q, %v, want %q", got, err, id)
	}
}

func TestHubIdentityConcurrentFirstOpen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "index.db")
	type result struct {
		id  string
		err error
	}
	results := make(chan result, 8)
	start := make(chan struct{})
	for range 8 {
		go func() {
			<-start
			id, err := NewHubIdentityStore(path).HubID()
			results <- result{id, err}
		}()
	}
	close(start)
	var want string
	for range 8 {
		got := <-results
		if got.err != nil || got.id == "" {
			t.Fatalf("HubID = %q, %v", got.id, got.err)
		}
		if want == "" {
			want = got.id
		}
		if got.id != want {
			t.Fatalf("concurrent HubID = %q, want %q", got.id, want)
		}
	}
}
