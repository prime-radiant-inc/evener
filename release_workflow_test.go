package evener_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The release workflow's publishing jobs run only on a push to main or on a
// version tag. A pull request build reports them as "skipping", so CI green on
// a PR proves nothing about them, and a mistake there is discovered by a
// broken release. These two tests are the whole successor to the deleted
// workflow_test.go: they pin only the shape whose absence CI structurally
// cannot see.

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
// version), and it is republished by this job alone.
func TestBinariesWorkflowSnapshotJobRefreshesTheChannel(t *testing.T) {
	workflow := readWorkflow(t, ".github/workflows/binaries.yml")

	job, ok := workflow.Jobs["snapshot"]
	if !ok {
		t.Fatal("binaries workflow is missing the snapshot job")
	}
	if job.If != "github.ref == 'refs/heads/main'" {
		t.Errorf("snapshot job condition = %q, want the exact main-branch guard", job.If)
	}
	if !workflowNeeds(job.Needs, "sign-macos") {
		t.Errorf("snapshot job needs = %#v, want sign-macos (it publishes signed artifacts)", job.Needs)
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
	if !workflowRuns(job.Steps, `echo "$GITHUB_SHA" > dist/version.txt`) {
		t.Error("snapshot job does not stamp the built commit into version.txt")
	}
	if !workflowRuns(job.Steps, "dist/version.txt --clobber") {
		t.Error("snapshot job does not upload version.txt with the release assets")
	}
}

func TestBinariesWorkflowSignsDarwinBeforePublishing(t *testing.T) {
	workflow := readWorkflow(t, ".github/workflows/binaries.yml")

	job, ok := workflow.Jobs["sign-macos"]
	if !ok {
		t.Fatal("binaries workflow is missing the sign-macos job")
	}
	if job.RunsOn != "xcode-27" {
		t.Errorf("sign-macos runner = %q, want xcode-27", job.RunsOn)
	}
	if !workflowNeeds(job.Needs, "build") {
		t.Errorf("sign-macos needs = %#v, want build", job.Needs)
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
}

const tagRefGuard = "github.ref_type == 'tag'"

func TestBinariesWorkflowReleaseVerifiesTagOnMain(t *testing.T) {
	workflow := readWorkflow(t, ".github/workflows/binaries.yml")

	job, ok := workflow.Jobs["release"]
	if !ok {
		t.Fatal("binaries workflow is missing the release job")
	}
	if !workflowRuns(job.Steps, "git fetch --no-tags origin main") {
		t.Error("release does not fetch main to check the tag's ancestry")
	}
	if !workflowRuns(job.Steps, "git merge-base --is-ancestor") {
		t.Error("release does not check that the release tag is on main")
	}
	if !workflowRuns(job.Steps, "git fetch --no-tags --unshallow origin main") {
		t.Error("release does not deepen a shallow checkout before rejecting a tag")
	}
}

func TestBinariesWorkflowSignMacOSVerifiesTagOnMain(t *testing.T) {
	workflow := readWorkflow(t, ".github/workflows/binaries.yml")

	job, ok := workflow.Jobs["sign-macos"]
	if !ok {
		t.Fatal("binaries workflow is missing the sign-macos job")
	}
	if !workflowRuns(job.Steps, "git fetch --no-tags origin main") {
		t.Error("sign-macos does not fetch main to check the tag's ancestry")
	}
	if !workflowRuns(job.Steps, "git merge-base --is-ancestor") {
		t.Error("sign-macos does not check that the release tag is on main")
	}
	if !workflowRuns(job.Steps, "git fetch --no-tags --unshallow origin main") {
		t.Error("sign-macos does not deepen a shallow checkout before rejecting a tag")
	}
	if !workflowStepWithRunHasIf(job.Steps, "git merge-base --is-ancestor", tagRefGuard) {
		t.Error("sign-macos ancestry check is not limited to tag refs")
	}
}

func TestBinariesWorkflowTagAncestryCheckBehavior(t *testing.T) {
	workflow := readWorkflow(t, ".github/workflows/binaries.yml")
	fixture := newTagAncestryFixture(t)

	for _, jobName := range []string{"sign-macos", "release"} {
		script := workflowStepRunContaining(t, workflow, jobName, "git merge-base --is-ancestor")
		for _, tc := range []struct {
			name    string
			tag     string
			sha     string
			wantErr bool
		}{
			{name: "tag on main", tag: "v1.0.0", sha: fixture.mainSHA},
			{name: "older tag on main", tag: "v0.9.0", sha: fixture.olderSHA},
			{name: "tag off main", tag: "v9.9.9", sha: fixture.offMainSHA, wantErr: true},
		} {
			t.Run(jobName+"/"+tc.name, func(t *testing.T) {
				checkout := fixture.cloneAtTag(t, tc.tag)
				err := runWorkflowScript(t, checkout, script, map[string]string{
					"GITHUB_SHA":      tc.sha,
					"GITHUB_REF_NAME": tc.tag,
				})
				if tc.wantErr && err == nil {
					t.Fatalf("ancestry check accepted %s at %s", tc.tag, tc.sha)
				}
				if !tc.wantErr && err != nil {
					t.Fatalf("ancestry check rejected %s at %s: %v", tc.tag, tc.sha, err)
				}
			})
		}
	}
}

func TestBinariesWorkflowDispatchIsRestrictedToMain(t *testing.T) {
	workflow := readWorkflow(t, ".github/workflows/binaries.yml")

	validate, ok := workflow.Jobs["validate-dispatch"]
	if !ok {
		t.Fatal("binaries workflow is missing the validate-dispatch job")
	}
	if validate.If != "" {
		t.Errorf("validate-dispatch condition = %q, want it to run for every trigger so signing can require it", validate.If)
	}
	sign, ok := workflow.Jobs["sign-macos"]
	if !ok {
		t.Fatal("binaries workflow is missing the sign-macos job")
	}
	if sign.If != "" {
		t.Errorf("sign-macos condition = %q, want the dispatch ref policy enforced by validate-dispatch", sign.If)
	}
	if !workflowNeeds(sign.Needs, "validate-dispatch") {
		t.Errorf("sign-macos needs = %#v, want validate-dispatch", sign.Needs)
	}
}

func TestBinariesWorkflowDispatchValidationIsCaseSensitive(t *testing.T) {
	workflow := readWorkflow(t, ".github/workflows/binaries.yml")
	script := workflowJobRunScript(t, workflow, "validate-dispatch")

	for _, tc := range []struct {
		name    string
		event   string
		ref     string
		wantErr bool
	}{
		{name: "exact main dispatch", event: "workflow_dispatch", ref: "refs/heads/main"},
		{name: "case-varied main dispatch", event: "workflow_dispatch", ref: "refs/heads/Main", wantErr: true},
		{name: "tag dispatch", event: "workflow_dispatch", ref: "refs/tags/v1.2.3", wantErr: true},
		{name: "tag push", event: "push", ref: "refs/tags/v1.2.3"},
		{name: "main push", event: "push", ref: "refs/heads/main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runWorkflowScript(t, t.TempDir(), script, map[string]string{
				"GITHUB_EVENT_NAME": tc.event,
				"GITHUB_REF":        tc.ref,
			})
			if tc.wantErr && err == nil {
				t.Fatalf("dispatch validation accepted %s %s", tc.event, tc.ref)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("dispatch validation rejected %s %s: %v", tc.event, tc.ref, err)
			}
		})
	}
}

