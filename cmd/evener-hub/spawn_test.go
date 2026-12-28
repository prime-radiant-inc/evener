package hub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/appwire"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acplaunch"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/rendezvous"
)

// writeFakeEvener writes an executable fake-evener stub that the test then runs
// through the hub spawner / launch-check.
//
// A freshly written executable can fail execve with ETXTBSY ("text file busy"):
// os.WriteFile holds the file open for writing, and if any sibling parallel test
// forks for its own os/exec during that window, the forked child inherits the
// still-open write fd. Until that child execs, the kernel refuses to execute
// this file. syscall.ForkLock is the standard guard: fork/exec takes it for
// writing (forkExec -> acquireForkLock), so holding it for reading across the
// whole write excludes any concurrent fork; once the fd is closed no child can
// inherit it. This keeps these tests parallel while removing the race at its
// source. See Go issue #22315.
func writeFakeEvener(t *testing.T, path, script string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-evener: %v", err)
	}
}

// fakeEvenerLaunchContract is the launch-check branch body that answers with
// the standard launch contract for appwire.ProtocolVersion.
const fakeEvenerLaunchContract = `  printf '{"protocol":"` + appwire.ProtocolVersion + `","launch_flags":["api-log","peer-messaging"]}\n'
  exit 0
`

// fakeEvenerScript builds a fake evener executable. launchCheck is the body
// of its launch-check branch and serve is the body of its serve branch; an
// empty launchCheck answers with fakeEvenerLaunchContract and an empty serve
// body leaves out the serve branch.
func fakeEvenerScript(launchCheck, serve string) string {
	if launchCheck == "" {
		launchCheck = fakeEvenerLaunchContract
	}
	script := "#!/bin/sh\nif [ \"$1\" = \"launch-check\" ]; then\n" + launchCheck + "fi\n"
	if serve != "" {
		script += "if [ \"$1\" = \"serve\" ]; then\n" + serve + "fi\n"
	}
	return script + "exit 2\n"
}

func TestBuildSpawnArgsPassesRequestedFlags(t *testing.T) {
	appReplaySize := 4096
	for _, tc := range []struct {
		name string
		req  hubcore.SpawnRequest
		want map[string]string
	}{
		{
			name: "full request",
			req: hubcore.SpawnRequest{
				Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
					Model:           "openai/gpt-5.2",
					FastCheapModel:  "openai/gpt-5-mini",
					Agent:           "default",
					ReasoningEffort: "medium",
					AppReplaySize:   &appReplaySize,
				}},
				WorkingDir:    "/Users/jesse/git/foo",
				StateDir:      "/Users/jesse/.local/state/evener/projects/foo",
				RunDir:        "/Users/jesse/.cache/evener/run",
				AgentsDocPath: "/Users/jesse/.config/evener/AGENTS.md",
			},
			want: map[string]string{
				"--model":            "openai/gpt-5.2",
				"--fast-cheap-model": "openai/gpt-5-mini",
				"--agent":            "default",
				"--reasoning-effort": "medium",
				"--app-replay-size":  "4096",
				"--dir":              "/Users/jesse/git/foo",
				"--state-dir":        "/Users/jesse/.local/state/evener/projects/foo",
				"--run-dir":          "/Users/jesse/.cache/evener/run",
				"--agents-doc":       "/Users/jesse/.config/evener/AGENTS.md",
				"--addr":             rendezvous.UnixListenAddr,
			},
		},
		{
			name: "resolved layer with skills dir",
			req: hubcore.SpawnRequest{
				Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
					Model:      "openai/gpt-5",
					Agent:      "default",
					SkillsDirs: []string{"/sk"},
				}},
				WorkingDir: "/wd",
				StateDir:   "/st",
				RunDir:     "/rn",
			},
			want: map[string]string{
				"--addr":       rendezvous.UnixListenAddr,
				"--dir":        "/wd",
				"--state-dir":  "/st",
				"--run-dir":    "/rn",
				"--model":      "openai/gpt-5",
				"--agent":      "default",
				"--skills-dir": "/sk",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := pairsToMap(buildSpawnArgs(tc.req))
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("arg %s: got %q, want %q", k, got[k], v)
				}
			}
			if _, ok := got["--provider"]; ok {
				t.Fatal("spawn args must not pass --provider; provider belongs in --model provider/model")
			}
		})
	}
}

// A request with no fields set starts with the listen address and passes none
// of the optional directories.
func TestBuildSpawnArgsEmptyRequestOmitsOptionalFlags(t *testing.T) {
	t.Parallel()
	got := buildSpawnArgs(hubcore.SpawnRequest{})
	if want := []string{"--addr", rendezvous.UnixListenAddr}; !slices.Equal(got[:len(want)], want) {
		t.Fatalf("buildSpawnArgs(empty) = %v, want it to start with %v", got, want)
	}
	for _, flag := range []string{"--dir", "--state-dir", "--run-dir", "--app-replay-size", "--model"} {
		if hasArg(got, flag) {
			t.Fatalf("buildSpawnArgs(empty) = %v, passed %s without a value to pass", got, flag)
		}
	}
}

// A resume starts with the session to resume, passes the directories it was
// given, and never passes the models that the saved session already owns.
func TestBuildResumeArgsPassesDirectoriesAndDropsModels(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		req    hubcore.ResumeRequest
		want   []string
		absent []string
	}{
		{
			name:   "session only",
			req:    hubcore.ResumeRequest{SessionID: "session-1"},
			want:   []string{"serve", "--addr", rendezvous.UnixListenAddr, "--resume", "session-1"},
			absent: []string{"--dir", "--state-dir", "--run-dir", "--app-replay-size"},
		},
		{
			name: "directories and replay size",
			req: hubcore.ResumeRequest{
				SessionID:     "session-1",
				WorkingDir:    "/work",
				StateDir:      "/state",
				RunDir:        "/run",
				AppReplaySize: 2048,
				Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
					Model:          "openai/gpt-5.2",
					FastCheapModel: "openai/gpt-5-mini",
				}},
			},
			want: []string{
				"serve", "--addr", rendezvous.UnixListenAddr, "--resume", "session-1",
				"--dir", "/work", "--state-dir", "/state", "--run-dir", "/run", "--app-replay-size", "2048",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := buildResumeArgs(tc.req)
			if len(got) < len(tc.want) || !slices.Equal(got[:len(tc.want)], tc.want) {
				t.Fatalf("buildResumeArgs = %v, want it to start with %v", got, tc.want)
			}
			for _, flag := range append([]string{"--model", "--fast-cheap-model"}, tc.absent...) {
				if hasArg(got, flag) {
					t.Fatalf("buildResumeArgs = %v, passed %s without a value to pass", got, flag)
				}
			}
		})
	}
}

// A timeout, a cancellation and any other failure each get their own label,
// the label follows a wrapped outcome, and a resume timeout keeps the label the
// hub-failure classifier keys on.
func TestLaunchFailurePrefixNamesTheOutcome(t *testing.T) {
	t.Parallel()
	timedOut := launchFailurePrefix("resume", errRendezvousTimeout)
	canceled := launchFailurePrefix("resume", errRendezvousCanceled)
	failed := launchFailurePrefix("resume", errors.New("some error"))
	if timedOut == canceled || canceled == failed || timedOut == failed {
		t.Fatalf("labels timed out=%q canceled=%q failed=%q, want three distinct labels", timedOut, canceled, failed)
	}
	if other := launchFailurePrefix("resume", errors.New("another error")); other != failed {
		t.Fatalf("another failure's label = %q, want the shared %q", other, failed)
	}
	if wrapped := launchFailurePrefix("resume", fmt.Errorf("wait: %w", errRendezvousTimeout)); wrapped != timedOut {
		t.Fatalf("a wrapped timeout's label = %q, want %q", wrapped, timedOut)
	}
	if got := diagnostic.Classify(timedOut).Source; got != diagnostic.SourceHub {
		t.Fatalf("Classify(%q).Source = %q, want %q", timedOut, got, diagnostic.SourceHub)
	}
}

// A launch failure wraps its cause and carries the daemon's stderr unless the
// cause already holds it; blank stderr adds nothing.
func TestLaunchFailureErrorWrapsTheCauseAndCarriesStderr(t *testing.T) {
	t.Parallel()
	cause := errors.New("daemon exited")
	const stderr = "bind: address in use"
	const prefix = "spawn failed"

	withStderr := launchFailureError(prefix, cause, stderr)
	if !errors.Is(withStderr, cause) {
		t.Fatalf("error %v does not wrap its cause", withStderr)
	}
	if !strings.Contains(withStderr.Error(), stderr) {
		t.Fatalf("error %q does not carry the daemon's stderr", withStderr)
	}
	if !strings.Contains(withStderr.Error(), prefix) {
		t.Fatalf("error %q does not carry the prefix", withStderr)
	}

	paddedStderr := launchFailureError(prefix, cause, "\n  "+stderr+"  \n")
	if paddedStderr.Error() != withStderr.Error() {
		t.Fatalf("padded stderr rendered %q, want the %q of the trimmed text", paddedStderr, withStderr)
	}

	bare := launchFailureError(prefix, cause, "")
	if !errors.Is(bare, cause) {
		t.Fatalf("error %v without stderr does not wrap its cause", bare)
	}
	if blank := launchFailureError(prefix, cause, " \n\t "); blank.Error() != bare.Error() {
		t.Fatalf("blank stderr rendered %q, want the %q of no stderr", blank, bare)
	}
	if strings.Contains(bare.Error(), stderr) {
		t.Fatalf("error %q without stderr mentions it", bare)
	}

	causeHoldingStderr := fmt.Errorf("daemon exited: %s", stderr)
	repeated := launchFailureError(prefix, causeHoldingStderr, stderr)
	if !errors.Is(repeated, causeHoldingStderr) {
		t.Fatalf("error %v does not wrap its cause", repeated)
	}
	if got := strings.Count(repeated.Error(), stderr); got != 1 {
		t.Fatalf("error %q holds the stderr %d times, want once", repeated, got)
	}
}

// envLookup returns the last value set for key in a KEY=VALUE environment.
func envLookup(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, entry := range slices.Backward(env) {
		if rest, ok := strings.CutPrefix(entry, prefix); ok {
			return rest, true
		}
	}
	return "", false
}

// pairsToMap collapses ["--k", "v", ...] to {"--k": "v"} for assertions.
func pairsToMap(args []string) map[string]string {
	out := make(map[string]string)
	for i := 0; i+1 < len(args); i += 2 {
		out[args[i]] = args[i+1]
	}
	return out
}

func TestBuildResumeArgsOmitAmbientModelKnobs(t *testing.T) {
	maxRounds := 50
	req := hubcore.ResumeRequest{
		SessionID:     "01JRESUME",
		WorkingDir:    "/wd",
		StateDir:      "/st",
		RunDir:        "/rn",
		AgentsDocPath: "/Users/jesse/.config/evener/AGENTS.md",
		Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
			Model:           "openai/gpt-env",
			FastCheapModel:  "openai/gpt-4.1-nano",
			ModelFallbacks:  &[]string{"openai/gpt-fallback"},
			Agent:           "default",
			ReasoningEffort: "medium",
			MaxRounds:       &maxRounds,
		}},
	}
	args := buildResumeArgs(req)
	for _, forbidden := range []string{"--model", "--fast-cheap-model", "--model-fallback"} {
		if hasArg(args, forbidden) {
			t.Fatalf("resume args must not include ambient %s: %v", forbidden, args)
		}
	}
	for _, required := range []string{"serve", "--resume", "01JRESUME", "--agent", "default", "--reasoning-effort", "medium", "--max-rounds", "50", "--agents-doc", "/Users/jesse/.config/evener/AGENTS.md"} {
		if !hasArg(args, required) {
			t.Fatalf("resume args missing %q: %v", required, args)
		}
	}
	// An explicit pick is the one model a resume launches with: the strip
	// above keeps the meta-reconstructed model out of the child's arguments,
	// and the override names the model the resumed daemon starts on.
	req.ModelOverride = "work/house-model"
	args = buildResumeArgs(req)
	// pairsToMap misaligns on buildResumeArgs's odd argv (its literal "serve"
	// prefix), so read the flag positionally.
	pick := ""
	for i, arg := range args {
		if arg == "--model" && i+1 < len(args) {
			pick = args[i+1]
		}
	}
	if pick != "work/house-model" {
		t.Fatalf("resume args --model=%q, want the pick work/house-model: %v", pick, args)
	}
}

func TestHubSpawnerResumeLaunchCheckOmitsAmbientModel(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	argsOut := filepath.Join(dir, "launch-check-args.txt")
	t.Setenv("ARGS_OUT", argsOut)
	bin := filepath.Join(dir, "fake-evener")
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
  printf '%s\n' "$@" > "$ARGS_OUT"
	  printf '{"protocol":"evener-appwire-v7","launch_flags":["api-log","peer-messaging"]}\n'
  exit 0
fi
if [ "$1" = "serve" ]; then
  mkdir -p "$EVENER_RUN_DIR"
  cat > "$EVENER_RUN_DIR/$$.json" <<EOF
{"pid":$$,"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}
EOF
  sleep 1
  exit 0
fi
exit 2
`
	writeFakeEvener(t, bin, script)

	cfg := DefaultConfig()
	cfg.SpawnTimeout = 2 * time.Second
	spawner := HubSpawner{Cfg: cfg, EvenerBinary: bin, RunDir: runDir}
	_, err := spawner.Resume(context.Background(), hubcore.ResumeRequest{
		SessionID: "01JRESUME",
		Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
			Model:          "openrouter/stale-model",
			FastCheapModel: "openrouter/stale-cheap",
		}},
		WorkingDir: dir,
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	data, err := os.ReadFile(argsOut)
	if err != nil {
		t.Fatalf("read launch-check args: %v", err)
	}
	args := strings.Fields(string(data))
	if hasArg(args, "--model") {
		t.Fatalf("resume launch-check must not pass ambient --model: %v", args)
	}
	// An explicit pick is the one model launch-check judges on resume: an
	// unlisted pick is refused there, before any child starts, by the same
	// live-listing judgment a fresh launch's model gets — the whole resume
	// fails with it instead of starting the session on a model the instance
	// cannot serve.
	serveMarker := filepath.Join(dir, "serve-ran")
	t.Setenv("SERVE_MARKER", serveMarker)
	refusingBin := filepath.Join(dir, "fake-evener-refusing")
	refusingScript := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
  if printf '%s' "$@" | grep -q "openai/not-listed"; then
    printf 'model openai/not-listed is not available from provider openai\n' >&2
    exit 1
  fi
  printf '{"protocol":"evener-appwire-v7","launch_flags":["api-log","peer-messaging"]}\n'
  exit 0
fi
if [ "$1" = "serve" ]; then
  : > "$SERVE_MARKER"
  mkdir -p "$EVENER_RUN_DIR"
  cat > "$EVENER_RUN_DIR/$$.json" <<EOF
{"pid":$$,"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}
EOF
  sleep 1
  exit 0
fi
exit 2
`
	writeFakeEvener(t, refusingBin, refusingScript)
	refusingSpawner := HubSpawner{Cfg: cfg, EvenerBinary: refusingBin, RunDir: filepath.Join(dir, "run-refused")}
	if _, err := refusingSpawner.Resume(context.Background(), hubcore.ResumeRequest{
		SessionID:     "01JRESUME",
		ModelOverride: "openai/not-listed",
		Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
			Model: "openrouter/stale-model",
		}},
		WorkingDir: dir,
	}); err == nil {
		t.Fatal("resume with an unlisted pick launched, want the launch-check refusal")
	}
	if _, statErr := os.Stat(serveMarker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("the refused resume still started a child")
	}
}

