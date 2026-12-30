package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/llm"
)

// writeTestFile writes content creating parent dirs.
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDoctorTurnIDsToolAppliesSinceAndBucket(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucketA := transcripttest.NewBucketUnder(t, stateHome)
	bucketB := transcripttest.NewBucketUnder(t, stateHome)

	sidA := writeDoctorFixtureSession(t, bucketA)
	sidB := writeDoctorFixtureSession(t, bucketB)

	// Write a reserved turn into sidA's transcript
	turnA := schema.NewTurn(schema.TurnUserInput, llm.User("ask"))
	turnA.ClientMutationID = "cm-turn_11"
	turnA.StableTurnID = "turn_11"
	transcripttest.SeedTranscript(t, bucketA, schema.SessionMeta{ID: sidA}, turnA)

	// Write a reserved turn into sidB's transcript
	turnB := schema.NewTurn(schema.TurnUserInput, llm.User("ask"))
	turnB.ClientMutationID = "cm-turn_12"
	turnB.StableTurnID = "turn_12"
	transcripttest.SeedTranscript(t, bucketB, schema.SessionMeta{ID: sidB}, turnB)

	// Set sidA's transcript mtime to 10 days ago
	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	if err := os.Chtimes(schema.SessionTranscriptPath(bucketA, sidA), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	rt := doctorToolForTest(t, stateHome)

	// Scoped to bucketA
	outBucketA, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "turnids",
		"bucket":  filepath.Base(bucketA),
	})
	if err != nil {
		t.Fatalf("turnids bucket: %v", err)
	}
	scanA, ok := outBucketA.(doctor.TurnIDScan)
	if !ok {
		t.Fatalf("result = %T, want doctor.TurnIDScan", outBucketA)
	}
	if scanA.SessionsScanned != 1 || len(scanA.Sessions) != 1 || scanA.Sessions[0].SessionID != sidA {
		t.Errorf("bucket filter: scanned = %d, sessions = %+v, want only sidA", scanA.SessionsScanned, scanA.Sessions)
	}

	// Filtered by since (24h)
	outSince, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "turnids",
		"since":   "24h",
	})
	if err != nil {
		t.Fatalf("turnids since: %v", err)
	}
	scanSince, ok := outSince.(doctor.TurnIDScan)
	if !ok {
		t.Fatalf("result = %T, want doctor.TurnIDScan", outSince)
	}
	if scanSince.SessionsScanned != 1 || len(scanSince.Sessions) != 1 || scanSince.Sessions[0].SessionID != sidB {
		t.Errorf("since filter: scanned = %d, sessions = %+v, want only sidB", scanSince.SessionsScanned, scanSince.Sessions)
	}

	// Cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = rt.Exec(ctx, nil, map[string]any{"command": "turnids"})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled ctx error = %v, want context.Canceled", err)
	}
}

func TestDoctorAPILogToolSurfacesUnrecordedHealth(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)

	// Empty 0-byte .api.jsonl file
	apiPath := filepath.Join(bucket, "sessions", sid+".api.jsonl")
	if err := os.WriteFile(apiPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Meta has TurnCount: 2
	if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{ID: sid, TurnCount: 2}); err != nil {
		t.Fatal(err)
	}

	rt := doctorToolForTest(t, stateHome)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command":  "apilog",
		"selector": sid,
		"health":   true,
	})
	if err != nil {
		t.Fatalf("apilog health: %v", err)
	}
	res, ok := out.(doctor.APIHealthResult)
	if !ok {
		t.Fatalf("result = %T, want doctor.APIHealthResult", out)
	}
	if res.APILogEnabled || !res.Unrecorded || res.Status != "not_recorded" {
		t.Errorf("unrecorded health: api_log_enabled=%t, unrecorded=%t, status=%q; want false/true/not_recorded", res.APILogEnabled, res.Unrecorded, res.Status)
	}
}

// doctorToolForTest builds a session with a real state dir (one bucket, one
// session fixture written by the caller) and returns its doctor_evener
// registered tool plus the state root to pass.
func doctorToolForTest(t *testing.T, stateHome string) tool.RegisteredTool {
	t.Helper()
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai"})
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: stateHome,
		clock:    agenttest.NewFakeClock(),
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)

	tools := doctorTools(newToolDeps(sess))
	if len(tools) != 1 || tools[0].Definition.Name != "doctor_evener" {
		t.Fatalf("doctorTools = %d tools, want exactly one named doctor_evener", len(tools))
	}
	return tools[0]
}

// TestDoctorEvener_LocateResolvesSelector proves the tool executes a locate
// against the session's own state root with no state_dir argument: the
// invocation class that failed with `evener: command not found` when the
// skill shelled out.
func TestDoctorEvener_LocateResolvesSelector(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)

	rt := doctorToolForTest(t, stateHome)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command":  "locate",
		"selector": sid,
	})
	if err != nil {
		t.Fatalf("doctor_evener locate: %v", err)
	}
	paths, ok := out.(doctor.Paths)
	if !ok {
		t.Fatalf("locate result = %T, want doctor.Paths", out)
	}
	if paths.SessionID != sid {
		t.Errorf("session_id = %q, want fixture sid %q", paths.SessionID, sid)
	}
	if !strings.HasSuffix(paths.TranscriptPath, sid+".transcript.jsonl") {
		t.Errorf("transcript_path = %q, want flat SID-prefixed path", paths.TranscriptPath)
	}
}

