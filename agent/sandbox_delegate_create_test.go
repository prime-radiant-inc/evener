package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

// TestDelegate_PerDelegateSandboxEnforced verifies that a delegate under
// an OFF parent that requests its own restricted box gets an environment enforced
// at its lane.
func TestDelegate_PerDelegateSandboxEnforced(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	s := sbxDelegateSession(t, facts) // parent env is off

	prepared := prepareWithDelegateSandbox(t, s, lane, &sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: new(true)})

	// Persisted snapshot reflects the requested box.
	if prepared.sandboxSnapshot == nil || prepared.sandboxSnapshot.Mode != "restricted" {
		t.Fatalf("prepared snapshot must reflect the requested restricted box, got %+v", prepared.sandboxSnapshot)
	}
	if prepared.sandboxSnapshot.Network == nil || !*prepared.sandboxSnapshot.Network {
		t.Errorf("prepared snapshot must persist net on, got %+v", prepared.sandboxSnapshot.Network)
	}

	// The live child env is enforced restricted, anchored at its own lane.
	le, ok := prepared.sub.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("child env must be a LocalExecutionEnvironment")
	}
	if le.Sandbox == nil || !le.Sandbox.Enforced() || le.Sandbox.Mode != sandbox.ModeRestricted {
		t.Fatalf("child env must be enforced restricted, got %+v", le.Sandbox)
	}
	if le.Sandbox.Git.WorktreeRoot != lane {
		t.Errorf("child box must anchor at the lane %q, got %q", lane, le.Sandbox.Git.WorktreeRoot)
	}
	if le.Wrapper == nil {
		t.Error("an enforced child box must provision a kernel wrapper")
	}

}

// TestDelegate_TerminalFinishCapturesScratchPath proves kata tpb0's
// scratch-path wiring against a real sandboxed env: buildDelegateFinish reads
// the delegate's own SessionScratchDir into the terminal packet metadata, the
// same absolute path the sandboxed child actually has as $EVENER_SCRATCH_DIR.
func TestDelegate_TerminalFinishCapturesScratchPath(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	s := sbxDelegateSession(t, facts)

	prepared := prepareWithDelegateSandbox(t, s, lane, &sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: new(true)})

	le, ok := prepared.sub.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok || le.Wrapper == nil {
		t.Fatal("sandboxed child env must have a kernel wrapper with a scratch dir")
	}
	wantScratch := le.SessionScratchDir()
	if wantScratch == "" {
		t.Fatal("sandboxed child env reports no scratch dir")
	}

	metadata := decodeDelegatePacketMetadata(t, *prepared.sub.buildDelegateFinish("", context.Canceled, nil).packet)
	if got := metadata["scratch_path"]; got != wantScratch {
		t.Fatalf("terminal metadata[scratch_path] = %#v, want %q", got, wantScratch)
	}
}

// TestDelegate_PerDelegateSandboxOverridesSandboxedParent: a tighter
// per-delegate box (restricted) OVERRIDES a looser sandboxed parent (workspace-write
// + an out-of-lane extra writable root). The child is restricted and the parent's
// extra writable root does NOT leak onto it — the delegate's box is a pure function
// of ITS OWN policy.
func TestDelegate_PerDelegateSandboxOverridesSandboxedParent(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	s := sbxDelegateSession(t, facts)
	parentExtra := sbxSandboxedParent(t, s, facts, lane) // parent is workspace-write + extra root

	prepared := prepareWithDelegateSandbox(t, s, lane, &sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: new(true)})

	le := prepared.sub.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if le.Sandbox == nil || le.Sandbox.Mode != sandbox.ModeRestricted {
		t.Fatalf("child must be restricted (tighter than the workspace-write parent), got %+v", le.Sandbox)
	}
	if slices.Contains(le.Sandbox.FileTool.WriteRoots, parentExtra) {
		t.Errorf("the parent's extra writable root %q leaked onto the delegate: %v", parentExtra, le.Sandbox.FileTool.WriteRoots)
	}
	if prepared.sandboxSnapshot == nil || prepared.sandboxSnapshot.Mode != "restricted" {
		t.Errorf("persisted snapshot must be the delegate's restricted box, not the parent's: %+v", prepared.sandboxSnapshot)
	}
}

// TestCreateDelegate_SandboxFloorRefusedEarly: a delegate that requests a LOOSER box
// than its parent is refused with a legible invalid_request error, and the refusal
// happens BEFORE minting any IDs (no delegate id is returned).
func TestCreateDelegate_SandboxFloorRefusedEarly(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	s := sbxDelegateSession(t, facts)
	sbxSetParentMode(t, s, facts, lane, sandbox.ModeRestricted) // parent restricted

	res := s.createDelegate(context.Background(), delegateArgs{Task: "do work", Sandbox: "workspace-write"})
	if res.Err == nil {
		t.Fatal("a looser delegate box under a restricted parent must be refused")
	}
	if !strings.Contains(res.Err.Error(), "invalid_request:") {
		t.Errorf("refusal must be an invalid_request error, got %v", res.Err)
	}
	if !strings.Contains(res.Err.Error(), "not at least as confining") {
		t.Errorf("refusal must explain the confinement failure, got %v", res.Err)
	}
	if res.DelegateID != "" {
		t.Errorf("floor refusal must not mint a delegate id, got %q", res.DelegateID)
	}
}

// TestSandboxPromptLine: an unsandboxed env sources no workspace sandbox line; a
// sandboxed env sources the mode + network line.
func TestSandboxPromptLine(t *testing.T) {
	t.Parallel()
	if line := sandboxPromptLine(newSession(t).currentEnv()); line != "" {
		t.Errorf("an unsandboxed env must have no sandbox line, got %q", line)
	}

	lane, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	s := sbxDelegateSession(t, facts)
	sbxSetParentMode(t, s, facts, lane, sandbox.ModeRestricted) // net on
	if got, want := sandboxPromptLine(s.currentEnv()), "restricted (network on) — fixed for this session"; got != want {
		t.Errorf("sandboxed env line = %q, want %q", got, want)
	}
}

