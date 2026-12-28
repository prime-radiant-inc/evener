package evener_test

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The release workflow's publishing jobs run only on a push to main or on a
// Release Tag workflow_run on main. A pull request build reports them as
// "skipping", so CI green on a PR proves nothing about them, and a mistake
// there is discovered by a broken release. These tests pin only the shape
// whose absence CI structurally cannot see.

// A job that shells out to git or gh needs the repository on disk: git refuses
// to run outside a work tree ("fatal: not in a git directory", exit 128) and
// gh resolves the target repo from the origin remote. Dropping the checkout
// from the snapshot job broke exactly this way and nothing said so.
func TestBinariesWorkflowJobsRunningGitOrGhCheckOutTheRepo(t *testing.T) {
	workflow := readWorkflow(t, ".github/workflows/binaries.yml")

	for name, job := range workflow.Jobs {
		needsRepo := ""
		for _, step := range job.Steps {
			if cmd := firstRepoCommand(step.Run); cmd != "" {
				needsRepo = cmd
				break
			}
		}
		if needsRepo == "" {
			continue
		}
		if !jobChecksOutRepo(job) {
			t.Errorf("job %q runs %q but has no actions/checkout step; git exits 128 and gh cannot resolve the repo without one", name, needsRepo)
		}
	}
}

// The snapshot channel is the default install path (install.sh's "snapshot"
// version), and it is republished by this job alone. Because workflow_run tag
// releases also execute with github.ref == 'refs/heads/main', snapshot must
// additionally gate on prepare's snapshot mode so a tagged release never
// overwrites the snapshot channel.
func TestBinariesWorkflowSnapshotJobRefreshesTheChannel(t *testing.T) {
	workflow := readWorkflow(t, ".github/workflows/binaries.yml")

	job, ok := workflow.Jobs["snapshot"]
	if !ok {
		t.Fatal("binaries workflow is missing the snapshot job")
	}
	wantIf := "github.ref == 'refs/heads/main' && needs.prepare.outputs.mode == 'snapshot'"
	if job.If != wantIf {
		t.Errorf("snapshot job condition = %q, want %q", job.If, wantIf)
	}
	if !workflowNeeds(job.Needs, "prepare") || !workflowNeeds(job.Needs, "sign-macos") {
		t.Errorf("snapshot job needs = %#v, want prepare and sign-macos (it publishes signed snapshot artifacts)", job.Needs)
	}
	if job.Permissions["contents"] != "write" {
		t.Errorf("snapshot contents permission = %q, want write", job.Permissions["contents"])
	}
	if !jobChecksOutRepo(job) {
		t.Error("snapshot job has no actions/checkout step")
	}
	if !workflowUsesPrefix(job.Steps, "actions/download-artifact@") {
		t.Error("snapshot job does not download the signed artifact")
	}
	if !workflowRuns(job.Steps, `gh release upload "snapshot"`) {
		t.Error("snapshot job does not upload assets to the snapshot release")
	}
	if workflowRuns(job.Steps, "refs/tags/snapshot") || workflowRuns(job.Steps, "git tag -f") {
		t.Error("snapshot job must not create or move a git tag; the channel resolves through the release's version.txt asset")
	}
	if !workflowRuns(job.Steps, `git fetch --depth=1 --no-tags origin "refs/heads/main"`) {
		t.Error("snapshot job must fetch refs/heads/main explicitly so a tag named main cannot shadow the branch")
	}
	if !workflowRuns(job.Steps, `echo "$GITHUB_SHA" > dist/version.txt`) {
		t.Error("snapshot job does not stamp the built commit into version.txt")
	}
	if !workflowRuns(job.Steps, "dist/version.txt --clobber") {
		t.Error("snapshot job does not upload version.txt with the release assets")
	}
}