// TestDoctorEvener_StateDirOverride proves an explicit state_dir beats the
// session default.
func TestDoctorEvener_StateDirOverride(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)

	other := transcripttest.NewStateHome(t)
	rt := doctorToolForTest(t, other)

	// against the session's own (empty) root: not found
	_, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "locate", "selector": sid,
	})
	if err == nil {
		t.Fatal("locate against empty root should fail")
	}

	// with explicit state_dir: resolves
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "locate", "selector": sid, "state_dir": stateHome,
	})
	if err != nil {
		t.Fatalf("locate with state_dir: %v", err)
	}
	paths, ok := out.(doctor.Paths)
	if !ok {
		t.Fatalf("locate result = %T, want doctor.Paths", out)
	}
	if paths.SessionID != sid {
		t.Errorf("session_id = %q, want fixture sid %q", paths.SessionID, sid)
	}
}

// An explicit state_dir reads only where the session's file tools may, judged at
// the location its symlinks lead to. The session's own root stays available.
func TestDoctorEvener_StateDirHonoursTheReadPolicy(t *testing.T) {
	work := worktree.CanonicalOrClean(t.TempDir())
	outside := transcripttest.NewStateHome(t)
	sid := writeDoctorFixtureSession(t, transcripttest.NewBucketUnder(t, outside))
	inside := filepath.Join(work, "state")
	insideSID := writeDoctorFixtureSession(t, transcripttest.NewBucketUnder(t, inside))
	link := filepath.Join(work, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
	masking, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly, DenylistAdd: []string{outside}}, facts, work)
	if err != nil {
		t.Fatal(err)
	}
	restricted, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}, facts, work)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		policy sandbox.ResolvedPolicy
		kind   sandbox.DenialReason
	}{
		{"masked", masking, sandbox.DenialMasked},
		{"outside the readable roots", restricted, sandbox.DenialOutsideReadRoots},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := execenv.NewLocalExecutionEnvironment(work)
			env.Sandbox = &tc.policy
			locate := func(tool tool.RegisteredTool, sid, dir string) error {
				_, err := tool.Exec(context.Background(), env, map[string]any{"command": "locate", "selector": sid, "state_dir": dir})
				return err
			}
			elsewhere := doctorToolForTest(t, transcripttest.NewStateHome(t))
			for _, dir := range []string{outside, link} {
				denied, ok := sandbox.AsDenied(locate(elsewhere, sid, dir))
				if !ok || denied.ReasonKind != tc.kind {
					t.Errorf("state_dir %q: denial = %+v, want kind %v", dir, denied, tc.kind)
				}
			}
			if err := locate(elsewhere, insideSID, inside); err != nil {
				t.Errorf("a readable state_dir must resolve: %v", err)
			}
			if err := locate(doctorToolForTest(t, outside), sid, outside); err != nil {
				t.Errorf("naming the session's own state root must resolve: %v", err)
			}
		})
	}
}

