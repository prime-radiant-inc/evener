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

func TestIsolatedE2EEnvScrubsEvenerVars(t *testing.T) {
	got := isolatedE2EEnv(
		[]string{"PATH=/usr/bin", "EVENER_PROVIDERS_CONFIG=/real/providers.toml", "HOME=/real/home", "KEEP=1"},
		"/t/home", "/t/cfg", "/t/state", "/t/cache", "/t/tmp",
	)
	for _, entry := range got {
		if strings.HasPrefix(entry, "EVENER_PROVIDERS_CONFIG=") || entry == "HOME=/real/home" {
			t.Errorf("leaked ambient env entry: %s", entry)
		}
	}
	for _, want := range []string{"PATH=/usr/bin", "KEEP=1", "HOME=/t/home", "XDG_CONFIG_HOME=/t/cfg", "EVENER_HOST_TEMP_BASES=/t/tmp"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %q in %v", want, got)
		}
	}
}

func TestAnswerE2EModelCallRoutesPromptToolAndAttachment(t *testing.T) {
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