// writeResumeFakeEvener writes the fake evener the automatic-resume tests
// share: launch-check answers the wire contract and serve runs serveScript,
// which must end with a newline.
func writeResumeFakeEvener(t *testing.T, path, serveScript string) {
	t.Helper()
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
  printf '{"protocol":"evener-appwire-v7","launch_flags":["api-log","peer-messaging"]}\n'
  exit 0
fi
if [ "$1" = "serve" ]; then
` + serveScript + `fi
exit 2
`
	writeFakeEvener(t, path, script)
}

// An automatic resume's rendezvous wait is bounded by the resume budget, not
// the fresh-spawn budget: a restore that outlasts SpawnTimeout still hands
// off instead of being killed mid-restore.
func TestHubSpawnerAutomaticResumeWaitsForSlowRestore(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin := filepath.Join(dir, "fake-evener")
	writeResumeFakeEvener(t, bin, `  sleep 1
  mkdir -p "$EVENER_RUN_DIR"
  cat > "$EVENER_RUN_DIR/$$.json" <<EOF
{"pid":$$,"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}
EOF
  sleep 1
  exit 0
`)

	cfg := DefaultConfig()
	cfg.SpawnTimeout = 100 * time.Millisecond
	spawner := HubSpawner{Cfg: cfg, EvenerBinary: bin, RunDir: runDir}
	entry, err := spawner.Resume(context.Background(), hubcore.ResumeRequest{
		SessionID:  "01JRESUME",
		Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{Model: "openai/gpt-5"}},
		WorkingDir: dir,
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if entry.PID == 0 {
		t.Fatalf("Resume returned no rendezvous entry: %+v", entry)
	}
}

// The same automatic resume stays bounded: a child that never registers is
// killed at the resume budget even when the spawn budget would have waited
// longer, so a hung restore cannot hold the session's ownership aliases
// indefinitely.
func TestHubSpawnerAutomaticResumeBoundByResumeBudget(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin := filepath.Join(dir, "fake-evener")
	writeResumeFakeEvener(t, bin, `  sleep 30
  exit 0
`)

	originalBudget := resumeRendezvousTimeout
	defer func() { resumeRendezvousTimeout = originalBudget }()
	resumeRendezvousTimeout = 500 * time.Millisecond

	// The spawn budget is only a stale threshold now: Resume no longer reads
	// it, and settling before it proves the wait ran on the resume budget.
	const staleSpawnBudget = 10 * time.Second
	spawner := HubSpawner{Cfg: DefaultConfig(), EvenerBinary: bin, RunDir: runDir}
	started := time.Now()
	_, err := spawner.Resume(context.Background(), hubcore.ResumeRequest{
		SessionID:  "01JRESUME",
		Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{Model: "openai/gpt-5"}},
		WorkingDir: dir,
	})
	if !errors.Is(err, errRendezvousTimeout) {
		t.Fatalf("Resume err = %v, want errRendezvousTimeout", err)
	}
	if elapsed := time.Since(started); elapsed >= staleSpawnBudget {
		t.Fatalf("automatic resume settled on the spawn budget after %s, want the resume budget", elapsed)
	}
}

func TestBuildSpawnArgsNonInteractiveOnlyWhenRequested(t *testing.T) {
	interactive := buildSpawnArgs(hubcore.SpawnRequest{Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{Model: "openai/gpt-5"}}})
	if hasArg(interactive, "--non-interactive") {
		t.Fatalf("interactive spawn args unexpectedly included --non-interactive: %v", interactive)
	}
	enabled := true
	nonInteractive := buildSpawnArgs(hubcore.SpawnRequest{
		Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{Model: "openai/gpt-5", NonInteractive: &enabled}},
	})
	if !hasArg(nonInteractive, "--non-interactive") {
		t.Fatalf("non-interactive spawn args missing --non-interactive: %v", nonInteractive)
	}
	disabled := false
	explicitInteractive := buildSpawnArgs(hubcore.SpawnRequest{
		Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{Model: "openai/gpt-5", NonInteractive: &disabled}},
	})
	if hasArg(explicitInteractive, "--non-interactive") {
		t.Fatalf("explicit interactive spawn args unexpectedly included --non-interactive: %v", explicitInteractive)
	}
}

func hasArg(args []string, want string) bool {
	return slices.Contains(args, want)
}

func TestHubSpawnerHasNoAmbientLaunchDefaults(t *testing.T) {
	if _, ok := reflect.TypeFor[HubSpawner]().FieldByName("LaunchDefaults"); ok {
		t.Fatal("HubSpawner must not keep ambient launch defaults; plugin dirs should come only from launch config")
	}
}

func TestPrepareResolvedForSpawnMaterializesInlinePrompts(t *testing.T) {
	stateDir := t.TempDir()
	const systemPrompt = "base inline prompt body"
	const appendPrompt = "append inline prompt body"
	resolved := launchconfig.Resolved{Effective: launchconfig.Layer{
		SystemPromptMode:       "inline",
		SystemPromptText:       systemPrompt,
		SystemPromptAppendMode: "inline",
		SystemPromptAppendText: appendPrompt,
	}}

	got, cleanup, err := prepareResolvedForSpawn(stateDir, resolved)
	if err != nil {
		t.Fatalf("prepareResolvedForSpawn: %v", err)
	}

	if got.Effective.SystemPromptMode != "file" {
		t.Fatalf("SystemPromptMode=%q, want file", got.Effective.SystemPromptMode)
	}
	if got.Effective.SystemPromptAppendMode != "file" {
		t.Fatalf("SystemPromptAppendMode=%q, want file", got.Effective.SystemPromptAppendMode)
	}
	if got.Effective.SystemPromptText != "" {
		t.Fatalf("SystemPromptText=%q, want cleared", got.Effective.SystemPromptText)
	}
	if got.Effective.SystemPromptAppendText != "" {
		t.Fatalf("SystemPromptAppendText=%q, want cleared", got.Effective.SystemPromptAppendText)
	}
	assertPromptFile(t, got.Effective.SystemPromptFile, stateDir, systemPrompt)
	assertPromptFile(t, got.Effective.SystemPromptAppendFile, stateDir, appendPrompt)
	cleanup()
	assertPromptFile(t, got.Effective.SystemPromptFile, stateDir, systemPrompt)
	assertPromptFile(t, got.Effective.SystemPromptAppendFile, stateDir, appendPrompt)
}

func TestBuildSpawnArgsPreparedInlinePromptsUseFilesWithoutLeakingText(t *testing.T) {
	stateDir := t.TempDir()
	const systemPrompt = "do not leak base prompt"
	const appendPrompt = "do not leak append prompt"
	resolved, cleanup, err := prepareResolvedForSpawn(stateDir, launchconfig.Resolved{Effective: launchconfig.Layer{
		Model:                  "openai/gpt-5",
		SystemPromptMode:       "inline",
		SystemPromptText:       systemPrompt,
		SystemPromptAppendMode: "inline",
		SystemPromptAppendText: appendPrompt,
	}})
	if err != nil {
		t.Fatalf("prepareResolvedForSpawn: %v", err)
	}
	cleanup()

	args := buildSpawnArgs(hubcore.SpawnRequest{Resolved: resolved, StateDir: stateDir})
	joined := strings.Join(args, "\x00")
	if strings.Contains(joined, systemPrompt) || strings.Contains(joined, appendPrompt) {
		t.Fatalf("buildSpawnArgs leaked inline prompt body text: %#v", args)
	}
	got := pairsToMap(args)
	if got["--system-prompt"] == "" {
		t.Fatalf("missing --system-prompt in %#v", args)
	}
	if got["--system-prompt-append"] == "" {
		t.Fatalf("missing --system-prompt-append in %#v", args)
	}
	assertPromptFile(t, got["--system-prompt"], stateDir, systemPrompt)
	assertPromptFile(t, got["--system-prompt-append"], stateDir, appendPrompt)
}

func assertPromptFile(t *testing.T, path, stateDir, want string) {
	t.Helper()
	if path == "" {
		t.Fatal("prompt path is empty")
	}
	rel, err := filepath.Rel(stateDir, path)
	if err != nil {
		t.Fatalf("prompt path %q is not relative to state dir %q: %v", path, stateDir, err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		t.Fatalf("prompt path %q is not under state dir %q", path, stateDir)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read prompt file %q: %v", path, err)
	}
	if string(data) != want {
		t.Fatalf("prompt file %q = %q, want %q", path, data, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat prompt file %q: %v", path, err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("prompt file mode=%#o, want 0600", got)
	}
}

// waitForRendezvous drives the launch wait with no child process to watch: a
// nil exited channel never fires in the loop's select, so the rendezvous file
// and the context are all that decide the outcome.
//
// That is precisely what the deleted exported WaitForRendezvous was — the same
// loop minus the exited arm — and it had already drifted from the live one
// twice: 0c3g had to patch the identical <-ctx.Done() arm in both copies just
// to keep the sentinel meaning one thing, and the copy still polled
// rendezvous.List while the live wait polled the listRendezvousForWait seam.
// Nothing outside these tests could ever have called it; it lived in package
// main, so no other package could import it (kata waf1).
//
// The tests below are the only place the wait's matching rules — PID, the
// startedAfter staleness filter, and which sentinel a done context yields — are
// asserted at all. Pointing them at the live loop puts that coverage on the
// code that ships instead of on a copy of it.
func waitForRendezvous(ctx context.Context, runDir string, pid int, opts ...WaitOption) (rendezvous.Entry, error) {
	return waitForRendezvousOrExit(ctx, runDir, pid, nil, opts...)
}

func TestWaitForRendezvous_AppearsInTime(t *testing.T) {
	dir := t.TempDir()

	go func() {
		time.Sleep(10 * time.Millisecond)
		_, _ = rendezvous.Write(dir, rendezvous.Entry{
			PID:     12345,
			Address: "127.0.0.1:50000",
		})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := waitForRendezvous(ctx, dir, 12345)
	if err != nil {
		t.Fatalf("waitForRendezvous: %v", err)
	}
	if got.Address != "127.0.0.1:50000" {
		t.Errorf("Address: %q", got.Address)
	}
}

func TestWaitForRendezvous_TimesOut(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := waitForRendezvous(ctx, dir, 99999)
	if !errors.Is(err, errRendezvousTimeout) {
		t.Fatalf("err = %v, want errRendezvousTimeout", err)
	}
	if errors.Is(err, errRendezvousCanceled) {
		t.Fatalf("a wait that ran out of time reported as canceled: %v", err)
	}
	if spawnRefusedBeforeCreation(err, "fixture") {
		t.Fatalf("timed-out ACP wait classified as a refused start: %v", err)
	}
}

// A caller that gave up is not the wait running out of time, and a caller
// classifying by sentinel must not be told otherwise (kata 0c3g). This is the
// only place that distinction is asserted at the sentinel rather than through a
// launch failure's rendered message.
func TestWaitForRendezvous_AbandonedCallerIsNotATimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := waitForRendezvous(ctx, t.TempDir(), 99999)
	if err == nil {
		t.Fatal("expected an error")
	}
	if errors.Is(err, errRendezvousTimeout) {
		t.Fatalf("abandoned wait reported as a timeout: %v", err)
	}
	if !errors.Is(err, errRendezvousCanceled) {
		t.Fatalf("err = %v, want errRendezvousCanceled", err)
	}
}

func TestWaitForRendezvous_WrongPID(t *testing.T) {
	dir := t.TempDir()
	_, _ = rendezvous.Write(dir, rendezvous.Entry{PID: 11111, Address: "x"})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := waitForRendezvous(ctx, dir, 22222); !errors.Is(err, errRendezvousTimeout) {
		t.Fatalf("err = %v for another process's entry, want errRendezvousTimeout", err)
	}
}

// A stale rendezvous file from a dead process whose PID was reused must not
// match our newly-spawned daemon. WaitForRendezvous filters by startedAfter.
func TestWaitForRendezvous_IgnoresStaleEntryFromBeforeStart(t *testing.T) {
	dir := t.TempDir()

	// Stale entry: same PID, but written before our spawn time.
	_, _ = rendezvous.Write(dir, rendezvous.Entry{
		PID:       55555,
		Address:   "127.0.0.1:11111",
		StartedAt: time.Now().Add(-1 * time.Hour),
	})

	startedAfter := time.Now()

	go func() {
		time.Sleep(10 * time.Millisecond)
		_, _ = rendezvous.Write(dir, rendezvous.Entry{
			PID:       55555,
			Address:   "127.0.0.1:22222",
			StartedAt: time.Now(),
		})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := waitForRendezvous(ctx, dir, 55555, WithStartedAfter(startedAfter))
	if err != nil {
		t.Fatalf("waitForRendezvous: %v", err)
	}
	if got.Address != "127.0.0.1:22222" {
		t.Errorf("matched stale entry: address=%q", got.Address)
	}
}

func TestSpawnDaemonReturnsWhenProcessExitsBeforeRendezvous(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-evener")
	script := fmt.Sprintf(`#!/bin/sh
echo 'evener serve: session creation: plugin initialization: resolving plugin dir "/Users/jesse/git/superpowers/superpowers": lstat /Users: no such file or directory' >&2
exit %d
`, cmdutil.ExitACPStartAuthRequired)
	writeFakeEvener(t, bin, script)
	started := time.Now()
	_, err := spawnDaemonWithProviderConfig(context.Background(), bin, filepath.Join(dir, "run"), hubcore.SpawnRequest{
		Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{Model: "openai/gpt-5.2"}},
	}, 60*time.Second, io.Discard, nil)
	if err == nil {
		t.Fatal("expected spawn error")
	}
	if !errors.Is(err, errExitedBeforeRendezvous) {
		t.Fatalf("error=%v", err)
	}
	// The worker already exited: nothing can answer a signal, so the launch
	// failure must not sit through the teardown grace the timeout path pays.
	if elapsed := time.Since(started); elapsed >= spawnStopGrace {
		t.Fatalf("early-exiting daemon delayed %v past its own exit", elapsed)
	}
	if spawnRefusedBeforeCreation(err, "") {
		t.Fatalf("native owner exit classified as a refused ACP start: %v", err)
	}
	if !strings.Contains(err.Error(), "plugin initialization: resolving plugin dir") {
		t.Fatalf("spawn error did not include daemon stderr: %v", err)
	}
}

// A harness that never started is a refused start, not an uncertain one: the
// process could not have received session/new, so the person's draft must stay
// retryable after the launcher's interpreter or binary is repaired. The auth
// refusal keeps its own code, and a worker that exited for any other reason
// before rendezvous stays uncertain.
func TestSpawnClassifiesANeverStartedACPWorkerAsRefusedBeforeCreation(t *testing.T) {
	t.Parallel()
	for _, code := range []int{cmdutil.ExitACPStartAuthRequired, cmdutil.ExitACPStartRefused} {
		dir := t.TempDir()
		bin := filepath.Join(dir, "fake-evener")
		script := fmt.Sprintf(`#!/bin/sh
echo 'evener serve: start ACP profile "fixture": harness process did not start' >&2
exit %d
`, code)
		writeFakeEvener(t, bin, script)
		_, err := spawnDaemonWithProviderConfig(context.Background(), bin, filepath.Join(dir, "run"), hubcore.SpawnRequest{
			Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{Model: "openai/gpt-5.2"}},
		}, 60*time.Second, io.Discard, nil)
		if err == nil {
			t.Fatal("expected spawn error")
		}
		if !errors.Is(err, errExitedBeforeRendezvous) {
			t.Fatalf("error=%v", err)
		}
		if !spawnRefusedBeforeCreation(err, "fixture") {
			t.Fatalf("exit %d not classified as a refused ACP start: %v", code, err)
		}
	}
}

// A worker still negotiating when the rendezvous deadline passes is stopped,
// and its own exit code is the account of whether the start created a session:
// a refusal code means none was, any other code leaves the outcome uncertain.
func TestSpawnClassifiesAStoppedACPWorkerByItsOwnExitCode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		code int
		want bool
	}{
		{"refusal code", cmdutil.ExitACPStartRefused, true},
		{"auth refusal code", cmdutil.ExitACPStartAuthRequired, true},
		{"any other code", 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			bin := filepath.Join(dir, "fake-evener")
			script := fmt.Sprintf("#!/bin/sh\ntrap 'exit %d' TERM\nwhile :; do sleep 0.05; done\n", tc.code)
			writeFakeEvener(t, bin, script)
			_, err := spawnDaemonWithProviderConfig(context.Background(), bin, filepath.Join(dir, "run"), hubcore.SpawnRequest{
				Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{Model: "openai/gpt-5.2"}},
			}, 500*time.Millisecond, io.Discard, nil)
			if !errors.Is(err, errRendezvousTimeout) {
				t.Fatalf("error=%v, want the rendezvous timeout", err)
			}
			if got := spawnRefusedBeforeCreation(err, "fixture"); got != tc.want {
				t.Fatalf("refused = %v, want %v: %v", got, tc.want, err)
			}
			if spawnRefusedBeforeCreation(err, "") {
				t.Fatalf("native owner stop classified as a refused ACP start: %v", err)
			}
		})
	}
}

// A hub launch fails for three different reasons and the message must name
// which: the child died first, the caller walked away, or the wait genuinely
// ran out of time. A daemon that fails validation and exits in milliseconds is
// not a timeout, and neither is a browser that navigates away mid-launch —
// saying either is a timeout sends an operator triaging it after a slow
// machine, a hung provider, or a too-short SpawnTimeout, none of which are
// involved. This is the first line surfaced for every hub launch failure,
// spawn and resume alike (katas 42ck, 0c3g).
//
// All three outcomes must stay inside diagnostic.HubFailureKeywords, the
// vocabulary the hub and its web client each classify these messages against
// to offer "Reconnect & retry" rather than a log to go read. The label is what
// changes; which family of failure this is does not.
func TestDaemonLaunchFailureNamesWhatActuallyHappened(t *testing.T) {
	t.Parallel()
	const exitsImmediately = `#!/bin/sh
echo 'evener serve: session sess_old is already running; send work to the live session or fork it' >&2
exit 1
`
	const neverRegisters = `#!/bin/sh
sleep 30
`
	launches := []struct {
		name string
		call func(ctx context.Context, evenerBinary, runDir string, timeout time.Duration) error
	}{
		{
			name: "spawn",
			call: func(ctx context.Context, evenerBinary, runDir string, timeout time.Duration) error {
				_, err := spawnDaemonWithProviderConfig(ctx, evenerBinary, runDir, hubcore.SpawnRequest{}, timeout, io.Discard, nil)
				return err
			},
		},
		{
			name: "resume",
			call: func(ctx context.Context, evenerBinary, runDir string, timeout time.Duration) error {
				_, err := resumeDaemon(ctx, evenerBinary, runDir, hubcore.ResumeRequest{SessionID: "sess_old"}, timeout, io.Discard)
				return err
			},
		},
	}
	// The outcomes a launch can end in. Each case names the one it must
	// report; the others must not be reported alongside it.
	launchOutcomes := []error{errExitedBeforeRendezvous, errRendezvousCanceled, errRendezvousTimeout}
	outcomes := []struct {
		name    string
		script  string
		timeout time.Duration
		// The context the hub hands the launch. Nil is an ordinary caller that
		// stays for the answer.
		callerCtx func() context.Context
		want      error
		// The child's own account of why, from its stderr.
		wantDetail string
	}{
		{
			// The wait returns as soon as the child exits, so the generous
			// timeout below is never reached — reaching it would itself be the
			// bug this case is about.
			name:       "child exits before rendezvous",
			script:     exitsImmediately,
			timeout:    60 * time.Second,
			want:       errExitedBeforeRendezvous,
			wantDetail: "is already running",
		},
		{
			// The caller's context is a live request context on both hub paths
			// — r.Context() on the REST resume, the websocket connection's ctx
			// on the RPC one — so a client that drops mid-launch cancels the
			// rendezvous wait. That is the caller walking away, not the machine
			// being slow, and the generous timeout below is never reached.
			name:    "caller abandons the request",
			script:  neverRegisters,
			timeout: 60 * time.Second,
			callerCtx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			want: errRendezvousCanceled,
		},
		{
			// A child that starts and never registers is the real timeout, and
			// it must keep saying so.
			name:    "child never registers",
			script:  neverRegisters,
			timeout: 20 * time.Millisecond,
			want:    errRendezvousTimeout,
		},
	}

	for _, launch := range launches {
		for _, tc := range outcomes {
			t.Run(launch.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				evenerBinary := filepath.Join(dir, "fake-evener")
				writeFakeEvener(t, evenerBinary, tc.script)

				ctx := context.Background()
				if tc.callerCtx != nil {
					ctx = tc.callerCtx()
				}
				err := launch.call(ctx, evenerBinary, filepath.Join(dir, "run"), tc.timeout)
				if err == nil {
					t.Fatal("launch succeeded, want a failure")
				}
				for _, outcome := range launchOutcomes {
					if errors.Is(err, outcome) != errors.Is(tc.want, outcome) {
						t.Fatalf("failure reports %v as %v, want only %v:\n%v", outcome, errors.Is(err, outcome), tc.want, err)
					}
				}
				if tc.wantDetail != "" && !strings.Contains(err.Error(), tc.wantDetail) {
					t.Fatalf("failure is missing the child's stderr %q:\n%v", tc.wantDetail, err)
				}
				if got := diagnostic.Classify(err.Error()).Source; got != diagnostic.SourceHub {
					t.Fatalf("diagnostic source=%q, want %q:\n%v", got, diagnostic.SourceHub, err)
				}
			})
		}
	}
}

func TestToEnvUsesExplicitConfigBeforeInheritedEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "parent-secret")
	t.Setenv("ANTHROPIC_API_KEY", "anthropic-parent-secret")

	env := launchconfig.ToEnv(launchconfig.EnvInputs{
		Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
			Env: map[string]string{"OPENROUTER_API_KEY": "configured-secret"},
		}},
		RunDir:    "/tmp/run",
		StateDir:  "/tmp/state",
		ParentEnv: os.Environ(),
	})
	got := envMap(env)

	if got["EVENER_HUB_SPAWNED"] != "1" {
		t.Fatalf("EVENER_HUB_SPAWNED=%q, want 1", got["EVENER_HUB_SPAWNED"])
	}
	if got["EVENER_RUN_DIR"] != "/tmp/run" {
		t.Fatalf("EVENER_RUN_DIR=%q, want /tmp/run", got["EVENER_RUN_DIR"])
	}
	if got["EVENER_STATE_DIR"] != "/tmp/state" {
		t.Fatalf("EVENER_STATE_DIR=%q, want /tmp/state", got["EVENER_STATE_DIR"])
	}
	if got["OPENROUTER_API_KEY"] != "configured-secret" {
		t.Fatalf("OPENROUTER_API_KEY=%q, want configured-secret", got["OPENROUTER_API_KEY"])
	}
	if got["ANTHROPIC_API_KEY"] != "anthropic-parent-secret" {
		t.Fatalf("ANTHROPIC_API_KEY was not inherited")
	}
}

// TestHubSpawnerSpawnAdoptsTheTokenTheDaemonPublishes pins the spawn contract:
// the child receives no bearer token, even one in the Hub's own environment,
// and the Hub dials with the token the child publishes in its rendezvous entry.
func TestHubSpawnerSpawnAdoptsTheTokenTheDaemonPublishes(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	tokenOut := filepath.Join(dir, "token.txt")
	t.Setenv("TOKEN_OUT", tokenOut)
	t.Setenv("EVENER_HUB_TOKEN", "hub-environment-token")
	bin := filepath.Join(dir, "fake-evener")
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
	  printf '{"protocol":"evener-appwire-v7","launch_flags":["api-log","peer-messaging"]}\n'
  exit 0
fi
if [ "$1" = "serve" ]; then
  printf 'token=%s' "$EVENER_HUB_TOKEN" > "$TOKEN_OUT"
  mkdir -p "$EVENER_RUN_DIR"
  cat > "$EVENER_RUN_DIR/$$.json" <<EOF
{"pid":$$,"address":"127.0.0.1:1","hub_token":"daemon-minted-token","started_at":"2999-01-01T00:00:00Z"}
EOF
  sleep 1
  exit 0
fi
exit 2
`
	writeFakeEvener(t, bin, script)

	cfg := DefaultConfig()
	cfg.SpawnTimeout = 2 * time.Second
	spawner := HubSpawner{Cfg: cfg, EvenerBinary: bin, RunDir: runDir}

	entry, err := spawner.Spawn(context.Background(), hubcore.SpawnRequest{
		Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{Model: "ollama/test"}},
		WorkingDir: dir,
		Provider:   "ollama",
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if entry.HubToken != "daemon-minted-token" {
		t.Fatalf("rendezvous hub token=%q, want the token the daemon published", entry.HubToken)
	}
	data, err := os.ReadFile(tokenOut)
	if err != nil {
		t.Fatalf("read token output: %v", err)
	}
	if string(data) != "token=" {
		t.Fatalf("child saw EVENER_HUB_TOKEN %q, want none", data)
	}
}

func TestSpawnPinsMCPOAuthStoreRootOverOverlay(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	envOut := filepath.Join(dir, "env.txt")
	t.Setenv("ENV_OUT", envOut)
	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "/parent-override")

	env := launchconfig.ToEnv(launchconfig.EnvInputs{
		Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{Env: map[string]string{
			"EVENER_MCP_OAUTH_STORE_ROOT": "/launch-override",
			"UNRELATED":                   "kept",
		}}},
		ParentEnv: []string{
			"EVENER_MCP_OAUTH_STORE_ROOT=/parent-a",
			"EVENER_MCP_OAUTH_STORE_ROOT=/parent-b",
		},
		MCPOAuthStoreRoot: "/pinned/store",
	})
	var pinnedEntries []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "EVENER_MCP_OAUTH_STORE_ROOT=") {
			pinnedEntries = append(pinnedEntries, kv)
		}
	}
	if len(pinnedEntries) != 1 || pinnedEntries[0] != "EVENER_MCP_OAUTH_STORE_ROOT=/pinned/store" {
		t.Fatalf("MCP OAuth store root entries = %q, want only the pinned value", pinnedEntries)
	}
	if !slices.Contains(env, "UNRELATED=kept") {
		t.Fatalf("unrelated launch env override was not preserved: %q", env)
	}

	bin := filepath.Join(dir, "fake-evener")
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
  printf '{"protocol":"evener-appwire-v7","launch_flags":["api-log","peer-messaging"]}\n'
  exit 0