// The read policy covers everything a command would open beneath an explicit
// state_dir, at whatever level a symlink leads out of it.
func TestDoctorEvener_StateDirLinksBeneathHonourTheReadPolicy(t *testing.T) {
	work := worktree.CanonicalOrClean(t.TempDir())
	outside := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, outside)
	sid := writeDoctorFixtureSession(t, bucket)
	facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
	masking, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, DenylistAdd: []string{outside}}, facts, work)
	if err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(work)
	env.Sandbox = &masking
	elsewhere := doctorToolForTest(t, transcripttest.NewStateHome(t))
	transcriptOf := func(stateDir, sid string) error {
		_, err := elsewhere.Exec(context.Background(), env, map[string]any{"command": "transcript", "selector": sid, "state_dir": stateDir})
		return err
	}

	linkedBucket := filepath.Join("evener", "projects", "p")
	sessionFile := func(suffix string) string { return filepath.Join("sessions", sid+suffix) }
	for _, tc := range []struct {
		name string
		// link is the symlink's place under the state_dir, target what it names.
		link, target string
	}{
		{"projects directory", "evener/projects", filepath.Join(outside, "evener", "projects")},
		{"bucket", "evener/projects/p", bucket},
		{"sessions directory", "evener/projects/p/sessions", filepath.Join(bucket, "sessions")},
		{"transcript", filepath.Join(linkedBucket, sessionFile(".transcript.jsonl")), filepath.Join(bucket, sessionFile(".transcript.jsonl"))},
		{"session directory", filepath.Join(linkedBucket, sessionFile("")), filepath.Join(bucket, sessionFile(""))},
		{"job journal", filepath.Join(linkedBucket, sessionFile(""), "jobs.jsonl"), filepath.Join(bucket, sessionFile(""), "jobs.jsonl")},
		{"mutation store", filepath.Join(linkedBucket, "mutations", sid+".json"), filepath.Join(bucket, sessionFile(".meta.json"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir, err := os.MkdirTemp(work, "state")
			if err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(stateDir, tc.link)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.target, link); err != nil {
				t.Fatal(err)
			}
			if denied, ok := sandbox.AsDenied(transcriptOf(stateDir, sid)); !ok || denied.ReasonKind != sandbox.DenialMasked {
				t.Errorf("denial = %+v, want a masked denial", denied)
			}
		})
	}

	t.Run("a bucket whose siblings lead out", func(t *testing.T) {
		stateDir := filepath.Join(work, "siblings")
		own := transcripttest.NewBucketUnder(t, stateDir)
		if err := os.Symlink(bucket, filepath.Join(filepath.Dir(own), "p")); err != nil {
			t.Fatal(err)
		}
		if denied, ok := sandbox.AsDenied(transcriptOf(own, sid)); !ok || denied.ReasonKind != sandbox.DenialMasked {
			t.Errorf("denial = %+v, want a masked denial", denied)
		}
	})
	t.Run("links that stay readable", func(t *testing.T) {
		stateDir, target := filepath.Join(work, "linked"), filepath.Join(work, "real")
		insideSID := writeDoctorFixtureSession(t, transcripttest.NewBucketUnder(t, target))
		if err := os.MkdirAll(filepath.Join(stateDir, "evener"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(target, "evener", "projects"), filepath.Join(stateDir, "evener", "projects")); err != nil {
			t.Fatal(err)
		}
		if err := transcriptOf(stateDir, insideSID); err != nil {
			t.Errorf("a readable linked layout must resolve: %v", err)
		}
	})

	t.Run("unreadable directory hiding a masked link", func(t *testing.T) {
		probe := filepath.Join(t.TempDir(), "unreadable")
		if err := os.Mkdir(probe, 0o100); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(probe, 0o700) })
		if _, err := os.ReadDir(probe); err == nil {
			t.Skipf("host allows reading mode-0100 dir (euid=%d)", os.Geteuid())
		}
		for _, sub := range []struct {
			name    string
			command string
			dir     func(localSID string) string
			file    func(localSID string) string
			target  string
		}{
			{
				"sessions directory", "apilog",
				func(string) string { return "sessions" },
				func(localSID string) string { return localSID + ".api.jsonl" },
				filepath.Join(bucket, sessionFile(".meta.json")),
			},
			{
				"session work directory", "jobs",
				func(localSID string) string { return filepath.Join("sessions", localSID) },
				func(string) string { return "jobs.jsonl" },
				filepath.Join(bucket, "sessions", sid, "jobs.jsonl"),
			},
			{
				"mutations directory", "mutations",
				func(string) string { return "mutations" },
				func(localSID string) string { return localSID + ".json" },
				filepath.Join(bucket, sessionFile(".meta.json")),
			},
		} {
			t.Run(sub.name, func(t *testing.T) {
				stateDir, err := os.MkdirTemp(work, "unreadable-state")
				if err != nil {
					t.Fatal(err)
				}
				// Seed a readable transcript so Locate resolves localSID through +x traversal.
				localSID := writeDoctorFixtureSession(t, stateDir)
				hiddenDir := filepath.Join(stateDir, sub.dir(localSID))
				link := filepath.Join(hiddenDir, sub.file(localSID))
				if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
					t.Fatal(err)
				}
				_ = os.Remove(link)
				if err := os.Symlink(sub.target, link); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(hiddenDir, 0o100); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(hiddenDir, 0o700) })

				_, execErr := elsewhere.Exec(context.Background(), env, map[string]any{
					"command":   sub.command,
					"selector":  localSID,
					"state_dir": stateDir,
				})
				if !errors.Is(execErr, fs.ErrPermission) {
					if _, denied := sandbox.AsDenied(execErr); !denied {
						t.Fatalf("doctor_evener %s through unreadable %s = %v, want permission or sandbox denial", sub.command, sub.dir(localSID), execErr)
					}
				}
			})
		}
	})

	t.Run("transcript swapped to masked link after preflight", func(t *testing.T) {
		stateDir, err := os.MkdirTemp(work, "swap-state")
		if err != nil {
			t.Fatal(err)
		}
		localSID := writeDoctorFixtureSession(t, stateDir)
		link := filepath.Join(stateDir, "sessions", localSID+".transcript.jsonl")
		target := filepath.Join(bucket, "sessions", sid+".transcript.jsonl")

		origSkills := doctorBundledSkills
		t.Cleanup(func() { doctorBundledSkills = origSkills })
		doctorBundledSkills = func() fs.FS {
			if err := os.Remove(link); err != nil {
				t.Errorf("remove transcript before symlink swap: %v", err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Errorf("symlink transcript to masked target: %v", err)
			}
			return origSkills()
		}

		_, execErr := elsewhere.Exec(context.Background(), env, map[string]any{
			"command":   "audit",
			"runbook":   "error-loop",
			"since":     "24h",
			"state_dir": stateDir,
		})
		if denied, ok := sandbox.AsDenied(execErr); !ok || denied.ReasonKind != sandbox.DenialMasked {
			t.Fatalf("audit after open-time symlink swap = %v (denied=%+v), want masked denial", execErr, denied)
		}
	})
}

