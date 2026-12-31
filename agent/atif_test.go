package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/atif"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/internal/testperm"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestSession_ExcludesConfiguredCredentialFromResponseEndpointArtifacts(t *testing.T) {
	t.Parallel()
	const credential = "endpoint-path-credential-sentinel"
	const communicateArgs = `{\"content\":\"done\",\"next\":\"send_and_end_turn\",\"output\":{\"message\":\"\",\"data\":{},\"artifacts\":[]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+credential+"/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte(`"stream":true`)) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+`{"id":"chatcmpl-endpoint-material","model":"test-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"communicate-endpoint-material","type":"function","function":{"name":"communicate","arguments":"`+communicateArgs+`"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-endpoint-material",
			"model":"test-model",
			"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{
				"id":"communicate-endpoint-material",
				"type":"function",
				"function":{"name":"communicate","arguments":"` + communicateArgs + `"}
			}]},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}
		}`))
	}))
	t.Cleanup(server.Close)

	// The instance's base URL carries the credential in its path, which is
	// exactly what must not reach a session artifact.
	r := mustTestRegistryOnly(map[string]registry.Provider{
		"credential-path-provider": {
			Base:      "openai-compatible",
			APIKey:    credential,
			Transport: registry.Transport{BaseURL: server.URL + "/" + credential},
		},
	})
	client := llm.NewClient(llm.WithRegistry(r))

	stateDir := t.TempDir()
	sess, err := NewSession(
		client,
		testOpenAICompatProfile("credential-path-provider", "test-model", 100_000),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	muteNoteElicitation(sess)
	ctx := tripwireCtx(t)
	if output, err := sess.ProcessInput(ctx, "reply once", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	} else if output != "done" {
		t.Fatalf("ProcessInput output = %q, want done", output)
	}
	sess.Close()

	transcriptPath := schema.SessionTranscriptPath(stateDir, sess.ID())
	transcriptBytes, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("ReadFile transcript: %v", err)
	}
	assertEndpointSentinelsAbsent(t, "transcript", transcriptBytes, credential)
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), transcriptPath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}
	for i, entry := range entries {
		if entry.Turn.ResponseEndpoint != "" {
			t.Fatalf("transcript entry %d response_endpoint = %q, want omitted", i, entry.Turn.ResponseEndpoint)
		}
	}

	outputPath := filepath.Join(stateDir, "trajectory.json")
	if err := exportATIF(transcriptPath, outputPath, ""); err != nil {
		t.Fatalf("exportATIF: %v", err)
	}
	atifBytes, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("ReadFile ATIF: %v", err)
	}
	assertEndpointSentinelsAbsent(t, "ATIF", atifBytes, credential)
	for i, step := range readExportedATIF(t, outputPath).Steps {
		if endpoint, ok := step.Extra["response_endpoint"]; ok {
			t.Fatalf("ATIF step %d response_endpoint = %#v, want omitted", i, endpoint)
		}
	}
}

func TestExportATIF_ExcludesCredentialBearingResponseEndpoint(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "sessions", "test-sess.transcript.jsonl")
	const (
		endpointUser     = "endpoint-user-sentinel"
		endpointPassword = "endpoint-password-sentinel"
		endpointQuery    = "endpoint-query-sentinel"
		endpointFragment = "endpoint-fragment-sentinel"
	)
	credentialEndpoint := "https://" + endpointUser + ":" + endpointPassword +
		"@provider.test/v1/responses?credential=" + endpointQuery + "#" + endpointFragment
	wantEndpoint := "https://provider.test/v1/responses"

	resp := llm.Response{Message: llm.Assistant("done")}
	llm.StampEndpointURL(&resp, credentialEndpoint, llm.APILogCredentialMaterial{})
	if got, _ := resp.Raw["endpoint_url"].(string); got != wantEndpoint {
		t.Fatalf("response endpoint metadata = %q, want %q", got, wantEndpoint)
	}
	meta := completeAttemptMetadata(ModelAttemptMetadata{
		EndpointFamily: "openai_public",
	}, resp)

	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{
		ID: "test-sess", Model: "gpt-5.3-codex", CreatedAt: time.Date(2026, 7, 16, 0, 0, 0, 0, time.UTC),
	}, schema.Turn{
		Kind:                   schema.TurnAssistant,
		Message:                resp.Message,
		ResponseEndpointFamily: meta.EndpointFamily,
		ResponseEndpoint:       meta.EndpointURL,
		Timestamp:              time.Date(2026, 7, 16, 0, 0, 1, 0, time.UTC),
	})

	transcriptBytes, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("ReadFile transcript: %v", err)
	}
	assertEndpointSentinelsAbsent(t, "transcript", transcriptBytes, endpointUser, endpointPassword, endpointQuery, endpointFragment)
	if !bytes.Contains(transcriptBytes, []byte(`"response_endpoint":"`+wantEndpoint+`"`)) {
		t.Fatalf("transcript omitted sanitized response endpoint: %s", transcriptBytes)
	}

	outputPath := filepath.Join(dir, "output", "trajectory.json")
	if err := exportATIF(transcriptPath, outputPath, ""); err != nil {
		t.Fatalf("exportATIF: %v", err)
	}
	atifBytes, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("ReadFile ATIF: %v", err)
	}
	assertEndpointSentinelsAbsent(t, "ATIF", atifBytes, endpointUser, endpointPassword, endpointQuery, endpointFragment)
	trajectory := readExportedATIF(t, outputPath)
	if got := trajectory.Steps[0].Extra["response_endpoint"]; got != wantEndpoint {
		t.Fatalf("ATIF response_endpoint = %#v, want %q", got, wantEndpoint)
	}
	if got := trajectory.Steps[0].Extra["response_endpoint_family"]; got != "openai_public" {
		t.Fatalf("ATIF response_endpoint_family = %#v, want openai_public", got)
	}
}

func TestExportATIF_SanitizesTranscriptResponseEndpoints(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "sessions", "test-sess.transcript.jsonl")
	const (
		endpointUser     = "endpoint-user-sentinel"
		endpointPassword = "endpoint-password-sentinel"
		endpointQuery    = "endpoint-query-sentinel"
		endpointFragment = "endpoint-fragment-sentinel"
	)
	credentialEndpoint := "https://" + endpointUser + ":" + endpointPassword +
		"@provider.test/v1/responses?credential=" + endpointQuery + "#" + endpointFragment

	var turns []schema.Turn
	for _, endpoint := range []string{credentialEndpoint, "://not-a-valid-endpoint?credential=" + endpointQuery} {
		turns = append(turns, schema.Turn{
			Kind:             schema.TurnAssistant,
			Message:          llm.Assistant("done"),
			ResponseEndpoint: endpoint,
			Timestamp:        time.Date(2026, 7, 17, 0, 0, 1, 0, time.UTC),
		})
	}
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{
		ID: "test-sess", Model: "custom-model", CreatedAt: time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC),
	}, turns...)

	outputPath := filepath.Join(dir, "output", "trajectory.json")
	if err := exportATIF(transcriptPath, outputPath, ""); err != nil {
		t.Fatalf("exportATIF: %v", err)
	}
	atifBytes, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("ReadFile ATIF: %v", err)
	}
	assertEndpointSentinelsAbsent(t, "ATIF", atifBytes, endpointUser, endpointPassword, endpointQuery, endpointFragment)

	trajectory := readExportedATIF(t, outputPath)
	if got := trajectory.Steps[0].Extra["response_endpoint"]; got != "https://provider.test/v1/responses" {
		t.Fatalf("ATIF response_endpoint = %#v, want sanitized endpoint", got)
	}
	if _, ok := trajectory.Steps[1].Extra["response_endpoint"]; ok {
		t.Fatalf("ATIF persisted invalid response_endpoint: %#v", trajectory.Steps[1].Extra["response_endpoint"])
	}
}

func assertEndpointSentinelsAbsent(t *testing.T, artifact string, data []byte, sentinels ...string) {
	t.Helper()
	for _, sentinel := range sentinels {
		if bytes.Contains(data, []byte(sentinel)) {
			t.Fatalf("%s contains endpoint credential sentinel %q", artifact, sentinel)
		}
	}
}

func TestExportATIF_WritesFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "sessions", "test-sess.transcript.jsonl")

	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	header := transcript.Header{
		SessionID:    "test-sess",
		Model:        "gpt-5.3-codex",
		BuildVersion: "v0.1.0",
		ProfileID:    "openai",
		CreatedAt:    ts,
	}

	tw, err := transcript.NewWriter(transcriptPath, header)
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}

	_, err = tw.Record(schema.Turn{
		Kind:      schema.TurnUserInput,
		Message:   llm.User("Hello!"),
		Timestamp: ts,
	}, transcript.RecordOptions{Door: transcript.DoorBuffered})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	outputPath := filepath.Join(dir, "output", "trajectory.json")
	if err := exportATIF(transcriptPath, outputPath, ""); err != nil {
		t.Fatalf("exportATIF: %v", err)
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	var traj atif.Trajectory
	if err := json.Unmarshal(data, &traj); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if traj.SessionID != "test-sess" {
		t.Errorf("SessionID = %q, want %q", traj.SessionID, "test-sess")
	}
	if traj.SchemaVersion != "ATIF-v1.7" {
		t.Errorf("SchemaVersion = %q, want %q", traj.SchemaVersion, "ATIF-v1.7")
	}
	if len(traj.Steps) != 1 {
		t.Errorf("len(Steps) = %d, want 1", len(traj.Steps))
	}
	if traj.Steps[0].Source != "user" {
		t.Errorf("Steps[0].Source = %q, want %q", traj.Steps[0].Source, "user")
	}
	if traj.Steps[0].Message != "Hello!" {
		t.Errorf("Steps[0].Message = %q, want %q", traj.Steps[0].Message, "Hello!")
	}
}

func TestExportATIF_ProviderHandleModes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "sessions", "test-sess.transcript.jsonl")

	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	header := transcript.Header{
		SessionID:    "test-sess",
		Model:        "gpt-5.3-codex",
		BuildVersion: "v0.1.0",
		ProfileID:    "openai",
		CreatedAt:    ts,
	}

	tw, err := transcript.NewWriter(transcriptPath, header)
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	if _, err := tw.Record(schema.Turn{
		Kind:           schema.TurnAssistant,
		Message:        llm.Assistant("done"),
		ResponseID:     "resp_raw_phase11",
		ResponseIDHash: "cont-handle-v1:response_id:phase11",
		Timestamp:      ts,
	}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	redactedPath := filepath.Join(dir, "output", "redacted.json")
	if err := exportATIF(transcriptPath, redactedPath, ""); err != nil {
		t.Fatalf("exportATIF redacted: %v", err)
	}
	redacted := readExportedATIF(t, redactedPath)
	if _, ok := redacted.Steps[0].Extra["response_id"]; ok {
		t.Fatalf("redacted export leaked response_id: %#v", redacted.Steps[0].Extra["response_id"])
	}
	if got := redacted.Steps[0].Extra["response_id_hash"]; got != "cont-handle-v1:response_id:phase11" {
		t.Fatalf("redacted response_id_hash = %#v, want hash", got)
	}

	rawPath := filepath.Join(dir, "output", "raw.json")
	if err := exportATIF(transcriptPath, rawPath, "raw-local"); err != nil {
		t.Fatalf("exportATIF raw-local: %v", err)
	}
	raw := readExportedATIF(t, rawPath)
	if got := raw.Steps[0].Extra["response_id"]; got != "resp_raw_phase11" {
		t.Fatalf("raw-local response_id = %#v, want raw response id", got)
	}
	if got := raw.Steps[0].Extra["response_id_hash"]; got != "cont-handle-v1:response_id:phase11" {
		t.Fatalf("raw-local response_id_hash = %#v, want hash", got)
	}
}

func readExportedATIF(t *testing.T, path string) atif.Trajectory {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var traj atif.Trajectory
	if err := json.Unmarshal(data, &traj); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	return traj
}

// A fork that starts with an empty transcript header saves the prompt it
// rendered to its meta. The export must record that prompt as the session's
// system prompt, or the trajectory loses the launch context entirely.
func TestExportATIF_ProjectsLaunchSystemPromptSavedInMeta(t *testing.T) {
	t.Parallel()
	const (
		id           = "launch-prompt-sess"
		launchPrompt = "You are the forked agent."
	)
	dir := t.TempDir()
	transcriptPath := schema.SessionTranscriptPath(dir, id)
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: id},
		schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("hello")})
	if err := schema.SaveSessionMeta(dir, schema.SessionMeta{ID: id, LaunchSystemPrompt: launchPrompt}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	outputPath := filepath.Join(dir, "trajectory.json")
	if err := exportATIF(transcriptPath, outputPath, ""); err != nil {
		t.Fatalf("exportATIF: %v", err)
	}
	if got := readExportedATIF(t, outputPath).Extra["system_prompt"]; got != launchPrompt {
		t.Fatalf("ATIF system_prompt = %#v, want the meta launch prompt %q", got, launchPrompt)
	}
}

// w3sub_writeATIFTranscript writes a minimal one-turn transcript and returns its
// path, so the exportATIF error-arm tests can reach the output-writing steps
// with valid upstream state.
func w3sub_writeATIFTranscript(t *testing.T, dir string) string {
	t.Helper()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: "sess", Model: "gpt-5.3-codex", ProfileID: "openai", CreatedAt: ts},
		schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("hi"), Timestamp: ts})
	return schema.SessionTranscriptPath(dir, "sess")
}

func TestW3Sub_ExportATIF_ErrorArms(t *testing.T) {
	t.Parallel()
	t.Run("invalid provider handle mode", func(t *testing.T) {
		dir := t.TempDir()
		src := w3sub_writeATIFTranscript(t, dir)
		if err := exportATIF(src, filepath.Join(dir, "out.json"), "not-a-real-mode"); err == nil {
			t.Fatalf("expected NormalizeProviderHandleMode error")
		}
	})

	t.Run("unreadable transcript", func(t *testing.T) {
		dir := t.TempDir()
		if err := exportATIF(filepath.Join(dir, "missing.jsonl"), filepath.Join(dir, "out.json"), ""); err == nil {
			t.Fatalf("expected read-transcript error")
		}
	})

	t.Run("output dir creation blocked by a file", func(t *testing.T) {
		dir := t.TempDir()
		src := w3sub_writeATIFTranscript(t, dir)
		// A regular file where a parent directory component is expected makes
		// MkdirAll fail.
		blocker := filepath.Join(dir, "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
			t.Fatalf("seed blocker: %v", err)
		}
		if err := exportATIF(src, filepath.Join(blocker, "child", "out.json"), ""); err == nil {
			t.Fatalf("expected MkdirAll error")
		}
	})

	t.Run("output path is a directory", func(t *testing.T) {
		dir := t.TempDir()
		src := w3sub_writeATIFTranscript(t, dir)
		outDir := filepath.Join(dir, "out.json")
		if err := os.Mkdir(outDir, 0o755); err != nil {
			t.Fatalf("seed out dir: %v", err)
		}
		if err := exportATIF(src, outDir, ""); err == nil {
			t.Fatalf("expected WriteFile error when output path is a directory")
		}
	})
}

func TestIdleLifecycleATIFPreservesTranscripts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		other bool
		link  func(string, string) error
	}{
		{"source", false, nil},
		{"source hard link", false, os.Link},
		{"source symlink", false, os.Symlink},
		{"another archive", true, nil},
		{"archive hard link", true, os.Link},
		{"archive symlink", true, os.Symlink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			src := w3sub_writeATIFTranscript(t, root)
			target := src
			if tc.other {
				target, _ = transcripttest.SeedIdle(t, root, "other")
			}
			out := target
			if tc.link != nil {
				out = filepath.Join(root, "trajectory.json")
				if err := tc.link(target, out); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			exportErr := exportATIF(src, out, "")
			after, err := os.ReadFile(target)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("export changed transcript from %d bytes to %d: export=%v read=%v", len(before), len(after), exportErr, err)
			}
			if exportErr == nil {
				readExportedATIF(t, out)
			}
		})
	}
}

func TestIdleLifecycleATIFOverwritesPrivateExport(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := w3sub_writeATIFTranscript(t, root)
	out := filepath.Join(root, "trajectory.json")
	if err := os.WriteFile(out, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := exportATIF(src, out, ""); err != nil {
		t.Fatal(err)
	}
	if len(readExportedATIF(t, out).Steps) == 0 {
		t.Fatal("empty trajectory")
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("private export permissions widened to %v", info.Mode())
	}
	t.Run("read-only", func(t *testing.T) {
		testperm.RequireUnwritableDirEnforced(t)
		previous := []byte("{}")
		if err := os.WriteFile(out, previous, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(out, 0o400); err != nil {
			t.Fatal(err)
		}
		exportErr := exportATIF(src, out, "")
		after, err := os.ReadFile(out)
		if !errors.Is(exportErr, os.ErrPermission) || err != nil || !bytes.Equal(previous, after) {
			t.Fatalf("read-only export: export=%v read=%v, saved %d bytes, now %d", exportErr, err, len(previous), len(after))
		}
	})
}