fi
if [ "$1" = "serve" ]; then
  env > "$ENV_OUT"
  mkdir -p "$EVENER_RUN_DIR"
  cat > "$EVENER_RUN_DIR/$$.json" <<EOF
{"pid":$$,"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}
EOF
  sleep 1
  exit 0
fi
exit 2
`
	writeFakeEvener(t, bin, script)

	pinned := filepath.Join(dir, "host-state", "mcp-oauth")
	cfg := DefaultConfig()
	cfg.SpawnTimeout = 2 * time.Second
	spawner := HubSpawner{Cfg: cfg, EvenerBinary: bin, RunDir: runDir, MCPOAuthStoreRoot: pinned}

	if _, err := spawner.Spawn(context.Background(), hubcore.SpawnRequest{
		Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
			Model: "ollama/test",
			Env:   map[string]string{"EVENER_MCP_OAUTH_STORE_ROOT": "/launch-override"},
		}},
		WorkingDir: dir,
		Provider:   "ollama",
	}); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	spawnEnv := readEnvMap(t, envOut)
	if spawnEnv["EVENER_MCP_OAUTH_STORE_ROOT"] != pinned {
		t.Fatalf("spawn child EVENER_MCP_OAUTH_STORE_ROOT=%q, want %q", spawnEnv["EVENER_MCP_OAUTH_STORE_ROOT"], pinned)
	}

	resumeEnvOut := filepath.Join(dir, "resume-env.txt")
	t.Setenv("ENV_OUT", resumeEnvOut)
	if _, err := spawner.Resume(context.Background(), hubcore.ResumeRequest{
		SessionID: "01JRESUME",
		Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
			Model: "ollama/test",
			Env:   map[string]string{"EVENER_MCP_OAUTH_STORE_ROOT": "/launch-override"},
		}},
		WorkingDir: dir,
	}); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	resumeEnv := readEnvMap(t, resumeEnvOut)
	if resumeEnv["EVENER_MCP_OAUTH_STORE_ROOT"] != pinned {
		t.Fatalf("resume child EVENER_MCP_OAUTH_STORE_ROOT=%q, want %q", resumeEnv["EVENER_MCP_OAUTH_STORE_ROOT"], pinned)
	}

	ownerEnv := envMap(spawner.acpOwnerEnvironment(acpprofile.Profile{}, nil, filepath.Join(dir, "acp-state")))
	if ownerEnv["EVENER_MCP_OAUTH_STORE_ROOT"] != pinned {
		t.Fatalf("ACP owner EVENER_MCP_OAUTH_STORE_ROOT=%q, want %q", ownerEnv["EVENER_MCP_OAUTH_STORE_ROOT"], pinned)
	}
}

func readEnvMap(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read child env %s: %v", path, err)
	}
	return envMap(strings.Split(strings.TrimSpace(string(data)), "\n"))
}

func TestHubSpawnerSpawnUsesConfiguredXDGStateHomeForStateDir(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	workDir := filepath.Join(dir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stateHome := filepath.Join(dir, "xdg-state")
	argsOut := filepath.Join(dir, "args.txt")
	envOut := filepath.Join(dir, "env.txt")
	t.Setenv("ARGS_OUT", argsOut)
	t.Setenv("ENV_OUT", envOut)
	bin := filepath.Join(dir, "fake-evener")
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
	  printf '{"protocol":"evener-appwire-v7","launch_flags":["api-log","peer-messaging"]}\n'
  exit 0
fi
if [ "$1" = "serve" ]; then
  printf '%s\n' "$@" > "$ARGS_OUT"
  env > "$ENV_OUT"
  mkdir -p "$EVENER_RUN_DIR"
  cat > "$EVENER_RUN_DIR/$$.json" <<EOF
{"pid":$$,"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}
EOF
  sleep 1
  exit 0
fi
exit 2
`
	writeFakeEvener(t, bin, script)

	cfg := DefaultConfig()
	cfg.SpawnTimeout = 2 * time.Second
	cfg.StateGlob = filepath.Join(stateHome, "evener", "projects", "*")
	hubStateRoot := filepath.Join(dir, "hub-state")
	cfg.HubStateRoot = hubStateRoot
	spawner := HubSpawner{Cfg: cfg, EvenerBinary: bin, RunDir: runDir}

	if _, err := spawner.Spawn(context.Background(), hubcore.SpawnRequest{
		Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
			Model: "ollama/test",
			Env:   map[string]string{"XDG_STATE_HOME": stateHome},
		}},
		WorkingDir: workDir,
		Provider:   "ollama",
	}); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	argsData, err := os.ReadFile(argsOut)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	stateDir := argValue(strings.Fields(string(argsData)), "--state-dir")
	wantPrefix := filepath.Join(stateHome, "evener", "projects") + string(os.PathSeparator)
	if !strings.HasPrefix(stateDir, wantPrefix) {
		t.Fatalf("--state-dir=%q, want under %q\nargs:\n%s", stateDir, wantPrefix, argsData)
	}
	envData, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("read env: %v", err)
	}
	env := envMap(strings.Split(strings.TrimSpace(string(envData)), "\n"))
	if env["XDG_STATE_HOME"] != stateHome {
		t.Fatalf("child XDG_STATE_HOME=%q, want %q", env["XDG_STATE_HOME"], stateHome)
	}
	if env["EVENER_STATE_DIR"] != stateDir {
		t.Fatalf("child EVENER_STATE_DIR=%q, want %q", env["EVENER_STATE_DIR"], stateDir)
	}
	if env["EVENER_HUB_STATE_ROOT"] != hubStateRoot {
		t.Fatalf("child EVENER_HUB_STATE_ROOT=%q, want %q", env["EVENER_HUB_STATE_ROOT"], hubStateRoot)
	}
}

func argValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func TestHubSpawnerListsModelsFromEvenerLaunchContract(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin := filepath.Join(dir, "fake-evener")
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
	  printf '{"protocol":"evener-appwire-v7","models":[{"provider":"openai","model":"gpt-5.5"}]}\n'
  exit 0
fi
exit 2
`
	writeFakeEvener(t, bin, script)

	spawner := HubSpawner{Cfg: DefaultConfig(), EvenerBinary: bin, RunDir: runDir}

	models, err := spawner.ListLaunchModels(context.Background())
	if err != nil {
		t.Fatalf("ListLaunchModels: %v", err)
	}
	if len(models) != 1 || models[0].Provider != "openai" || models[0].Model != "gpt-5.5" {
		t.Fatalf("models=%+v", models)
	}
}

// TestListEvenerLaunchModelContractCarriesModelFacts: the launch contract's
// models are the picker's primary source and the spawn composer's inputs, so
// the facts a child's contract states must survive the hub's parse instead of
// being flattened to provider/model.
func TestListEvenerLaunchModelContractCarriesModelFacts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		contract string
		check    func(t *testing.T, resp appwire.ModelListResponse)
	}{
		{
			// The launch contract's models are the picker's primary source, so a
			// resolved row's registry warning (a global-only model under a regional
			// Vertex location) must survive the parse instead of being flattened to
			// provider/model.
			name:     "warnings survive",
			contract: `{"protocol":"` + appwire.ProtocolVersion + `","models":[{"provider":"vertex","model":"gemini-3.5-flash","warnings":["regional Vertex location \\"us-central1\\" does not serve Gemini 3 or later; use global, us, or eu for gemini-3.5-flash"]}]}`,
			check: func(t *testing.T, resp appwire.ModelListResponse) {
				if len(resp.Data) != 1 {
					t.Fatalf("data=%+v, want one model", resp.Data)
				}
				got := resp.Data[0]
				if got.Provider != "vertex" || got.Model != "gemini-3.5-flash" {
					t.Fatalf("descriptor=%+v", got)
				}
				if !slices.ContainsFunc(got.Warnings, func(w string) bool {
					return strings.Contains(w, "regional Vertex location")
				}) {
					t.Fatalf("warnings=%v, want the regional-location note", got.Warnings)
				}
			},
		},
		{
			// The launch contract's instance-default marker decides whether
			// onboarding may adopt a model automatically, so the child's JSON must
			// survive the parse instead of being flattened to provider/model.
			name:     "instance default survives",
			contract: `{"protocol":"` + appwire.ProtocolVersion + `","models":[{"provider":"team","model":"chosen","instanceDefault":true},{"provider":"team","model":"first"}]}`,
			check: func(t *testing.T, resp appwire.ModelListResponse) {
				if len(resp.Data) != 2 {
					t.Fatalf("data=%+v, want two models", resp.Data)
				}
				if got := resp.Data[0]; got.Provider != "team" || got.Model != "chosen" || !got.InstanceDefault {
					t.Fatalf("descriptor=%+v, want team/chosen marked as the instance default", got)
				}
				if got := resp.Data[1]; got.Provider != "team" || got.Model != "first" || got.InstanceDefault {
					t.Fatalf("descriptor=%+v, want team/first unmarked", got)
				}
			},
		},
		{
			// The contract's rows are appwire.ModelDescriptor, and a capability the
			// child's contract states — context window, token limits, tools, vision,
			// costs — must survive the hub's parse into the composer's model list,
			// not be rebuilt down to a hand-maintained subset that silently drops
			// whatever was not re-listed (the failure mode behind 52315a95de, fixed
			// wholesale).
			name:     "every stated capability survives",
			contract: `{"protocol":"` + appwire.ProtocolVersion + `","models":[{"provider":"team","model":"glm-5.3","contextWindow":200000,"maxInputTokens":190000,"maxOutputTokens":32000,"supportsTools":true,"supportsVision":true,"inputCostPerMillion":3,"outputCostPerMillion":15}]}`,
			check: func(t *testing.T, resp appwire.ModelListResponse) {
				if len(resp.Data) != 1 {
					t.Fatalf("data=%+v, want one model", resp.Data)
				}
				got := resp.Data[0]
				if got.ContextWindow == nil || *got.ContextWindow != 200000 {
					t.Fatalf("contextWindow=%v, want the stated 200000", got.ContextWindow)
				}
				if got.MaxInputTokens == nil || *got.MaxInputTokens != 190000 {
					t.Fatalf("maxInputTokens=%v, want the stated 190000", got.MaxInputTokens)
				}
				if got.MaxOutputTokens == nil || *got.MaxOutputTokens != 32000 {
					t.Fatalf("maxOutputTokens=%v, want the stated 32000", got.MaxOutputTokens)
				}
				if got.SupportsTools == nil || !*got.SupportsTools {
					t.Fatalf("supportsTools=%v, want the stated tools support", got.SupportsTools)
				}
				if got.SupportsVision == nil || !*got.SupportsVision {
					t.Fatalf("supportsVision=%v, want the stated vision support", got.SupportsVision)
				}
				if got.InputCostPerMillion == nil || *got.InputCostPerMillion != 3 {
					t.Fatalf("inputCostPerMillion=%v, want the stated 3", got.InputCostPerMillion)
				}
				if got.OutputCostPerMillion == nil || *got.OutputCostPerMillion != 15 {
					t.Fatalf("outputCostPerMillion=%v, want the stated 15", got.OutputCostPerMillion)
				}
			},
		},
		{
			// The spawn composer builds its effort options from the served
			// descriptor's ladder (catalogEffortLevels), so the child's
			// reasoning-effort facts must survive the parse instead of being flattened
			// to provider/model - a flattened row falls back to a generic ladder, and
			// the composer's levels stop matching the running session's.
			name:     "effort levels survive",
			contract: `{"protocol":"` + appwire.ProtocolVersion + `","models":[{"provider":"lunaroute","model":"glm-5.3","reasoningEffortLevels":["low","high","max"],"supportsReasoning":true},{"provider":"lunaroute","model":"plain"}]}`,
			check: func(t *testing.T, resp appwire.ModelListResponse) {
				if len(resp.Data) != 2 {
					t.Fatalf("data=%+v, want two models", resp.Data)
				}
				glm := resp.Data[0]
				if glm.Provider != "lunaroute" || glm.Model != "glm-5.3" {
					t.Fatalf("descriptor=%+v, want lunaroute/glm-5.3", glm)
				}
				if !slices.Equal(glm.ReasoningEffortLevels, []string{"low", "high", "max"}) {
					t.Fatalf("reasoningEffortLevels=%v, want the ladder the contract carried", glm.ReasoningEffortLevels)
				}
				if glm.SupportsReasoning == nil || !*glm.SupportsReasoning {
					t.Fatalf("supportsReasoning=%v, want the carried capability", glm.SupportsReasoning)
				}
				plain := resp.Data[1]
				if len(plain.ReasoningEffortLevels) != 0 || plain.SupportsReasoning != nil {
					t.Fatalf("plain carries no reasoning facts the contract did not state: %+v", plain)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			bin := filepath.Join(dir, "fake-evener")
			writeFakeEvener(t, bin, fakeEvenerScript("  printf '"+tc.contract+`\n'
  exit 0
`, ""))

			resp, err := listEvenerLaunchModelContract(context.Background(), bin, nil)
			if err != nil {
				t.Fatalf("listEvenerLaunchModelContract: %v", err)
			}
			tc.check(t, resp)
		})
	}
}

// TestListEvenerLaunchModelContractCarriesWarnings: the launch contract's
// models are the picker's primary source, so a resolved row's registry warning
// (a global-only model under a regional Vertex location) must survive the
// parse instead of being flattened to provider/model.
func TestListEvenerLaunchModelContractCarriesWarnings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-evener")
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
	  printf '{"protocol":"evener-appwire-v7","models":[{"provider":"vertex","model":"gemini-3.5-flash","warnings":["regional Vertex location \\"us-central1\\" does not serve Gemini 3 or later; use global, us, or eu for gemini-3.5-flash"]}]}\n'
  exit 0
fi
exit 2
`
	writeFakeEvener(t, bin, script)

	resp, err := listEvenerLaunchModelContract(context.Background(), bin, nil)
	if err != nil {
		t.Fatalf("listEvenerLaunchModelContract: %v", err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("data=%+v, want one model", resp.Data)
	}
	got := resp.Data[0]
	if got.Provider != "vertex" || got.Model != "gemini-3.5-flash" {
		t.Fatalf("descriptor=%+v", got)
	}
	if !slices.ContainsFunc(got.Warnings, func(w string) bool {
		return strings.Contains(w, "regional Vertex location")
	}) {
		t.Fatalf("warnings=%v, want the regional-location note", got.Warnings)
	}
}

// TestListEvenerLaunchModelContractCarriesInstanceDefault: the launch
// contract's instance-default marker decides whether onboarding may adopt a
// model automatically, so the child's JSON must survive the parse instead of
// being flattened to provider/model.
func TestListEvenerLaunchModelContractCarriesInstanceDefault(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-evener")
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
	  printf '{"protocol":"evener-appwire-v7","models":[{"provider":"team","model":"chosen","instanceDefault":true},{"provider":"team","model":"first"}]}\n'
  exit 0
fi
exit 2
`
	writeFakeEvener(t, bin, script)

	resp, err := listEvenerLaunchModelContract(context.Background(), bin, nil)
	if err != nil {
		t.Fatalf("listEvenerLaunchModelContract: %v", err)
	}
	if len(resp.Data) != 2 {
		t.Fatalf("data=%+v, want two models", resp.Data)
	}
	if got := resp.Data[0]; got.Provider != "team" || got.Model != "chosen" || !got.InstanceDefault {
		t.Fatalf("descriptor=%+v, want team/chosen marked as the instance default", got)
	}
	if got := resp.Data[1]; got.Provider != "team" || got.Model != "first" || got.InstanceDefault {
		t.Fatalf("descriptor=%+v, want team/first unmarked", got)
	}
}

// TestListEvenerLaunchModelContractCarriesEveryDescriptorCapability: the
// contract's rows are appwire.ModelDescriptor, and a capability the child's
// contract states — context window, token limits, tools, vision, costs — must
// survive the hub's parse into the composer's model list, not be rebuilt down
// to a hand-maintained subset that silently drops whatever was not re-listed
// (the failure mode behind 52315a95de, fixed wholesale).
func TestListEvenerLaunchModelContractCarriesEveryDescriptorCapability(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-evener")
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
	  printf '{"protocol":"evener-appwire-v7","models":[{"provider":"team","model":"glm-5.3","contextWindow":200000,"maxInputTokens":190000,"maxOutputTokens":32000,"supportsTools":true,"supportsVision":true,"inputCostPerMillion":3,"outputCostPerMillion":15}]}\n'
	  exit 0
fi
exit 2
`
	writeFakeEvener(t, bin, script)

	resp, err := listEvenerLaunchModelContract(context.Background(), bin, nil)
	if err != nil {
		t.Fatalf("listEvenerLaunchModelContract: %v", err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("data=%+v, want one model", resp.Data)
	}
	got := resp.Data[0]
	if got.ContextWindow == nil || *got.ContextWindow != 200000 {
		t.Fatalf("contextWindow=%v, want the stated 200000", got.ContextWindow)
	}
	if got.MaxInputTokens == nil || *got.MaxInputTokens != 190000 {
		t.Fatalf("maxInputTokens=%v, want the stated 190000", got.MaxInputTokens)
	}
	if got.MaxOutputTokens == nil || *got.MaxOutputTokens != 32000 {
		t.Fatalf("maxOutputTokens=%v, want the stated 32000", got.MaxOutputTokens)
	}
	if got.SupportsTools == nil || !*got.SupportsTools {
		t.Fatalf("supportsTools=%v, want the stated tools support", got.SupportsTools)
	}
	if got.SupportsVision == nil || !*got.SupportsVision {
		t.Fatalf("supportsVision=%v, want the stated vision support", got.SupportsVision)
	}
	if got.InputCostPerMillion == nil || *got.InputCostPerMillion != 3 {
		t.Fatalf("inputCostPerMillion=%v, want the stated 3", got.InputCostPerMillion)
	}
	if got.OutputCostPerMillion == nil || *got.OutputCostPerMillion != 15 {
		t.Fatalf("outputCostPerMillion=%v, want the stated 15", got.OutputCostPerMillion)
	}
}

// TestListEvenerLaunchModelContractCarriesEffortLevels: the spawn composer
// builds its effort options from the served descriptor's ladder
// (catalogEffortLevels), so the child's reasoning-effort facts must survive
// the parse instead of being flattened to provider/model - a flattened row
// falls back to a generic ladder, and the composer's levels stop matching the
// running session's.
func TestListEvenerLaunchModelContractCarriesEffortLevels(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-evener")
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
	  printf '{"protocol":"evener-appwire-v7","models":[{"provider":"lunaroute","model":"glm-5.3","reasoningEffortLevels":["low","high","max"],"supportsReasoning":true},{"provider":"lunaroute","model":"plain"}]}\n'
  exit 0
fi
exit 2
`
	writeFakeEvener(t, bin, script)

	resp, err := listEvenerLaunchModelContract(context.Background(), bin, nil)
	if err != nil {
		t.Fatalf("listEvenerLaunchModelContract: %v", err)
	}
	if len(resp.Data) != 2 {
		t.Fatalf("data=%+v, want two models", resp.Data)
	}
	glm := resp.Data[0]
	if glm.Provider != "lunaroute" || glm.Model != "glm-5.3" {
		t.Fatalf("descriptor=%+v, want lunaroute/glm-5.3", glm)
	}
	if !slices.Equal(glm.ReasoningEffortLevels, []string{"low", "high", "max"}) {
		t.Fatalf("reasoningEffortLevels=%v, want the ladder the contract carried", glm.ReasoningEffortLevels)
	}
	if glm.SupportsReasoning == nil || !*glm.SupportsReasoning {
		t.Fatalf("supportsReasoning=%v, want the carried capability", glm.SupportsReasoning)
	}
	plain := resp.Data[1]
	if len(plain.ReasoningEffortLevels) != 0 || plain.SupportsReasoning != nil {
		t.Fatalf("plain carries no reasoning facts the contract did not state: %+v", plain)
	}
}

func TestValidateEvenerLaunchContractRejectsIncompatibleProtocolBinary(t *testing.T) {
	evenerBinary := filepath.Join(t.TempDir(), "old-evener")
	writeFakeEvener(t, evenerBinary, `#!/bin/sh
case " $* " in
	  *" --protocol evener-appwire-v7 "*)
    printf '{"protocol":"evener-appwire-v2"}\n'
    exit 0
    ;;
esac
echo 'unsupported appwire protocol' >&2
exit 2
`)

	err := validateEvenerLaunchContract(context.Background(), evenerBinary, "", nil)
	if err == nil {
		t.Fatal("validateEvenerLaunchContract accepted an evener-appwire-v2 child binary")
	}
	assertHubLaunchError(t, err)
}

// A launch-check that never produced a verdict was stopped for one of two
// unrelated reasons — the evenerLaunchCheckTimeout budget ran out, or the caller
// that asked for the answer went away — and checkCtx.Err() is non-nil for both.
// Calling the second one a timeout sends an operator triaging it after a slow
// machine or a hung `evener launch-check`, when nothing was slow and nobody is
// waiting for the answer any more (kata zg02).
//
// This is the FIRST place a mid-launch cancellation lands. The launch-check runs
// ahead of the rendezvous wait 0c3g covers and carries its own budget, so it is
// the message an operator actually sees when a client drops mid-launch.
//
// Every outcome stays an appwire.HubLaunchError. That is the discriminator each
// surface keys off — the web client's isHubLaunchError (protocol/errors.ts) and
// the TUI notice panel both read evenerErrorInfo "hubLaunch" to headline the
// failure "Couldn't start this session" — so the label is what changes and the
// family of failure is not. Unlike the daemon launch failures of 42ck and 0c3g,
// these strings are never keyword-classified: no surface runs
// diagnostic.Classify over them, because the structured error carries the
// attribution instead.
func TestEvenerLaunchCheckFailureNamesWhatActuallyHappened(t *testing.T) {
	t.Parallel()
	const neverAnswers = `#!/bin/sh
sleep 30
`
	const rejectsTheLaunch = `#!/bin/sh
echo 'unknown provider: openrouter' >&2
exit 2
`
	checks := []struct {
		name string
		call func(ctx context.Context, evenerBinary string) error
	}{
		{
			name: "validate",
			call: func(ctx context.Context, evenerBinary string) error {
				return validateEvenerLaunchContract(ctx, evenerBinary, "openrouter/free", nil)
			},
		},
		{
			name: "models",
			call: func(ctx context.Context, evenerBinary string) error {
				_, err := listEvenerLaunchModelContract(ctx, evenerBinary, nil)
				return err
			},
		},
	}
	outcomes := []struct {
		name   string
		script string
		// The context the hub hands the check. Every hub path that reaches one
		// passes a live request context: r.Context() on the REST resume, the
		// websocket connection's ctx on the RPC one.
		callerCtx func(t *testing.T) context.Context
		want      error
	}{
		{
			// A browser that navigates away, a dropped connection, or a
			// keepalive that gives up cancels the check without any budget
			// having elapsed. Nobody was slow; the requester simply left.
			name:   "caller abandons the request",
			script: neverAnswers,
			callerCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				t.Cleanup(cancel)
				return ctx
			},
			want: errLaunchCheckCanceled,
		},
		{
			// A check that starts and never answers is the real timeout, and it
			// must keep saying so. A deadline the caller brought with it is the
			// same thing as the hub's own budget — time genuinely ran out —
			// which is why this drives the branch through the caller's context
			// rather than waiting out evenerLaunchCheckTimeout.
			name:   "the check never answers",
			script: neverAnswers,
			callerCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
				t.Cleanup(cancel)
				return ctx
			},
			want: errLaunchCheckTimedOut,
		},
		{
			// The control: a check that ran, answered, and refused the launch is
			// neither of the above, and none of the three may borrow another's
			// label.
			name:   "the check refuses the launch",
			script: rejectsTheLaunch,
			want:   errLaunchCheckFailed,
		},
	}
	checkOutcomes := []error{errLaunchCheckCanceled, errLaunchCheckTimedOut, errLaunchCheckFailed}

	for _, check := range checks {
		for _, tc := range outcomes {
			t.Run(check.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				evenerBinary := filepath.Join(t.TempDir(), "fake-evener")
				writeFakeEvener(t, evenerBinary, tc.script)

				ctx := context.Background()
				if tc.callerCtx != nil {
					ctx = tc.callerCtx(t)
				}
				err := check.call(ctx, evenerBinary)
				assertHubLaunchError(t, err)
				for _, outcome := range checkOutcomes {
					if errors.Is(err, outcome) != errors.Is(tc.want, outcome) {
						t.Fatalf("failure reports %v as %v, want only %v:\n%v", outcome, errors.Is(err, outcome), tc.want, err)
					}
				}
			})
		}
	}
}

func TestValidateEvenerLaunchContractRejectsUnsupportedProvider(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-evener")
	writeFakeEvener(t, bin, "#!/bin/sh\necho 'unknown provider: openrouter' >&2\nexit 2\n")
	err := validateEvenerLaunchContract(context.Background(), bin, "openrouter/free", envFromMap(map[string]string{}))
	assertHubLaunchError(t, err)
	if !errors.Is(err, errLaunchCheckFailed) {
		t.Fatalf("error=%v", err)
	}
}

func TestValidateEvenerLaunchContractMissingBinaryReturnsStructuredDiagnostic(t *testing.T) {
	err := validateEvenerLaunchContract(context.Background(), filepath.Join(t.TempDir(), "missing-evener"), "openai/gpt-5", envFromMap(map[string]string{}))
	assertHubLaunchError(t, err)
	if !errors.Is(err, errLaunchCheckFailed) {
		t.Fatalf("error=%v", err)
	}
}

func TestRedactEnvSecretsKeepsShortSensitiveValues(t *testing.T) {
	got := redactEnvSecrets("evener launch-check exited with code 1", envFromMap(map[string]string{
		"EVENER_HUB_TOKEN": "1",
	}))
	if got != "evener launch-check exited with code 1" {
		t.Fatalf("diagnostic=%q", got)
	}
}

func TestResolveEvenerStateDirMatchesServeDefaultForWorkingDir(t *testing.T) {
	dir := t.TempDir()
	got, err := resolveEvenerStateDir(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := filepath.Join(os.Getenv("XDG_STATE_HOME"), "evener", "projects")
	if !strings.HasPrefix(got, wantPrefix) {
		t.Fatalf("state dir=%q, want prefix %q", got, wantPrefix)
	}
}

// TestResolveEvenerStateDirLinkedWorktreeSameAsMain proves the fix for the bug
// described in
// docs/superpowers/specs/2026-07-02-native-worktree-tools-design.md §1
// ("Runtime state keying at launch"): resolveEvenerStateDirWithStateHome (the
// path that computes req.StateDir for every hub-spawned evener session) used
// to key off the raw workDir, so for an origin-less repo, spawning from a
// linked worktree computed a different session state dir than spawning from
// the main checkout — the same class of bug Task 3 already fixed in
// cmdutil.DefaultProjectStateDir for `evener run`/`evener serve`.
func TestResolveEvenerStateDirLinkedWorktreeSameAsMain(t *testing.T) {
	main, wt := gittest.NewLinkedWorktree(t)

	mainDir, err := resolveEvenerStateDir(main, "")
	if err != nil {
		t.Fatal(err)
	}
	wtDir, err := resolveEvenerStateDir(wt, "")
	if err != nil {
		t.Fatal(err)
	}

	if mainDir != wtDir {
		t.Errorf("state dir differs between main root and linked worktree:\n  main = %q\n  wt   = %q", mainDir, wtDir)
	}
}

// TestResolveEvenerStateDirNotInRepoFallsBackToWorkDir covers the
// not-in-a-repo case: ResolveMainRepoRootLocal returns "" and the state dir
// must key off workDir unchanged, matching pre-existing (pre-fix) behavior
// for non-git directories. The path must land under the state home it was
// given, named by the project id workDir resolves to, and two distinct
// non-repo dirs must not share one.
func TestResolveEvenerStateDirNotInRepoFallsBackToWorkDir(t *testing.T) {
	workDir := t.TempDir()
	other := t.TempDir()
	stateHome := t.TempDir()

	project, got, err := resolveEvenerStateDirWithProject(workDir, "", stateHome)
	if err != nil {
		t.Fatal(err)
	}
	if project.ID == "" {
		t.Fatalf("resolveEvenerStateDir(%q) resolved no project id for a non-repo dir", workDir)
	}
	if want := filepath.Join(stateHome, "evener", "projects", project.ID); got != want {
		t.Errorf("state dir = %q, want %q", got, want)
	}
	otherDir, err := resolveEvenerStateDirWithStateHome(other, "", stateHome)
	if err != nil {
		t.Fatal(err)
	}
	if got == otherDir {
		t.Errorf("resolveEvenerStateDir collided for distinct non-repo workDirs %q and %q: %q", workDir, other, got)
	}
}

// newSpawnGateRegistry builds a hermetic registry holding exactly the named
// instances, resolved against an env and a state root the test owns, and
// wraps it in the holder the spawn gate reads. A caller that hands this
// registry to a hub fixture passes the store that fixture writes through
// evener/auth/apiKey, so the two resolve the same credentials; the spawn-gate
// callers that read no store at all pass none.
func newSpawnGateRegistry(t *testing.T, stateRoot string, env map[string]string, instances map[string]registry.Provider, creds ...*credentials.Store) *hubcore.ProviderRegistry {
	t.Helper()
	var store *credentials.Store
	if len(creds) > 0 {
		store = creds[0]
	}
	holder := hubcore.NewProviderRegistry(func(extra ...registry.Option) (*registry.Registry, *credentials.Store, error) {
		opts := []registry.Option{
			registry.WithOffline(true),
			registry.WithoutCache(),
			registry.WithNoUserLayer(),
			registry.WithStateRoot(stateRoot),
			registry.WithEnv(func(name string) (string, bool) {
				v, ok := env[name]
				return v, ok
			}),
			registry.WithInstances(instances),
		}
		if store != nil {
			opts = append(opts, registry.WithCredentials(cmdutil.StoreCredentialSource{Store: store}))
		}
		r, err := registry.Load(append(opts, extra...)...)
		return r, store, err
	})
	if err := holder.Reload(); err != nil {
		t.Fatalf("registry: %v", err)
	}
	return holder
}

// writeCodexOAuthRecord writes a usable Codex OAuth record for instanceName
// where the registry looks for one: <stateRoot>/auth/<instance>.json.
func writeCodexOAuthRecord(t *testing.T, stateRoot, instanceName string) {
	t.Helper()
	if err := authopenai.SaveAuth(stateRoot, instanceName, authopenai.AuthRecord{
		Version:      1,
		Provider:     "openai",
		Source:       authopenai.AuthSourceOAuth,
		ObtainedAt:   time.Now().Add(-time.Minute),
		TokenType:    "Bearer",
		Scope:        "openid profile email offline_access",
		AccessToken:  "oauth-access-token",
		RefreshToken: "oauth-refresh-token",
		Expiry:       time.Now().Add(time.Hour),
		Email:        "work@example.com",
	}); err != nil {
		t.Fatalf("SaveAuth: %v", err)
	}
}

// TestValidateProviderCredentials_CodexInstanceOAuth puts the spawn gate on
// the Codex transport: the record at auth/<instance>.json is the credential,
// and without it the refusal names the login command the registry's warning
// carries (spec §9.5, §11.3).
func TestValidateProviderCredentials_CodexInstanceOAuth(t *testing.T) {
	for _, tt := range []struct {
		name      string
		hasRecord bool
	}{
		{name: "with an OAuth record", hasRecord: true},
		{name: "without an OAuth record"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stateRoot := t.TempDir()
			if tt.hasRecord {
				writeCodexOAuthRecord(t, stateRoot, "work")
			}
			reg := newSpawnGateRegistry(t, stateRoot, nil, map[string]registry.Provider{
				"work": {Base: "openai-codex"},
			})
			err := validateProviderCredentials("work", "", reg)
			if tt.hasRecord {
				if err != nil {
					t.Fatalf("validateProviderCredentials(work) with auth/work.json: %v", err)
				}
				return
			}
			assertHubLaunchError(t, err)
			if refusal, ok := errors.AsType[*launchCredentialError](err); !ok || refusal.target != "work" || refusal.scheme != registry.AuthOAuthOpenAICodex {
				t.Fatalf("the refusal judges work's Codex sign-in: %v", err)
			}
		})
	}
}

// TestValidateProviderCredentials_AuthSchemesNeedingNothing covers the two
// schemes that have no credential to look for: auth = none and
// optional-bearer both launch with nothing configured (spec §11.3).
func TestValidateProviderCredentials_AuthSchemesNeedingNothing(t *testing.T) {
	for _, auth := range []string{registry.AuthNone, registry.AuthOptionalBearer} {
		t.Run(auth, func(t *testing.T) {
			reg := newSpawnGateRegistry(t, t.TempDir(), nil, map[string]registry.Provider{
				"local": {
					Base:      "openai-compatible",
					Transport: registry.Transport{BaseURL: "http://127.0.0.1:11434/v1", Auth: auth},
				},
			})
			if err := validateProviderCredentials("local", "", reg); err != nil {
				t.Fatalf("validateProviderCredentials(local) with auth = %q: %v", auth, err)
			}
		})
	}
}

// TestValidateProviderCredentials_ResolvedKeyPasses walks the credential
// sources an instance can launch with, and the empty environment that
// refuses it.
func TestValidateProviderCredentials_ResolvedKeyPasses(t *testing.T) {
	for _, tt := range []struct {
		name     string
		provider registry.Provider
		env      map[string]string
		wantErr  bool
	}{
		{
			name:     "inline api_key",
			provider: registry.Provider{Base: "anthropic", APIKey: "sk-inline-key"},
		},
		{
			// The credential follows the scheme's auth header, and the
			// anthropic base sends x-api-key.
			name:     "credential header",
			provider: registry.Provider{Base: "anthropic", CredentialHeaders: map[string]string{"x-api-key": "$GATEWAY_KEY"}},
			env:      map[string]string{"GATEWAY_KEY": "gk"},
		},
		{
			name:     "named api_key_env",
			provider: registry.Provider{Base: "anthropic", APIKeyEnv: []string{"WORK_KEY"}},
			env:      map[string]string{"WORK_KEY": "wk"},
		},
		{
			name:     "no credential anywhere",
			provider: registry.Provider{Base: "anthropic", APIKeyEnv: []string{"WORK_KEY"}},
			wantErr:  true,
		},
		{
			name:     "credential header whose variable is unset",
			provider: registry.Provider{Base: "anthropic", CredentialHeaders: map[string]string{"x-api-key": "$GATEWAY_KEY"}},
			wantErr:  true,
		},
		{
			// The credential follows the scheme's auth header: anthropic
			// sends x-api-key, so an Authorization entry is a plain header
			// and authors no credential for the gate to pass.
			name:     "authorization entry under an x-api-key scheme",
			provider: registry.Provider{Base: "anthropic", CredentialHeaders: map[string]string{"Authorization": "Bearer $GATEWAY_KEY"}},
			env:      map[string]string{"GATEWAY_KEY": "gk"},
			wantErr:  true,
		},
		{
			// The gate judges the launch a bare instance name makes, so the
			// default model row's auth_header override carries the credential
			// even when the provider-level header names another slot.
			name: "default row's auth_header override",
			provider: registry.Provider{
				Base:              "anthropic",
				CredentialHeaders: map[string]string{"Authorization": "Bearer $GATEWAY_KEY"},
				DefaultModel:      "house-model",
				Models: map[string]registry.Model{
					"house-model": {Transport: &registry.Transport{AuthHeader: "Authorization"}},
				},
			},
			env: map[string]string{"GATEWAY_KEY": "gk"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reg := newSpawnGateRegistry(t, t.TempDir(), tt.env, map[string]registry.Provider{"work": tt.provider})
			err := validateProviderCredentials("work", "", reg)
			if tt.wantErr {
				assertHubLaunchError(t, err)
				if refusal, ok := errors.AsType[*launchCredentialError](err); !ok || refusal.target != "work" {
					t.Fatalf("the refusal names the instance: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateProviderCredentials(work): %v", err)
			}
		})
	}
}

// TestValidateProviderCredentials_EndpointStop is spec §10's rule at the
// spawn gate: an instance with its own base_url never inherits the vendor
// key, so a launch that would 401 is refused before the daemon starts.
func TestValidateProviderCredentials_EndpointStop(t *testing.T) {
	env := map[string]string{"ANTHROPIC_API_KEY": "vendor-key"}
	reg := newSpawnGateRegistry(t, t.TempDir(), env, map[string]registry.Provider{
		"gateway": {Base: "anthropic", Transport: registry.Transport{BaseURL: "https://gw.example.test/v1"}},
	})
	err := validateProviderCredentials("gateway", "", reg)
	assertHubLaunchError(t, err)
	if refusal, ok := errors.AsType[*launchCredentialError](err); !ok || refusal.target != "gateway" {
		t.Fatalf("the refusal names the gateway instance: %v", err)
	}
}

// TestValidateProviderCredentials_CuratedImplicitWithoutCredential covers the
// name that is a curated implicit provider but has no credential in this
// environment, so it never became an instance: the refusal names the way in,
// and which way in depends on how the provider authenticates. The Codex
// transport reads no key at all (spec §5.1), so telling a fresh install to
// "export one of" its empty api_key_env list is advice that cannot work.
func TestValidateProviderCredentials_CuratedImplicitWithoutCredential(t *testing.T) {
	for _, tt := range []struct {
		provider   string
		want       launchRemedy
		wantKeyEnv []string
	}{
		{provider: "groq", want: remedyAPIKey, wantKeyEnv: []string{"GROQ_API_KEY"}},
		{provider: "openai-codex", want: remedyCodexLogin},
	} {
		t.Run(tt.provider, func(t *testing.T) {
			reg := newSpawnGateRegistry(t, t.TempDir(), nil, nil)
			err := validateProviderCredentials(tt.provider, "", reg)
			assertHubLaunchError(t, err)
			refusal, ok := errors.AsType[*launchCredentialError](err)
			if !ok || refusal.target != tt.provider || refusal.remedy != tt.want || !slices.Equal(refusal.keyEnv, tt.wantKeyEnv) {
				t.Fatalf("the refusal names the way in (remedy %v, key variables %v): %v", tt.want, tt.wantKeyEnv, err)
			}
		})
	}

	// A signed-out Copilot launch must offer its device sign-in, not a key the
	// transport never reads.
	t.Run("github-copilot", func(t *testing.T) {
		reg := newSpawnGateRegistry(t, t.TempDir(), nil, nil)
		err := validateProviderCredentials("github-copilot", "", reg)
		assertHubLaunchError(t, err)
		refusal, ok := errors.AsType[*launchCredentialError](err)
		if !ok || refusal.target != "github-copilot" || refusal.scheme != registry.AuthOAuthGitHubCopilot {
			t.Fatalf("the refusal judges github-copilot's Copilot sign-in: %v", err)
		}
		if refusal.remedy != remedyCopilotLogin {
			t.Fatalf("the refusal offers the Copilot device sign-in (remedy %v): %v", refusal.remedy, err)
		}
	})
}

// TestValidateProviderCredentials_UnknownInstance covers a name the registry
// has never heard of: the refusal says how to declare it.
func TestValidateProviderCredentials_UnknownInstance(t *testing.T) {
	reg := newSpawnGateRegistry(t, t.TempDir(), nil, nil)
	err := validateProviderCredentials("nowhere", "", reg)
	assertHubLaunchError(t, err)
	if refusal, ok := errors.AsType[*launchCredentialError](err); !ok || refusal.target != "nowhere" || refusal.remedy != remedyDeclareInstance {
		t.Fatalf("the refusal says how to declare the instance: %v", err)
	}
}

// TestValidateProviderCredentials_BrokenUserProvider surfaces the isolated
// provider's own load error rather than reporting it as undeclared or letting
// it fall through to a curated implicit provider of the same name, while a
// healthy sibling still passes.
func TestValidateProviderCredentials_BrokenUserProvider(t *testing.T) {
	reg := newSpawnGateRegistry(t, t.TempDir(), map[string]string{"OPENAI_API_KEY": "sk-openai"}, map[string]registry.Provider{
		"kimi":   {Base: "not-a-registry-id"},
		"openai": {Base: "not-a-registry-id"},
		"work":   {Base: "openai-compatible", Transport: registry.Transport{BaseURL: "http://127.0.0.1:9/v1"}, APIKey: "sk-work"},
	})
	for _, broken := range []string{"kimi", "openai"} {
		err := validateProviderCredentials(broken, broken+"/any-model", reg)
		assertHubLaunchError(t, err)
		loadErr, ok := errors.AsType[*registry.ProviderLoadError](err)
		if !ok || loadErr.Provider != broken {
			t.Fatalf("validateProviderCredentials(%q) = %v (%T), want *registry.ProviderLoadError for %q", broken, err, err, broken)
		}
	}
	if err := validateProviderCredentials("work", "work/house", reg); err != nil {
		t.Fatalf("healthy sibling work refused alongside broken providers: %v", err)
	}
}

// TestValidateProviderCredentials_NoRegistryOrProviderSkips keeps the gate
// open where there is nothing to check: no launched instance, or a hub whose
// registry never loaded.
func TestValidateProviderCredentials_NoRegistryOrProviderSkips(t *testing.T) {
	reg := newSpawnGateRegistry(t, t.TempDir(), nil, nil)
	if err := validateProviderCredentials("", "", reg); err != nil {
		t.Fatalf("no provider, no gate: %v", err)
	}
	if err := validateProviderCredentials("anything", "", nil); err != nil {
		t.Fatalf("no registry, no gate: %v", err)
	}
	if err := validateProviderCredentials("anything", "", hubcore.NewProviderRegistry(nil)); err != nil {
		t.Fatalf("a registry that never loaded, no gate: %v", err)
	}
}

// TestHubSpawnerResumeAcceptsCredentiallessOllamaConfig resumes against a
// registry whose only instance authenticates with nothing — the shape a
// machine with no provider keys ends up with. Resume must still reach the
// daemon.
func TestHubSpawnerResumeAcceptsCredentiallessOllamaConfig(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin := filepath.Join(dir, "fake-evener")
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
	  printf '{"protocol":"evener-appwire-v7","launch_flags":["api-log","peer-messaging"]}\n'
  exit 0
fi
if [ "$1" = "serve" ]; then
  mkdir -p "$EVENER_RUN_DIR"
  cat > "$EVENER_RUN_DIR/$$.json" <<RENDEZVOUS
{"pid":$$,"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}
RENDEZVOUS
  sleep 1
  exit 0
fi
exit 2
`
	writeFakeEvener(t, bin, script)

	reg := newSpawnGateRegistry(t, t.TempDir(), nil, map[string]registry.Provider{
		"ollama": {Base: "ollama"},
	})
	spawner := HubSpawner{
		Cfg:                 DefaultConfig(),
		EvenerBinary:        bin,
		RunDir:              runDir,
		Registry:            reg,
		ProvidersConfigPath: filepath.Join(dir, "providers.toml"),
		CredentialsPath:     filepath.Join(dir, "credentials.toml"),
	}
	if _, err := spawner.Resume(context.Background(), hubcore.ResumeRequest{
		SessionID:  "01JRESUME",
		Provider:   "ollama",
		Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{Model: "ollama/llama3"}},
		WorkingDir: dir,
	}); err != nil {
		t.Fatalf("Resume with a credential-less ollama instance: %v", err)
	}
}