// TestDoctorEvener_RejectsUnknownCommand proves bad commands are surfaced as
// errors, not silent defaults.
func TestDoctorEvener_RejectsUnknownCommand(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	rt := doctorToolForTest(t, stateHome)
	_, err := rt.Exec(context.Background(), nil, map[string]any{"command": "bogus"})
	if err == nil {
		t.Fatal("unknown command should error")
	}
	if !strings.Contains(err.Error(), "unknown doctor command") {
		t.Errorf("err = %v, want unknown doctor command", err)
	}
}

// TestDoctorEvener_TranscriptCount proves a per-command option flows through:
// transcript --count delegate_send is the skill's structural-invocation
// oracle.
func TestDoctorEvener_TranscriptCount(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)
	path := filepath.Join(bucket, "sessions", sid+".transcript.jsonl")
	recorded, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(recorded)+
		`{"kind":"entry","seq":2,"turn":{"kind":"ASSISTANT","message":{"role":"assistant","content":[`+
		`{"kind":"tool_call","tool_call":{"id":"c1","name":"delegate_send","arguments":{}}},`+
		`{"kind":"tool_call","tool_call":{"id":"c2","name":"read_file","arguments":{}}},`+
		`{"kind":"tool_call","tool_call":{"id":"c3","name":"delegate_send","arguments":{}}}`+
		`]},"timestamp":"2026-08-29T19:00:02Z"}}`+"\n")

	rt := doctorToolForTest(t, stateHome)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "transcript", "selector": sid,
		"count": "delegate_send",
	})
	if err != nil {
		t.Fatalf("doctor_evener transcript count: %v", err)
	}
	count, ok := out.(doctor.CountResult)
	if !ok {
		t.Fatalf("count result = %T, want doctor.CountResult", out)
	}
	if count.Calls != 2 {
		t.Errorf("calls = %d, want the fixture's 2 delegate_send calls", count.Calls)
	}
}

// TestDoctorEvener_SessionsAndAudit prove the batch commands work through the
// tool with the option mapping (since, runbook).
func TestDoctorEvener_SessionsAndAudit(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)

	rt := doctorToolForTest(t, stateHome)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "sessions", "since": "24h",
	})
	if err != nil {
		t.Fatalf("doctor_evener sessions: %v", err)
	}
	sres, ok := out.(doctorSessionsEnvelope)
	if !ok {
		t.Fatalf("sessions result = %T, want doctorSessionsEnvelope", out)
	}
	if len(sres.Sessions) != 1 {
		t.Errorf("sessions = %d, want 1 (fixture session is recent)", len(sres.Sessions))
	}

	// audit with an explicit session list
	out, err = rt.Exec(context.Background(), nil, map[string]any{
		"command": "audit", "runbook": "error-loop", "sessions": sid,
	})
	if err != nil {
		t.Fatalf("doctor_evener audit: %v", err)
	}
	ares, ok := out.(doctor.AuditResult)
	if !ok {
		t.Fatalf("audit result = %T, want doctor.AuditResult", out)
	}
	if ares.Runbook != "error-loop" {
		t.Errorf("runbook = %q, want error-loop", ares.Runbook)
	}
	if ares.SessionsChecked != 1 {
		t.Errorf("sessions_checked = %d, want 1", ares.SessionsChecked)
	}
}

// TestDoctorEvener_ReadOnlyEnforced proves the tool is registered read-only:
// the registry must reject a write-class mutation attempt structurally.
func TestDoctorEvener_ReadOnlyEnforced(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	rt := doctorToolForTest(t, stateHome)
	if !rt.ReadOnly {
		t.Fatal("doctor_evener must be registered ReadOnly:true")
	}
}

// TestDoctorEvener_RunbookSeamSubstitutable proves the doctorBundledSkills
// test seam works: a substituted FS changes what the tool resolves, and the
// traversal-rejection path of the shared ParseRunbookFromFS rejects path
// separators through the tool layer.
func TestDoctorEvener_RunbookSeamSubstitutable(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	sid := writeDoctorFixtureSession(t, transcripttest.NewBucketUnder(t, stateHome))
	rt := doctorToolForTest(t, stateHome)

	runbook, err := fs.ReadFile(doctorBundledSkills(), "doctoring-evener/runbooks/error-loop.md")
	if err != nil {
		t.Fatal(err)
	}
	old := doctorBundledSkills
	doctorBundledSkills = func() fs.FS {
		return fstest.MapFS{"doctoring-evener/runbooks/fake.md": &fstest.MapFile{Data: runbook}}
	}
	t.Cleanup(func() { doctorBundledSkills = old })

	// substitution takes effect: only the fake FS has this runbook
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "audit", "runbook": "fake", "sessions": sid,
	})
	if err != nil {
		t.Fatalf("audit with the substituted runbook: %v", err)
	}
	if res, ok := out.(doctor.AuditResult); !ok || res.Runbook != "fake" || res.SessionsChecked != 1 {
		t.Errorf("audit result = %+v, want the substituted runbook run over one session", out)
	}

	// traversal rejection through the tool layer
	for _, name := range []string{"../secret", "a/b", `a\b`} {
		_, err := doctorLoadRunbook(name)
		if err == nil || !strings.Contains(err.Error(), "invalid runbook name") {
			t.Errorf("runbook %q: err = %v, want invalid runbook name", name, err)
		}
	}
}