// TestSandboxPromptLineIncludesScratchDir: kata g8q6 — once EnableSandbox has
// provisioned a real kernel wrapper (Wrapper != nil), the workspace section
// must also tell the model where its scratch directory is. The model's file
// tools have no other way to discover it: a spawned shell command learns it
// through $EVENER_SCRATCH_DIR (agent/sandbox/env_floor.go), but the model's
// own write_file/read_file calls never see process environment variables.
// sbxSetParentMode (used by TestSandboxPromptLine above) deliberately builds an
// env with no Wrapper "so a createDelegate floor test can run under a concrete
// parent box" — this test instead exercises the real EnableSandbox path so a
// Wrapper (and its real, on-disk scratch dir) exists.
func TestSandboxPromptLineIncludesScratchDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host := sbxOverlayBwrapFacts(t.TempDir())
	local := sbxSandboxPromptEnv(t, host, root, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite})

	got := sandboxPromptLine(local)
	if !strings.Contains(got, "workspace-write (network on) — fixed for this session") {
		t.Fatalf("sandbox prompt line lost the mode/network text: %q", got)
	}
	scratch := local.Wrapper.ScratchDir()
	if scratch == "" {
		t.Fatal("EnableSandbox must provision a session scratch dir")
	}
	if !strings.Contains(got, scratch) {
		t.Fatalf("sandbox prompt line must name the scratch directory so the model can find it: got %q, want it to contain %q", got, scratch)
	}
}

func TestSandboxPromptLineReadOnlyDelegateScratchGuidance(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	net := true
	host := sbxOverlayBwrapFacts(t.TempDir())
	local := sbxSandboxPromptEnv(t, host, root, sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly, Network: &net})

	got := sandboxPromptLine(local)
	if !strings.Contains(got, "read-only (network on) — fixed for this session") {
		t.Fatalf("read-only prompt line lost the mode/network text: %q", got)
	}
	scratch := local.Wrapper.ScratchDir()
	if scratch == "" {
		t.Fatal("EnableSandbox must provision a session scratch dir")
	}
	if !strings.Contains(got, scratch) {
		t.Fatalf("read-only prompt line must name the scratch directory: got %q, want it to contain %q", got, scratch)
	}
	if !strings.Contains(got, "$"+envvars.TmpDir.Name) {
		t.Fatalf("read-only prompt line must name the other writable directory: %q", got)
	}

	// A read-only box also states where writes are allowed, which names $TMPDIR
	// again; a writable box names it only as a directory that exists.
	other := sbxSandboxPromptEnv(t, host, root, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net})
	tmpVar := "$" + envvars.TmpDir.Name
	writableLine := sandboxPromptLine(other)
	if strings.Count(got, tmpVar) <= strings.Count(writableLine, tmpVar) {
		t.Fatalf("read-only prompt line must add a write boundary naming %s:\nread-only: %q\nwritable: %q", tmpVar, got, writableLine)
	}
}

// sbxSandboxPromptEnv resolves policy on host for root and enables a real
// sandbox wrapper and scratch directory on a fresh local environment.
func sbxSandboxPromptEnv(t *testing.T, host sandbox.HostFacts, root string, policy sandbox.SandboxPolicy) *execenv.LocalExecutionEnvironment {
	t.Helper()
	rp, err := sandbox.Resolve(policy, host, root)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	local := execenv.NewLocalExecutionEnvironment(root)
	t.Cleanup(func() { local.Cleanup(); local.DisposeSandboxScratch() })
	if err := local.EnableSandbox(&rp); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	return local
}

func TestReadOnlyDelegateDumbModelWritesOnlyToPromptNamedScratch(t *testing.T) {
	// The absolute path the prompt gives alongside the scratch variable.
	namedScratch := regexp.MustCompile(regexp.QuoteMeta("$"+envvars.EVENERScratchDir.Name) + `[^\n]*?: (/[^\n]+?)\.(?:\s|$)`)

	root := t.TempDir()
	sbxIsolatedTmpDir(t)
	host := sbxOverlayBwrapFacts(t.TempDir())
	var chosenPath string
	var sawGuidance bool
	childFinished := make(chan struct{}, 1)
	childClient := llm.NewClient()
	childAdapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		var prompt strings.Builder
		for _, msg := range req.Messages {
			prompt.WriteString(msg.Text())
			prompt.WriteByte('\n')
		}
		promptText := prompt.String()
		// This intentionally literal model has no recovery strategy: without
		// the scratch path, it tries the obvious relative path in the
		// worktree and the real read-only file tool must reject it.
		chosenPath = "dumb-report.md"
		if match := namedScratch.FindStringSubmatch(promptText); match != nil {
			sawGuidance = true
			chosenPath = filepath.Join(match[1], "dumb-report.md")
		}

		args, _ := json.Marshal(map[string]string{
			"file_path": chosenPath,
			"content":   "the literal delegate wrote this report\n",
		})
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "write_scratch_report",
			Name:      "write_file",
			Arguments: args,
			Type:      "function",
		})
	}, func(req llm.Request) llm.Response {
		childFinished <- struct{}{}
		return communicateWithDefaultOutput("wrote the report")
	})
	childClient.Register(childAdapter)
	registerTestSessionNamer(childClient)

	parent := newSession(t, withClient(delegateTestClient(func(req llm.Request) llm.Response {
		return communicateWithDefaultOutput("parent done")
	})), withDir(root), withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot: true,
			noSyncJobStore:  true,
			childClientFactory: func() *llm.Client {
				return childClient
			},
			sandboxProber: sandboxtest.FakeProber{Facts: host},
		},
	}))
	eventsDone := make(chan struct{})
	go func() {
		for range parent.Events() {
		}
		close(eventsDone)
	}()
	t.Cleanup(func() {
		parent.Close()
		<-eventsDone
	})

	net := true
	ctx := tripwireCtx(t)
	res := parent.createDelegate(ctx, delegateArgs{
		Task:       "write a tiny report in the only writable location available to you",
		Sandbox:    "read-only",
		SandboxNet: &net,
	})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v", res.Err)
	}
	waitForTestSignal(t, childFinished, "read-only delegate completion")
	if !sawGuidance {
		t.Fatal("the literal delegate did not find the scratch directory in its system prompt")
	}
	if filepath.Base(chosenPath) != "dumb-report.md" || !filepath.IsAbs(chosenPath) {
		t.Fatalf("literal delegate chose %q, want an absolute scratch report path", chosenPath)
	}
	contents, err := os.ReadFile(chosenPath)
	if err != nil {
		t.Fatalf("read delegate scratch report %q: %v", chosenPath, err)
	}
	if string(contents) != "the literal delegate wrote this report\n" {
		t.Fatalf("scratch report contents = %q", contents)
	}
	if _, err := os.Stat(filepath.Join(root, "dumb-report.md")); !os.IsNotExist(err) {
		t.Fatalf("literal delegate unexpectedly wrote in the read-only worktree: err=%v", err)
	}
	if len(childAdapter.Requests()) < 2 {
		t.Fatalf("child model made %d requests, want a write turn followed by communicate", len(childAdapter.Requests()))
	}
}

