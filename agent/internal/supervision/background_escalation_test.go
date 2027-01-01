package supervision

import "testing"

func TestBackgroundEscalationAnnouncesAfterAFullParkAndGivesUpAfterTwoTurns(t *testing.T) {
	t.Parallel()
	var e BackgroundEscalation
	jobs := []string{"job_a", "job_b"}
	if action, key := e.Observe(jobs, jobs, true, false, false); action != BackgroundWait || key != "" {
		t.Fatalf("first sighting = (%v, %q), want wait without a set key", action, key)
	}
	action, key := e.Observe(jobs, jobs, true, false, false)
	if action != BackgroundAnnounce || key != "job_a,job_b" {
		t.Fatalf("after full park = (%v, %q), want first announcement keyed by the sorted set", action, key)
	}
	e.RecordAnnouncement(key)
	action, key = e.Observe(jobs, jobs, true, false, false)
	if action != BackgroundFinalWarning || key != "job_a,job_b" {
		t.Fatalf("after first announcement = (%v, %q), want final warning for the same set", action, key)
	}
	e.RecordAnnouncement(key)
	if action, _ := e.Observe(jobs, jobs, true, false, false); action != BackgroundGiveUp {
		t.Fatalf("after final warning = %v, want give up", action)
	}
	if action, _ := e.Observe(jobs, jobs, true, false, false); action != BackgroundGiveUp {
		t.Fatalf("repeated after give up = %v, want give up", action)
	}
}

func TestBackgroundEscalationWakeCutsOnlyTheParkShort(t *testing.T) {
	t.Parallel()
	var e BackgroundEscalation
	jobs := []string{"job_a"}
	if action, _ := e.Observe(jobs, jobs, true, false, false); action != BackgroundWait {
		t.Fatalf("first sighting = %v, want wait", action)
	}
	e.Wake()
	if action, _ := e.Observe(jobs, jobs, true, false, false); action != BackgroundWait {
		t.Fatalf("after wake-cut park = %v, want wait for another full park", action)
	}
	action, key := e.Observe(jobs, jobs, true, false, false)
	if action != BackgroundAnnounce || key != "job_a" {
		t.Fatalf("after full park = (%v, %q), want first announcement", action, key)
	}
	e.RecordAnnouncement(key)
	e.Wake()
	action, key = e.Observe(jobs, jobs, true, false, false)
	if action != BackgroundFinalWarning || key != "job_a" {
		t.Fatalf("after wake following an announcement = (%v, %q), want final warning", action, key)
	}
}

func TestBackgroundEscalationKeepsCountsForEachJobSet(t *testing.T) {
	t.Parallel()
	var e BackgroundEscalation
	setA := []string{"job_a"}
	setB := []string{"job_b"}
	if action, _ := e.Observe(setA, setA, true, false, false); action != BackgroundWait {
		t.Fatalf("first sighting of A = %v, want wait", action)
	}
	if action, _ := e.Observe(setA, setA, false, false, false); action != BackgroundWait {
		t.Fatalf("A beside other work = %v, want wait", action)
	}
	if action, _ := e.Observe(setA, setA, true, false, false); action != BackgroundWait {
		t.Fatalf("A sole again = %v, want wait for a full park", action)
	}
	action, key := e.Observe(setA, setA, true, false, false)
	if action != BackgroundAnnounce || key != "job_a" {
		t.Fatalf("A after full park = (%v, %q), want first announcement", action, key)
	}
	e.RecordAnnouncement(key)
	if action, _ := e.Observe(setA, setA, false, false, false); action != BackgroundWait {
		t.Fatalf("A beside other work after an announcement = %v, want wait", action)
	}
	if action, _ := e.Observe(setB, setB, true, false, false); action != BackgroundWait {
		t.Fatalf("first sighting of B = %v, want wait", action)
	}
	if action, key := e.Observe(setB, setB, true, false, false); action != BackgroundAnnounce || key != "job_b" {
		t.Fatalf("B after full park = (%v, %q), want its own first announcement", action, key)
	}
	e.RecordAnnouncement("job_b")
	if action, key := e.Observe(setA, setA, true, false, false); action != BackgroundFinalWarning || key != "job_a" {
		t.Fatalf("A after B = (%v, %q), want A's final warning", action, key)
	}
}