// A resume's credential gate judges the model the session persisted
// (resumeRequestForConfig builds it from the session meta), not the
// per-instance listing: a model row may override the auth scheme, so the
// instance view can vouch for a launch the resumed session's own model
// cannot authenticate — the mid-session 401 the gate exists to prevent.
func TestHubSpawnerResumeJudgesThePersistedModel(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin := filepath.Join(dir, "fake-evener")
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
  printf '{"protocol":"evener-appwire-v7","launch_flags":["api-log","peer-messaging"]}\n'
  exit 0
fi
if [ "$1" = "serve" ]; then
  mkdir -p "$EVENER_RUN_DIR"
  cat > "$EVENER_RUN_DIR/$$.json" <<RENDEZVOUS
{"pid":$$,"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}
RENDEZVOUS
  sleep 1
  exit 0
fi
exit 2
`
	writeFakeEvener(t, bin, script)

	// The default row carries the credential (the instance view resolves
	// one); the persisted session's own model resolves none.
	reg := newSpawnGateRegistry(t, t.TempDir(), map[string]string{"K": "k-1"}, map[string]registry.Provider{
		"gw": {
			Base:     "openai-compatible",
			Protocol: registry.ProtocolOpenAIChat,
			Transport: registry.Transport{
				BaseURL:    "https://gw.internal.example/v1",
				Auth:       registry.AuthHeader,
				AuthHeader: "X-Provider-Key",
			},
			CredentialHeaders: map[string]string{"Authorization": "$K"},
			DefaultModel:      "house-model",
			Models: map[string]registry.Model{
				"house-model": {Transport: &registry.Transport{AuthHeader: "Authorization"}},
				"bare-model":  {},
			},
		},
	})
	spawner := HubSpawner{
		Cfg:                 DefaultConfig(),
		EvenerBinary:        bin,
		RunDir:              runDir,
		Registry:            reg,
		ProvidersConfigPath: filepath.Join(dir, "providers.toml"),
		CredentialsPath:     filepath.Join(dir, "credentials.toml"),
	}
	_, err := spawner.Resume(context.Background(), hubcore.ResumeRequest{
		SessionID:  "01JRESUME2",
		Provider:   "gw",
		Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{Model: "gw/bare-model"}},
		WorkingDir: dir,
	})
	if err == nil {
		t.Fatal("Resume succeeded behind a gate the instance view vouched for; the persisted model's own row resolves no credential")
	}
	if refusal, ok := errors.AsType[*launchCredentialError](err); !ok || refusal.target != "gw/bare-model" {
		t.Fatalf("Resume err = %v; want the refusal to name the persisted model", err)
	}
}

func envFromMap(values map[string]string) []string {
	env := make([]string, 0, len(values))
	for k, v := range values {
		env = append(env, k+"="+v)
	}
	return env
}

func envMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		out[k] = v
	}
	return out
}

// TestHubSpawnerListLaunchModelContract_NonexistentWorkingDir verifies the
// model picker keeps working before the spawn form's working directory has
// been created. The spawn flow lets a user type a not-yet-existing directory
// (preflight offers to create it on submit), and the model selector loads its
// launchable set scoped by that cwd. Resolving the project state dir for a
// non-existent path fails at EvalSymlinks; the lister must fall back to the
// unscoped (default) model contract instead of returning an error that empties
// the picker. See ModelField.tsx: a rejected model/list surfaces
// "Couldn't load models" in the catalog.
func TestHubSpawnerListLaunchModelContract_NonexistentWorkingDir(t *testing.T) {
	dir := t.TempDir()
	// A working directory that does not (yet) exist on disk.
	nonexistent := filepath.Join(dir, "never", "created")

	var capturedStateDir string
	oldFn := listEvenerLaunchModelContractFn
	listEvenerLaunchModelContractFn = func(_ context.Context, _ string, env []string) (appwire.ModelListResponse, error) {
		capturedStateDir = envMap(env)["EVENER_STATE_DIR"]
		return appwire.ModelListResponse{
			Data: []appwire.ModelDescriptor{{Provider: "openai", Model: "gpt-5.2"}},
		}, nil
	}
	t.Cleanup(func() { listEvenerLaunchModelContractFn = oldFn })

	h := &HubSpawner{}
	resp, err := h.ListLaunchModelContractForWorkingDir(context.Background(), nonexistent)
	if err != nil {
		t.Fatalf("ListLaunchModelContractForWorkingDir(nonexistent) = err %v, want nil (fall back to unscoped contract)", err)
	}
	if len(resp.Data) == 0 {
		t.Fatalf("resp.Data empty; want the fallback model contract")
	}
	// The fallback must use the unscoped state dir (resolved from an empty
	// workDir, i.e. the hub's own cwd), NOT a path derived from the
	// non-existent directory.
	if capturedStateDir == "" {
		t.Fatalf("EVENER_STATE_DIR not set in spawned env")
	}
	if strings.Contains(capturedStateDir, nonexistent) {
		t.Fatalf("EVENER_STATE_DIR = %q, must not be derived from the non-existent working dir", capturedStateDir)
	}
}

// TestHubSpawnerNoUserLayerFollowsTheLiveRegistry: the child provider source
// follows the live registry. Valid files use their source path, invalid edits
// use the retained user layer, and repairs return to the source. A startup-only
// choice would discard a usable provider or reread an invalid file.
func TestHubSpawnerNoUserLayerFollowsTheLiveRegistry(t *testing.T) {
	f := newInstancesFixture(t, map[string]string{"GROQ_API_KEY": "gk"})
	const good = "default = \"groq\"\n"
	const broken = "default = \"openai\"\n[instances.openai]\ntype = \"openai\"\n"
	if err := os.WriteFile(f.tomlPath, []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.ctl.reg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	var captured []string
	oldFn := listEvenerLaunchModelContractFn
	listEvenerLaunchModelContractFn = func(_ context.Context, _ string, env []string) (appwire.ModelListResponse, error) {
		captured = env
		return appwire.ModelListResponse{}, nil
	}
	t.Cleanup(func() { listEvenerLaunchModelContractFn = oldFn })

	h := &HubSpawner{Registry: f.ctl.reg, ProvidersConfigPath: f.tomlPath, CredentialsPath: f.credsPath}
	childProvidersConfig := func() (string, bool) {
		captured = nil
		if _, err := h.ListLaunchModelContract(context.Background()); err != nil {
			t.Fatalf("ListLaunchModelContract: %v", err)
		}
		return envLookup(captured, "EVENER_PROVIDERS_CONFIG")
	}

	if got, ok := childProvidersConfig(); !ok || got != f.tomlPath {
		t.Fatalf("EVENER_PROVIDERS_CONFIG = %q (present %v), want the path the hub is reading", got, ok)
	}

	// A broken edit retains the usable user layer for new children.
	if err := os.WriteFile(f.tomlPath, []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.ctl.reg.Reload(); err == nil {
		t.Fatal("the registry accepted an old-schema file")
	}
	if got, ok := childProvidersConfig(); !ok || got == "" || got == f.tomlPath {
		t.Fatalf("EVENER_PROVIDERS_CONFIG = %q (present %v), want a retained copy of the usable user file", got, ok)
	}

	// broken → fixed: the user repairs the file and a credential action
	// reloads it, so the child returns to the source file.
	if err := os.WriteFile(f.tomlPath, []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.ctl.reg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got, ok := childProvidersConfig(); !ok || got != f.tomlPath {
		t.Fatalf("EVENER_PROVIDERS_CONFIG = %q (present %v), want the path back", got, ok)
	}
}

// TestHubSpawnerNoUserLayerHonoursTheTriState: an explicitly empty
// EVENER_PROVIDERS_CONFIG means "no user layer" whatever the registry says.
func TestHubSpawnerNoUserLayerHonoursTheTriState(t *testing.T) {
	var captured []string
	oldFn := listEvenerLaunchModelContractFn
	listEvenerLaunchModelContractFn = func(_ context.Context, _ string, env []string) (appwire.ModelListResponse, error) {
		captured = env
		return appwire.ModelListResponse{}, nil
	}
	t.Cleanup(func() { listEvenerLaunchModelContractFn = oldFn })

	h := &HubSpawner{NoUserLayer: true, Registry: newSpawnGateRegistry(t, t.TempDir(), nil, nil)}
	if _, err := h.ListLaunchModelContract(context.Background()); err != nil {
		t.Fatalf("ListLaunchModelContract: %v", err)
	}
	if got, ok := envLookup(captured, "EVENER_PROVIDERS_CONFIG"); !ok || got != "" {
		t.Fatalf("EVENER_PROVIDERS_CONFIG = %q (present %v), want present and empty", got, ok)
	}
}

// Both launch-check entry points share one subprocess path, so a secret in a
// failing check's output, an unparseable answer, a wrong-protocol answer, a
// refusal by the child, a binary that checks the protocol argument before
// answering with another protocol, and a missing binary must each land the
// same way through either one.
func TestEvenerLaunchCheckEntryPointsShareFailureHandling(t *testing.T) {
	t.Parallel()
	checks := map[string]func(ctx context.Context, evenerBinary string, env []string) error{
		"validate": func(ctx context.Context, evenerBinary string, env []string) error {
			return validateEvenerLaunchContract(ctx, evenerBinary, "openrouter/free", env)
		},
		"models": func(ctx context.Context, evenerBinary string, env []string) error {
			_, err := listEvenerLaunchModelContract(ctx, evenerBinary, env)
			return err
		},
	}
	env := envFromMap(map[string]string{"OPENROUTER_API_KEY": "super-secret-key"})
	cases := []struct {
		name         string
		script       string // empty means the binary does not exist
		wantFailed   bool
		wantNoSecret bool
		wantRedacted bool
	}{
		{name: "failing check echoes a secret", script: "#!/bin/sh\necho \"$OPENROUTER_API_KEY\" >&2\nexit 2\n", wantFailed: true, wantNoSecret: true, wantRedacted: true},
		{name: "answer is not JSON", script: "#!/bin/sh\necho not-json\n"},
		{name: "answer names another protocol", script: "#!/bin/sh\nprintf '{\"protocol\":\"evener-appwire-v2\"}\\n'\n"},
		{name: "refusal from the child", script: "#!/bin/sh\necho 'unknown provider: openrouter' >&2\nexit 2\n", wantFailed: true},
		{
			name: "old binary checks the protocol argument then answers another protocol",
			script: `#!/bin/sh
case " $* " in
	  *" --protocol evener-appwire-v7 "*)
    printf '{"protocol":"evener-appwire-v2"}\n'
    exit 0
    ;;
esac
echo 'unsupported appwire protocol' >&2
exit 2
`,
		},
		{name: "binary is missing", wantFailed: true},
	}
	for checkName, call := range checks {
		for _, tc := range cases {
			t.Run(checkName+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				bin := filepath.Join(t.TempDir(), "fake-evener")
				if tc.script != "" {
					writeFakeEvener(t, bin, tc.script)
				}
				err := call(context.Background(), bin, env)
				assertHubLaunchError(t, err)
				if errors.Is(err, errLaunchCheckFailed) != tc.wantFailed {
					t.Fatalf("errLaunchCheckFailed = %v, want %v: %v", !tc.wantFailed, tc.wantFailed, err)
				}
				if tc.wantNoSecret && strings.Contains(err.Error(), "super-secret-key") {
					t.Fatalf("diagnostic leaked secret: %v", err)
				}
				if tc.wantRedacted && !strings.Contains(err.Error(), "[redacted]") {
					t.Fatalf("diagnostic did not redact secret: %v", err)
				}
			})
		}
	}
}

func TestHubSpawnerFastCheapCredentialPreflight(t *testing.T) {
	t.Parallel()
	const primaryModel = "primary/main-model"
	writeStubEvener := func(t *testing.T, dir, execMarker string) string {
		t.Helper()
		bin := filepath.Join(dir, "fake-evener")
		script := "#!/bin/sh\n" +
			": > \"" + execMarker + "\"\n" +
			"if [ \"$1\" = \"launch-check\" ]; then\n" +
			"  printf '{\"protocol\":\"" + appwire.ProtocolVersion + "\",\"launch_flags\":[\"api-log\",\"peer-messaging\"]}\\n'\n" +
			"  exit 0\n" +
			"fi\n" +
			"if [ \"$1\" = \"serve\" ]; then\n" +
			"  mkdir -p \"$EVENER_RUN_DIR\"\n" +
			"  printf '{\"pid\":%s,\"address\":\"127.0.0.1:1\",\"started_at\":\"2999-01-01T00:00:00Z\"}\\n' \"$$\" > \"$EVENER_RUN_DIR/$$.json\"\n" +
			"  sleep 1\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 2\n"
		writeFakeEvener(t, bin, script)
		return bin
	}

	t.Run("missing credential on implicit and explicit cross-provider fails pre-exec without launching child", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			fastCheapModel string
			wantTarget     string
			wantRemedy     launchRemedy
		}{
			{
				name:           "implicit provider without credential",
				fastCheapModel: "anthropic/claude-haiku-4-5-20251001",
				wantTarget:     "anthropic",
				wantRemedy:     remedyAPIKey,
			},
			{
				name:           "explicit instance without credential",
				fastCheapModel: "work/claude-haiku-4-5-20251001",
				wantTarget:     "work/claude-haiku-4-5-20251001",
				wantRemedy:     remedyInstanceCredential,
			},
			{
				name:           "unknown provider",
				fastCheapModel: "nowhere/cheap-model",
				wantTarget:     "nowhere",
				wantRemedy:     remedyDeclareInstance,
			},
			{
				name:           "cross-provider multi-slash model without credential",
				fastCheapModel: "openrouter/anthropic/claude-haiku-4-5",
				wantTarget:     "openrouter",
				wantRemedy:     remedyAPIKey,
			},
			{
				name:           "cross-provider row without credential despite credentialed default",
				fastCheapModel: "gw/bare-model",
				wantTarget:     "gw/bare-model",
				wantRemedy:     remedyInstanceCredential,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				execMarker := filepath.Join(dir, "evener-executed")
				bin := writeStubEvener(t, dir, execMarker)
				reg := newSpawnGateRegistry(t, t.TempDir(), map[string]string{"PRIMARY_KEY": "pk"}, map[string]registry.Provider{
					"primary": {Base: "openai-compatible", Transport: registry.Transport{BaseURL: "http://127.0.0.1:9/v1"}, APIKeyEnv: []string{"PRIMARY_KEY"}},
					"work":    {Base: "anthropic", APIKeyEnv: []string{"WORK_KEY"}},
					"gw": {
						Base:              "openai-compatible",
						Transport:         registry.Transport{BaseURL: "http://127.0.0.1:9/v1", Auth: registry.AuthHeader, AuthHeader: "X-Provider-Key"},
						CredentialHeaders: map[string]string{"Authorization": "$PRIMARY_KEY"},
						DefaultModel:      "house-model",
						Models: map[string]registry.Model{
							"house-model": {Transport: &registry.Transport{AuthHeader: "Authorization"}},
							"bare-model":  {},
						},
					},
				})
				spawner := HubSpawner{
					Cfg:          DefaultConfig(),
					EvenerBinary: bin,
					RunDir:       filepath.Join(dir, "run"),
					Registry:     reg,
				}
				_, err := spawner.Spawn(t.Context(), hubcore.SpawnRequest{
					Provider:   "primary",
					StateDir:   filepath.Join(dir, "state"),
					WorkingDir: dir,
					Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
						Model:          primaryModel,
						FastCheapModel: tc.fastCheapModel,
					}},
				})
				if err == nil {
					t.Fatalf("Spawn succeeded with uncredentialed fast_cheap_model=%q", tc.fastCheapModel)
				}
				if _, pre := errors.AsType[preExecSpawnError](err); !pre {
					t.Fatalf("Spawn err = %T (%v), want preExecSpawnError", err, err)
				}
				refusal, ok := errors.AsType[*launchCredentialError](err)
				if !ok || refusal.target != tc.wantTarget || refusal.remedy != tc.wantRemedy {
					t.Fatalf("refusal = %+v (err=%v), want target=%q remedy=%v", refusal, err, tc.wantTarget, tc.wantRemedy)
				}
				if _, statErr := os.Stat(execMarker); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("evener binary executed despite preflight refusal (stat=%v)", statErr)
				}
			})
		}
	})

	t.Run("adding stored credential clears refusal and allows spawn", func(t *testing.T) {
		dir := t.TempDir()
		execMarker := filepath.Join(dir, "evener-executed")
		bin := writeStubEvener(t, dir, execMarker)
		store, err := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
		if err != nil {
			t.Fatal(err)
		}
		reg := newSpawnGateRegistry(t, t.TempDir(), map[string]string{"PRIMARY_KEY": "pk"}, map[string]registry.Provider{
			"primary": {Base: "openai-compatible", Transport: registry.Transport{BaseURL: "http://127.0.0.1:9/v1"}, APIKeyEnv: []string{"PRIMARY_KEY"}},
		}, store)
		spawner := HubSpawner{
			Cfg:          DefaultConfig(),
			EvenerBinary: bin,
			RunDir:       filepath.Join(dir, "run"),
			Registry:     reg,
		}
		req := hubcore.SpawnRequest{
			Provider:   "primary",
			StateDir:   filepath.Join(dir, "state"),
			WorkingDir: dir,
			Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
				Model:          primaryModel,
				FastCheapModel: "anthropic/claude-haiku-4-5-20251001",
			}},
		}
		_, err = spawner.Spawn(t.Context(), req)
		if _, pre := errors.AsType[preExecSpawnError](err); !pre {
			t.Fatalf("initial Spawn err = %T (%v), want preExecSpawnError", err, err)
		}
		if err := store.Set("anthropic", "sk-ant-stored"); err != nil {
			t.Fatal(err)
		}
		if err := reg.Reload(); err != nil {
			t.Fatal(err)
		}
		entry, err := spawner.Spawn(t.Context(), req)
		if err != nil {
			t.Fatalf("Spawn after adding credential: %v", err)
		}
		if proc, findErr := os.FindProcess(entry.PID); findErr == nil {
			_ = proc.Kill()
		}
	})

	t.Run("accepted fast/cheap states pass preflight", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			fastCheapModel string
		}{
			{name: "empty", fastCheapModel: ""},
			{name: "whitespace", fastCheapModel: "   "},
			{name: "bare off token", fastCheapModel: "off"},
			{name: "bare none token", fastCheapModel: "none"},
			{name: "bare disabled token", fastCheapModel: "disabled"},
			{name: "bare model inherits primary", fastCheapModel: "fast-model"},
			{name: "equals primary", fastCheapModel: primaryModel},
			{name: "same provider different model", fastCheapModel: "primary/fast-model"},
			{name: "same provider case-insensitive", fastCheapModel: "Primary/fast-model"},
			{name: "keyless implicit ollama", fastCheapModel: "ollama/llama3"},
			{name: "explicit auth none instance", fastCheapModel: "localnone/cheap"},
			{name: "row-level auth none override", fastCheapModel: "gw/free-row"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				execMarker := filepath.Join(dir, "evener-executed")
				bin := writeStubEvener(t, dir, execMarker)
				reg := newSpawnGateRegistry(t, t.TempDir(), map[string]string{"PRIMARY_KEY": "pk"}, map[string]registry.Provider{
					"primary":   {Base: "openai-compatible", Transport: registry.Transport{BaseURL: "http://127.0.0.1:9/v1"}, APIKeyEnv: []string{"PRIMARY_KEY"}},
					"localnone": {Base: "openai-compatible", Transport: registry.Transport{BaseURL: "http://127.0.0.1:9/v1", Auth: registry.AuthNone}},
					"gw": {
						Base:              "openai-compatible",
						Transport:         registry.Transport{BaseURL: "http://127.0.0.1:9/v1", Auth: registry.AuthHeader, AuthHeader: "X-K"},
						CredentialHeaders: map[string]string{"X-K": "$MISSING"},
						Models: map[string]registry.Model{
							"free-row": {Transport: &registry.Transport{Auth: registry.AuthNone}},
						},
					},
				})
				spawner := HubSpawner{
					Cfg:          DefaultConfig(),
					EvenerBinary: bin,
					RunDir:       filepath.Join(dir, "run"),
					Registry:     reg,
				}
				entry, err := spawner.Spawn(t.Context(), hubcore.SpawnRequest{
					Provider:   "primary",
					StateDir:   filepath.Join(dir, "state"),
					WorkingDir: dir,
					Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{
						Model:          primaryModel,
						FastCheapModel: tc.fastCheapModel,
					}},
				})
				if err != nil {
					t.Fatalf("Spawn(%q): %v", tc.fastCheapModel, err)
				}
				if proc, findErr := os.FindProcess(entry.PID); findErr == nil {
					_ = proc.Kill()
				}
			})
		}
	})
}

const diagnosticMarker = "STDERR-MARKER-9f3a"

// diagnosticWritingWorker is a stub `evener serve` that behaves like a worker
// whose fresh ACP start failed: it saves the diagnostic to the file the hub
// named, says the marker on stderr, and exits as a refused start.
func diagnosticWritingWorker(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "fake-evener")
	writeFakeEvener(t, bin, fmt.Sprintf(`#!/bin/sh
printf '%%s' '{"id":"pi","class":"harness_error","step":"session_new","exit":{"code":3,"confirmed":true},"stderr":"%[1]s"}' > "$%[3]s"
echo %[1]s >&2
exit %[2]d
`, diagnosticMarker, cmdutil.ExitACPStartRefused, envvars.EVENERACPDiagnosticFile.Name))
	return bin
}

func spawnACPFresh(bin, runDir string, hubLog io.Writer) error {
	_, err := spawnDaemonWithProviderConfig(context.Background(), bin, runDir, hubcore.SpawnRequest{ACPHarness: "pi"}, 60*time.Second, hubLog, nil)
	return err
}

func launchDiagnosticFiles(t *testing.T, runDir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(runDir, daemonLogDirName, "*.diagnostic.json"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestSpawnACPFailureConsumesLaunchDiagnostic(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	err = spawnACPFresh(diagnosticWritingWorker(t, dir), runDir, io.Discard)
	if !spawnRefusedBeforeCreation(err, "pi") {
		t.Fatalf("spawn error = %v", err)
	}
	d, found, loadErr := acpdiag.Load(root, "pi")
	if loadErr != nil || !found {
		t.Fatalf("Load = %v, %v", found, loadErr)
	}
	if d.Class != acpdiag.ClassHarnessError || d.Step != "session_new" {
		t.Fatalf("recorded diagnostic = %+v", d)
	}
	if files := launchDiagnosticFiles(t, runDir); len(files) != 0 {
		t.Fatalf("launch files left behind: %v", files)
	}
}

// A launch file the hub cannot record, because it is truncated or names no
// valid profile, is still removed and leaves the launch outcome unchanged.
func TestSpawnACPRemovesUnrecordableLaunchFile(t *testing.T) {
	for name, content := range map[string]string{
		"truncated":  `{"id":"pi","class":`,
		"invalid id": `{"id":"../escape","class":"harness_error"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			dir := t.TempDir()
			runDir := filepath.Join(dir, "run")
			bin := filepath.Join(dir, "fake-evener")
			writeFakeEvener(t, bin, fmt.Sprintf(`#!/bin/sh
printf '%%s' '%s' > "$%s"
exit %d
`, content, envvars.EVENERACPDiagnosticFile.Name, cmdutil.ExitACPStartRefused))
			err := spawnACPFresh(bin, runDir, io.Discard)
			if !spawnRefusedBeforeCreation(err, "pi") {
				t.Fatalf("spawn error = %v", err)
			}
			if files := launchDiagnosticFiles(t, runDir); len(files) != 0 {
				t.Fatalf("launch files left behind: %v", files)
			}
		})
	}
}