// TestCreateDelegate_ResultEchoesSandboxBox: an enforced delegate echoes its box
// (mode + network) in the delegate result so the parent can verify the child's
// actual confinement; an unsandboxed delegate omits the key.
func TestCreateDelegate_ResultEchoesSandboxBox(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	c := delegateTestClient(func(req llm.Request) llm.Response { return communicateWithDefaultOutput("done") })
	s := sbxDelegateSessionAt(t, facts, c, lane, "sbx-echo-*", nil)

	res := s.createDelegate(context.Background(), delegateArgs{
		Task:       "do sandboxed work",
		Sandbox:    "restricted",
		SandboxNet: new(false),
	})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v", res.Err)
	}
	if res.Sandbox == nil || res.Sandbox.Mode != "restricted" || res.Sandbox.Network {
		t.Fatalf("result must echo the enforced box {restricted, net off}, got %+v", res.Sandbox)
	}

	out, err := marshalDelegateCreateResult(delegateCreateResult{
		DelegateID:     res.DelegateID,
		ChildSessionID: res.ChildSessionID,
		Type:           res.Type,
		Status:         string(res.Status),
		Reason:         res.Reason,
		Resumable:      res.Resumable,
		TranscriptRef:  res.TranscriptRef,
		Sandbox:        res.Sandbox,
	}, 30000)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(out, `"sandbox":{"mode":"restricted","network":false}`) {
		t.Errorf("marshaled result must include the sandbox object, got %s", out)
	}

	// An unsandboxed result omits the key entirely.
	out, err = marshalDelegateCreateResult(delegateCreateResult{
		DelegateID:     res.DelegateID,
		ChildSessionID: res.ChildSessionID,
		Type:           res.Type,
		Status:         string(res.Status),
		Reason:         res.Reason,
		Resumable:      res.Resumable,
		TranscriptRef:  res.TranscriptRef,
	}, 30000)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(out, `"sandbox"`) {
		t.Errorf("unsandboxed delegate must omit the sandbox key, got %s", out)
	}
}

// TestDelegate_PerDelegateSandboxWithoutIsolationDoesNotMutateParent: a
// delegate may request its own box WITHOUT isolation="worktree" (empty workingDir),
// which shares the parent's working dir. The per-delegate EnableSandbox mutates its
// env IN PLACE, so the clone-before-mutate guard is containment-critical: without it
// EnableSandbox would sandbox (or re-box) the SHARED parent env mid-session. Assert
// the child gets the requested box AND the parent env is untouched.
func TestDelegate_PerDelegateSandboxWithoutIsolationDoesNotMutateParent(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	// Root the OFF parent session at a real worktree so the child's restricted box
	// (resolved at the shared working dir, since workingDir=="") anchors there.
	s := sbxDelegateSessionAt(t, facts, nil, lane, "sbx-noiso-*", nil)

	parentEnv := s.currentEnv()
	parentLocal, ok := parentEnv.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("parent env must be a LocalExecutionEnvironment")
	}
	if parentLocal.Sandbox != nil || parentLocal.Wrapper != nil {
		t.Fatal("parent must start unsandboxed (off)")
	}

	// No isolation lane: a per-delegate sandbox on the parent's shared working dir.
	prepared := prepareStableChild(t, s, delegateArgs{Task: "child task", Sandbox: "restricted", SandboxNet: new(true), DelegationAllowance: new(0)})

	// (a) The child env is enforced with the REQUESTED box.
	childLocal, ok := prepared.sub.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("child env must be a LocalExecutionEnvironment")
	}
	if childLocal.Sandbox == nil || !childLocal.Sandbox.Enforced() || childLocal.Sandbox.Mode != sandbox.ModeRestricted {
		t.Fatalf("child env must be enforced restricted, got %+v", childLocal.Sandbox)
	}

	// (b) The SHARED parent env is UNCHANGED — same instance, still unsandboxed.
	if s.currentEnv() != parentEnv {
		t.Error("parent env identity changed after a no-isolation per-delegate sandbox spawn")
	}
	if parentLocal.Sandbox != nil || parentLocal.Wrapper != nil {
		t.Errorf("per-delegate sandbox mutated the shared parent env: Sandbox=%v Wrapper=%v", parentLocal.Sandbox, parentLocal.Wrapper)
	}
	// The child must be a distinct env instance (clone-before-mutate), not the parent.
	if childLocal == parentLocal {
		t.Error("child env must be a clone of the parent, not the shared parent instance")
	}
}

// TestCreateDelegate_SandboxNetWithoutModeRefusedEarly: setting sandbox_net alone
// under an unsandboxed parent is refused with a legible error (not silently
// dropped), before any IDs are minted.
func TestCreateDelegate_SandboxNetWithoutModeRefusedEarly(t *testing.T) {
	t.Parallel()
	_, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	s := sbxDelegateSession(t, facts) // parent env is off

	res := s.createDelegate(context.Background(), delegateArgs{Task: "do work", SandboxNet: new(false)})
	if res.Err == nil {
		t.Fatal("sandbox_net without a mode under an unsandboxed parent must be refused")
	}
	if !strings.Contains(res.Err.Error(), "invalid_request:") || !strings.Contains(res.Err.Error(), "requires a sandbox mode") {
		t.Errorf("refusal must explain sandbox_net requires a sandbox mode, got %v", res.Err)
	}
	if res.DelegateID != "" {
		t.Errorf("refusal must not mint a delegate id, got %q", res.DelegateID)
	}
}