type githubActionsWorkflow struct {
	Env         map[string]string     `yaml:"env"`
	On          githubActionsTriggers `yaml:"on"`
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress string `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
	Jobs map[string]githubActionsJob `yaml:"jobs"`
}

type githubActionsTriggers struct {
	Push        githubActionsPushTrigger `yaml:"push"`
	PullRequest githubActionsPushTrigger `yaml:"pull_request"`
}

type githubActionsPushTrigger struct {
	Branches []string `yaml:"branches"`
	Tags     []string `yaml:"tags"`
	Paths    []string `yaml:"paths"`
}

type githubActionsJob struct {
	If          string             `yaml:"if"`
	Needs       any                `yaml:"needs"`
	RunsOn      string             `yaml:"runs-on"`
	Permissions map[string]string  `yaml:"permissions"`
	Steps       []githubActionStep `yaml:"steps"`
}

type githubActionStep struct {
	Name string            `yaml:"name"`
	ID   string            `yaml:"id"`
	Uses string            `yaml:"uses"`
	If   string            `yaml:"if"`
	Env  map[string]string `yaml:"env"`
	Run  string            `yaml:"run"`
	With map[string]any    `yaml:"with"`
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

func workflowStepWithRunHasIf(steps []githubActionStep, run, want string) bool {
	for _, step := range steps {
		if strings.Contains(step.Run, run) {
			return step.If == want
		}
	}
	return false
}

type tagAncestryFixture struct {
	origin     string
	mainSHA    string
	olderSHA   string
	offMainSHA string
}

func newTagAncestryFixture(t *testing.T) tagAncestryFixture {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatalf("create fixture seed: %v", err)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + root,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0",
			"LC_ALL=C",
		}
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
		}
		return string(output)
	}
	write := func(name, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(seed, name), []byte(contents), 0o644); err != nil {
			t.Fatalf("write fixture file: %v", err)
		}
	}

	git(root, "init", "--bare", "--quiet", "--initial-branch=main", origin)
	git(seed, "init", "--quiet", "--initial-branch=main")
	git(seed, "config", "user.name", "Fixture")
	git(seed, "config", "user.email", "fixture@example.invalid")
	write("file.txt", "one\n")
	git(seed, "add", "file.txt")
	git(seed, "commit", "--quiet", "-m", "first")
	olderSHA := strings.TrimSpace(git(seed, "rev-parse", "HEAD"))
	write("file.txt", "two\n")
	git(seed, "commit", "--quiet", "-am", "second")
	mainSHA := strings.TrimSpace(git(seed, "rev-parse", "HEAD"))
	git(seed, "checkout", "--quiet", "-b", "feature", olderSHA)
	write("feature.txt", "off main\n")
	git(seed, "add", "feature.txt")
	git(seed, "commit", "--quiet", "-m", "off-main")
	offMainSHA := strings.TrimSpace(git(seed, "rev-parse", "HEAD"))
	git(seed, "checkout", "--quiet", "main")
	git(seed, "tag", "v0.9.0", olderSHA)
	git(seed, "tag", "v1.0.0", mainSHA)
	git(seed, "tag", "v9.9.9", offMainSHA)
	git(seed, "remote", "add", "origin", origin)
	git(seed, "push", "--quiet", "--tags", "origin", "main")

	return tagAncestryFixture{
		origin:     origin,
		mainSHA:    mainSHA,
		olderSHA:   olderSHA,
		offMainSHA: offMainSHA,
	}
}

func (f tagAncestryFixture) cloneAtTag(t *testing.T, tag string) string {
	t.Helper()
	checkout := filepath.Join(t.TempDir(), "checkout")
	cmd := exec.Command("git", "clone", "--quiet", "--depth", "1", "--branch", tag, "file://"+f.origin, checkout)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("clone %s: %v\n%s", tag, err, output)
	}
	return checkout
}

func workflowJobRunScript(t *testing.T, workflow githubActionsWorkflow, jobName string) string {
	t.Helper()
	job, ok := workflow.Jobs[jobName]
	if !ok {
		t.Fatalf("workflow is missing the %s job", jobName)
	}
	for _, step := range job.Steps {
		if strings.TrimSpace(step.Run) != "" {
			return step.Run
		}
	}
	t.Fatalf("job %q has no run step", jobName)
	return ""
}

func workflowStepRunContaining(t *testing.T, workflow githubActionsWorkflow, jobName, marker string) string {
	t.Helper()
	job, ok := workflow.Jobs[jobName]
	if !ok {
		t.Fatalf("workflow is missing the %s job", jobName)
	}
	for _, step := range job.Steps {
		if strings.Contains(step.Run, marker) {
			return step.Run
		}
	}
	t.Fatalf("job %q has no run step containing %q", jobName, marker)
	return ""
}

func runWorkflowScript(t *testing.T, dir, script string, env map[string]string) error {
	t.Helper()
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	}
	for name, value := range env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("workflow script output:\n%s", output)
	}
	return err
}
