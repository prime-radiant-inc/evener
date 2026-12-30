package hubcore

import "testing"

// Only a change of a session's unfinished input is progress. That a daemon
// started again is none: it may crash on the same message as the last one.
func TestCrashRestartsStartAfreshOnlyWithProgress(t *testing.T) {
	const id = "session"
	locks := NewResumeLocks()
	untilStopped := func(input ...string) (restarts int) {
		t.Helper()
		for {
			died, ok := locks.NextCrashRestart(id, input)
			if !ok {
				return restarts
			}
			if died != (restarts > 0) {
				t.Fatalf("restart %d: died = %v", restarts+1, died)
			}
			// Tries that fail, or wait after the daemon's death, start none.
			for range 2 * maxCrashRestarts {
				if died, ok := locks.NextCrashRestart(id, input); died || !ok {
					t.Fatalf("restart %d: a failed try counted: died = %v, ok = %v", restarts+1, died, ok)
				}
			}
			restarts++
			locks.NoteSessionResumed(id, false)
			locks.NoteCrashRestarted(id)
		}
	}
	if got := untilStopped("m1", "m2"); got != maxCrashRestarts {
		t.Fatalf("%d restarts, want %d", got, maxCrashRestarts)
	}
	for _, step := range []struct {
		name  string
		input []string
		want  int
	}{
		{"nothing changed", []string{"m1", "m2"}, 0},
		{"a message finished", []string{"m2"}, maxCrashRestarts},
		{"a message arrived", []string{"m2", "m3"}, maxCrashRestarts},
	} {
		if got := untilStopped(step.input...); got != step.want {
			t.Errorf("%s: %d restarts, want %d", step.name, got, step.want)
		}
	}
	locks.NoteSessionResumed(id, true)
	if got := untilStopped("m2", "m3"); got != maxCrashRestarts {
		t.Errorf("after a person's resume: %d restarts, want %d", got, maxCrashRestarts)
	}
}

// One caller restarts a session at a time, and none of its crashes is lost.
func TestACrashDuringARestartIsLeftToTheCallerAtWork(t *testing.T) {
	const id = "session"
	locks := NewResumeLocks()
	if !locks.BeginCrashRestart(id) || locks.BeginCrashRestart(id) {
		t.Fatal("want the first caller alone to restart the session")
	}
	if !locks.EndCrashRestart(id) {
		t.Fatal("the second crash was lost")
	}
	if locks.EndCrashRestart(id) || !locks.BeginCrashRestart(id) {
		t.Fatal("the session was not free again after both crashes")
	}
}
