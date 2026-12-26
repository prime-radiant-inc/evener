package evener_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"primeradiant.com/evener/gittest"
)

// Apple signing and App Store Connect credentials live solely in the
// apple-release Environment, whose deployment policy admits main alone.
// Pushing a tag executes workflow YAML from the tagged commit rather than main,
// so no workflow that uses apple-release may trigger directly on tag pushes:
// release-tag.yml runs secretless on v* tags and triggers main's release
// workflows via workflow_run. Every job that reads an Apple credential must
// declare apple-release, keep credentials step-scoped after running
// verify-commit-on-main.sh, and (in any workflow_run workflow) depend on a
// secretless pre-job on main that verified the target commit first.

const (
	appleReleaseEnvironment = "apple-release"
	releaseTagWorkflowPath  = ".github/workflows/release-tag.yml"
	releaseTagWorkflowName  = "Release Tag"
	verifyCommitOnMain      = "scripts/ops/verify-commit-on-main.sh"
)

var appleCredentialSecret = regexp.MustCompile(`secrets\.(?:APPLE_|APP_STORE_CONNECT_|(?:MACOS_)?DEVELOPER_ID_|IOS_)[A-Z0-9_]*|secrets: inherit|toJSON\(secrets\)`)

func TestAppleCredentialJobsRunInTheReleaseEnvironment(t *testing.T) {
	paths, err := filepath.Glob(".github/workflows/*.yml")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var raw struct {
			Name string                `yaml:"name"`
			On   githubActionsTriggers `yaml:"on"`
			Env  yaml.Node             `yaml:"env"`
			Jobs map[string]yaml.Node  `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(data, &raw); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		env, err := yaml.Marshal(&raw.Env)
		if err != nil {
			t.Fatal(err)
		}
		if secret := appleCredentialSecret.FindString(string(env)); secret != "" {
			t.Errorf("%s passes %s to every job through workflow-level env", path, secret)
		}

		decodedJobs := make(map[string]githubActionsJob, len(raw.Jobs))
		secretJobs := make(map[string]bool)
		for name, node := range raw.Jobs {
			var job githubActionsJob
			if err := node.Decode(&job); err != nil {
				t.Fatalf("parse %s job %q: %v", path, name, err)
			}
			decodedJobs[name] = job
			text, err := yaml.Marshal(&node)
			if err != nil {
				t.Fatal(err)
			}
			if appleCredentialSecret.Match(text) {
				secretJobs[name] = true
			}
		}

		for name, node := range raw.Jobs {
			text, err := yaml.Marshal(&node)
			if err != nil {
				t.Fatal(err)
			}
			secret := appleCredentialSecret.FindString(string(text))
			if secret == "" {
				continue
			}
			job := decodedJobs[name]
			found[filepath.Base(path)+"/"+name] = true

			if len(raw.On.Push.Tags) > 0 {
				t.Errorf("%s job %q reads %s in a workflow triggered by push.tags (%v); tag pushes execute workflow YAML from the tag commit rather than main", path, name, secret, raw.On.Push.Tags)
			}
			if job.Environment != appleReleaseEnvironment {
				t.Errorf("%s job %q reads %s but its environment is %#v, want %q", path, name, secret, job.Environment, appleReleaseEnvironment)
			}

			jobEnvText, err := yaml.Marshal(job.Env)
			if err != nil {
				t.Fatal(err)
			}
			if jobSecret := appleCredentialSecret.FindString(string(jobEnvText)); jobSecret != "" {
				t.Errorf("%s job %q exposes %s in job-level env before verification steps complete", path, name, jobSecret)
			}

			verifyStep, firstSecretStep := -1, -1
			for i, step := range job.Steps {
				if verifyStep < 0 && strings.Contains(step.Run, verifyCommitOnMain) {
					verifyStep = i
				}
				stepBytes, err := yaml.Marshal(step)
				if err != nil {
					t.Fatal(err)
				}
				if firstSecretStep < 0 && appleCredentialSecret.Match(stepBytes) {
					firstSecretStep = i
				}
			}
			if verifyStep < 0 {
				t.Errorf("%s job %q reads %s without running %s", path, name, secret, verifyCommitOnMain)
			} else if firstSecretStep >= 0 && verifyStep >= firstSecretStep {
				t.Errorf("%s job %q reads %s at step %d before %s runs at step %d", path, name, secret, firstSecretStep, verifyCommitOnMain, verifyStep)
			}

			if len(raw.On.WorkflowRun.Workflows) > 0 && !jobExcludesWorkflowRun(job.If) {
				if !hasSecretlessMainPreVerifier(decodedJobs, secretJobs, job) {
					t.Errorf("%s job %q can run on workflow_run without depending on a secretless pre-job outside %s that runs %s from main", path, name, appleReleaseEnvironment, verifyCommitOnMain)
				}
			}
		}
	}
	for _, want := range []string{"binaries.yml/sign-macos", "ios-testflight.yml/archive-and-upload", "ios-testflight.yml/verify-upload"} {
		if !found[want] {
			t.Errorf("%s no longer reads an Apple credential; update this test's expected jobs", want)
		}
	}
}

func hasSecretlessMainPreVerifier(jobs map[string]githubActionsJob, secretJobs map[string]bool, job githubActionsJob) bool {
	for depName, dep := range jobs {
		if !workflowNeeds(job.Needs, depName) {
			continue
		}
		if secretJobs[depName] || dep.Environment != nil {
			continue
		}
		if !workflowRuns(dep.Steps, verifyCommitOnMain) {
			continue
		}
		customCheckoutRef := false
		for _, step := range dep.Steps {
			if strings.HasPrefix(step.Uses, "actions/checkout@") && step.With["ref"] != nil {
				customCheckoutRef = true
			}
		}
		if !customCheckoutRef {
			return true
		}
	}
	return false
}

func jobExcludesWorkflowRun(cond string) bool {
	return strings.Contains(cond, "github.event_name == 'workflow_dispatch'") && !strings.Contains(cond, "workflow_run")
}

func TestReleaseTagWorkflowIsSecretlessAndCheckoutFree(t *testing.T) {
	data, err := os.ReadFile(releaseTagWorkflowPath)
	if err != nil {
		t.Fatalf("read %s: %v", releaseTagWorkflowPath, err)
	}
	if strings.Contains(string(data), "secrets.") {
		t.Fatalf("%s references secrets; tag-push workflows execute untrusted tag YAML", releaseTagWorkflowPath)
	}
	var wf struct {
		Name        string                      `yaml:"name"`
		RunName     string                      `yaml:"run-name"`
		On          githubActionsTriggers       `yaml:"on"`
		Permissions yaml.Node                   `yaml:"permissions"`
		Jobs        map[string]githubActionsJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatalf("parse %s: %v", releaseTagWorkflowPath, err)
	}
	if wf.Name != releaseTagWorkflowName {
		t.Errorf("release-tag workflow name = %q, want %q", wf.Name, releaseTagWorkflowName)
	}
	if wf.RunName != "${{ github.ref_name }}" {
		t.Errorf("release-tag run-name = %q, want \"${{ github.ref_name }}\" so workflow_run.display_title carries the tag when head_branch is null", wf.RunName)
	}
	if !reflect.DeepEqual(wf.On.Push.Tags, []string{"v*"}) || len(wf.On.Push.Branches) != 0 {
		t.Errorf("release-tag push trigger = %+v, want tags [\"v*\"] and no branches", wf.On.Push)
	}
	if wf.Permissions.Kind != yaml.MappingNode || len(wf.Permissions.Content) != 0 {
		t.Errorf("release-tag permissions kind=%v len=%d, want explicit empty mapping {}", wf.Permissions.Kind, len(wf.Permissions.Content))
	}
	if len(wf.Jobs) == 0 {
		t.Fatalf("%s declares no jobs", releaseTagWorkflowPath)
	}
	for name, job := range wf.Jobs {
		if job.Environment != nil {
			t.Errorf("release-tag job %q declares environment %#v, want none", name, job.Environment)
		}
		if len(job.Permissions) != 0 {
			t.Errorf("release-tag job %q declares permissions %v, want none", name, job.Permissions)
		}
		if jobChecksOutRepo(job) {
			t.Errorf("release-tag job %q checks out repository code on an unverified tag push", name)
		}
	}
}

func TestVerifyCommitOnMain(t *testing.T) {
	origin, onMain, offMain, annotatedHeadTagSHA := commitOnMainFixture(t)
	script, err := filepath.Abs(verifyCommitOnMain)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		checkout string
		args     []string
		wantOut  string
		wantErr  bool
	}{
		{name: "commit at main head", checkout: "v1.0.0", args: []string{onMain[2]}},
		{name: "commit on older main revision", checkout: "v0.9.0", args: []string{onMain[1]}},
		{name: "commit beyond shallow checkout of main", checkout: "v1.0.0", args: []string{onMain[0]}},
		{name: "lightweight v tag on main", checkout: "v1.0.0", args: []string{"--tag", "v1.0.0", onMain[2]}},
		{name: "annotated v tag at main head", checkout: "v1.0.0", args: []string{"--tag", "v1.1.0", onMain[2]}},
		{name: "annotated v tag beyond shallow checkout of main", checkout: "v1.0.0", args: []string{"--tag", "v0.9.0", onMain[0]}},
		{name: "resolve lightweight v tag on main", checkout: "v1.0.0", args: []string{"--resolve-tag", "v1.0.0"}, wantOut: onMain[2]},
		{name: "resolve annotated v tag beyond shallow checkout of main", checkout: "v1.0.0", args: []string{"--resolve-tag", "v0.9.0"}, wantOut: onMain[0]},
		{name: "resolve annotated v tag off main despite shadow refs/tags/main", checkout: "v1.0.0", args: []string{"--resolve-tag", "v9.0.0-ann"}, wantErr: true},
		{name: "resolve branch under refs/heads/refs/tags is not a tag ref", checkout: "v1.0.0", args: []string{"--resolve-tag", "v1.3.0-shadow"}, wantErr: true},
		{name: "annotated tag object sha instead of commit sha", checkout: "v1.0.0", args: []string{"--tag", "v1.1.0", annotatedHeadTagSHA}, wantErr: true},
		{name: "lightweight v tag off main despite shadow refs/tags/main", checkout: "v1.0.0", args: []string{"--tag", "v9.0.0-light", offMain}, wantErr: true},
		{name: "annotated v tag off main despite shadow refs/tags/main", checkout: "v1.0.0", args: []string{"--tag", "v9.0.0-ann", offMain}, wantErr: true},
		{name: "off-main commit without tag flag despite shadow refs/tags/main", checkout: "v9.0.0-light", args: []string{offMain}, wantErr: true},
		{name: "tag moved or commit sha mismatch", checkout: "v1.0.0", args: []string{"--tag", "v0.9.0", onMain[2]}, wantErr: true},
		{name: "missing tag on origin", checkout: "v1.0.0", args: []string{"--tag", "v2.0.0", onMain[2]}, wantErr: true},
		{name: "branch named like v tag is not a tag ref", checkout: "v1.0.0", args: []string{"--tag", "v1.2.0-branch", onMain[2]}, wantErr: true},
		{name: "branch under refs/heads/refs/tags is not a tag ref", checkout: "v1.0.0", args: []string{"--tag", "v1.3.0-shadow", onMain[2]}, wantErr: true},
		{name: "non-v tag name", checkout: "v1.0.0", args: []string{"--tag", "snapshot", onMain[2]}, wantErr: true},
		{name: "symbolic ref instead of hex sha", checkout: "v1.0.0", args: []string{"HEAD"}, wantErr: true},
		{name: "unknown commit", checkout: "v1.0.0", args: []string{strings.Repeat("e", 40)}, wantErr: true},
		{name: "no commit", checkout: "v1.0.0", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkout := filepath.Join(t.TempDir(), "checkout")
			gittest.Run(t, t.TempDir(), "clone", "--quiet", "--depth", "1", "--branch", tc.checkout, "file://"+origin, checkout)
			cmd := exec.Command(script, tc.args...)
			cmd.Dir = checkout
			cmd.Env = gittest.Env()
			out, err := cmd.CombinedOutput()
			if tc.wantErr && err == nil {
				t.Fatalf("accepted %q:\n%s", tc.args, out)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("rejected %q: %v\n%s", tc.args, err, out)
			}
			if tc.wantOut != "" && strings.TrimSpace(string(out)) != tc.wantOut {
				t.Fatalf("output for %q = %q, want %q", tc.args, strings.TrimSpace(string(out)), tc.wantOut)
			}
		})
	}
}

// commitOnMainFixture builds a bare origin whose main has three commits,
// lightweight and annotated v* tags on main (both at head and on the first
// commit), a non-v "snapshot" tag on main, a branch named "v1.2.0-branch" at
// main's head (not a tag), and lightweight and annotated v* tags on an
// off-main commit branched from main's first commit.
func commitOnMainFixture(t *testing.T) (origin string, onMain []string, offMain string, annotatedHeadTagSHA string) {
	t.Helper()
	root := t.TempDir()
	origin = filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	gittest.Run(t, root, "init", "--quiet", "--bare", "--initial-branch=main", origin)
	gittest.Run(t, root, "init", "--quiet", "--initial-branch=main", seed)
	for _, message := range []string{"first", "second", "third"} {
		gittest.Run(t, seed, "commit", "--quiet", "--allow-empty", "-m", message)
		onMain = append(onMain, gittest.Run(t, seed, "rev-parse", "HEAD"))
	}
	gittest.Run(t, seed, "tag", "-a", "-m", "release 0.9.0", "v0.9.0", onMain[0])
	gittest.Run(t, seed, "tag", "v1.0.0", onMain[2])
	gittest.Run(t, seed, "tag", "-a", "-m", "release 1.1.0", "v1.1.0", onMain[2])
	annotatedHeadTagSHA = gittest.Run(t, seed, "rev-parse", "refs/tags/v1.1.0")
	gittest.Run(t, seed, "tag", "snapshot", onMain[2])
	gittest.Run(t, seed, "branch", "v1.2.0-branch", onMain[2])
	gittest.Run(t, seed, "checkout", "--quiet", "-b", "feature", onMain[0])
	gittest.Run(t, seed, "commit", "--quiet", "--allow-empty", "-m", "off main")
	offMain = gittest.Run(t, seed, "rev-parse", "HEAD")
	gittest.Run(t, seed, "tag", "v9.0.0-light", offMain)
	gittest.Run(t, seed, "tag", "-a", "-m", "off main release", "v9.0.0-ann", offMain)
	// A tag named "main" pointing off main must never shadow refs/heads/main.
	gittest.Run(t, seed, "tag", "main", offMain)
	gittest.Run(t, seed, "push", "--quiet", "--tags", origin, "refs/heads/main:refs/heads/main", "v1.2.0-branch", onMain[2]+":refs/heads/refs/tags/v1.3.0-shadow")
	return origin, onMain, offMain, annotatedHeadTagSHA
}
