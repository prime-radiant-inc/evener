package hub

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/execsupport/valueexpr"
	"primeradiant.com/evener/internal/credentials"
)

func speechTestConfig(t *testing.T, gateway string) (hubcore.WebConfig, *credentials.Store) {
	t.Helper()
	dir := t.TempDir()
	path := writeProvidersToml(t, dir, "[providers.lunaroute]\nbase = \"openai-compatible\"\nbase_url = \""+gateway+"/v1\"\n")
	store, err := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Set("lunaroute", "test-provider-key"); err != nil {
		t.Fatal(err)
	}
	return hubcore.WebConfig{HubStateRoot: dir, AuthToken: "test-hub-token", Registry: newTestRegistry(t, dir, path, store, nil)}, store
}

func enabledSpeechConfig(t *testing.T, gateway string) (hubcore.WebConfig, *credentials.Store) {
	t.Helper()
	cfg, keys := speechTestConfig(t, gateway)
	store, err := hubcore.NewSpeechStore(cfg.HubStateRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Set(appwire.SpeechSettingsSetParams{Provider: "lunaroute", Model: "whisper-large-v3"}); err != nil {
		t.Fatal(err)
	}
	cfg.SpeechStore = store
	return cfg, keys
}

func postSpeech(t *testing.T, server *httptest.Server, pcm []byte, token, mediaType, origin string, status int) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/speech/transcribe", bytes.NewReader(pcm))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mediaType)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Origin", origin)
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != status {
		t.Fatalf("got HTTP %d, want %d", response.StatusCode, status)
	}
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Error("speech response can be cached")
	}
	if status == http.StatusOK && response.ContentLength != int64(len(body)) {
		t.Errorf("Content-Length %d, got %d bytes", response.ContentLength, len(body))
	}
	return body
}

func TestSpeechTranscribe(t *testing.T) {
	t.Setenv(envvars.EVENERRecordHTTP.Name, "1")
	pcm := bytes.Repeat([]byte{0, 1, 0xff, 0xfe}, 240000)
	transcript := strings.Repeat("β", 1500)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer test-provider-key" {
			t.Error("wrong provider endpoint or credential")
		}
		if r.FormValue("model") != "whisper-large-v3" || r.FormValue("response_format") != "json" {
			t.Error("wrong model or response format")
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = file.Close() }()
		wav, err := io.ReadAll(file)
		if err != nil || len(wav) != 44+len(pcm) || !bytes.Equal(wav[44:], pcm) ||
			header.Header.Get("Content-Type") != "audio/wav" || !strings.HasSuffix(header.Filename, ".wav") {
			t.Error("expected lossless WAV upload")
			return
		}
		word, half := binary.LittleEndian.Uint32, binary.LittleEndian.Uint16
		if string(wav[:4]) != "RIFF" || word(wav[4:]) != uint32(len(wav)-8) || string(wav[8:16]) != "WAVEfmt " ||
			word(wav[16:]) != 16 || half(wav[20:]) != 1 || half(wav[22:]) != 1 || word(wav[24:]) != 16000 ||
			word(wav[28:]) != 32000 || half(wav[32:]) != 2 || half(wav[34:]) != 16 || string(wav[36:40]) != "data" || word(wav[40:]) != uint32(len(pcm)) {
			t.Error("invalid WAV header")
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"text": transcript, "internal": "private"})
	}))
	defer gateway.Close()
	cfg, _ := enabledSpeechConfig(t, gateway.URL)
	server := httptest.NewServer(newTestWebServerWithConfig(t, cfg).Handler())
	defer server.Close()
	body := postSpeech(t, server, pcm, cfg.AuthToken, "application/octet-stream", "", 200)
	var draft map[string]string
	if json.Unmarshal(body, &draft) != nil || len(draft) != 1 || draft["text"] != transcript {
		t.Error("expected just the provider transcript")
	}
	if records := readHTTPRecordings(t, filepath.Join(cfg.HubStateRoot, "hub-http.jsonl")); len(records) != 0 {
		t.Error("speech reached HTTP recorder")
	}
}

func TestSpeechAdmission(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unexpected provider request")
	}))
	defer gateway.Close()
	cfg, _ := enabledSpeechConfig(t, gateway.URL)
	handler := newTestWebServerWithConfig(t, cfg).Handler()
	server := httptest.NewServer(handler)
	defer server.Close()
	const pcm = "application/octet-stream"
	sample := []byte{1, 2}
	postSpeech(t, server, sample, "wrong", pcm, "", 401)
	postSpeech(t, server, sample, cfg.AuthToken, pcm, "https://foreign.example", 403)
	postSpeech(t, server, sample, cfg.AuthToken, "audio/wav", "", 415)
	postSpeech(t, server, nil, cfg.AuthToken, pcm, "", 400)
	postSpeech(t, server, []byte{1}, cfg.AuthToken, pcm, "", 400)
	postSpeech(t, server, make([]byte, 960002), cfg.AuthToken, pcm, "", 413)
	silence := postSpeech(t, server, []byte{0, 0, 163, 0, 93, 255}, cfg.AuthToken, pcm, "", 200)
	var result struct {
		Text *string `json:"text"`
	}
	if json.Unmarshal(silence, &result) != nil || result.Text == nil || *result.Text != "" {
		t.Error("expected empty text for quiet audio")
	}
	broken := httptest.NewRequest(http.MethodPost, "https://hub.example/api/speech/transcribe", iotest.ErrReader(io.ErrUnexpectedEOF))
	broken.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	broken.Header.Set("Content-Type", pcm)
	reply := httptest.NewRecorder()
	handler.ServeHTTP(reply, broken)
	if reply.Code != 400 || reply.Header().Get("Connection") != "close" {
		t.Error("incomplete recording kept connection open")
	}
	cfg.AuthToken = ""
	public := httptest.NewServer(newTestWebServerWithConfig(t, cfg).Handler())
	defer public.Close()
	postSpeech(t, public, sample, "", pcm, "", 503)
}

