package evener_test

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestFlight uploads are expensive and land in a real Apple distribution
// channel, so they ship only from numeric version tags on main (arriving via
// Release Tag workflow_run so the workflow executes from main rather than the
// tag commit) or an explicit manual dispatch from main. A pull request reports
// this workflow as "skipping", so CI green on a PR proves nothing about these
// conditions, and no mutable ref — the `snapshot` channel binaries.yml
// refreshes on every green main build — may be mistaken for a release. These
// tests pin the trigger shape and the exact job guards, which the rest of CI
// structurally cannot see.

const (
	iosWorkflowPath = ".github/workflows/ios-testflight.yml"

	iosVerifyReleaseGuard = "(github.event_name == 'workflow_run' && github.event.workflow_run.event == 'push' && github.event.workflow_run.conclusion == 'success' && github.event.workflow_run.head_repository.full_name == github.repository && github.ref == 'refs/heads/main') || (github.event_name == 'workflow_dispatch' && inputs.recovery_run_id == '' && github.ref == 'refs/heads/main')"

	iosArchiveGuard = "github.ref == 'refs/heads/main' && needs.verify-release.outputs.should_archive == 'true' && ((github.event_name == 'workflow_run' && github.event.workflow_run.event == 'push' && github.event.workflow_run.conclusion == 'success' && github.event.workflow_run.head_repository.full_name == github.repository) || (github.event_name == 'workflow_dispatch' && inputs.recovery_run_id == ''))"

	iosVerifyUploadGuard = "github.event_name == 'workflow_dispatch' && inputs.recovery_run_id != '' && github.ref == 'refs/heads/main'"
)

func TestIOSWorkflowTriggersOnlyViaMainReleaseTagOrDispatch(t *testing.T) {
	workflow := readWorkflow(t, iosWorkflowPath)

	push := workflow.On.Push
	if len(push.Tags) != 0 {
		t.Errorf("ios-testflight push tags = %#v, want none (tag pushes must go through %s + workflow_run on main)", push.Tags, releaseTagWorkflowPath)
	}
	if len(push.Branches) != 0 {
		t.Errorf("ios-testflight push branches = %#v, want none (branch pushes must not build)", push.Branches)
	}
	if len(push.Paths) != 0 {
		t.Errorf("ios-testflight push paths = %#v, want none", push.Paths)
	}
	if !reflect.DeepEqual(workflow.On.WorkflowRun.Workflows, []string{releaseTagWorkflowName}) || !reflect.DeepEqual(workflow.On.WorkflowRun.Types, []string{"completed"}) {
		t.Errorf("ios-testflight workflow_run = %+v, want workflows [%q] types [\"completed\"]", workflow.On.WorkflowRun, releaseTagWorkflowName)
	}
	if _, ok := workflow.On.WorkflowDispatch.Inputs["release_tag"]; !ok {
		t.Error("ios-testflight workflow_dispatch is missing release_tag input for commits predating release-tag.yml")
	}
	verifyJob, ok := workflow.Jobs["verify-release"]
	if !ok {
		t.Fatal("ios-testflight workflow is missing the verify-release job")
	}
	if !workflowRuns(verifyJob.Steps, `^v[0-9]`) {
		t.Error("verify-release does not filter workflow_run tags to v[0-9]*")
	}
	if !workflowRuns(verifyJob.Steps, verifyCommitOnMain+" --resolve-tag") {
		t.Error("verify-release does not resolve and verify manual release_tag dispatches against origin/main")
	}
	if !workflowStepHasEnv(verifyJob.Steps, "WORKFLOW_RUN_TITLE", "${{ github.event.workflow_run.display_title }}") {
		t.Error("verify-release does not fall back to workflow_run.display_title when head_branch is null")
	}
}

