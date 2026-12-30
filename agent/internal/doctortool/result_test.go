package doctortool

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

func TestDoctorAPILogToolSurfacesUnrecordedHealth(t *testing.T) {
	t.Parallel()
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

	rt := Tool(stateHome, 0)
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
	out, err = rt.Exec(t.Context(), nil, map[string]any{
		"command": "apilog", "selector": sid, "validate": true, "health": true,
	})
	if _, ok := out.(doctor.APILogValidationResult); !ok || err != nil {
		t.Errorf("validate with health: got (%T, %v), want validation", out, err)
	}
}

// TestDoctorEvener_TranscriptCount proves a per-command option flows through:
// transcript --count delegate_send is the skill's structural-invocation
// oracle.
func TestDoctorEvener_TranscriptCount(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := identifier.MustNewSessionID()
	const input = "hi"
	calls := agenttest.ToolCallResponse(
		llm.ToolCallData{ID: "c1", Name: "delegate_send", Arguments: json.RawMessage(`{}`)},
		llm.ToolCallData{ID: "c2", Name: "read_file", Arguments: json.RawMessage(`{}`)},
		llm.ToolCallData{ID: "c3", Name: "delegate_send", Arguments: json.RawMessage(`{}`)},
	)
	transcripttest.SeedTranscript(t, bucket, schema.SessionMeta{ID: sid},
		schema.NewTurn(schema.TurnUserInput, llm.User(input)),
		schema.NewTurn(schema.TurnAssistant, calls.Message),
	)

	rt := Tool(stateHome, 0)
	for _, args := range []map[string]any{
		{"command": "transcript", "selector": sid, "count": "delegate_send"},
		{"command": "transcript", "selector": sid, "count": "delegate_send", "health": true},
	} {
		out, err := rt.Exec(t.Context(), nil, args)
		if count, ok := out.(doctor.CountResult); err != nil || !ok || count.Calls != 2 {
			t.Errorf("%v: got (%+v, %v), want a count of 2 delegate_send calls", args, out, err)
		}
	}

	args := map[string]any{"command": "transcript", "selector": sid, "text_max": 1}
	for _, full := range []bool{false, true} {
		args["full_text"] = full
		out, err := rt.Exec(t.Context(), nil, args)
		res, ok := out.(doctor.TranscriptResult)
		if err != nil || !ok || len(res.Turns) == 0 {
			t.Fatalf("%v: got (%+v, %v), want rendered turns", args, out, err)
		}
		want := input
		if !full {
			want = doctor.Truncate(want, 1)
		}
		if res.Turns[0].Text != want {
			t.Errorf("%v: first turn = %q, want %q", args, res.Turns[0].Text, want)
		}
	}
	out, err := rt.Exec(t.Context(), nil, map[string]any{"command": "transcript", "selector": sid, "text_max": 0})
	if err == nil || out != nil {
		t.Errorf("zero text cap returned (%v, %v), want no data and an error", out, err)
	}
}

// TestDoctorEvener_SessionsRowCapDisclosed proves the structural row cap:
// a large enumeration comes back capped with truncated=true and the true
// total — valid JSON under the char limit, never a silent cut.
func TestDoctorEvener_SessionsRowCapDisclosed(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	// The census needs only a header and matching metadata for each row.
	for range doctorRowCap + 25 {
		sid := identifier.MustNewSessionID()
		testfs.WriteFile(t, schema.SessionTranscriptPath(bucket, sid), transcripttest.TranscriptHeaderLine(t, sid)+"\n")
		testfs.WriteFile(t, schema.SessionMetaPath(bucket, sid), `{"id":"`+sid+`"}`)
	}

	rt := Tool(stateHome, 0)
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
	if res.UnreadableTruncated || res.TotalUnreadableRows != 0 {
		t.Error("capping the sessions must not report an unreadable cut")
	}
	bad := doctorCapSessionsRows(doctor.SessionsResult{Unreadable: make([]doctor.UnreadableSession, doctorRowCap+1)})
	if !bad.UnreadableTruncated || bad.TotalUnreadableRows != doctorRowCap+1 || len(bad.Unreadable) != doctorRowCap || bad.Truncated {
		t.Errorf("unreadable rows = %d/%d, caps = %t/%t", len(bad.Unreadable), bad.TotalUnreadableRows, bad.Truncated, bad.UnreadableTruncated)
	}
}

// TestDoctorEvener_LocateNotFoundIsErrorResultNotEmptyStruct proves a locate
// miss surfaces as an error result — the error text naming where the sweep
// looked — and never as the zero Paths struct. The tool layer renders a
// non-nil erroring value as the tool-result content, so returning the zero
// struct alongside the error printed an all-empty JSON object to the model:
// a miss was indistinguishable from a resolver that found nothing to say.
func TestDoctorEvener_LocateNotFoundIsErrorResultNotEmptyStruct(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	writeDoctorFixtureSession(t, bucket)
	missing := identifier.MustNewSessionID()

	rt := Tool(stateHome, 0)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "locate", "selector": missing,
	})
	if err == nil {
		t.Fatal("locate of a missing session should error")
	}
	if out != nil {
		t.Errorf("locate miss returned %T (%v), want nil — the zero struct marshals as an all-empty result", out, out)
	}
	if !strings.Contains(err.Error(), missing) || !strings.Contains(err.Error(), stateHome) {
		t.Errorf("err = %v, want the requested id and the search scope", err)
	}
}

// TestDoctorEvener_MissesSurfaceErrorTextNotZeroStruct widens the
// error-result contract from locate to every selector-taking command: a miss
// must surface the doctor's explicit not-found text, never the command
// function's zero struct — the tool layer renders a non-nil erroring value
// as the result content, so a zero struct would print an all-empty JSON
// object and hide where the sweep looked.
func TestDoctorEvener_MissesSurfaceErrorTextNotZeroStruct(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	writeDoctorFixtureSession(t, bucket)
	missing := identifier.MustNewSessionID()

	rt := Tool(stateHome, 0)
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
		if !strings.Contains(err.Error(), missing) || !strings.Contains(err.Error(), stateHome) {
			t.Errorf("%v: err = %v, want the requested id and the search scope", args, err)
		}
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

	rt := Tool(transcripttest.NewStateHome(t), 0)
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