func TestSpeechProviderResponses(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		response string
		want     int
		code     string
	}{
		{"silence", 200, `{"text":""}`, 200, ""},
		{"no transcript", 200, `{"text":null}`, 502, "transcription_failed"},
		{"invalid", 200, `{"text":"private"} incomplete`, 502, "transcription_failed"},
		{"oversized", 200, `{"text":"` + strings.Repeat("x", 65536) + `"}`, 502, "transcription_failed"},
		{"redirect", 307, "", 502, "transcription_failed"},
		{"rejected", 401, "private", 502, "transcription_failed"},
		{"throttle", 429, "private", 429, "transcription_busy"},
		{"timeout", 504, "private", 504, "transcription_timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/elsewhere" {
					t.Error("followed provider redirect")
					return
				}
				if tc.status == http.StatusTemporaryRedirect {
					w.Header().Set("Location", "/elsewhere")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.response)
			}))
			defer gateway.Close()
			cfg, _ := enabledSpeechConfig(t, gateway.URL)
			server := httptest.NewServer(newTestWebServerWithConfig(t, cfg).Handler())
			defer server.Close()
			body := postSpeech(t, server, []byte{1, 2}, cfg.AuthToken, "application/octet-stream", "", tc.want)
			var fields map[string]string
			if err := json.Unmarshal(body, &fields); err != nil {
				t.Fatal(err)
			}
			field := "code"
			if tc.want == http.StatusOK {
				field = "text"
			}
			value, ok := fields[field]
			if !ok || len(fields) != 1 || value != tc.code {
				t.Error("unexpected public response")
			}
		})
	}
}

func checkSpeechCapability(t *testing.T, server *httptest.Server, token string, want bool) {
	t.Helper()
	client := dialHubRPCWithHeaders(t, server, http.Header{"Authorization": {"Bearer " + token}})
	defer func() { _ = client.Close() }()
	reply, err := client.Initialize(t.Context(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion})
	if err != nil {
		t.Fatal(err)
	}
	if reply.Features.SpeechTranscriptionV1 != want {
		t.Fatalf("want speech available: %t", want)
	}
}

func TestSpeechCapabilityFollowsProviderCredentials(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer rotated-key" {
			t.Error("stale credential")
		}
		_, _ = io.WriteString(w, `{"text":"ok"}`)
	}))
	defer gateway.Close()
	cfg, store := enabledSpeechConfig(t, gateway.URL)
	server := httptest.NewServer(newTestWebServerWithConfig(t, cfg).Handler())
	defer server.Close()
	checkSpeechCapability(t, server, cfg.AuthToken, true)
	if err := store.Clear("lunaroute"); err != nil {
		t.Fatal(err)
	}
	checkSpeechCapability(t, server, cfg.AuthToken, false)
	sample := []byte{1, 2}
	postSpeech(t, server, sample, cfg.AuthToken, "application/octet-stream", "", 503)
	if err := store.Set("lunaroute", "rotated-key"); err != nil {
		t.Fatal(err)
	}
	checkSpeechCapability(t, server, cfg.AuthToken, true)
	postSpeech(t, server, sample, cfg.AuthToken, "application/octet-stream", "", 200)
	writeProvidersToml(t, cfg.HubStateRoot, "[")
	if err := cfg.Registry.Reload(); err == nil {
		t.Fatal("malformed TOML loaded successfully")
	}
	checkSpeechCapability(t, server, cfg.AuthToken, true)
	postSpeech(t, server, sample, cfg.AuthToken, "application/octet-stream", "", 200)
	writeProvidersToml(t, cfg.HubStateRoot, "[providers.lunaroute]\nbase = \"openai-compatible\"\nbase_url = \""+gateway.URL+"/v1\"\ndisabled = true\n")
	if err := cfg.Registry.Reload(); err != nil {
		t.Fatal(err)
	}
	checkSpeechCapability(t, server, cfg.AuthToken, false)
	postSpeech(t, server, sample, cfg.AuthToken, "application/octet-stream", "", 503)
}