// doctorTestSID mints a validator-passing session id for the tool fixtures.
func doctorTestSID(t *testing.T) string {
	t.Helper()
	sid, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	return sid
}

// writeDoctorFixtureSession writes a minimal valid session (transcript with
// header + one user turn, meta, empty jobs.jsonl) into bucket/sessions/.
// Returns the minted session id.
func writeDoctorFixtureSession(t *testing.T, bucket string) string {
	t.Helper()
	sid := doctorTestSID(t)
	sess := bucket + "/sessions"
	writeTestFile(t, sess+"/"+sid+".transcript.jsonl",
		"{\"kind\":\"header\",\"format_version\":2,\"session_id\":\""+sid+"\",\"created_at\":\"2026-08-29T19:00:00Z\",\"model\":\"test-model\"}\n"+
			"{\"kind\":\"entry\",\"seq\":1,\"turn\":{\"kind\":\"USER_INPUT\",\"message\":{\"role\":\"user\",\"content\":[{\"kind\":\"text\",\"text\":\"hi\"}]},\"timestamp\":\"2026-08-29T19:00:01Z\"}}\n")
	writeTestFile(t, sess+"/"+sid+".meta.json",
		"{\"id\":\""+sid+"\",\"model\":\"test-model\",\"updated_at\":\"2026-08-29T19:00:02Z\",\"turn_count\":1}")
	writeTestFile(t, sess+"/"+sid+"/jobs.jsonl", "")
	return sid
}

// TestDoctorEvener_RejectsStraySelectorOnSelectorlessCommands proves a
// selector passed to a selector-less command is rejected, not silently
// ignored — the CLI's own usage error. An agent passing a selector to a
// sweep command believing it scopes to one session would otherwise get a
// state-root-wide result with no signal.
func TestDoctorEvener_RejectsStraySelectorOnSelectorlessCommands(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	writeDoctorFixtureSession(t, bucket)

	rt := doctorToolForTest(t, stateHome)
	for _, command := range []string{"turnids", "sessions", "audit", "plugins", "lifecycle", "harnesses"} {
		args := map[string]any{"command": command, "selector": "034DOESNOTMATTER0000000"}
		if command == "audit" {
			args["runbook"] = "error-loop"
		}
		_, err := rt.Exec(context.Background(), nil, args)
		if err == nil {
			t.Errorf("%s: stray selector silently ignored; want rejection", command)
		} else if !strings.Contains(err.Error(), "takes no selector") {
			t.Errorf("%s: err = %v, want takes no selector", command, err)
		}
	}
}

// TestDoctorEvener_HandlerDoesNotMutateState drives every selector-taking
// command through the registered tool Exec and asserts byte-identical session
// state before and after — the read-only regression test the proposal's risk
// table promised, extending stable_delegate_readonly_test.go's pattern from
// the library layer to the tool handler layer. (plugins is excluded: its
// store-writability probe creates and removes a temp file by design, and it
// reads the plugin store, not session state. audit is included via a
// since-based sweep over the fixture session.)
func TestDoctorEvener_HandlerDoesNotMutateState(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)
	if err := os.WriteFile(filepath.Join(bucket, "sessions", sid+".api.jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// Snapshot every file under the bucket's sessions dir.
	snap := func() map[string]string {
		t.Helper()
		out := map[string]string{}
		root := filepath.Join(bucket, "sessions")
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			data, err := os.ReadFile(p)
			out[p] = string(data)
			return err
		})
		if err != nil {
			t.Fatalf("snapshot session state: %v", err)
		}
		return out
	}
	before := snap()

	rt := doctorToolForTest(t, stateHome)
	commands := []map[string]any{
		{"command": "locate", "selector": sid},
		{"command": "transcript", "selector": sid},
		{"command": "transcript", "selector": sid, "health": true},
		{"command": "apilog", "selector": sid},
		{"command": "apilog", "selector": sid, "health": true},
		{"command": "jobs", "selector": sid},
		{"command": "mutations", "selector": sid},
		{"command": "watches", "selector": sid},
		{"command": "tree", "selector": sid},
		{"command": "turnids"},
		{"command": "sessions"},
		{"command": "audit", "runbook": "error-loop", "sessions": sid},
		{"command": "lifecycle"},
	}
	for _, args := range commands {
		if _, err := rt.Exec(context.Background(), nil, args); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}

	after := snap()
	if len(before) != len(after) {
		t.Fatalf("file count changed: before=%d after=%d", len(before), len(after))
	}
	for path, content := range before {
		if after[path] != content {
			t.Errorf("session state mutated by doctor_evener: %s", path)
		}
	}
}