func unsandboxedDelegateParent(t *testing.T) *Session {
	t.Helper()
	s := sbxDelegateSession(t, sbxBwrapFacts(t.TempDir()))
	sbxSetParentEnv(t, s, t.TempDir())
	return s
}

func requirePrepareFault(t *testing.T, point, dir string, policy *sandbox.SandboxPolicy) {
	t.Helper()
	s := unsandboxedDelegateParent(t)
	fault := errors.New(point)
	var reached bool
	s.cfg.testOnly.subagentPrepareFault = func(step string) error {
		if step == point {
			reached = true
			return fault
		}
		return nil
	}
	env, ownsFresh, err := s.prepareSubagentEnvironment(dir, policy)
	if !reached || err == nil || env != nil || ownsFresh {
		t.Fatalf("prepare at %s: reached=%v env=%T ownsFresh=%v err=%v", point, reached, env, ownsFresh, err)
	}
	// The two environment type checks reject an unsupported operation outright.
	// Re-rooting, resolving and enabling instead wrap the underlying cause.
	if point != "working_dir_env" && point != "sandbox_env" && !errors.Is(err, fault) {
		t.Fatalf("prepare at %s lost its cause: %v", point, err)
	}
}

func TestPrepareSubagentEnvironment_WorkingDirEnvFault(t *testing.T) {
	t.Parallel()
	requirePrepareFault(t, "working_dir_env", "/some/dir", nil)
}

func TestPrepareSubagentEnvironment_SandboxRerootFault(t *testing.T) {
	t.Parallel()
	requirePrepareFault(t, "sandbox_reroot", t.TempDir(), nil)
}

func TestPrepareSubagentEnvironment_SandboxEnvFault(t *testing.T) {
	t.Parallel()
	requirePrepareFault(t, "sandbox_env", "", &sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly})
}

func TestPrepareSubagentEnvironment_SandboxResolveFault(t *testing.T) {
	t.Parallel()
	requirePrepareFault(t, "sandbox_resolve", "", &sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly})
}

func TestPrepareSubagentEnvironment_SandboxEnableFault(t *testing.T) {
	t.Parallel()
	requirePrepareFault(t, "sandbox_enable", "", &sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly})
}

func TestPrepareSubagentEnvironment_NoWorkingDirNoSandbox(t *testing.T) {
	t.Parallel()
	s := unsandboxedDelegateParent(t)
	env, ownsFresh, err := s.prepareSubagentEnvironment("", nil)
	if err != nil || env == nil || env != s.currentEnv() || ownsFresh {
		t.Fatalf("inherit: env=%T ownsFresh=%v err=%v", env, ownsFresh, err)
	}
}

func TestPrepareSubagentEnvironment_WorkingDirSuccess(t *testing.T) {
	t.Parallel()
	s := unsandboxedDelegateParent(t)
	dir := realTempDirForTest(t)
	env, ownsFresh, err := s.prepareSubagentEnvironment(dir, nil)
	if err != nil || env == nil || env == s.currentEnv() || !ownsFresh {
		t.Fatalf("re-root: env=%T ownsFresh=%v err=%v", env, ownsFresh, err)
	}
	if got := env.WorkingDirectory(); got != dir {
		t.Fatalf("delegate working directory = %q, want %q", got, dir)
	}
}

// A delegate, with or without its own box, whose working directory leads into
// another repository is refused, including one inside the parent's workspace that
// is now a link.
func TestDelegateRefusesAWorkingDirectoryInAnotherRepository(t *testing.T) {
	lane, home := sbxLane(t)
	otherLane, _ := sbxLane(t)
	facts := sbxBwrapFacts(home)
	parent := sbxDelegateSession(t, facts)
	sbxSandboxedParent(t, parent, facts, lane)

	link := filepath.Join(lane, "delegate-dir")
	if err := os.Symlink(otherLane, link); err != nil {
		t.Fatal(err)
	}
	net := true
	own := &sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net}
	for _, dir := range []string{otherLane, link} {
		for _, requested := range []*sandbox.SandboxPolicy{nil, own} {
			_, _, err := parent.prepareSubagentEnvironment(dir, requested)
			if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
				t.Errorf("delegate at %s (own box %v) was not refused: %v", dir, requested != nil, err)
			}
		}
	}
	if _, _, err := parent.prepareSubagentEnvironment(lane, own); err != nil {
		t.Errorf("a delegate in the parent's own worktree was refused: %v", err)
	}
}

// A delegate in a workspace whose .git is a link, with or without its own box,
// is refused once the link leads to another repository in the workspace, and
// accepted again when the identical link is back.
func TestDelegateRefusesAChangedGitLink(t *testing.T) {
	work, home := testfs.CanonicalTempDir(t), t.TempDir()
	sbxGit(t, work, "init", "-q", "second")
	sbxGit(t, work, "init", "-q", "real")
	link := filepath.Join(work, ".git")
	relink := func(target string) {
		t.Helper()
		if err := os.RemoveAll(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	relink("real/.git")
	facts := sbxBwrapFacts(home)
	parent := sbxDelegateSession(t, facts)
	sbxSandboxedParent(t, parent, facts, work)

	net := true
	own := &sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net}
	for _, requested := range []*sandbox.SandboxPolicy{nil, own} {
		relink("second/.git")
		_, _, err := parent.prepareSubagentEnvironment(work, requested)
		if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
			t.Errorf("a delegate (own box %v) adopted the changed link: %v", requested != nil, err)
		}
		relink("real/.git")
		if _, _, err := parent.prepareSubagentEnvironment(work, requested); err != nil {
			t.Errorf("a delegate (own box %v) was refused with the recorded link back: %v", requested != nil, err)
		}
	}
}