func TestBackgroundEscalationResetsOnWatchEndAndWatchLoss(t *testing.T) {
	t.Parallel()
	announceFirst := func(t *testing.T, e *BackgroundEscalation, jobs []string) {
		t.Helper()
		if action, _ := e.Observe(jobs, jobs, true, false, false); action != BackgroundWait {
			t.Fatalf("arming %v = %v, want wait", jobs, action)
		}
		action, key := e.Observe(jobs, jobs, true, false, false)
		if action != BackgroundAnnounce {
			t.Fatalf("first announcement for %v = %v, want announce", jobs, action)
		}
		e.RecordAnnouncement(key)
	}
	t.Run("cleared watch resets the suppressed set", func(t *testing.T) {
		var e BackgroundEscalation
		jobs := []string{"job_a"}
		announceFirst(t, &e, jobs)
		e.Observe(nil, jobs, false, true, false)
		e.Observe(nil, jobs, false, false, true)
		if action, _ := e.Observe(jobs, jobs, true, false, false); action != BackgroundWait {
			t.Fatalf("after cleared watch = %v, want re-arm", action)
		}
		if action, key := e.Observe(jobs, jobs, true, false, false); action != BackgroundAnnounce || key != "job_a" {
			t.Fatalf("fresh episode after cleared watch = (%v, %q), want first announcement", action, key)
		}
	})
	t.Run("cleared watch without suppression resets the current set", func(t *testing.T) {
		var e BackgroundEscalation
		jobs := []string{"job_a"}
		announceFirst(t, &e, jobs)
		e.Observe(nil, jobs, false, false, true)
		if action, _ := e.Observe(jobs, jobs, true, false, false); action != BackgroundWait {
			t.Fatalf("after cleared watch = %v, want re-arm", action)
		}
		if action, key := e.Observe(jobs, jobs, true, false, false); action != BackgroundAnnounce || key != "job_a" {
			t.Fatalf("fresh episode after cleared watch = (%v, %q), want first announcement", action, key)
		}
	})
	t.Run("watch loss resets the suppressed set without a watch end", func(t *testing.T) {
		var e BackgroundEscalation
		jobs := []string{"job_a"}
		announceFirst(t, &e, jobs)
		e.Observe(nil, jobs, false, true, false)
		e.Observe(nil, jobs, false, false, false)
		if action, _ := e.Observe(jobs, jobs, true, false, false); action != BackgroundWait {
			t.Fatalf("after watch loss = %v, want re-arm", action)
		}
		if action, key := e.Observe(jobs, jobs, true, false, false); action != BackgroundAnnounce || key != "job_a" {
			t.Fatalf("fresh episode after watch loss = (%v, %q), want first announcement", action, key)
		}
	})
	t.Run("cleared watch resets the suppressed set not the current set", func(t *testing.T) {
		var e BackgroundEscalation
		setA := []string{"job_a"}
		setB := []string{"job_b"}
		announceFirst(t, &e, setA)
		announceFirst(t, &e, setB)
		e.Observe(nil, setA, false, true, false)
		e.Observe(nil, setB, false, false, true)
		if action, _ := e.Observe(setA, setA, true, false, false); action != BackgroundWait {
			t.Fatalf("A after its watch was cleared = %v, want re-arm", action)
		}
		if action, key := e.Observe(setA, setA, true, false, false); action != BackgroundAnnounce || key != "job_a" {
			t.Fatalf("A fresh episode = (%v, %q), want first announcement", action, key)
		}
		if action, key := e.Observe(setB, setB, true, false, false); action != BackgroundFinalWarning || key != "job_b" {
			t.Fatalf("B after A's watch end = (%v, %q), want B's final warning kept", action, key)
		}
	})
}

func TestBackgroundEscalationRollbackKeepsFirstAnnouncement(t *testing.T) {
	t.Parallel()
	var e BackgroundEscalation
	jobs := []string{"job_a"}
	if action, _ := e.Observe(jobs, jobs, true, false, false); action != BackgroundWait {
		t.Fatalf("first sighting = %v, want wait", action)
	}
	action, key := e.Observe(jobs, jobs, true, false, false)
	if action != BackgroundAnnounce || key != "job_a" {
		t.Fatalf("after full park = (%v, %q), want first announcement", action, key)
	}
	e.RecordAnnouncement(key)
	e.RollbackAnnouncement(key)
	if action, key := e.Observe(jobs, jobs, true, false, false); action != BackgroundAnnounce || key != "job_a" {
		t.Fatalf("after admission rollback = (%v, %q), want first announcement again", action, key)
	}
	e.RecordAnnouncement(key)
	if action, key := e.Observe(jobs, jobs, true, false, false); action != BackgroundFinalWarning || key != "job_a" {
		t.Fatalf("after recorded announcement = (%v, %q), want final warning", action, key)
	}
}
