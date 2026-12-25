package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/test/e2e/fakellm"
)

func TestE2E_VoiceArmBindsExistingManager(t *testing.T) {
	stack, provider := startE2EHubStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)
	ref := startManagerThread(ctx, t, client, stack, "VOICE-ARM-OPENING")
	request, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	request.RespondToolCall("communicate", communicateArgs("VOICE-ARM-READY"))
	awaitThread(ctx, t, client, ref, "manager settled", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == ""
	})
	initial, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	thread := initial.Thread
	body := map[string]any{
		"ref": ref, "expectedInstanceId": thread.Evener.InstanceID,
		"deviceId": "installation-one", "provider": "fake",
	}
	status, _ := voiceTestPost(ctx, t, stack, "/api/voice/arm", "", body)
	if status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated Arm status = %d", status)
	}
	body["expectedInstanceId"] = "replaced-instance"
	status, _ = voiceTestPost(ctx, t, stack, "/api/voice/arm", stack.token, body)
	if status != http.StatusConflict {
		t.Fatalf("Arm against replaced instance status = %d, want conflict", status)
	}
	body["expectedInstanceId"] = thread.Evener.InstanceID
	status, raw := voiceTestPost(ctx, t, stack, "/api/voice/arm", stack.token, body)
	if status != http.StatusOK {
		t.Fatalf("Arm status = %d", status)
	}
	var armed struct {
		BindingID  string    `json:"bindingId"`
		Epoch      string    `json:"epoch"`
		Grant      string    `json:"grant"`
		SocketPath string    `json:"socketPath"`
		ExpiresAt  time.Time `json:"expiresAt"`
		SampleRate int       `json:"sampleRate"`
	}
	if err := json.Unmarshal(raw, &armed); err != nil {
		t.Fatal(err)
	}
	if armed.BindingID == "" || armed.Epoch == "" || len(armed.Grant) < 32 || armed.Grant == stack.token || !armed.ExpiresAt.After(time.Now()) || armed.SocketPath != "/api/voice/socket" || armed.SampleRate != 24000 {
		t.Fatal("Arm did not return a complete, separate voice grant")
	}
	journal, err := hubcore.NewVoiceJournal(filepath.Join(stack.home, "state", "evener"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = journal.Close() }()
	binding, err := journal.Binding(ctx, armed.BindingID)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(armed.Grant))
	if binding.Ref != ref || binding.InstanceID != thread.Evener.InstanceID || binding.DeviceID != "installation-one" || binding.Epoch != armed.Epoch || binding.GrantHash != hex.EncodeToString(digest[:]) || !binding.Active {
		t.Fatal("durable binding disagrees with selected session, owner or grant hash")
	}
	status, _ = voiceTestPost(ctx, t, stack, "/api/voice/arm", armed.Grant, body)
	if status != http.StatusUnauthorized {
		t.Fatalf("scoped grant could create another binding: %d", status)
	}
	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+armed.Grant)
	headers.Set("X-Evener-Voice-Binding", armed.BindingID)
	headers.Set("X-Evener-Voice-Epoch", armed.Epoch)
	headers.Set("X-Evener-Voice-Device", "installation-one")
	device, response, err := websocket.Dial(ctx, "ws://"+stack.addr+armed.SocketPath, &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		code := 0
		if response != nil {
			code = response.StatusCode
			_ = response.Body.Close()
		}
		t.Fatalf("scoped socket rejected durable Arm: HTTP %d", code)
	}
	defer func() { _ = device.CloseNow() }()
	_, packet, err := device.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ready struct {
		Type, BindingID, Epoch string
		Generation             uint64
	}
	if err := json.Unmarshal(packet, &ready); err != nil || ready.Type != "ready" || ready.BindingID != armed.BindingID || ready.Epoch != armed.Epoch || ready.Generation == 0 {
		t.Fatal("socket did not establish its current binding generation")
	}
	peer := realtimePeer{conn: device, ctx: ctx, t: t}
	voiceJourneyAcknowledgeReady(t, peer, map[string]any{"generation": float64(ready.Generation)}, 0)
	voiceJourneyEvent(t, peer, "stop")
	body["deviceId"] = "installation-two"
	status, _ = voiceTestPost(ctx, t, stack, "/api/voice/arm", stack.token, body)
	if status != http.StatusConflict {
		t.Fatalf("second device silently took over: %d", status)
	}
	body["takeover"] = true
	status, raw = voiceTestPost(ctx, t, stack, "/api/voice/arm", stack.token, body)
	if status != http.StatusOK {
		t.Fatalf("explicit takeover status = %d", status)
	}
	var replacement voiceArmResponse
	if err := json.Unmarshal(raw, &replacement); err != nil {
		t.Fatal(err)
	}
	closedCtx, closedCancel := context.WithTimeout(ctx, 2*time.Second)
	defer closedCancel()
	_, _, err = device.Read(closedCtx)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("takeover left the previous device connected")
	}
	binding, err = journal.Binding(ctx, armed.BindingID)
	if err != nil || binding.Active {
		t.Fatalf("takeover did not retire old binding: active=%t err=%v", binding.Active, err)
	}
	read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
	if err != nil || read.Thread.Evener.InstanceID != thread.Evener.InstanceID || !read.Thread.Evener.Manager {
		t.Fatalf("Arm replaced the manager: %v", err)
	}
	status, _ = voiceTestPost(ctx, t, stack, "/api/voice/disarm", stack.token, map[string]string{"bindingId": replacement.BindingID, "epoch": replacement.Epoch})
	if status != http.StatusOK {
		t.Fatalf("Disarm status = %d", status)
	}
	binding, err = journal.Binding(ctx, replacement.BindingID)
	if err != nil || binding.Active {
		t.Fatal("Disarm did not persist binding retirement")
	}

	// Signing a paired device out ends the voice session it armed, whose socket
	// presents only the scoped grant.
	var pairing appwire.MobilePairingResponse
	if err := client.Request(ctx, appwire.MethodEvenerMobilePairing, appwire.MobilePairingParams{Origin: "http://192.0.2.1:9180"}, &pairing); err != nil {
		t.Fatal(err)
	}
	phone := linkSecret(pairing.AuthURL, "http://192.0.2.1:9180")
	status, raw = voiceTestPost(ctx, t, stack, "/api/voice/arm", phone, body)
	if status != http.StatusOK {
		t.Fatalf("Arm with a device secret: status %d, want 200", status)
	}
	var paired voiceArmResponse
	if err := json.Unmarshal(raw, &paired); err != nil {
		t.Fatal(err)
	}
	headers.Set("Authorization", "Bearer "+paired.Grant)
	headers.Set("X-Evener-Voice-Binding", paired.BindingID)
	headers.Set("X-Evener-Voice-Epoch", paired.Epoch)
	headers.Set("X-Evener-Voice-Device", "installation-two")
	device = voiceJourneyConnect(ctx, t, "ws://"+stack.addr+paired.SocketPath, headers)
	defer func() { _ = device.CloseNow() }()
	if _, _, err := device.Read(ctx); err != nil {
		t.Fatal(err)
	}
	signIns := listSignIns(t, client)
	if len(signIns) != 1 {
		t.Fatalf("sign-ins = %+v, want the paired device", signIns)
	}
	if err := client.Request(ctx, appwire.MethodEvenerSignInRevoke, appwire.SignInRevokeParams{ID: signIns[0].ID}, &appwire.EmptyResponse{}); err != nil {
		t.Fatal(err)
	}
	for {
		if _, _, err = device.Read(ctx); err != nil {
			break
		}
	}
	if ctx.Err() != nil {
		t.Fatal("a signed-out device kept its voice session")
	}
	if conn, response, err := websocket.Dial(ctx, "ws://"+stack.addr+paired.SocketPath, &websocket.DialOptions{HTTPHeader: headers}); err == nil {
		_ = conn.CloseNow()
		t.Fatal("a signed-out device reopened its voice session")
	} else if response == nil || response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reopened voice session: %v, want 401", err)
	}
}