// A cold delegate restore whose saved working directory is now a link into
// another repository is refused, and nothing is written there.
func TestDelegateRestoreRefusesAWorkingDirectoryThatIsNowALink(t *testing.T) {
	lane, home := sbxLane(t)
	otherLane, _ := sbxLane(t)
	facts := sbxBwrapFacts(home)
	parent := sbxDelegateSession(t, facts)
	sbxSandboxedParent(t, parent, facts, lane)

	workdir := filepath.Join(lane, "delegate-dir")
	if err := os.Mkdir(workdir, 0o755); err != nil {
		t.Fatal(err)
	}
	childID := identifier.MustNewSessionID()
	descriptor := delegatestore.Descriptor{
		ChildSessionID:    childID,
		TranscriptRef:     bucketref.RefFor("", childID),
		OwnerSessionID:    parent.id,
		VisibleSessionID:  parent.id,
		Task:              "work in the delegate directory",
		AgentType:         "default",
		ResolvedProfileID: "openai",
		ResolvedModel:     "gpt-5.2",
		FrozenRolePrompt:  defaultSubagentInstructions,
		ToolNameCeiling:   []string{"communicate", "write_file"},
		WorkingDir:        workdir,
		LocalEnvPolicy:    "default",
		Resumable:         true,
	}
	descriptor.Config.AgentName = "subagent"
	saveColdRestorableChild(t, parent.stateDir, schema.SessionMeta{}, childID, parent.id, descriptor.Task, workdir, 1)

	if err := os.Remove(workdir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherLane, workdir); err != nil {
		t.Fatal(err)
	}
	before := dirNames(t, otherLane)
	_, _, err := (delegateRuntime{owner: parent}).restoreIdle(delegateStartCommit{
		lease:      delegateLease{delegateID: identifier.MustNewDelegateID()},
		ctx:        context.Background(),
		descriptor: descriptor,
	})
	if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
		t.Fatalf("a restore into another repository was not refused: %v", err)
	}
	if after := dirNames(t, otherLane); !slices.Equal(before, after) {
		t.Errorf("the refused restore wrote into the other repository: %v -> %v", before, after)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// grantsToolchain reports whether a policy admits dir as a read root of its
// own.
func grantsToolchain(rp *sandbox.ResolvedPolicy, dir string) bool {
	if rp == nil {
		return false
	}
	want, err := os.Stat(dir)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(rp.Spawned.ReadRoots, func(root string) bool {
		got, err := os.Stat(root)
		return err == nil && os.SameFile(got, want)
	})
}

// A Go toolchain the parent session keeps inside its own worktree is admitted
// with that worktree. A delegate started in another worktree with an explicit
// sandbox must not receive it as a read root of its own: the parent can write
// that tree, so a task there could replace the toolchain with a link and have
// the delegate read wherever the link leads. A toolchain outside every
// worktree is granted as usual.
func TestExplicitDelegateSandboxLeavesTheParentWorktreeToolchainBehind(t *testing.T) {
	main := t.TempDir()
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	laneA := main + "-a"
	laneB := main + "-b"
	gittest.Run(t, main, "worktree", "add", "-q", laneA)
	gittest.Run(t, main, "worktree", "add", "-q", laneB)

	delegate := func(toolchain string) *sandbox.ResolvedPolicy {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		facts := sbxBwrapFacts(t.TempDir())
		facts.GoRoot = toolchain
		net := true
		env := execenv.NewLocalExecutionEnvironment(laneA)
		env.Sandbox = sbxResolve(t, facts, laneA, sandbox.ModeRestricted)
		t.Cleanup(env.Cleanup)
		s := &Session{cfg: SessionConfig{
			Sandbox:    sandbox.ModeRestricted.String(),
			SandboxNet: &net,
			testOnly:   testConfig{sandboxProber: sandboxtest.FakeProber{Facts: facts}},
		}, env: env}

		child, owns, err := s.prepareSubagentEnvironmentFor(laneB, &sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: &net}, "", "")
		if err != nil {
			t.Fatalf("prepare the delegate environment: %v", err)
		}
		if !owns {
			t.Fatal("the delegate must own a fresh environment")
		}
		local, ok := child.(*execenv.LocalExecutionEnvironment)
		if !ok {
			t.Fatalf("delegate environment is %T, want a local execution environment", child)
		}
		t.Cleanup(local.Cleanup)
		return local.Sandbox
	}

	if rp := delegate(filepath.Join(laneA, "vendor", "go")); grantsToolchain(rp, filepath.Join(laneA, "vendor", "go")) {
		t.Errorf("a toolchain inside the parent's worktree became a read root of the delegate's: %v", rp.Spawned.ReadRoots)
	}
	outside := filepath.Join(t.TempDir(), "sdk", "go")
	if rp := delegate(outside); !grantsToolchain(rp, outside) {
		t.Errorf("a toolchain outside every worktree was not granted to the delegate: %v", rp.Spawned.ReadRoots)
	}
}

// sbxMintScratchEnv runs a command in raw's local environment so it mints its
// session scratch, returning that environment and scratch directory.
func sbxMintScratchEnv(t *testing.T, raw execenv.ExecutionEnvironment) (*execenv.LocalExecutionEnvironment, string) {
	t.Helper()
	env, ok := raw.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("env = %T, want a local environment", raw)
	}
	if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	return env, env.SessionScratchDir()
}

// A candidate does not always OWN what it holds: prepareSubagentEnvironment
// hands back the parent's environment untouched when the delegate needs neither
// a working-dir re-root nor a box of its own. close() already guards its scratch
// handoff on the child's ownsEnv for exactly that reason, and the discard path
// has to make the same distinction — otherwise aborting one candidate deletes the
// scratch dir out from under the live parent still working in it.
func TestDiscardRestoredCandidateLeavesASharedEnvironmentAlone(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	parent := newSession(t, withClient(client), withDir(t.TempDir()))
	shared, sharedScratch := sbxMintScratchEnv(t, parent.currentEnv())
	if sharedScratch == "" {
		t.Fatal("the parent minted no session scratch, so there is nothing to protect")
	}

	// A candidate on the parent's own environment, exactly as a delegate with no
	// working dir and no per-delegate box gets one.
	candidate, err := NewSession(client, parent.currentProfile(), shared, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the parent's environment: %v", err)
	}

	candidate.discardRestoredCandidate()

	if _, err := os.Stat(sharedScratch); err != nil {
		t.Errorf("discarding a candidate on the parent's shared environment removed its scratch %s: %v", sharedScratch, err)
	}
	if got := shared.SessionScratchDir(); got != sharedScratch {
		t.Errorf("parent scratch = %q after the discard, want the one it is still using %q", got, sharedScratch)
	}
}