func TestBinariesWorkflowSignsDarwinBeforePublishing(t *testing.T) {
	workflow := readWorkflow(t, ".github/workflows/binaries.yml")

	if !reflect.DeepEqual(workflow.On.Push.Branches, []string{"main"}) || len(workflow.On.Push.Tags) != 0 {
		t.Errorf("binaries push trigger = %+v, want branches [\"main\"] and no direct tag push trigger", workflow.On.Push)
	}
	if !reflect.DeepEqual(workflow.On.WorkflowRun.Workflows, []string{releaseTagWorkflowName}) || !reflect.DeepEqual(workflow.On.WorkflowRun.Types, []string{"completed"}) {
		t.Errorf("binaries workflow_run trigger = %+v, want workflows [%q] types [\"completed\"]", workflow.On.WorkflowRun, releaseTagWorkflowName)
	}
	if _, ok := workflow.On.WorkflowDispatch.Inputs["release_tag"]; !ok {
		t.Error("binaries workflow_dispatch is missing release_tag input for commits predating release-tag.yml")
	}

	prepare, ok := workflow.Jobs["prepare"]
	if !ok {
		t.Fatal("binaries workflow is missing the prepare job")
	}
	if !workflowRuns(prepare.Steps, verifyCommitOnMain+" --tag") {
		t.Error("prepare job does not verify release tags against origin/main")
	}
	if !workflowRuns(prepare.Steps, verifyCommitOnMain+" --resolve-tag") {
		t.Error("prepare job does not resolve and verify manual release_tag dispatches against origin/main")
	}
	if !workflowStepHasEnv(prepare.Steps, "WORKFLOW_RUN_TITLE", "${{ github.event.workflow_run.display_title }}") {
		t.Error("prepare job does not fall back to workflow_run.display_title when head_branch is null")
	}
	if workflowRuns(prepare.Steps, "checkout_ref=$GITHUB_REF") {
		t.Error("prepare job sets checkout_ref=$GITHUB_REF, which makes actions/checkout fetch the live branch tip instead of pinning GITHUB_SHA")
	}

	build, ok := workflow.Jobs["build"]
	if !ok {
		t.Fatal("binaries workflow is missing the build job")
	}
	if !workflowNeeds(build.Needs, "prepare") {
		t.Errorf("build needs = %#v, want prepare", build.Needs)
	}
	if !workflowRuns(build.Steps, `test "$actual" = "$EXPECTED_SHA"`) {
		t.Error("build job does not verify checked-out HEAD against prepare's verified commit SHA")
	}

	job, ok := workflow.Jobs["sign-macos"]
	if !ok {
		t.Fatal("binaries workflow is missing the sign-macos job")
	}
	wantSignIf := "github.ref == 'refs/heads/main' && (needs.prepare.outputs.mode == 'snapshot' || needs.prepare.outputs.mode == 'release')"
	if job.If != wantSignIf {
		t.Errorf("sign-macos condition = %q, want %q", job.If, wantSignIf)
	}
	if job.RunsOn != "xcode-27" {
		t.Errorf("sign-macos runner = %q, want xcode-27", job.RunsOn)
	}
	if !workflowNeeds(job.Needs, "prepare") || !workflowNeeds(job.Needs, "build") {
		t.Errorf("sign-macos needs = %#v, want prepare and build", job.Needs)
	}
	if !workflowUsesPrefix(job.Steps, "actions/download-artifact@") {
		t.Error("sign-macos does not download unsigned artifacts")
	}
	if !workflowUsesPrefix(job.Steps, "actions/upload-artifact@") {
		t.Error("sign-macos does not upload signed artifacts")
	}
	if !workflowRuns(job.Steps, "codesign --force") {
		t.Error("sign-macos does not sign the Darwin binaries")
	}
	if !workflowRuns(job.Steps, `grep -F -- "$MACOS_DEVELOPER_ID_APPLICATION"`) {
		t.Error("sign-macos does not validate the configured Developer ID identity")
	}
	if workflowRuns(job.Steps, `MACOS_DEVELOPER_ID_APPLICATION ($APPLE_TEAM_ID)`) {
		t.Error("sign-macos validates the identity with a duplicated team suffix")
	}
	if !workflowRuns(job.Steps, "xcrun notarytool submit") {
		t.Error("sign-macos does not submit the Darwin payload for notarization")
	}
	if !workflowRuns(job.Steps, "shasum -a 256 evener_*.tar.gz") {
		t.Error("sign-macos does not regenerate checksums after repacking")
	}

	releaseJob, ok := workflow.Jobs["release"]
	if !ok {
		t.Fatal("binaries workflow is missing the release job")
	}
	wantReleaseIf := "github.ref == 'refs/heads/main' && needs.prepare.outputs.mode == 'release'"
	if releaseJob.If != wantReleaseIf {
		t.Errorf("release job condition = %q, want %q", releaseJob.If, wantReleaseIf)
	}
	if !workflowNeeds(releaseJob.Needs, "prepare") || !workflowNeeds(releaseJob.Needs, "sign-macos") {
		t.Errorf("release job needs = %#v, want prepare and sign-macos", releaseJob.Needs)
	}
	if workflowRuns(releaseJob.Steps, "GITHUB_REF_NAME") {
		t.Error("release job uses GITHUB_REF_NAME, which is 'main' under workflow_run rather than the verified release tag")
	}
	if !workflowRuns(releaseJob.Steps, `gh release create "$RELEASE_TAG"`) || !workflowRuns(releaseJob.Steps, "--verify-tag") {
		t.Error("release job does not publish an existing verified tag with --verify-tag")
	}
}