func voiceTestPost(ctx context.Context, t *testing.T, stack hubStack, path, token string, body any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+stack.addr+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, err = io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, raw
}

// An Arm that names no provider uses the hub's OpenAI instance, not its
// OpenAI-compatible default, and both the response and the binding name it.
func TestE2E_VoiceArmDefaultsToOpenAIInstance(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs a hub + daemon")
	}
	// A dev shell's keys add the curated openai instance, which outranks house.
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("EVENER_CREDENTIALS_CONFIG", "")
	provider := newFakeLLMProvider(t)
	stack := startHubStackOnProvider(t, fmt.Sprintf(`
default = "fake"

[providers.fake]
base     = "openai-compatible"
base_url = %q
api_key  = "fakellm-not-a-secret"

[providers.house]
base     = "openai"
base_url = %q
api_key  = "fakellm-not-a-secret"
`, provider.BaseURL(), provider.BaseURL()), "fake/"+fakellm.ModelID)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)
	ref := startManagerThread(ctx, t, client, stack, "VOICE-ARM-DEFAULT-OPENING")
	request, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	request.RespondToolCall("communicate", communicateArgs("VOICE-ARM-DEFAULT-READY"))
	awaitThread(ctx, t, client, ref, "manager settled", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == ""
	})
	read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	status, raw := voiceTestPost(ctx, t, stack, "/api/voice/arm", stack.token, map[string]any{
		"ref": ref, "expectedInstanceId": read.Thread.Evener.InstanceID, "deviceId": "installation-default",
	})
	if status != http.StatusOK {
		t.Fatalf("Arm without a provider status = %d", status)
	}
	var armed voiceArmResponse
	if err := json.Unmarshal(raw, &armed); err != nil {
		t.Fatal(err)
	}
	if armed.Provider != "house" {
		t.Fatalf("Arm chose provider %q, want the OpenAI instance %q", armed.Provider, "house")
	}
	journal, err := hubcore.NewVoiceJournal(filepath.Join(stack.home, "state", "evener"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = journal.Close() }()
	binding, err := journal.Binding(ctx, armed.BindingID)
	if err != nil || binding.Provider != "house" {
		t.Fatalf("binding provider = %q, err = %v, want house", binding.Provider, err)
	}
}

