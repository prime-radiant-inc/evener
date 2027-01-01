package supervision

import "testing"

func TestJobStatusPollsRepeatsWithoutNews(t *testing.T) {
	t.Parallel()
	var polls JobStatusPolls
	if polls.RepeatsWithoutNews("job-1", "running/working") {
		t.Fatal("first report for a target counted as a repeat")
	}
	if !polls.RepeatsWithoutNews("job-1", "running/working") {
		t.Fatal("same state reported twice did not count as a repeat")
	}
	if polls.RepeatsWithoutNews("job-1", "running/stalled") {
		t.Fatal("changed state counted as a repeat")
	}
	if !polls.RepeatsWithoutNews("job-1", "running/stalled") {
		t.Fatal("repeated changed state did not count as a repeat")
	}
	if polls.RepeatsWithoutNews("job-2", "running/working") {
		t.Fatal("first report for a second target counted as a repeat")
	}
	polls.Forget("job-1")
	if polls.RepeatsWithoutNews("job-1", "running/stalled") {
		t.Fatal("report after Forget counted as a repeat")
	}
	if !polls.RepeatsWithoutNews("job-2", "running/working") {
		t.Fatal("forgetting one target dropped another target's remembered state")
	}
}

func TestJobStatusPollsForgetDelegatesLeavesJobsRemembered(t *testing.T) {
	t.Parallel()
	var polls JobStatusPolls
	for _, target := range []string{"dlg_one", "dlg_two", "job-three", "not_dlg_four"} {
		if polls.RepeatsWithoutNews(target, "running/working") {
			t.Fatalf("first report for %q counted as a repeat", target)
		}
	}
	polls.ForgetDelegates()
	for _, target := range []string{"dlg_one", "dlg_two"} {
		if polls.RepeatsWithoutNews(target, "running/working") {
			t.Fatalf("delegate %q stayed remembered after ForgetDelegates", target)
		}
	}
	for _, target := range []string{"job-three", "not_dlg_four"} {
		if !polls.RepeatsWithoutNews(target, "running/working") {
			t.Fatalf("non-delegate target %q was forgotten by ForgetDelegates", target)
		}
	}
}

func TestJobStatusPollsForgetAllClearsEveryTarget(t *testing.T) {
	t.Parallel()
	var polls JobStatusPolls
	polls.ForgetAll()
	for _, target := range []string{"dlg_one", "job-two"} {
		polls.RepeatsWithoutNews(target, "running/working")
	}
	polls.ForgetAll()
	for _, target := range []string{"dlg_one", "job-two"} {
		if polls.RepeatsWithoutNews(target, "running/working") {
			t.Fatalf("target %q stayed remembered after ForgetAll", target)
		}
	}
}