func TestIOSWorkflowJobGuards(t *testing.T) {
	workflow := readWorkflow(t, iosWorkflowPath)

	for _, want := range []struct {
		job  string
		cond string
	}{
		{"verify-release", iosVerifyReleaseGuard},
		{"archive-and-upload", iosArchiveGuard},
		{"verify-upload", iosVerifyUploadGuard},
	} {
		job, ok := workflow.Jobs[want.job]
		if !ok {
			t.Fatalf("ios-testflight workflow is missing the %s job", want.job)
		}
		if job.If != want.cond {
			t.Errorf("%s condition = %q, want %q", want.job, job.If, want.cond)
		}
	}

	archive := workflow.Jobs["archive-and-upload"]
	if !workflowNeeds(archive.Needs, "verify-release") {
		t.Errorf("archive-and-upload needs = %#v, want verify-release", archive.Needs)
	}
	if workflowRuns(archive.Steps, "GITHUB_REF_NAME") {
		t.Error("archive-and-upload reads GITHUB_REF_NAME, which is 'main' under workflow_run rather than the release tag")
	}
	verifyIdx, targetCheckoutIdx := -1, -1
	for i, step := range archive.Steps {
		if verifyIdx < 0 && strings.Contains(step.Run, verifyCommitOnMain) {
			verifyIdx = i
		}
		if strings.HasPrefix(step.Uses, "actions/checkout@") && step.With["ref"] != nil {
			targetCheckoutIdx = i
		}
	}
	if verifyIdx < 0 || targetCheckoutIdx < 0 || verifyIdx >= targetCheckoutIdx {
		t.Errorf("archive-and-upload must run main's %s (step %d) before checking out checkout_sha (step %d) so commits predating %s can archive", verifyCommitOnMain, verifyIdx, targetCheckoutIdx, releaseTagWorkflowPath)
	}
}

func TestIOSWorkflowRecoveryHandlesTagRuns(t *testing.T) {
	workflow := readWorkflow(t, iosWorkflowPath)

	job, ok := workflow.Jobs["verify-upload"]
	if !ok {
		t.Fatal("ios-testflight workflow is missing the verify-upload job")
	}
	if !workflowRuns(job.Steps, `run["event"] == "workflow_run"`) {
		t.Error("verify-upload cannot recover a workflow_run release-tag build, which is the primary upload lane")
	}
	if !workflowRuns(job.Steps, `run["event"] == "push"`) || !workflowRuns(job.Steps, "head_branch.match?") {
		t.Error("verify-upload no longer validates historical v[0-9]* tag-push runs properly")
	}
}

// A scheduled workflow never runs on the PR that changes it. Read all event
// keys, including bare triggers such as workflow_dispatch with a null value.
func TestIOSBoardRunsOnlyNightly(t *testing.T) {
	data, err := os.ReadFile(".github/workflows/ios-board-nightly.yml")
	if err != nil {
		t.Fatal(err)
	}
	var nightly struct {
		On map[string][]map[string]string `yaml:"on"`
	}
	if err := yaml.Unmarshal(data, &nightly); err != nil {
		t.Fatal(err)
	}
	want := map[string][]map[string]string{"schedule": {{"cron": "23 10 * * *"}}}
	if !reflect.DeepEqual(nightly.On, want) {
		t.Errorf("Board triggers = %v, want %v", nightly.On, want)
	}
	// Reads the file rather than its steps: a selector can sit in a matrix.
	checkSelectors := func(path string, want ...string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for arg := range strings.FieldsSeq(string(data)) {
			if strings.HasPrefix(arg, "-only-testing") || strings.HasPrefix(arg, "-skip-testing") {
				got = append(got, arg)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: simulator selectors = %v, want %v", path, got, want)
		}
	}
	checkSelectors(".github/workflows/ios-board-nightly.yml", "-only-testing:EvenerUITests/BoardTests")
	checkSelectors(iosSwiftWorkflowPath, "-only-testing:EvenerShareTests",
		"-only-testing:EvenerUITests/ShellTests/testOpeningASessionAndSendingALine",
		"-only-testing:EvenerViewTests")
}