// Status answers from the same evidence Arm admits on, so the app can decide
// whether to offer voice before the user taps.
func TestE2E_VoiceStatusReportsSupport(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs a hub + daemon")
	}
	// A dev shell's keys add the curated openai instance, which would make the
	// OpenAI-compatible-only stack support voice.
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("EVENER_CREDENTIALS_CONFIG", "")
	for _, test := range []struct {
		name          string
		providersTOML func(baseURL string) string
		supported     bool
		reason        string
	}{
		{
			name: "openai transport configured",
			providersTOML: func(baseURL string) string {
				return fmt.Sprintf(`
default = "fake"

[providers.fake]
base     = "openai-compatible"
base_url = %q
api_key  = "fakellm-not-a-secret"

[providers.house]
base     = "openai"
base_url = %q
api_key  = "fakellm-not-a-secret"
`, baseURL, baseURL)
			},
			supported: true,
		},
		{
			name: "openai-compatible only",
			providersTOML: func(baseURL string) string {
				return fmt.Sprintf(`
default = "fake"

[providers.fake]
base     = "openai-compatible"
base_url = %q
api_key  = "fakellm-not-a-secret"
`, baseURL)
			},
			reason: "voice_provider_unavailable",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := newFakeLLMProvider(t)
			stack := startHubStackOnProvider(t, test.providersTOML(provider.BaseURL()), "fake/"+fakellm.ModelID)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			client := stack.dialRPC(ctx, t)
			ref := startManagerThread(ctx, t, client, stack, "VOICE-STATUS-OPENING")
			request, err := provider.Next(ctx.Done())
			if err != nil {
				t.Fatal(err)
			}
			request.RespondToolCall("communicate", communicateArgs("VOICE-STATUS-READY"))
			awaitThread(ctx, t, client, ref, "manager settled", func(thread appwire.Thread) bool {
				return thread.Evener.ActiveTurnID == ""
			})
			read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
			if err != nil {
				t.Fatal(err)
			}
			instance := read.Thread.Evener.InstanceID
			if instance == "" {
				t.Fatal("manager thread has no instance")
			}
			if read.Thread.Evener.Capabilities.VoiceArm != test.supported {
				t.Fatalf("read advertised voiceArm=%t, want %t", read.Thread.Evener.Capabilities.VoiceArm, test.supported)
			}
			code, raw := voiceTestPost(ctx, t, stack, "/api/voice/status", stack.token, map[string]any{
				"ref": ref, "expectedInstanceId": instance,
			})
			var availability voiceStatusResponse
			if err := json.Unmarshal(raw, &availability); err != nil {
				t.Fatal(err)
			}
			if code != http.StatusOK || availability.Supported != test.supported || availability.Reason != test.reason {
				t.Fatalf("status = HTTP %d supported=%t reason=%q, want supported=%t reason=%q", code, availability.Supported, availability.Reason, test.supported, test.reason)
			}
			code, raw = voiceTestPost(ctx, t, stack, "/api/voice/status", stack.token, map[string]any{
				"ref": ref, "expectedInstanceId": "replaced-instance",
			})
			if err := json.Unmarshal(raw, &availability); err != nil {
				t.Fatal(err)
			}
			if code != http.StatusOK || availability.Supported || availability.Reason != "instance_changed" {
				t.Fatalf("replaced-instance status = HTTP %d supported=%t reason=%q", code, availability.Supported, availability.Reason)
			}
		})
	}
}
