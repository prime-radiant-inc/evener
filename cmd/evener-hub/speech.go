package hub

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"strconv"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

const (
	speechSampleRate = 16000
	speechMaxBytes   = 30 * speechSampleRate * 2
	speechReplyLimit = 64 << 10
)

// Discovery must never run credential commands. Only a submitted recording
// needs the material to authenticate with the selected provider.
func speechProvider(cfg hubcore.WebConfig, presence bool) (registry.Resolved, string, bool) {
	name := envvars.EVENERSpeechProvider.Trimmed()
	if name == "" || cfg.AuthToken == "" || cfg.Registry == nil || cfg.Registry.LoadError() != nil {
		return registry.Resolved{}, "", false
	}
	reg := cfg.Registry.Get()
	if reg == nil {
		return registry.Resolved{}, "", false
	}
	if disabled, ok := reg.InstanceDisabled(name); !ok || disabled {
		return registry.Resolved{}, "", false
	}
	resolve := reg.ResolveInstance
	if presence {
		resolve = reg.ResolveInstancePresence
	}
	provider, err := resolve(name)
	if err != nil || !isOpenAIProtocol(provider.Protocol) || provider.Credential.Source == "none" || provider.Credential.Source == "" {
		return registry.Resolved{}, "", false
	}
	switch provider.Transport.Auth {
	case registry.AuthBearer, registry.AuthOptionalBearer, registry.AuthHeader:
	default:
		return registry.Resolved{}, "", false
	}
	base, err := url.Parse(provider.Transport.BaseURL)
	if err != nil || base.Hostname() == "" || base.User != nil || base.Fragment != "" {
		return registry.Resolved{}, "", false
	}
	ip, _ := netip.ParseAddr(base.Hostname())
	if base.Scheme != "https" && !(base.Scheme == "http" && ip.IsLoopback()) {
		return registry.Resolved{}, "", false
	}
	return provider, base.JoinPath("audio/transcriptions").String(), true
}

func (v *voiceService) transcribe(w http.ResponseWriter, r *http.Request) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/octet-stream" || r.Header.Get("Content-Encoding") != "" {
		voiceHTTPError(w, http.StatusUnsupportedMediaType, "unsupported_audio")
		return
	}
	// Bound memory and paid requests even when multiple paired devices talk.
	if !v.transcribing.CompareAndSwap(false, true) {
		voiceHTTPError(w, http.StatusTooManyRequests, "transcription_busy")
		return
	}
	defer v.transcribing.Store(false)
	control := http.NewResponseController(w)
	_ = control.SetReadDeadline(time.Now().Add(30 * time.Second))
	pcm, err := io.ReadAll(http.MaxBytesReader(w, r.Body, speechMaxBytes))
	_ = control.SetReadDeadline(time.Time{})
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		voiceHTTPError(w, http.StatusRequestEntityTooLarge, "audio_too_long")
		return
	}
	if err != nil || len(pcm) == 0 || len(pcm)%2 != 0 {
		voiceHTTPError(w, http.StatusBadRequest, "invalid_audio")
		return
	}
	provider, endpoint, ok := speechProvider(v.web.cfg, false)
	if !ok {
		voiceHTTPError(w, http.StatusServiceUnavailable, "transcription_unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	req, err := speechRequest(ctx, endpoint, provider, pcm)
	if err != nil {
		voiceHTTPError(w, http.StatusServiceUnavailable, "transcription_unavailable")
		return
	}
	// Neither provider credentials nor microphone audio may follow redirects.
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		speechFailure(w, 0, err)
		return
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		speechFailure(w, response.StatusCode, nil)
		return
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, speechReplyLimit+1))
	var result struct {
		Text *string `json:"text"`
	}
	if err != nil || len(body) > speechReplyLimit || !utf8.Valid(body) || json.Unmarshal(body, &result) != nil || result.Text == nil {
		speechFailure(w, 0, err)
		return
	}
	// HTTP/1.0 readers need a length even for drafts larger than net/http's buffer.
	encoded, _ := json.Marshal(result)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(encoded)))
	_, _ = w.Write(encoded)
}

func speechFailure(w http.ResponseWriter, status int, err error) {
	switch {
	case status == http.StatusTooManyRequests:
		voiceHTTPError(w, status, "transcription_busy")
	case status == http.StatusGatewayTimeout || status == http.StatusRequestTimeout || errors.Is(err, context.DeadlineExceeded):
		voiceHTTPError(w, http.StatusGatewayTimeout, "transcription_timeout")
	default:
		voiceHTTPError(w, http.StatusBadGateway, "transcription_failed")
	}
}

func speechRequest(ctx context.Context, endpoint string, provider registry.Resolved, pcm []byte) (*http.Request, error) {
	var body bytes.Buffer
	body.Grow(len(pcm) + 1024)
	form := multipart.NewWriter(&body)
	if err := form.WriteField("model", "whisper-large-v3"); err != nil {
		return nil, err
	}
	if err := form.WriteField("response_format", "json"); err != nil {
		return nil, err
	}
	file, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="voice.wav"`},
		"Content-Type":        {"audio/wav"},
	})
	if err != nil {
		return nil, err
	}
	// Fixed mono PCM16 needs only a RIFF header. Keep the samples unchanged.
	var wav [44]byte
	copy(wav[:], "RIFF")
	binary.LittleEndian.PutUint32(wav[4:], uint32(36+len(pcm)))
	copy(wav[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], 1)
	binary.LittleEndian.PutUint32(wav[24:], speechSampleRate)
	binary.LittleEndian.PutUint32(wav[28:], 2*speechSampleRate)
	binary.LittleEndian.PutUint16(wav[32:], 2)
	binary.LittleEndian.PutUint16(wav[34:], 16)
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], uint32(len(pcm)))
	if _, err := file.Write(wav[:]); err != nil {
		return nil, err
	}
	if _, err := file.Write(pcm); err != nil {
		return nil, err
	}
	if err := form.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return nil, err
	}
	for key, value := range provider.Headers {
		req.Header.Set(key, value)
	}
	for key, value := range provider.CredentialHeaders {
		req.Header.Set(key, value)
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	auth, ok := llm.AuthenticatorFor(provider.Transport.Auth)
	if !ok {
		return nil, errors.New("speech provider authentication unavailable")
	}
	if err := auth.Apply(ctx, req, provider); err != nil {
		return nil, err
	}
	return req, nil
}
