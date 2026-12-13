package dev

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/test/e2e/fakellm"
)

func TestParseWebE2EOptions(t *testing.T) {
	var stderr bytes.Buffer
	opts, err := parseWebE2EOptions([]string{"--port", "4299", "--evener", "/tmp/evener", "--info-file", "/tmp/info.json"}, &stderr)
	if err != nil {
		t.Fatalf("parseWebE2EOptions: %v", err)
	}
	if opts.port != 4299 || opts.evenerBin != "/tmp/evener" || opts.infoFile != "/tmp/info.json" {
		t.Fatalf("unexpected opts = %+v", opts)
	}
	for _, bad := range [][]string{{"--port", "0"}, {"--port", "70000"}, {"extra"}} {
		stderr.Reset()
		if _, err := parseWebE2EOptions(bad, &stderr); err == nil {
			t.Errorf("parseWebE2EOptions(%q) succeeded, want error", bad)
		}
	}
}

func TestIsolatedE2EEnvUsesMinimalAllowlist(t *testing.T) {
	got := isolatedE2EEnv(
		[]string{
			"PATH=/usr/bin",
			"LANG=C.UTF-8",
			"LC_ALL=C.UTF-8",
			"LC_CTYPE=C.UTF-8",
			"USER=alice",
			"LOGNAME=alice",
			"SHELL=/bin/sh",
			"TERM=xterm-256color",
			"TZ=UTC",
			"HOME=/real/home",
			"EVENER_PROVIDERS_CONFIG=/real/providers.toml",
			"OPENAI_API_KEY=sk-openai-leak",
			"ANTHROPIC_API_KEY=sk-ant-leak",
			"GEMINI_API_KEY=gm-leak",
			"OLLAMA_HOST=http://10.0.0.5:11434",
			"OLLAMA_BASE_URL=http://10.0.0.5:11434/v1",
			"OPENROUTER_API_KEY=sk-or-leak",
			"UNRELATED_AMBIENT=should-not-leak",
		},
		"/t/home", "/t/cfg", "/t/state", "/t/cache", "/t/tmp",
	)
	forbidden := []string{
		"EVENER_PROVIDERS_CONFIG=",
		"HOME=/real/home",
		"OPENAI_API_KEY=",
		"ANTHROPIC_API_KEY=",
		"GEMINI_API_KEY=",
		"OLLAMA_HOST=",
		"OLLAMA_BASE_URL=",
		"OPENROUTER_API_KEY=",
		"UNRELATED_AMBIENT=",
	}
	for _, entry := range got {
		for _, bad := range forbidden {
			if strings.HasPrefix(entry, bad) {
				t.Errorf("leaked ambient env entry: %s", entry)
			}
		}
	}
	for _, want := range []string{
		"PATH=/usr/bin", "LANG=C.UTF-8", "LC_ALL=C.UTF-8", "LC_CTYPE=C.UTF-8",
		"USER=alice", "LOGNAME=alice", "SHELL=/bin/sh", "TERM=xterm-256color", "TZ=UTC",
		"HOME=/t/home", "XDG_CONFIG_HOME=/t/cfg", "XDG_STATE_HOME=/t/state",
		"XDG_CACHE_HOME=/t/cache", "TMPDIR=/t/tmp",
		"EVENER_HOST_TEMP_BASES=/t/tmp", "EVENER_OFFLINE=1",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %q in %v", want, got)
		}
	}
}