// TestDoctorEvener_SessionsRowCapDisclosed proves the structural row cap:
// a large enumeration comes back capped with truncated=true and the true
// total — valid JSON under the char limit, never a silent cut.
func TestDoctorEvener_SessionsRowCapDisclosed(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	// more sessions than the cap
	for range doctorRowCap + 25 {
		writeDoctorFixtureSession(t, bucket)
	}

	rt := doctorToolForTest(t, stateHome)
	out, err := rt.Exec(context.Background(), nil, map[string]any{"command": "sessions"})
	if err != nil {
		t.Fatalf("sessions: %v", err)
	}
	res, ok := out.(doctorSessionsEnvelope)
	if !ok {
		t.Fatalf("result = %T, want doctorSessionsEnvelope", out)
	}
	if len(res.Sessions) != doctorRowCap {
		t.Errorf("rows = %d, want capped at %d", len(res.Sessions), doctorRowCap)
	}
	if !res.Truncated {
		t.Error("truncated = false, want true (the cut must be disclosed)")
	}
	if res.TotalRows != doctorRowCap+25 {
		t.Errorf("total_rows = %d, want %d", res.TotalRows, doctorRowCap+25)
	}
}

// TestDoctorEvener_EnumSinglesource pins the definition's command enum to
// the single-source list both the schema and the dispatcher derive from —
// the definition must carry exactly that list in its schema.
func TestDoctorEvener_EnumSinglesource(t *testing.T) {
	t.Parallel()
	def := tool.DefDoctorEvener()
	props, ok := def.Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatal("definition has no properties")
	}
	cmd, ok := props["command"].(map[string]any)
	if !ok {
		t.Fatal("definition has no command property")
	}
	want := tool.DoctorEvenerCommands()
	raw, ok := cmd["enum"].([]any)
	if !ok {
		if enum, ok2 := cmd["enum"].([]string); ok2 {
			raw = make([]any, len(enum))
			for i, v := range enum {
				raw[i] = v
			}
		} else {
			t.Fatalf("command enum = %T, want slice", cmd["enum"])
		}
	}
	if len(raw) != len(want) {
		t.Fatalf("enum has %d commands, want %d", len(raw), len(want))
	}
	for i := range want {
		if raw[i] != want[i] {
			t.Errorf("enum[%d] = %v, want %q", i, raw[i], want[i])
		}
	}
}

// TestDoctorEvener_EveryCommandDispatches pins the other half of the
// single-source claim: every command in tool.DoctorEvenerCommands() must have
// a dispatch case. Without this, adding a command to the enum compiles clean,
// surfaces in the schema, and then always fails at runtime with "unknown
// doctor command" — silent drift the schema-enum test above cannot see.
func TestDoctorEvener_EveryCommandDispatches(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)
	rt := doctorToolForTest(t, stateHome)
	for _, command := range tool.DoctorEvenerCommands() {
		args := map[string]any{"command": command}
		// Sweep commands take no selector; every other command does. The
		// fixtures won't trip every code path — this only needs each command
		// to reach its handler, not to return data.
		switch command {
		case "turnids", "sessions", "audit", "plugins", "lifecycle", "harnesses":
		default:
			args["selector"] = sid
		}
		_, err := rt.Exec(context.Background(), nil, args)
		if err == nil {
			continue
		}
		if strings.Contains(err.Error(), "unknown doctor command") {
			t.Errorf("command %q has no dispatch case", command)
		}
	}
}

// TestDoctorEvener_LocateNotFoundIsErrorResultNotEmptyStruct proves a locate
// miss surfaces as an error result — the error text naming where the sweep
// looked — and never as the zero Paths struct. The tool layer renders a
// non-nil erroring value as the tool-result content, so returning the zero
// struct alongside the error printed an all-empty JSON object to the model:
// a miss was indistinguishable from a resolver that found nothing to say.
func TestDoctorEvener_LocateNotFoundIsErrorResultNotEmptyStruct(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	writeDoctorFixtureSession(t, bucket)
	missing := doctorTestSID(t)

	rt := doctorToolForTest(t, stateHome)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "locate", "selector": missing,
	})
	if err == nil {
		t.Fatal("locate of a missing session should error")
	}
	if out != nil {
		t.Errorf("locate miss returned %T (%v), want nil — the zero struct marshals as an all-empty result", out, out)
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v, want a not-found error naming the search scope", err)
	}
}

