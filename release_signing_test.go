package evener_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"primeradiant.com/evener/gittest"
)

// Apple signing and App Store Connect credentials live in the apple-release
// Environment, whose deployment policy admits only main and v* tags. That
// policy covers only the Environment's own secrets, so Apple credentials are
// stored nowhere else. Every job that can reach one must declare the
// Environment and run verify-commit-on-main.sh. Credentials never reach a job
// through workflow-level env or inherited secrets, which would bypass that
// check.

const (
	appleReleaseEnvironment = "apple-release"
	verifyCommitOnMain      = "scripts/ops/verify-commit-on-main.sh"
)

var appleCredentialSecret = regexp.MustCompile(`secrets\.((?:APPLE_|APP_STORE_CONNECT_|(?:MACOS_)?DEVELOPER_ID_|IOS_)[A-Z0-9_]*)|secrets: inherit|toJSON\(secrets\)`)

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
			Env  yaml.Node            `yaml:"env"`
			Jobs map[string]yaml.Node `yaml:"jobs"`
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
		workflow := readWorkflow(t, path)
		for name, node := range raw.Jobs {
			text, err := yaml.Marshal(&node)
			if err != nil {
				t.Fatal(err)
			}
			secret := appleCredentialSecret.FindString(string(text))
			if secret == "" {
				continue
			}
			job := workflow.Jobs[name]
			found[filepath.Base(path)+"/"+name] = true
			if job.Environment != appleReleaseEnvironment {
				t.Errorf("%s job %q reads %s but its environment is %#v, want %q", path, name, secret, job.Environment, appleReleaseEnvironment)
			}
			if !workflowRuns(job.Steps, verifyCommitOnMain) {
				t.Errorf("%s job %q reads %s without running %s", path, name, secret, verifyCommitOnMain)
			}
		}
	}
	for _, want := range []string{"binaries.yml/sign-macos", "ios-testflight.yml/archive-and-upload", "ios-testflight.yml/verify-upload"} {
		if !found[want] {
			t.Errorf("%s no longer reads an Apple credential; update this test's expected jobs", want)
		}
	}
}

func TestVerifyCommitOnMain(t *testing.T) {
	origin, onMain := commitOnMainFixture(t)

	for _, tc := range []struct {
		name     string
		checkout string
		commit   string
		wantErr  bool
	}{
		{name: "tag at main's head", checkout: "head", commit: onMain[len(onMain)-1]},
		{name: "tag on an older main commit", checkout: "older", commit: onMain[1]},
		{name: "commit beyond the shallow checkout of main", checkout: "head", commit: onMain[0]},
		{name: "tag off main", checkout: "off-main", commit: "off-main", wantErr: true},
		{name: "unknown commit", checkout: "head", commit: strings.Repeat("e", 40), wantErr: true},
		{name: "no commit", checkout: "head", commit: "", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkout := filepath.Join(t.TempDir(), "checkout")
			gittest.Run(t, t.TempDir(), "clone", "--quiet", "--depth", "1", "--branch", tc.checkout, "file://"+origin, checkout)
			commit := tc.commit
			if commit == "off-main" {
				commit = gittest.Run(t, checkout, "rev-parse", "HEAD")
			}
			args := []string{}
			if commit != "" {
				args = append(args, commit)
			}
			cmd := exec.Command(filepath.Join(repoRoot(t), verifyCommitOnMain), args...)
			cmd.Dir = checkout
			cmd.Env = gittest.Env()
			out, err := cmd.CombinedOutput()
			if tc.wantErr && err == nil {
				t.Fatalf("accepted %q:\n%s", commit, out)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("rejected %q: %v\n%s", commit, err, out)
			}
		})
	}
}

// commitOnMainFixture builds a bare origin whose main has three commits, a tag
// "head" at main's head, a tag "older" on main's second commit, and a tag
// "off-main" on a commit branched from main's first commit. It returns the
// origin and main's commits, oldest first.
func commitOnMainFixture(t *testing.T) (string, []string) {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	gittest.Run(t, root, "init", "--quiet", "--bare", "--initial-branch=main", origin)
	gittest.Run(t, root, "init", "--quiet", "--initial-branch=main", seed)
	var onMain []string
	for _, message := range []string{"first", "second", "third"} {
		gittest.Run(t, seed, "commit", "--quiet", "--allow-empty", "-m", message)
		onMain = append(onMain, gittest.Run(t, seed, "rev-parse", "HEAD"))
	}
	gittest.Run(t, seed, "tag", "head", onMain[2])
	gittest.Run(t, seed, "tag", "older", onMain[1])
	gittest.Run(t, seed, "checkout", "--quiet", "-b", "feature", onMain[0])
	gittest.Run(t, seed, "commit", "--quiet", "--allow-empty", "-m", "off main")
	gittest.Run(t, seed, "tag", "off-main")
	gittest.Run(t, seed, "push", "--quiet", "--tags", origin, "main")
	return origin, onMain
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return root
}
