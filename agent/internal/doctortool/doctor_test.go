package doctortool

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testswap"
	"primeradiant.com/evener/llm"
)

func TestDoctorTurnIDsToolAppliesSinceAndBucket(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucketA := transcripttest.NewBucketUnder(t, stateHome)
	bucketB := transcripttest.NewBucketUnder(t, stateHome)

	sidA := identifier.MustNewSessionID()
	sidB := identifier.MustNewSessionID()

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

	rt := Tool(stateHome, 0)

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

// Command validation must identify the bad input and offer the advertised
// choices before either selector validation or the dispatch fallback runs.
func TestDoctorEvener_RejectsUnknownCommand(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	sid := writeDoctorFixtureSession(t, transcripttest.NewBucketUnder(t, stateHome))
	rt := Tool(stateHome, 0)
	for _, command := range []string{"", t.Name()} {
		subject := command
		if command == "" {
			subject = rt.Definition.Name
		}
		for _, args := range []map[string]any{
			{"command": command},
			{"command": command, "selector": sid},
		} {
			out, err := rt.Exec(t.Context(), nil, args)
			if err == nil || out != nil {
				t.Errorf("%v returned (%T, %v), want no data and an error", args, out, err)
				continue
			}
			for _, token := range append(tool.DoctorEvenerCommands(), subject) {
				if !strings.Contains(err.Error(), token) {
					t.Errorf("%v: command error omits %q: %v", args, token, err)
					break
				}
			}
		}
	}
}

// TestDoctorEvener_SessionsAndAudit prove the batch commands work through the
// tool with the option mapping (since, runbook).
func TestDoctorEvener_SessionsAndAudit(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)

	rt := Tool(stateHome, 0)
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
	if len(sres.Sessions) != 1 || sres.Sessions[0].SessionID != sid || sres.Truncated || sres.TotalRows != 0 {
		t.Errorf("sessions = %+v, want only %s without a cap disclosure", sres, sid)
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

// TestDoctorEvener_RunbookSeamSubstitutable proves the doctorBundledSkills
// test seam works: a substituted FS changes what the tool resolves, and the
// traversal-rejection path of the shared ParseRunbookFromFS rejects path
// separators through the tool layer.
func TestDoctorEvener_RunbookSeamSubstitutable(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	sid := writeDoctorFixtureSession(t, transcripttest.NewBucketUnder(t, stateHome))
	rt := Tool(stateHome, 0)

	runbook, err := fs.ReadFile(doctorBundledSkills(), "doctoring-evener/runbooks/error-loop.md")
	if err != nil {
		t.Fatal(err)
	}
	testswap.Swap(t, &doctorBundledSkills, func() fs.FS {
		return fstest.MapFS{"doctoring-evener/runbooks/fake.md": &fstest.MapFile{Data: runbook}}
	})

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
		if _, opened := errors.AsType[*fs.PathError](err); err == nil || opened {
			t.Errorf("runbook %q: err = %v, want rejection before opening the path", name, err)
		}
	}
}

// writeDoctorFixtureSession writes a minimal valid session (transcript with
// header + one user turn, meta, empty jobs.jsonl) into bucket/sessions/.
// Returns the minted session id.
func writeDoctorFixtureSession(t *testing.T, bucket string) string {
	t.Helper()
	sid := identifier.MustNewSessionID()
	meta := schema.SessionMeta{ID: sid, Model: "test-model", CreatedAt: time.Now().UTC()}
	transcripttest.SeedTranscript(t, bucket, meta, schema.NewTurn(schema.TurnUserInput, llm.User("hi")))
	transcripttest.SaveSessionSpec(t, bucket, transcripttest.SessionSpec{ID: sid, Model: meta.Model, UpdatedAt: meta.CreatedAt, TurnCount: 1})
	testfs.WriteFile(t, filepath.Join(schema.SessionsDir(bucket), sid, "jobs.jsonl"), "")
	return sid
}

// TestDoctorEvener_RejectsStraySelectorOnSelectorlessCommands proves a
// selector passed to a selector-less command is rejected, not silently
// ignored — the CLI's own usage error. An agent passing a selector to a
// sweep command believing it scopes to one session would otherwise get a
// state-root-wide result with no signal.
func TestDoctorEvener_RejectsStraySelectorOnSelectorlessCommands(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)

	rt := Tool(stateHome, 0)
	for _, command := range []string{"turnids", "sessions", "audit", "plugins", "lifecycle", "harnesses"} {
		args := map[string]any{"command": command}
		if command == "audit" {
			args["runbook"] = "error-loop"
			args["sessions"] = sid
		}
		if out, err := rt.Exec(t.Context(), nil, args); err != nil || out == nil {
			t.Fatalf("%s without selector returned (%T, %v)", command, out, err)
		}
		// A valid session and a valid duration must both fail at the command
		// boundary, before any option parser can consume the stray value.
		for _, selector := range []string{sid, tool.DoctorSessionsDefaultSince.String()} {
			args["selector"] = selector
			out, err := rt.Exec(t.Context(), nil, args)
			if err == nil || out != nil || errors.Unwrap(err) != nil || !strings.Contains(err.Error(), command) {
				t.Errorf("%s with selector %q returned (%T, %v), want a command rejection", command, selector, out, err)
			}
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
	t.Parallel()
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

	rt := Tool(stateHome, 0)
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

// TestDoctorEvener_EnumSinglesource pins the definition's command enum to
// the single-source list both the schema and the dispatcher derive from —
// the definition must carry exactly that list in its schema.
func TestDoctorEvener_EnumSinglesource(t *testing.T) {
	t.Parallel()
	def := Tool("", 0).Definition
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
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)
	testfs.WriteFile(t, filepath.Join(schema.SessionsDir(bucket), sid+".api.jsonl"), "")
	rt := Tool(stateHome, 0)
	for _, command := range tool.DoctorEvenerCommands() {
		args := map[string]any{"command": command}
		switch command {
		case "audit":
			args["runbook"] = "error-loop"
			args["sessions"] = sid
		case "turnids", "sessions", "plugins", "lifecycle", "harnesses":
		default:
			out, err := rt.Exec(t.Context(), nil, args)
			if err == nil || out != nil || !strings.Contains(err.Error(), command) {
				t.Errorf("%s without selector returned (%T, %v), want a command rejection", command, out, err)
			}
			args["selector"] = sid
		}
		if _, err := rt.Exec(t.Context(), nil, args); err != nil {
			t.Errorf("command %q: %v", command, err)
		}
	}
}

// A sessions census with no since covers only the default window; an explicit
// since reaches further back. Sessions older than the window are never read.
func TestDoctorSessionsToolAppliesDefaultSince(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	recent := writeDoctorFixtureSession(t, bucket)
	old := writeDoctorFixtureSession(t, bucket)
	oldTime := time.Now().Add(-2 * tool.DoctorSessionsDefaultSince)
	if err := os.Chtimes(schema.SessionTranscriptPath(bucket, old), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	rt := Tool(stateHome, 0)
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