// A grandchild restore runs as the CHILD owner, and a child never runs
// prepareRetainedScratch — so the failed restore settles with no pool, the
// exact state the round-11 nil-pool dispose branch was written for. But the
// environment it fails on can be the live parent's shared one, not a fresh
// one this restore created: the caller's mintedScratch gate only proves the
// environment held no SCRATCH at adoption time, while the parent's
// world-usable TMPDIR directory — provisioned long before this restore and
// still serving the parent's spawned children — is something
// DisposeSessionScratch also removes, breaking removeUnsandboxedTmpLocked's
// own rule that a live env keeps its container. The settle must leave the
// shared environment alone entirely — its container by that rule, and since
// round 51 its scratch too: the empty-snapshot record cannot attribute what
// stands there, so the construction's own mint now stays with the live parent
// that owns it.
func TestRestoreIdleFailureOnASharedEnvKeepsTheParentTempContainer(t *testing.T) {
	meta, client, profile, stateDir, workspace, _ := closedDelegateResourceBootstrapFixture(t)
	root, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()

	// The child owner: its own working directory gives it a private plain
	// unsandboxed environment (the write-capable ceiling keeps the restore off
	// the read-only floor), and being a child it owns no retained-scratch pool.
	childID := identifier.MustNewSessionID()
	childWorkspace := t.TempDir()
	childConfig := meta.Config.Clone()
	childConfig.AgentName = "subagent"
	childDescriptor := delegatestore.Descriptor{
		ChildSessionID:    childID,
		TranscriptRef:     bucketref.RefFor("", childID),
		OwnerSessionID:    meta.ID,
		VisibleSessionID:  meta.ID,
		Task:              "own the grandchild's restore",
		AgentType:         "default",
		ResolvedProfileID: "openai",
		ResolvedModel:     "gpt-5.2",
		FrozenRolePrompt:  defaultSubagentInstructions,
		ToolNameCeiling:   []string{"communicate", "write_file"},
		WorkingDir:        childWorkspace,
		LocalEnvPolicy:    "default",
		Config:            childConfig,
		Resumable:         true,
	}
	saveColdRestorableChild(t, stateDir, meta, childID, meta.ID, childDescriptor.Task, childWorkspace, 1)
	childSub, _, err := (delegateRuntime{owner: root}).restoreIdle(delegateStartCommit{
		lease:      delegateLease{delegateID: identifier.MustNewDelegateID()},
		ctx:        context.Background(),
		descriptor: childDescriptor,
	})
	if err != nil {
		t.Fatalf("restore the child owner: %v", err)
	}
	defer childSub.sess.discardRestoredCandidate()
	parent := childSub.sess
	parentEnv, ok := parent.env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("child owner env = %T, want a local environment", parent.env)
	}
	if dir := parentEnv.SessionScratchDir(); dir != "" {
		t.Fatalf("fixture expected the child owner's environment scratchless before the grandchild restore, got %q", dir)
	}

	// The parent's environment has already served commands, so it holds the
	// world-usable TMPDIR directory every spawned child receives. The scratch
	// that first command minted is then dropped — DisposeUnsandboxedScratch's
	// own contract keeps the container and its lease — so the grandchild's
	// restore enters against a scratchless environment that nonetheless holds
	// a live container: exactly the live-parent shape.
	probe, err := parentEnv.ExecCommand(context.Background(), `printf %s "$TMPDIR"`, 5000, "", nil)
	if err != nil {
		t.Fatalf("probe the parent's TMPDIR: %v", err)
	}
	containerDir := strings.TrimSpace(probe.Stdout)
	if containerDir == "" {
		t.Fatal("fixture expected the parent environment to hold a TMPDIR directory")
	}
	parentEnv.DisposeUnsandboxedScratch()
	if dir := parentEnv.SessionScratchDir(); dir != "" {
		t.Fatalf("fixture expected the parent environment scratchless before the grandchild restore, got %q", dir)
	}

	// The grandchild is committed against the child owner with the SAME
	// working directory, which is what routes its restore onto the parent's
	// live shared environment instead of building a fresh one.
	grandchildID := identifier.MustNewSessionID()
	grandchildConfig := meta.Config.Clone()
	grandchildConfig.AgentName = "subagent"
	grandchildDescriptor := delegatestore.Descriptor{
		ChildSessionID:    grandchildID,
		TranscriptRef:     bucketref.RefFor("", grandchildID),
		OwnerSessionID:    childID,
		VisibleSessionID:  childID,
		Task:              "fail construction on the shared environment",
		AgentType:         "default",
		ResolvedProfileID: "openai",
		ResolvedModel:     "gpt-5.2",
		FrozenRolePrompt:  defaultSubagentInstructions,
		ToolNameCeiling:   []string{"communicate", "write_file"},
		WorkingDir:        childWorkspace,
		LocalEnvPolicy:    "default",
		Config:            grandchildConfig,
		Resumable:         true,
	}
	saveColdRestorableChild(t, stateDir, meta, grandchildID, childID, grandchildDescriptor.Task, childWorkspace, 2)
	// The snapshot only runs commands in a repo, and running commands is what
	// mints the shared environment's scratch.
	sbxGit(t, childWorkspace, "init", "-q")
	scratchBase := sbxIsolatedTmpDir(t)
	boom := errors.New("grandchild construction failed")
	parent.cfg.testOnly.skipGitSnapshot = false
	parent.cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return boom
		}
		return nil
	}

	if _, _, err := (delegateRuntime{owner: parent}).restoreIdle(delegateStartCommit{
		lease:      delegateLease{delegateID: identifier.MustNewDelegateID()},
		ctx:        context.Background(),
		descriptor: grandchildDescriptor,
	}); !errors.Is(err, boom) {
		t.Fatalf("restoreIdle error = %v, want %v", err, boom)
	}

	// The grandchild's construction minted a fresh scratch on the shared
	// environment — and on a shared environment that mint cannot be told
	// apart from a concurrent actor's, so it stays with the live parent that
	// owns it: the environment reuses it on its next command, and its close
	// releases the lease for the sweeper to collect.
	if dirs := sandboxScratchDirs(t, scratchBase); len(dirs) != 1 {
		t.Errorf("failed grandchild restore left %v scratch dirs; the shared env must keep exactly the one mint it holds", dirs)
	}
	if dir := parentEnv.SessionScratchDir(); dir == "" {
		t.Fatal("the shared environment lost the minted scratch it owns")
	}
	// The parent's container is NOT this restore's to remove: the live parent
	// and its already-spawned children still point at it as TMPDIR.
	if _, err := os.Stat(containerDir); err != nil {
		t.Errorf("the failed grandchild restore destroyed the live parent's TMPDIR directory %q: %v", containerDir, err)
	}
}