func TestSpeechModelSelection(t *testing.T) {
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	var commands atomic.Int32
	valueexpr.RunCommand = func(string, []string) (string, error) {
		commands.Add(1)
		return "test-key", nil
	}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Whisper-Key") != "test-key" || r.FormValue("model") != "whisper-large-v3" {
			t.Error("wrong model credential")
		}
		_, _ = io.WriteString(w, `{"text":"ok"}`)
	}))
	defer gateway.Close()
	for _, tc := range []struct {
		name, settings string
		available      bool
	}{
		{"chat default uses different auth", `default_model = "house-model"
[providers.lunaroute.models."house-model"]
[models."*house*"]
auth = "none"
[models."*whisper*"]
auth = "header"
auth_header = "X-Whisper-Key"`, true},
		{"disabled model", `[providers.lunaroute.models."whisper-large-v3"]
disabled = true`, false},
		{"missing auth header", `auth = "header"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := enabledSpeechConfig(t, gateway.URL)
			writeProvidersToml(t, cfg.HubStateRoot, "[providers.lunaroute]\nbase = \"openai-compatible\"\nbase_url = \""+gateway.URL+"/v1\"\napi_key = '$(get-test-key)'\n"+tc.settings+"\n")
			if err := cfg.Registry.Reload(); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(newTestWebServerWithConfig(t, cfg).Handler())
			defer server.Close()
			commands.Store(0)
			checkSpeechCapability(t, server, cfg.AuthToken, tc.available)
			if commands.Load() != 0 {
				t.Error("discovery ran credential command")
			}
			status, calls := 503, int32(0)
			if tc.available {
				status, calls = 200, 1
			}
			postSpeech(t, server, []byte{1, 2}, cfg.AuthToken, "application/octet-stream", "", status)
			if commands.Load() != calls {
				t.Errorf("credential commands = %d, want %d", commands.Load(), calls)
			}
		})
	}
}

func TestSpeechCancellationReleasesAdmission(t *testing.T) {
	deadline, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	started, canceled, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_, _ = io.Copy(io.Discard, r.Body)
			close(started)
			select {
			case <-r.Context().Done():
				close(canceled)
			case <-deadline.Done():
			}
			return
		}
		_, _ = io.WriteString(w, `{"text":"ok"}`)
	}))
	defer gateway.Close()
	cfg, _ := enabledSpeechConfig(t, gateway.URL)
	handler := newTestWebServerWithConfig(t, cfg).Handler()
	ctx, cancel := context.WithCancel(deadline)
	defer cancel()
	record := func(ctx context.Context) int {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "https://hub.example/api/speech/transcribe", bytes.NewReader([]byte{0, 128}))
		r.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
		r.Header.Set("Content-Type", "application/octet-stream")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	await := func(signal chan struct{}) {
		t.Helper()
		select {
		case <-signal:
		case <-deadline.Done():
			t.Fatal(deadline.Err())
		}
	}
	go func() { record(ctx); close(returned) }()
	await(started)
	if record(deadline) != 429 || calls.Load() != 1 {
		t.Error("second upload admitted while busy")
	}
	cancel()
	await(returned)
	await(canceled)
	if record(deadline) != 200 || calls.Load() != 2 {
		t.Error("admission unavailable after cancellation")
	}
}

type speechUpload struct {
	io.Reader
	change func()
}

func (b *speechUpload) Read(dst []byte) (int, error) {
	if b.change != nil {
		b.change()
		b.change = nil
	}
	return b.Reader.Read(dst)
}

func TestSpeechProviderChangesDuringRecording(t *testing.T) {
	var delivered atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		delivered.Add(1)
		_, _ = io.WriteString(w, `{"text":"ok"}`)
	})
	first, second := httptest.NewServer(handler), httptest.NewServer(handler)
	defer first.Close()
	defer second.Close()
	for _, tc := range []struct{ name, endpoint, setting string }{
		{"disabled", first.URL, "disabled = true"},
		{"off", first.URL, ""},
		{"moved", second.URL, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := enabledSpeechConfig(t, first.URL)
			hub := newTestWebServerWithConfig(t, cfg)
			payload := &speechUpload{Reader: bytes.NewReader([]byte{1, 2}), change: func() {
				if tc.name == "off" {
					if _, err := cfg.SpeechStore.Set(appwire.SpeechSettingsSetParams{ExpectedRevision: 1}); err != nil {
						t.Fatal(err)
					}
					return
				}
				writeProvidersToml(t, cfg.HubStateRoot, "[providers.lunaroute]\nbase = \"openai-compatible\"\nbase_url = \""+tc.endpoint+"/v1\"\n"+tc.setting)
				if err := cfg.Registry.Reload(); err != nil {
					t.Fatal(err)
				}
			}}
			r := httptest.NewRequest(http.MethodPost, "https://hub.example/api/speech/transcribe", payload)
			r.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
			r.Header.Set("Content-Type", "application/octet-stream")
			reply := httptest.NewRecorder()
			hub.Handler().ServeHTTP(reply, r)
			if reply.Code != 503 || delivered.Load() != 0 {
				t.Errorf("HTTP %d and %d deliveries across provider change", reply.Code, delivered.Load())
			}
		})
	}
}
