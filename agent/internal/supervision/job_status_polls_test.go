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
	if polls.RepeatsWithoutNews("job-1", "") {
		t.Fatal("empty state counted as a repeat")
	}
	if polls.RepeatsWithoutNews("job-1", "") {
		t.Fatal("empty state did not drop the target's remembered state")
	}
	if polls.RepeatsWithoutNews("job-1", "running/stalled") {
		t.Fatal("report after an empty state counted as a repeat")
	}
	if !polls.RepeatsWithoutNews("job-2", "running/working") {
		t.Fatal("resetting one target dropped another target's remembered state")
	}
	polls.Forget("job-1")
	if polls.RepeatsWithoutNews("job-1", "running/stalled") {
		t.Fatal("report after Forget counted as a repeat")
	}
	if !polls.RepeatsWithoutNews("job-2", "running/working") {
		t.Fatal("forgetting one target dropped another target's remembered state")
	}
}

func TestJobStatusPollState(t *testing.T) {
	t.Parallel()
	running := int64(0)
	if got := JobStatusPollState("running", "working", &running); got != "running/working" {
		t.Fatalf("running shell job poll state = %q, want %q", got, "running/working")
	}
	if got := JobStatusPollState("running", "working", nil); got != "" {
		t.Fatalf("stopped shell job poll state = %q, want empty", got)
	}
}

func TestDelegateStatusPollState(t *testing.T) {
	t.Parallel()
	running := int64(0)
	if got := DelegateStatusPollState("running", "tool_running", false, 1, &running); got != "running/tool_running/false/1" {
		t.Fatalf("running delegate poll state = %q, want %q", got, "running/tool_running/false/1")
	}
	if got := DelegateStatusPollState("running", "tool_running", true, 12, &running); got != "running/tool_running/true/12" {
		t.Fatalf("needs-attention delegate poll state = %q, want %q", got, "running/tool_running/true/12")
	}
	if got := DelegateStatusPollState("idle", "idle", false, 1, nil); got != "" {
		t.Fatalf("stopped delegate poll state = %q, want empty", got)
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