func TestSpawnACPSuccessLeavesNoLaunchFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin := filepath.Join(dir, "fake-evener")
	writeFakeEvener(t, bin, registeringFakeEvener(runDir, "033z7k96Nj0LLiLImAqa9s", "out", "err"))
	if err := spawnACPFresh(bin, runDir, io.Discard); err != nil {
		t.Fatal(err)
	}
	if files := launchDiagnosticFiles(t, runDir); len(files) != 0 {
		t.Fatalf("launch files left behind: %v", files)
	}
}

// stalledACPWorker is a stub worker still negotiating with its harness: it
// reports ready once it handles SIGTERM, and on SIGTERM saves the diagnostic
// of a cancelled start to the launch file, as a real worker does.
func stalledACPWorker(t *testing.T, dir string) (bin, ready string) {
	t.Helper()
	bin = filepath.Join(dir, "fake-evener")
	ready = filepath.Join(dir, "ready")
	writeFakeEvener(t, bin, fmt.Sprintf(`#!/bin/sh
trap 'printf "%%s" "{\"id\":\"pi\",\"class\":\"unknown\",\"step\":\"initialize\",\"elapsed_ms\":1200,\"exit\":{\"by_evener\":true,\"confirmed\":true},\"stderr\":\"%[1]s\"}" > "$%[2]s"; exit 1' TERM
: > "%[3]s"
while :; do sleep 0.05; done
`, diagnosticMarker, envvars.EVENERACPDiagnosticFile.Name, ready))
	return bin, ready
}