type githubActionsWorkflow struct {
	Name        string                `yaml:"name"`
	RunName     string                `yaml:"run-name"`
	Permissions yaml.Node             `yaml:"permissions"`
	Env         map[string]string     `yaml:"env"`
	On          githubActionsTriggers `yaml:"on"`
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress string `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
	Jobs map[string]githubActionsJob `yaml:"jobs"`
}

type githubActionsTriggers struct {
	Push             githubActionsPushTrigger        `yaml:"push"`
	PullRequest      githubActionsPushTrigger        `yaml:"pull_request"`
	WorkflowRun      githubActionsWorkflowRunTrigger `yaml:"workflow_run"`
	WorkflowDispatch githubActionsDispatchTrigger    `yaml:"workflow_dispatch"`
}

type githubActionsDispatchTrigger struct {
	Inputs map[string]yaml.Node `yaml:"inputs"`
}

type githubActionsPushTrigger struct {
	Branches []string `yaml:"branches"`
	Tags     []string `yaml:"tags"`
	Paths    []string `yaml:"paths"`
}

type githubActionsWorkflowRunTrigger struct {
	Workflows []string `yaml:"workflows"`
	Types     []string `yaml:"types"`
}

type githubActionsJob struct {
	Name        string            `yaml:"name"`
	If          string            `yaml:"if"`
	Environment any               `yaml:"environment"`
	Env         map[string]string `yaml:"env"`
	Needs       any               `yaml:"needs"`
	Outputs     map[string]string `yaml:"outputs"`
	RunsOn      string            `yaml:"runs-on"`
	Permissions map[string]string `yaml:"permissions"`
	Strategy    struct {
		Matrix map[string]any `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []githubActionStep `yaml:"steps"`
}

type githubActionStep struct {
	Name            string            `yaml:"name"`
	ID              string            `yaml:"id"`
	Uses            string            `yaml:"uses"`
	If              string            `yaml:"if"`
	Env             map[string]string `yaml:"env"`
	Run             string            `yaml:"run"`
	With            map[string]any    `yaml:"with"`
	ContinueOnError bool              `yaml:"continue-on-error"`
}

type githubActionsAction struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Inputs      map[string]struct {
		Description string `yaml:"description"`
	} `yaml:"inputs"`
	Runs struct {
		Steps []githubActionStep `yaml:"steps"`
	} `yaml:"runs"`
}

func readWorkflow(t *testing.T, path string) githubActionsWorkflow {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var workflow githubActionsWorkflow
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	if len(workflow.Jobs) == 0 {
		t.Fatalf("%s declares no jobs", path)
	}
	return workflow
}

func readAction(t *testing.T, path string) githubActionsAction {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var action githubActionsAction
	if err := yaml.Unmarshal(data, &action); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return action
}

func readActionSteps(t *testing.T, path string) []githubActionStep {
	t.Helper()
	action := readAction(t, path)
	if len(action.Runs.Steps) == 0 {
		t.Fatalf("%s has no steps", path)
	}
	return action.Runs.Steps
}

// stepWithString returns a step's `with` scalar as text, or "" when unset.
func stepWithString(step githubActionStep, key string) string {
	value, ok := step.With[key]
	if !ok || value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return fmt.Sprint(value)
}

// firstRepoCommand returns the first git or gh invocation in a run script, or
// "" when it has none. Matching is per word so "gh release" is a hit and
// "github.ref" or "straight" are not.
func firstRepoCommand(run string) string {
	for line := range strings.Lines(run) {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		for field := range strings.FieldsSeq(trimmed) {
			if field == "git" || field == "gh" {
				return trimmed
			}
		}
	}
	return ""
}

func jobChecksOutRepo(job githubActionsJob) bool {
	return workflowUsesPrefix(job.Steps, "actions/checkout@")
}

func workflowNeeds(needs any, want string) bool {
	switch values := needs.(type) {
	case string:
		return values == want
	case []any:
		for _, value := range values {
			if value == want {
				return true
			}
		}
	}
	return false
}

func workflowUsesPrefix(steps []githubActionStep, prefix string) bool {
	for _, step := range steps {
		if strings.HasPrefix(step.Uses, prefix) {
			return true
		}
	}
	return false
}

func workflowRuns(steps []githubActionStep, want string) bool {
	for _, step := range steps {
		if strings.Contains(step.Run, want) {
			return true
		}
	}
	return false
}

func workflowStepHasEnv(steps []githubActionStep, key, want string) bool {
	for _, step := range steps {
		if step.Env[key] == want {
			return true
		}
	}
	return false
}