func TestRenderE2EProvidersConfigHidesImplicitOllama(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "providers.toml")
	data, err := renderE2EProvidersConfig("http://127.0.0.1:19999/v1")
	if err != nil {
		t.Fatalf("renderE2EProvidersConfig: %v", err)
	}
	if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Load(
		registry.WithConfigPath(cfgPath),
		registry.WithStateRoot(dir),
		registry.WithEnv(func(key string) (string, bool) {
			if key == "EVENER_OFFLINE" {
				return "1", true
			}
			return "", false
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	var visible []string
	for _, inst := range reg.Instances() {
		if !inst.Hidden {
			visible = append(visible, inst.Name)
		}
	}
	if !slices.Equal(visible, []string{e2eFakeProviderName, e2eFakeSecondaryName}) {
		t.Fatalf("visible instances = %v, want both scripted instances", visible)
	}
}

func TestAnswerE2EModelCallRoutesPromptToolAndAttachment(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	provider, err := fakellm.New()
	if err != nil {
		t.Fatalf("fakellm.New: %v", err)
	}
	defer provider.Close()

	const notesPath = "/tmp/workspace/NOTES.md"
	send := func(messages []map[string]any) (toolName string, args map[string]any) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			call, nextErr := provider.Next(nil)
			if nextErr != nil {
				return
			}
			answerE2EModelCall(call, notesPath)
		}()
		payload, err := json.Marshal(map[string]any{
			"model":    fakellm.ModelID,
			"stream":   false,
			"tools":    []map[string]any{{"type": "function", "function": map[string]any{"name": "communicate"}}},
			"messages": messages,
		})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Post(provider.BaseURL()+"/chat/completions", "application/json", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("post chat/completions: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		var decoded struct {
			Choices []struct {
				Message struct {
					ToolCalls []struct {
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		<-done
		tc := decoded.Choices[0].Message.ToolCalls[0].Function
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
			t.Fatalf("unmarshal args: %v", err)
		}
		return tc.Name, args
	}

	// Plain prompt -> communicate echo.
	name, args := send([]map[string]any{{"role": "user", "content": "E2E_ECHO_ALPHA"}})
	if name != "communicate" || !strings.Contains(args["message"].(string), "E2E_REPLY E2E_ECHO_ALPHA") {
		t.Fatalf("plain prompt -> %s(%v)", name, args)
	}

	// Tool trigger -> read_file call, followed by tool result -> communicate completion.
	name, args = send([]map[string]any{{"role": "user", "content": e2eToolTrigger}})
	if name != "read_file" || args["file_path"] != notesPath {
		t.Fatalf("tool trigger -> %s(%v)", name, args)
	}
	name, args = send([]map[string]any{
		{"role": "user", "content": e2eToolTrigger},
		{"role": "tool", "content": "1\t" + e2eNotesSentinel},
	})
	if name != "communicate" || !strings.Contains(args["message"].(string), "E2E_TOOL_DONE "+e2eNotesSentinel) {
		t.Fatalf("tool result -> %s(%v)", name, args)
	}

	// Trigger text WITHOUT an actual materialized attachment must NOT emit E2E_ATTACH_ACK.
	name, args = send([]map[string]any{{"role": "user", "content": "E2E_ATTACH_TRIGGER E2E_NO_FILE"}})
	if name != "communicate" || strings.Contains(args["message"].(string), "E2E_ATTACH_ACK") {
		t.Fatalf("trigger text without attachment must not emit E2E_ATTACH_ACK, got %s(%v)", name, args)
	}

	// Trigger text WITH the materialized fixture attachment manifest -> attachment ack.
	name, args = send([]map[string]any{{
		"role": "user",
		"content": []map[string]any{
			{"type": "text", "text": "E2E_ATTACH_TRIGGER E2E_ATTACH_MSG_503"},
			{
				"type": "text",
				"text": "<system-notification>\nThe attachments to this message were saved to disk and can be read again later with the read_file tool:\nattached file 1: e2e-artifact.txt (text/plain, 27 bytes) at /tmp/scratch/uploads/e2e-artifact.txt\n</system-notification>",
			},
		},
	}})
	if name != "communicate" || !strings.Contains(args["message"].(string), "E2E_ATTACH_ACK") {
		t.Fatalf("materialized attachment manifest -> %s(%v)", name, args)
	}

	// Image attachment part -> attachment ack.
	name, args = send([]map[string]any{{
		"role": "user",
		"content": []map[string]any{
			{"type": "text", "text": "E2E_IMG_TOKEN"},
			{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
		},
	}})
	if name != "communicate" || !strings.Contains(args["message"].(string), "E2E_ATTACH_ACK E2E_IMG_TOKEN") {
		t.Fatalf("attachment prompt -> %s(%v)", name, args)
	}
}

func TestWriteServerInfoRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "info.json")
	want := webE2EServerInfo{
		BaseURL:   "http://127.0.0.1:4183",
		AuthURL:   "http://127.0.0.1:4183/auth/tok",
		WorkDir:   "/tmp/ws",
		NotesFile: "/tmp/ws/NOTES.md",
		Model:     e2eFakeModel,
	}
	if err := writeServerInfo(path, want); err != nil {
		t.Fatalf("writeServerInfo: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got webE2EServerInfo
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestInitE2EWorkspaceIgnoresAmbientGitDir(t *testing.T) {
	decoyGitDir := filepath.Join(t.TempDir(), "decoy.git")
	workDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", decoyGitDir)
	notesFile, err := initE2EWorkspace(t.Context(), workDir, os.Environ())
	if err != nil {
		t.Fatalf("initE2EWorkspace: %v", err)
	}
	if notesFile != filepath.Join(workDir, "NOTES.md") {
		t.Fatalf("notesFile = %q, want %q", notesFile, filepath.Join(workDir, "NOTES.md"))
	}
	if _, err := os.Stat(filepath.Join(workDir, ".git")); err != nil {
		t.Fatalf("workspace .git not created when ambient GIT_DIR was set: %v", err)
	}
	if _, err := os.Stat(decoyGitDir); !os.IsNotExist(err) {
		t.Fatalf("ambient GIT_DIR %q was touched by git init (err=%v)", decoyGitDir, err)
	}
}

func TestExtractDaemonPIDsMatchesLaunchAndSessionLines(t *testing.T) {
	hubLog := strings.Join([]string{
		"[hub] evener-hub dev listening on 127.0.0.1:4183 (run_dir=/tmp/run)",
		"[hub] daemon launch pid=1001",
		"[hub] daemon session=033z7k96Nj0LLiLImAqa9s pid=1001 log=/tmp/run/logs/daemon-033z7k96Nj0LLiLImAqa9s.log",
		"[hub] daemon launch pid=1002",
		"[hub] daemon session=01JRESUME pid=1003 log=/tmp/run/logs/daemon-01JRESUME.log",
	}, "\n") + "\n"
	got := extractDaemonPIDs(hubLog)
	if want := []int{1001, 1002, 1003}; !slices.Equal(got, want) {
		t.Fatalf("extractDaemonPIDs = %v, want %v", got, want)
	}
}