// A worker the hub stops at its startup deadline has not failed on its own, so
// its diagnostic is recorded as a timeout and keeps what the worker saw.
func TestSpawnACPStartupTimeoutRecordsTimedOut(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin, _ := stalledACPWorker(t, dir)
	_, err = spawnDaemonWithProviderConfig(context.Background(), bin, runDir, hubcore.SpawnRequest{ACPHarness: "pi"}, 500*time.Millisecond, io.Discard, nil)
	if err == nil {
		t.Fatal("a stalled worker produced a rendezvous")
	}
	d, found, loadErr := acpdiag.Load(root, "pi")
	if loadErr != nil || !found {
		t.Fatalf("Load = %v, %v", found, loadErr)
	}
	if d.Class != acpdiag.ClassTimedOut || d.Step != "initialize" || d.ElapsedMS != 1200 || !d.Exit.ByEvener || d.Stderr != diagnosticMarker {
		t.Fatalf("recorded diagnostic = %+v", d)
	}
	if files := launchDiagnosticFiles(t, runDir); len(files) != 0 {
		t.Fatalf("launch files left behind: %v", files)
	}
}

// A caller that gives up on the start is not a harness failure.
func TestSpawnACPCallerCancelRecordsNothing(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin, ready := stalledACPWorker(t, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// The caller gives up once the worker handles SIGTERM, so the signal the
	// hub sends is never lost before the worker can answer it.
	go func() {
		for {
			if _, err := os.Stat(ready); err == nil {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	_, err = spawnDaemonWithProviderConfig(ctx, bin, runDir, hubcore.SpawnRequest{ACPHarness: "pi"}, 60*time.Second, io.Discard, nil)
	if ctx.Err() != context.Canceled {
		t.Fatalf("the spawn ended on %v, not on the caller's cancellation", ctx.Err())
	}
	if err == nil {
		t.Fatal("a cancelled spawn produced a rendezvous")
	}
	if _, found, loadErr := acpdiag.Load(root, "pi"); loadErr != nil || found {
		t.Fatalf("history for pi: found=%t err=%v, want none", found, loadErr)
	}
	if files := launchDiagnosticFiles(t, runDir); len(files) != 0 {
		t.Fatalf("launch files left behind: %v", files)
	}
}

// The launch file's path reaches only a fresh ACP worker, and through its
// environment: a worker from an earlier release rejects an unknown flag, and
// the same hub spawns it.
func TestSpawnACPEnvCarriesDiagnosticFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	argsOut := filepath.Join(dir, "args")
	envOut := filepath.Join(dir, "env")
	bin := filepath.Join(dir, "fake-evener")
	writeFakeEvener(t, bin, fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > "%[1]s"
printf '%%s' "$%[3]s" > "%[4]s"
mkdir -p "%[2]s"
cat > "%[2]s/$$.json" <<RENDEZVOUS
{"pid":$$,"address":"127.0.0.1:1","session_id":"033z7k96Nj0LLiLImAqa9s","started_at":"2999-01-01T00:00:00Z"}
RENDEZVOUS
sleep 1
`, argsOut, runDir, envvars.EVENERACPDiagnosticFile.Name, envOut))
	launched := func(launch func() error) (args []string, file string) {
		t.Helper()
		if err := launch(); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(argsOut)
		if err != nil {
			t.Fatal(err)
		}
		env, err := os.ReadFile(envOut)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Fields(string(data)), string(env)
	}
	spawn := func(req hubcore.SpawnRequest) func() error {
		return func() error {
			_, err := spawnDaemonWithProviderConfig(context.Background(), bin, runDir, req, 60*time.Second, io.Discard, nil)
			return err
		}
	}
	args, file := launched(spawn(hubcore.SpawnRequest{ACPHarness: "pi"}))
	if filepath.Dir(file) != filepath.Join(runDir, daemonLogDirName) {
		t.Fatalf("ACP fresh start launch file %q is not beside the daemon log", file)
	}
	wantArgs := append([]string{"serve"}, buildSpawnArgs(hubcore.SpawnRequest{ACPHarness: "pi"})...)
	if !slices.Equal(args, wantArgs) {
		t.Fatalf("ACP fresh start args = %v, want only the arguments an earlier release accepts: %v", args, wantArgs)
	}
	if _, file := launched(spawn(hubcore.SpawnRequest{})); file != "" {
		t.Fatalf("native start launch file = %q", file)
	}
	resume := func() error {
		_, err := resumeDaemon(context.Background(), bin, runDir, hubcore.ResumeRequest{SessionID: "sess_old", ACPHarness: "pi"}, 60*time.Second, io.Discard)
		return err
	}
	if _, file := launched(resume); file != "" {
		t.Fatalf("ACP resume launch file = %q", file)
	}
}

func TestHubLogLineCarriesNoHarnessOutput(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	var hubLog bytes.Buffer
	_ = spawnACPFresh(diagnosticWritingWorker(t, dir), filepath.Join(dir, "run"), &hubLog)
	for _, want := range []string{"id=pi", string(acpdiag.ClassHarnessError), "session_new"} {
		if !strings.Contains(hubLog.String(), want) {
			t.Fatalf("hub log lacks %q:\n%s", want, hubLog.String())
		}
	}
	if strings.Contains(hubLog.String(), diagnosticMarker) {
		t.Fatalf("harness output reached the hub log:\n%s", hubLog.String())
	}
}

// recordLaunchDiagnostic records what the worker saved as the given record
// function says, and leaves the file for the caller's single removal.
func TestRecordLaunchDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name      string
		record    func(root, path string) (acpdiag.Diagnostic, bool, error)
		wantClass acpdiag.Class
	}{
		{"record", acpdiag.RecordLaunchFile, acpdiag.ClassHarnessError},
		{"record timed out", acpdiag.RecordTimedOutLaunchFile, acpdiag.ClassTimedOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			root, err := userdirs.DefaultStateRoot()
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "daemon.log.diagnostic.json")
			saved := acpdiag.Diagnostic{ID: "pi", Class: acpdiag.ClassHarnessError, Step: "session_new", Exit: acpdiag.Exit{Code: 3, Confirmed: true}}
			if err := acpdiag.WriteLaunchFile(path, saved); err != nil {
				t.Fatal(err)
			}
			recordLaunchDiagnostic(io.Discard, path, tc.record)
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("launch file after recording: %v, want it left for the caller", err)
			}
			d, found, err := acpdiag.Load(root, "pi")
			if err != nil || !found {
				t.Fatalf("Load = %v, %v; want a recorded diagnostic", found, err)
			}
			if d.Class != tc.wantClass || d.Step != saved.Step || d.Exit != saved.Exit {
				t.Fatalf("recorded diagnostic = %+v, want class %q and the worker's step and exit", d, tc.wantClass)
			}
		})
	}
}

// The error a failed ACP start returns carries the diagnostic the worker
// saved, and still answers the refused-before-creation question.
func TestSpawnACPFailureCarriesLaunchDiagnostic(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	err := spawnACPFresh(diagnosticWritingWorker(t, dir), filepath.Join(dir, "run"), io.Discard)
	d, ok := acplaunch.DiagnosticOf(err)
	if !ok || d.Class != acpdiag.ClassHarnessError || !strings.Contains(d.Stderr, diagnosticMarker) {
		t.Fatalf("launchDiagnosticOf = %+v, %t", d, ok)
	}
	if !spawnRefusedBeforeCreation(err, "pi") {
		t.Fatalf("the exit error was lost behind the diagnostic: %v", err)
	}
}

func TestSpawnACPStartupTimeoutCarriesTimedOutDiagnostic(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	bin, _ := stalledACPWorker(t, dir)
	_, err := spawnDaemonWithProviderConfig(context.Background(), bin, filepath.Join(dir, "run"), hubcore.SpawnRequest{ACPHarness: "pi"}, 500*time.Millisecond, io.Discard, nil)
	d, ok := acplaunch.DiagnosticOf(err)
	if !ok || d.Class != acpdiag.ClassTimedOut {
		t.Fatalf("launchDiagnosticOf = %+v, %t", d, ok)
	}
}

// A diagnostic the worker saved still reaches the caller when the host's state
// directory cannot take the record.
func TestRecordLaunchDiagnosticKeepsDiagnosticWhenRecordFails(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", notADir)
	path := filepath.Join(t.TempDir(), "daemon.log.diagnostic.json")
	if err := acpdiag.WriteLaunchFile(path, acpdiag.Diagnostic{ID: "pi", Class: acpdiag.ClassHarnessError}); err != nil {
		t.Fatal(err)
	}
	d, ok := recordLaunchDiagnostic(io.Discard, path, acpdiag.RecordLaunchFile)
	if !ok || d.ID != "pi" || d.Class != acpdiag.ClassHarnessError {
		t.Fatalf("recordLaunchDiagnostic = %+v, %t; want the worker's diagnostic", d, ok)
	}
}

func TestWaitForRendezvousOrExitReportsAChildThatExitsFirst(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cause := errors.New("child exit status 3")
	exited := make(chan error, 1)
	exited <- cause
	_, err := waitForRendezvousOrExit(ctx, t.TempDir(), 123, exited)
	if !errors.Is(err, errExitedBeforeRendezvous) || !errors.Is(err, cause) {
		t.Fatalf("wait after a failing child exit = %v, want errExitedBeforeRendezvous wrapping the exit error", err)
	}

	exited = make(chan error, 1)
	exited <- nil
	_, err = waitForRendezvousOrExit(ctx, t.TempDir(), 123, exited)
	if !errors.Is(err, errExitedBeforeRendezvous) {
		t.Fatalf("wait after a clean child exit = %v, want errExitedBeforeRendezvous", err)
	}
}

func TestSpawnAndResumeFailWhenTheEvenerBinaryIsMissing(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "missing-evener")
	if _, err := spawnDaemonWithProviderConfig(context.Background(), missing, t.TempDir(), hubcore.SpawnRequest{}, time.Second, io.Discard, nil); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("spawn with a missing binary = %v, want the start failure (fs.ErrNotExist)", err)
	}
	if _, err := resumeDaemon(context.Background(), missing, t.TempDir(), hubcore.ResumeRequest{SessionID: "s"}, time.Second, io.Discard); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("resume with a missing binary = %v, want the start failure (fs.ErrNotExist)", err)
	}
}

// Inline prompts are written under the session state directory, so without one
// the launch is refused before any directory is created.
func TestPrepareResolvedForSpawnRefusesInlinePromptsWithoutAStateDir(t *testing.T) {
	previousMkdirAll := spawnMkdirAll
	t.Cleanup(func() { spawnMkdirAll = previousMkdirAll })
	spawnMkdirAll = func(string, os.FileMode) error { return nil }

	_, _, err := prepareResolvedForSpawn("", launchconfig.Resolved{Effective: launchconfig.Layer{SystemPromptMode: "inline"}})
	if err == nil {
		t.Fatal("inline prompt without a state directory was accepted")
	}
}

func TestEnvToMapKeepsTheLastValueAndSkipsEntriesWithoutEquals(t *testing.T) {
	got := envToMap([]string{"A=1", "bad", "A=2", "B=x=y"})
	if len(got) != 2 || got["A"] != "2" || got["B"] != "x=y" {
		t.Fatalf("envToMap = %v, want A=2 and B=x=y", got)
	}
}

func TestIsSensitiveEnvKeyMatchesCredentialNamesCaseInsensitively(t *testing.T) {
	for _, key := range []string{"API_KEY", "auth_token", "CLIENT_SECRET", "DB_PASSWORD", "AWS_CREDENTIAL_FILE"} {
		if !isSensitiveEnvKey(key) {
			t.Errorf("isSensitiveEnvKey(%q) = false, want true", key)
		}
	}
	for _, key := range []string{"HOME", "PATH", "EVENER_RUN_DIR"} {
		if isSensitiveEnvKey(key) {
			t.Errorf("isSensitiveEnvKey(%q) = true, want false", key)
		}
	}
}

func TestBuildSpawnArgsPassesTheRequestedAppReplaySize(t *testing.T) {
	args := buildSpawnArgs(hubcore.SpawnRequest{WorkingDir: "/work", StateDir: "/state", RunDir: "/run", AppReplaySize: 2})
	if got := argValue(args, "--app-replay-size"); got != "2" {
		t.Fatalf("--app-replay-size = %q in %v, want 2", got, args)
	}
	if hasArg(buildSpawnArgs(hubcore.SpawnRequest{WorkingDir: "/work", StateDir: "/state", RunDir: "/run"}), "--app-replay-size") {
		t.Fatal("a request with no replay size still passed --app-replay-size")
	}
}

func TestResolveEvenerStateDirPrefersTheExplicitOverride(t *testing.T) {
	got, err := resolveEvenerStateDirWithStateHome(t.TempDir(), "/override", t.TempDir())
	if err != nil || got != "/override" {
		t.Fatalf("state dir with an override = %q, %v, want the override", got, err)
	}
}