// disposeUnadoptedSubagentSession is the create-path twin of
// discardRestoredCandidate, and the two have to make the same two decisions:
// drop BOTH scratch dirs of an environment built for the child (Close only
// releases the unsandboxed one's lease and keeps the directory), and leave a
// shared environment alone, since it belongs to the live parent.
func TestDisposeUnadoptedSubagentSessionDisposesEveryScratchItOwns(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})

	owned := newSession(t, withClient(client), withDir(t.TempDir()))
	_, ownedScratch := sbxMintScratchEnv(t, owned.currentEnv())
	if ownedScratch == "" {
		t.Fatal("the child env minted no session scratch, so there is nothing to dispose")
	}

	owned.ownsEnv = true
	disposeUnadoptedSubagentSession(owned)

	if got := owned.State(); got != SessionClosed {
		t.Errorf("unadopted child state = %q, want %q", got, SessionClosed)
	}
	if _, err := os.Stat(ownedScratch); !os.IsNotExist(err) {
		t.Errorf("unadopted child retained its scratch %s: stat err = %v", ownedScratch, err)
	}

	parent := newSession(t, withClient(client), withDir(t.TempDir()))
	shared, sharedScratch := sbxMintScratchEnv(t, parent.currentEnv())
	// Counting Cleanup is how the second decision is observable: Cleanup is what
	// releases the environment's live scratch leases and signals the processes it
	// tracks, and on a shared environment both belong to the live parent.
	counted := &cleanupCountingEnv{ExecutionEnvironment: shared}
	sharing, err := NewSession(client, parent.currentProfile(), counted, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the parent's environment: %v", err)
	}

	disposeUnadoptedSubagentSession(sharing)

	if got := sharing.State(); got != SessionClosed {
		t.Errorf("child sharing the parent's environment was left %q, want %q", got, SessionClosed)
	}
	if got := counted.count(); got != 0 {
		t.Errorf("unadopted child ran Cleanup %d time(s) on the parent's environment, releasing the parent's live scratch lease and signalling the processes it tracks", got)
	}
	if _, err := os.Stat(sharedScratch); err != nil {
		t.Errorf("disposing a child on the parent's shared environment removed its scratch %s: %v", sharedScratch, err)
	}
}

// A stable delegate's construction hands prepareSubagentRunFromSelection an
// environment the isolation step already prepared, so the spawn's own rollback
// deliberately leaves that environment alone and delegateIsolation.cleanup is
// what rolls it back. The construction it wraps runs the child's git snapshot, which mints an
// unsandboxed environment's scratch, so this rollback has to drop both dirs too.
func TestDelegateIsolationCleanupDisposesEveryScratchItOwns(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	owner := newSession(t, withClient(client), withDir(t.TempDir()))
	fresh, scratch := sbxMintScratchEnv(t, owner.currentEnv().(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(t.TempDir()))
	if scratch == "" {
		t.Fatal("the isolated env minted no session scratch, so there is nothing to dispose")
	}

	// No worktree path: this is the plain re-rooted/boxed lane, whose rollback is
	// only the environment.
	delegateIsolation{env: fresh, ownsFreshEnv: true}.cleanup(owner, "")

	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Errorf("delegate isolation rollback retained scratch %s: stat err = %v", scratch, err)
	}
}

// Worktree re-entry (a resume of a session that was working in a worktree)
// REPLACES the session's environment with a clone rooted in that worktree, and
// initSessionState's snapshot then mints THAT clone's scratch, named after the
// session. A restore that fails after re-entry keeps that named scratch for the
// next resume and leaves no disposable scratch behind.
func TestWorktreeReentryRestoreFailureKeepsOnlyTheNamedScratch(t *testing.T) {
	lane, _ := sbxLane(t)
	launchDir := t.TempDir()
	stateDir := t.TempDir()
	meta := artifactRestoreMeta(t)
	meta.WorktreePath = lane
	meta.WorktreeRestoreRoot = launchDir

	scratchBase := sbxIsolatedTmpDir(t)
	boom := errors.New("restore failed after the snapshot")
	cfg := artifactRestoreConfig(t, stateDir)
	// Production's snapshot path, so the re-entered environment mints its scratch
	// before the fault fails the restore after it.
	cfg.testOnly.skipGitSnapshot = false
	cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return boom
		}
		return nil
	}

	launchEnv := execenv.NewLocalExecutionEnvironment(launchDir)
	if _, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), launchEnv, meta, cfg); !errors.Is(err, boom) {
		t.Fatalf("restore error = %v, want %v", err, boom)
	}
	// The launch environment belongs to the caller, whose own failure path
	// disposes it (run.go, serve.go, restoreIdle); everything left after that is
	// the restore's own.
	_ = launchEnv.DisposeSessionScratch()

	want := filepath.Join("scratch", meta.ID, meta.ID)
	if left := sandboxScratchDirs(t, scratchBase); !slices.Equal(left, []string{want}) {
		t.Errorf("failed worktree re-entry restore left scratch %v, want only the session's named %s", left, want)
	}
}