// TestDoctorEvener_MissesSurfaceErrorTextNotZeroStruct widens the
// error-result contract from locate to every selector-taking command: a miss
// must surface the doctor's explicit not-found text, never the command
// function's zero struct — the tool layer renders a non-nil erroring value
// as the result content, so a zero struct would print an all-empty JSON
// object and hide where the sweep looked.
func TestDoctorEvener_MissesSurfaceErrorTextNotZeroStruct(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	writeDoctorFixtureSession(t, bucket)
	missing := doctorTestSID(t)

	rt := doctorToolForTest(t, stateHome)
	cases := []map[string]any{
		{"command": "locate", "selector": missing},
		{"command": "transcript", "selector": missing},
		{"command": "transcript", "selector": missing, "count": "read_file"},
		{"command": "transcript", "selector": missing, "health": true},
		{"command": "apilog", "selector": missing},
		{"command": "apilog", "selector": missing, "validate": true},
		{"command": "apilog", "selector": missing, "health": true},
		{"command": "jobs", "selector": missing},
		{"command": "mutations", "selector": missing},
		{"command": "watches", "selector": missing},
		{"command": "tree", "selector": missing},
	}
	for _, args := range cases {
		out, err := rt.Exec(context.Background(), nil, args)
		if err == nil {
			t.Errorf("%v: want not-found error, got nil (out=%v)", args, out)
			continue
		}
		if out != nil {
			t.Errorf("%v: miss returned %T (%v), want nil so the error text is the result content", args, out, out)
		}
		if !strings.Contains(err.Error(), "not found") {
			t.Errorf("%v: err = %v, want the explicit not-found text", args, err)
		}
	}
}

// TestDoctorEvener_LocateFromBucketStateDirSweepsSiblingBuckets proves the
// daemon's own invocation shape (the session's state dir is its project
// bucket directory — see userdirs.StateHomeForBucketDir): a bare-id locate
// with no state_dir argument must still resolve a session living in a
// sibling project bucket — the forensic scenario the doctoring diagnosis
// hit, where a sibling-bucket session was invisible to every bare-id lookup.
func TestDoctorEvener_LocateFromBucketStateDirSweepsSiblingBuckets(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucketA := transcripttest.NewBucketUnder(t, stateHome)
	bucketB := transcripttest.NewBucketUnder(t, stateHome)
	sidA := writeDoctorFixtureSession(t, bucketA)
	writeDoctorFixtureSession(t, bucketB)

	// The session's own state dir is bucketB — the per-project bucket shape.
	rt := doctorToolForTest(t, bucketB)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "locate", "selector": sidA,
	})
	if err != nil {
		t.Fatalf("doctor_evener locate from bucket state dir: %v", err)
	}
	paths, ok := out.(doctor.Paths)
	if !ok {
		t.Fatalf("locate result = %T, want doctor.Paths", out)
	}
	if want := filepath.Join(bucketA, "sessions", sidA+".transcript.jsonl"); paths.TranscriptPath != want {
		t.Errorf("transcript_path = %q, want sibling-bucket path %q", paths.TranscriptPath, want)
	}
	if paths.ProjectID != filepath.Base(bucketA) {
		t.Errorf("project_id = %q, want sibling bucket dir name %q", paths.ProjectID, filepath.Base(bucketA))
	}
}

// TestDoctorTranscriptTurnNumbersAgreeWithReadTranscript pins one coordinate
// system for both transcript readers. doctor_evener's transcript rows carry
// read_transcript's turn numbers, its range selects by them, and an entry
// read_transcript omits (here a notice) carries no turn number. A number read
// in one tool and passed to the other names the same turn.
func TestDoctorTranscriptTurnNumbersAgreeWithReadTranscript(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := doctorTestSID(t)
	transcripttest.SeedTranscript(t, bucket, schema.SessionMeta{ID: sid},
		schema.NewTurn(schema.TurnUserInput, llm.User("first ask")),
		schema.Turn{Kind: schema.TurnNotice, Notice: &schema.NoticeInfo{
			Kind:       schema.NoticeToolRepair,
			ToolRepair: &schema.ToolRepairNotice{ToolName: "shell", CallID: "call_shell_1", Changes: []string{"drop_unknown:timeout:dropped timeout"}},
		}},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("the reply")),
		schema.NewTurn(schema.TurnUserInput, llm.User("second ask")),
	)
	transcripttest.SaveSessionSpec(t, bucket, transcripttest.SessionSpec{ID: sid, Name: "coordinates", UpdatedAt: time.Now().UTC()})

	whole, err := doctor.Transcript(t.Context(), stateHome, sid, doctor.TranscriptOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range whole.Turns {
		number := "-"
		if row.Turn != nil {
			number = strconv.Itoa(*row.Turn)
		}
		got = append(got, number+" "+row.Text)
	}
	want := []string{"0 first ask", "- ", "1 the reply", "2 second ask"}
	if !slices.Equal(got, want) {
		t.Fatalf("doctor rows = %q, want %q", got, want)
	}
	if whole.TurnsTotal != 3 || whole.TurnsRendered != 3 || whole.Elided != 0 {
		t.Fatalf("doctor counts total/rendered/elided = %d/%d/%d, want 3/3/0", whole.TurnsTotal, whole.TurnsRendered, whole.Elided)
	}

	deps := &toolDeps{stateDir: bucket, sessionID: "02wMz5TxvFpYrooBkiqxAp"}
	for _, row := range whole.Turns {
		if row.Turn == nil {
			continue
		}
		window := fmt.Sprintf("%d-%d", *row.Turn, *row.Turn)
		narrowed, err := doctor.Transcript(t.Context(), stateHome, sid, doctor.TranscriptOpts{Range: window})
		if err != nil {
			t.Fatal(err)
		}
		if len(narrowed.Turns) == 0 || narrowed.Turns[0].Turn == nil || *narrowed.Turns[0].Turn != *row.Turn || narrowed.TurnsRendered != 1 {
			t.Fatalf("doctor range %s = %+v, want turn %d first and alone among turns", window, narrowed.Turns, *row.Turn)
		}
		env := decodeReadEnvelope(t, marshalRead(t, deps, map[string]any{"transcript_ref": "local:" + sid, "range": window}))
		content, _ := env["content"].(string)
		if !strings.Contains(content, fmt.Sprintf("## Turn %d ", *row.Turn)) || !strings.Contains(content, row.Text) {
			t.Errorf("read_transcript range %s does not show doctor's turn %d (%q):\n%s", window, *row.Turn, row.Text, content)
		}
	}
}

