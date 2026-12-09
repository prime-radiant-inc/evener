package hubcore

import "testing"

// The commit hook owns one discipline: the callback is read while the host
// still holds the lock that guards registration, released, then fired. These
// tests pin that ordering directly; the stores and controllers embedding the
// hook rely on it rather than re-deriving it.

func TestCommitHookEmitsRegisteredCallback(t *testing.T) {
	t.Parallel()
	var hook CommitHook[int]
	got := make(chan int, 1)
	hook.OnCommitted(func(v int) { got <- v })

	hook.EmitCommitted(7)

	select {
	case v := <-got:
		if v != 7 {
			t.Errorf("callback received %d, want 7", v)
		}
	default:
		t.Fatal("registered callback was not fired")
	}
}

func TestCommitHookEmitWithoutRegistrationIsANoop(t *testing.T) {
	t.Parallel()
	var hook CommitHook[int]
	hook.EmitCommitted(1) // must not panic on the nil callback
}

func TestCommitHookFireOutsideReleasesThenFires(t *testing.T) {
	t.Parallel()
	var hook CommitHook[int]
	released := false
	hook.OnCommitted(func(v int) {
		if !released {
			t.Error("callback ran before release")
		}
	})

	hook.FireOutside(true, func() { released = true }, 3)
	if !released {
		t.Error("release did not run")
	}
}

func TestCommitHookFireOutsideReadsCallbackBeforeRelease(t *testing.T) {
	t.Parallel()
	var hook CommitHook[int]
	first, second := false, false
	hook.OnCommitted(func(int) { first = true })
	// release swaps in a second registration; the fire must use the callback
	// read before release ran, not the new one.
	hook.FireOutside(true, func() { hook.OnCommitted(func(int) { second = true }) }, 1)

	if !first {
		t.Error("callback registered before release did not fire")
	}
	if second {
		t.Error("callback registered during release fired")
	}
}

func TestCommitHookFireOutsideSkipsWhenKeepFalse(t *testing.T) {
	t.Parallel()
	var hook CommitHook[int]
	fired, released := false, false
	hook.OnCommitted(func(int) { fired = true })

	hook.FireOutside(false, func() { released = true }, 1)

	if !released {
		t.Error("keep=false skipped release")
	}
	if fired {
		t.Error("keep=false fired the callback")
	}
}

func TestOnChangeHookFireReportsAndFires(t *testing.T) {
	t.Parallel()
	var hook onChangeHook
	if hook.Fire() {
		t.Error("Fire without registration reported true")
	}
	fired := false
	hook.Set(func() { fired = true })

	if !hook.Fire() {
		t.Error("Fire with registration reported false")
	}
	if !fired {
		t.Error("Fire with registration did not run the callback")
	}
}

func TestOnChangeHookFireOutsideReleasesThenFires(t *testing.T) {
	t.Parallel()
	var hook onChangeHook
	released := false
	hook.Set(func() {
		if !released {
			t.Error("callback ran before release")
		}
	})

	if !hook.FireOutside(true, func() { released = true }) {
		t.Error("FireOutside with registration reported false")
	}
	if !released {
		t.Error("release did not run")
	}
}

func TestOnChangeHookFireOutsideSkipsWhenKeepFalse(t *testing.T) {
	t.Parallel()
	var hook onChangeHook
	fired, released := false, false
	hook.Set(func() { fired = true })

	if hook.FireOutside(false, func() { released = true }) {
		t.Error("FireOutside with keep=false reported true")
	}
	if !released {
		t.Error("keep=false skipped release")
	}
	if fired {
		t.Error("keep=false fired the callback")
	}
}