// A fresh WithWorkingDirectory clone SHARES the parent's process table -- the
// runningPIDs map is copied by pointer -- so Cleanup on a child's OWN clone
// signals the parent's in-flight tools, not just the child's. An unadopted child
// therefore never runs its environment's Cleanup at all: it closes the session
// and disposes the scratch it owns, and every tracked process stays with the
// environment that tracks it.
func TestDisposeUnadoptedSubagentSessionLeavesTheParentsProcessesAlone(t *testing.T) {
	dir := t.TempDir()
	parentEnv := execenv.NewLocalExecutionEnvironment(dir)
	t.Cleanup(parentEnv.Cleanup)
	handle, err := parentEnv.StreamCommand(context.Background(), "sleep 30", dir, nil, io.Discard)
	if err != nil {
		t.Fatalf("StreamCommand: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_, _ = handle.Wait()
		close(exited)
	}()

	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	child, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), parentEnv.WithWorkingDirectory(t.TempDir()), SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on a fresh clone: %v", err)
	}

	child.ownsEnv = true
	disposeUnadoptedSubagentSession(child)

	// No bound needed: a Cleanup that reached this process would have signalled
	// it, waited out the termination grace and killed it, all before the dispose
	// call returned — so its exit is already visible here if it happened at all.
	select {
	case <-exited:
		t.Fatalf("disposing an unadopted child ended the parent's in-flight process %d", handle.Pid)
	default:
	}
	// The other half: the process is still the parent's to end, so it never left
	// the environment that tracks it. Awaiting the real exit rather than a bound;
	// a cleanup that never ends it hangs until the package deadline, which is the
	// same failure with a clearer report.
	parentEnv.Cleanup()
	<-exited
}

// TestDegradedDelegateSpawnFailureReleasesItsScratchLease: the degraded box
// provisions a scratch dir like any other per-delegate sandbox, so a spawn that
// fails after provisioning must release it. The scratch holds a flock lease
// until it is retained or cleaned, and the crashed-scratch sweeper only
// reclaims candidates whose lease it can acquire — so a leaked lease survives
// the sweeper for the daemon's whole uptime. Driven through the real abort path
// (a nil child client fails NewSession after the environment is prepared). Not
// parallel: it isolates TMPDIR to observe the scratch base.
func TestDegradedDelegateSpawnFailureReleasesItsScratchLease(t *testing.T) {
	isolated := sbxIsolatedTmpDir(t)

	lane, home := sbxLane(t)
	facts := sbxNoBackendFacts(home)
	s := sbxDelegateSessionAt(t, facts, nil, lane, "sbx-degrade-leak-*", func() *llm.Client { return nil })

	if before := sandboxScratchDirs(t, isolated); len(before) != 0 {
		t.Fatalf("isolated tmp base must start free of sandbox scratch, got %v", before)
	}

	// A read-only agent type derives the degraded box on its own.
	res := s.createDelegate(context.Background(), delegateArgs{Task: "child task", AgentType: "explorer"})
	if res.Err == nil {
		t.Fatal("expected NewSession to fail with a nil child client")
	}
	kept := sandboxScratchDirs(t, isolated)
	if len(kept) == 0 {
		t.Fatal("the failed start kept no scratch, so the lease check below would prove nothing")
	}
	for _, dir := range kept {
		if scratchLeaseHeld(t, filepath.Join(sandbox.UserTempDir(isolated), dir)) {
			t.Errorf("degraded delegate scratch %s still holds its lease after the failed start", dir)
		}
	}
}

// TestDelegate_PerDelegateSandboxCleansScratchOnSpawnFailure: when a
// per-delegate sandbox EnableSandbox's a fresh env and the spawn then fails at
// NewSession, the provisioned scratch dir must release its lease, not leak it. A nil child
// client (via childClientFactory) forces NewSession to fail AFTER EnableSandbox. Not
// parallel: it isolates TMPDIR to observe the sandbox scratch base.
func TestDelegate_PerDelegateSandboxCleansScratchOnSpawnFailure(t *testing.T) {
	isolated := sbxIsolatedTmpDir(t)

	lane, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	s := sbxDelegateSessionAt(t, facts, nil, lane, "sbx-leak-*", func() *llm.Client { return nil })

	if before := sandboxScratchDirs(t, isolated); len(before) != 0 {
		t.Fatalf("isolated tmp base must start free of sandbox scratch, got %v", before)
	}

	res := s.createDelegate(context.Background(), delegateArgs{Task: "child task", Sandbox: "restricted"})
	if res.Err == nil {
		t.Fatal("expected NewSession to fail with a nil child client")
	}
	// The failed start keeps its stable identity, so its named scratch stays
	// in the root's tree for the archive; what must not outlive the failure
	// is the lease that keeps the crashed-scratch sweeper away from it.
	kept := sandboxScratchDirs(t, isolated)
	if len(kept) == 0 {
		t.Fatal("the failed start kept no scratch, so the lease check below would prove nothing")
	}
	for _, dir := range kept {
		if scratchLeaseHeld(t, filepath.Join(sandbox.UserTempDir(isolated), dir)) {
			t.Errorf("per-delegate sandbox scratch %s still holds its lease after the failed start", dir)
		}
	}
}

// A per-delegate-sandbox delegate owns a fresh env whose EnableSandbox mints its
// scratch in the root's tree. Closing an unarchived parent keeps that scratch.
// Not parallel: isolates TMPDIR to observe the scratch base.
func TestParentCloseKeepsPerDelegateSandboxScratch(t *testing.T) {
	isolated := sbxIsolatedTmpDir(t)

	lane, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	c := delegateTestClient(func(req llm.Request) llm.Response { return communicateWithDefaultOutput("done") })
	s := sbxDelegateSessionAt(t, facts, c, lane, "sbx-close-*", nil)

	res := s.createDelegate(context.Background(), delegateArgs{
		Task:    "do sandboxed work",
		Sandbox: "restricted",
	})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v", res.Err)
	}
	// The sandboxed child provisioned a scratch dir named in the parent's tree.
	got := sandboxScratchDirs(t, isolated)
	if len(got) == 0 {
		t.Fatalf("expected a per-delegate sandbox scratch dir after spawn, found none in %s", isolated)
	}
	tree := filepath.Join("scratch", s.id) + string(filepath.Separator)
	for _, dir := range got {
		if !strings.HasPrefix(dir, tree) {
			t.Errorf("delegate scratch %s is outside the root's tree %s", dir, tree)
		}
	}

	// Closing an unarchived parent keeps the child's scratch: only archiving the
	// root removes the tree.
	s.Close()
	if left := sandboxScratchDirs(t, isolated); !slices.Equal(left, got) {
		t.Errorf("parent close changed the per-delegate scratch: before %v, after %v", got, left)
	}
}