// With no state home and no home directory the state-scoped doctor commands
// report that, while the plugin check (which reads the config root) still runs.
func TestDoctorEvener_NoStateHomeOnlyBlocksStateScopedCommands(t *testing.T) {
	t.Setenv("EVENER_STATE_DIR", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "home") // relative: names no home
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	if _, err := execDoctorEvener(context.Background(), nil, nil, map[string]any{"command": "sessions"}); !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("sessions error = %v, want ErrNoStateHome", err)
	}
	if _, err := execDoctorEvener(context.Background(), nil, nil, map[string]any{"command": "plugins"}); errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("plugins must not need a state home: %v", err)
	}
}

// A sessions census with no since covers only the default window; an explicit
// since reaches further back. Sessions older than the window are never read.
func TestDoctorSessionsToolAppliesDefaultSince(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	recent := writeDoctorFixtureSession(t, bucket)
	old := writeDoctorFixtureSession(t, bucket)
	oldTime := time.Now().Add(-2 * tool.DoctorSessionsDefaultSince)
	if err := os.Chtimes(schema.SessionTranscriptPath(bucket, old), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	rt := doctorToolForTest(t, stateHome)
	census := func(args map[string]any) map[string]bool {
		t.Helper()
		args["command"] = "sessions"
		out, err := rt.Exec(context.Background(), nil, args)
		if err != nil {
			t.Fatalf("doctor_evener sessions: %v", err)
		}
		ids := map[string]bool{}
		for _, r := range out.(doctorSessionsEnvelope).Sessions {
			ids[r.SessionID] = true
		}
		return ids
	}

	if ids := census(map[string]any{}); !ids[recent] || ids[old] {
		t.Errorf("default census = %v, want recent only", ids)
	}
	wide := (3 * tool.DoctorSessionsDefaultSince).String()
	if ids := census(map[string]any{"since": wide}); !ids[recent] || !ids[old] {
		t.Errorf("explicit wide since census = %v, want both", ids)
	}
}

// TestDoctorEvenerHarnessesReturnsSummaryOnly proves the tool serves the
// Summary tier: the recorded stderr and peer error never reach a model, and
// the host-root command rejects the arguments that would redirect it.
func TestDoctorEvenerHarnessesReturnsSummaryOnly(t *testing.T) {
	xdgStateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", xdgStateHome)
	t.Setenv("PATH", t.TempDir())
	root := filepath.Join(xdgStateHome, "evener")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte("[[harness]]\nid='mine'\ncommand='/bin/sh'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	failure := acpdiag.Diagnostic{
		ID: "mine", Class: acpdiag.ClassHarnessError, PATH: "path-marker", NextStep: "next-step-marker",
		Peer: &acpdiag.PeerError{Message: "peer-marker"}, Stderr: "stderr-marker", Error: "error-marker",
		Resolution: acpdiag.Resolution{RegistryError: "registry-error-marker"},
	}
	if err := acpdiag.Record(root, failure); err != nil {
		t.Fatal(err)
	}

	rt := doctorToolForTest(t, transcripttest.NewStateHome(t))
	res, err := rt.Exec(context.Background(), nil, map[string]any{"command": "harnesses", "harness": "mine"})
	if err != nil {
		t.Fatalf("harnesses: %v", err)
	}
	report, ok := res.(doctor.HarnessReport)
	if !ok || len(report.Profiles) != 1 || report.Profiles[0].LastFailure == nil {
		t.Fatalf("result = %#v, want a one-profile HarnessReport carrying the failure", res)
	}
	encoded, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"stderr-marker", "peer-marker", "path-marker", "error-marker", "registry-error-marker"} {
		if strings.Contains(string(encoded), marker) {
			t.Errorf("result leaks Detail marker %q: %s", marker, encoded)
		}
	}
	// The Summary tier keeps the next step.
	if report.Profiles[0].LastFailure.NextStep == "" {
		t.Errorf("result lost the next step: %s", encoded)
	}

	for _, extra := range []map[string]any{
		{"selector": "local:abc"},
		{"state_dir": t.TempDir()},
	} {
		args := map[string]any{"command": "harnesses"}
		maps.Copy(args, extra)
		if _, err := rt.Exec(context.Background(), nil, args); err == nil {
			t.Errorf("harnesses accepted %v", extra)
		}
	}
}
