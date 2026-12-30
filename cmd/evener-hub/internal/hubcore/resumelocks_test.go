package hubcore

import (
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// TestResumeLocksForSharesOneMutexPerSession pins that every caller resuming
// one session serializes on the same mutex, and different sessions do not.
func TestResumeLocksForSharesOneMutexPerSession(t *testing.T) {
	r := NewResumeLocks()
	s1 := r.For("s1")
	if s1 == nil {
		t.Fatal("For(s1) returned nil")
	}
	if again := r.For("s1"); again != s1 {
		t.Fatal("For(s1) returned a different mutex on a second call")
	}
	if s2 := r.For("s2"); s2 == s1 {
		t.Fatal("For(s2) returned the same mutex as For(s1)")
	}
	s1.Lock()
	if again := r.For("s1"); again != s1 {
		t.Fatal("For(s1) returned a different mutex while the first was held")
	}
	s1.Unlock()
}

// TestResumeLocksForConcurrentCallersShareOneMutex pins that concurrent first
// calls for one session still agree on a single mutex.
func TestResumeLocksForConcurrentCallersShareOneMutex(t *testing.T) {
	r := NewResumeLocks()
	start := make(chan struct{})
	results := make(chan *ResumeMutex, 20)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			<-start
			results <- r.For("shared")
		})
	}
	close(start)
	wg.Wait()
	close(results)
	want := r.For("shared")
	for got := range results {
		if got != want {
			t.Fatalf("For(shared) returned distinct mutexes: %p and %p", want, got)
		}
	}
}

// TestResumePauseGrowsWithEveryFailureUntilItIsEnded pins how long a
// session's resumes wait after one failed: a pause that doubles up to its
// limit, that belongs to the one session, and that starts over once it was ended
// or after a long quiet time.
func TestResumePauseGrowsWithEveryFailureUntilItIsEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewResumeLocks()
		failure := errors.New("no daemon")
		pauseOf := func() time.Duration {
			t.Helper()
			r.PauseResume("s1", failure)
			if err := r.PausedResume("s2"); err != nil {
				t.Fatalf("another session's resume waits too: %v", err)
			}
			started := time.Now()
			for r.PausedResume("s1") != nil {
				if err := r.PausedResume("s1"); !errors.Is(err, failure) {
					t.Fatalf("PausedResume = %v, want the failure it waits for", err)
				}
				time.Sleep(500 * time.Millisecond)
			}
			return time.Since(started)
		}

		if err := r.PausedResume("s1"); err != nil {
			t.Fatalf("a session with no failed resume waits: %v", err)
		}
		previous := pauseOf()
		if previous != firstResumePause {
			t.Fatalf("first pause = %v, want %v", previous, firstResumePause)
		}
		for previous < longestResumePause {
			next := pauseOf()
			if want := min(2*previous, longestResumePause); next != want {
				t.Fatalf("pause after one of %v = %v, want %v", previous, next, want)
			}
			previous = next
		}
		if next := pauseOf(); next != longestResumePause {
			t.Fatalf("pause at the limit = %v, want %v", next, longestResumePause)
		}

		time.Sleep(longestResumePause)
		if next := pauseOf(); next != firstResumePause {
			t.Fatalf("pause after a quiet time = %v, want %v", next, firstResumePause)
		}

		r.PauseResume("s1", failure)
		r.EndResumePause("s1")
		if err := r.PausedResume("s1"); err != nil {
			t.Fatalf("a resume waits though the pause was ended: %v", err)
		}
		if next := pauseOf(); next != firstResumePause {
			t.Fatalf("pause after one that was ended = %v, want %v", next, firstResumePause)
		}
	})
}
