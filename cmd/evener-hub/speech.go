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
	"strings"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

const (
	speechSampleRate = 16000
	speechMaxBytes   = 30 * speechSampleRate * 2
	speechReplyLimit = 64 << 10
)

type speechTarget struct {
	registry  *registry.Registry
	reference string
	endpoint  string
	wireModel string
	revision  uint64
}

// Discovery and uploads select the same speech model, independent of the
// instance's default chat model. Neither lookup executes credential commands.
func speechProvider(cfg hubcore.WebConfig, selected hubcore.SpeechSelection) (speechTarget, bool) {
	name, id := selected.Provider, selected.Model
	if name == "" || id == "" || cfg.AuthToken == "" || cfg.Registry == nil ||
		strings.TrimSpace(id) != id || strings.ContainsAny(id, "*\r\n\t") {
		return speechTarget{}, false
	}
	// A failed reload preserves the effective configuration. A malformed
	// first load has only implicit providers and cannot choose a recipient.
	if _, raw, retained := cfg.Registry.RetainedUserConfig(); retained && raw == nil {
		return speechTarget{}, false
	}
	reg := cfg.Registry.Get()
	if disabled, ok := reg.InstanceDisabled(name); !ok || disabled {
		return speechTarget{}, false
	}
	reference := (registry.Ref{Instance: name, Model: id}).String()
	model, err := reg.ResolveListing(reference)
	if err != nil || model.Instance != name || model.ModelID != id || !isOpenAIProtocol(model.Protocol) {
		return speechTarget{}, false
	}
	switch model.Transport.Auth {
	case registry.AuthBearer, registry.AuthOptionalBearer:
	case registry.AuthHeader:
		if strings.TrimSpace(model.Transport.AuthHeader) == "" {
			return speechTarget{}, false
		}
	default:
		return speechTarget{}, false
	}
	base, err := url.Parse(model.Transport.BaseURL)
	if err != nil || base.Hostname() == "" || base.User != nil || base.Fragment != "" {
		return speechTarget{}, false
	}
	if base.Scheme != "https" {
		ip, _ := netip.ParseAddr(base.Hostname())
		if base.Scheme != "http" || !ip.IsLoopback() {
			return speechTarget{}, false
		}
	}
	gate, err := reg.ResolveGateCredential(name, reference)
	if err != nil || gate.Credential.Source == "" || gate.Credential.Source == "none" {
		return speechTarget{}, false
	}
	return speechTarget{
		registry: reg, reference: reference, wireModel: model.WireID, revision: selected.Revision,
		endpoint: base.JoinPath("audio/transcriptions").String(),
	}, true
}

// Keep one destination for a take. Reloading during upload or credential
// resolution must not send the clip to a retired or replacement provider.
func (target speechTarget) current(ctx context.Context, cfg hubcore.WebConfig) bool {
	return ctx.Err() == nil && cfg.Registry.Get() == target.registry && cfg.SpeechStore.Snapshot().Revision == target.revision
}

func (v *voiceService) transcribe(w http.ResponseWriter, r *http.Request) {
	// Leave the deadline in place for net/http's drain on early rejection.
	control := http.NewResponseController(w)
	_ = control.SetReadDeadline(time.Now().Add(30 * time.Second))
	target, ok := speechProvider(v.web.cfg, v.web.cfg.SpeechStore.Snapshot())
	if !ok {
		voiceHTTPError(w, http.StatusServiceUnavailable, "transcription_unavailable")
		return
	}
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
	var recording bytes.Buffer
	if r.ContentLength > 0 && r.ContentLength <= speechMaxBytes {
		// Leave room for ReadFrom's final EOF check without copying the clip.
		recording.Grow(int(r.ContentLength) + bytes.MinRead)
	}
	_, err = recording.ReadFrom(http.MaxBytesReader(w, r.Body, speechMaxBytes))
	pcm := recording.Bytes()
	if err == nil {
		_ = control.SetReadDeadline(time.Time{})
	} else {
		w.Header().Set("Connection", "close")
	}
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		voiceHTTPError(w, http.StatusRequestEntityTooLarge, "audio_too_long")
		return
	}
	if err != nil || len(pcm) == 0 || len(pcm)%2 != 0 {
		voiceHTTPError(w, http.StatusBadRequest, "invalid_audio")
		return
	}
	if quietRecording(pcm) {
		writeSpeechDraft(w, "")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	if !target.current(ctx, v.web.cfg) {
		voiceHTTPError(w, http.StatusServiceUnavailable, "transcription_unavailable")
		return
	}
	req, err := target.request(ctx, pcm)
	if err != nil || !target.current(ctx, v.web.cfg) {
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
	writeSpeechDraft(w, strings.TrimSpace(*result.Text))
}

// Avoid paying for provider guesses on silence. A peak below 0.5% of
// full-scale signed PCM16 has amplitude at most 163 in either direction.
func quietRecording(pcm []byte) bool {
	for len(pcm) > 0 {
		sample := int16(binary.LittleEndian.Uint16(pcm))
		if sample > 163 || sample < -163 {
			return false
		}
		pcm = pcm[2:]
	}
	return true
}

func writeSpeechDraft(w http.ResponseWriter, text string) {
	// HTTP/1.0 readers need a length even for drafts larger than net/http's buffer.
	encoded, _ := json.Marshal(struct {
		Text string `json:"text"`
	}{text})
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

func (target speechTarget) request(ctx context.Context, pcm []byte) (*http.Request, error) {
	provider, err := target.registry.Resolve(target.reference)
	if err != nil || provider.Credential.Source == "" || provider.Credential.Source == "none" {
		return nil, errors.New("speech provider credential unavailable")
	}
	var body bytes.Buffer
	body.Grow(len(pcm) + 1024)
	form := multipart.NewWriter(&body)
	if err := form.WriteField("model", provider.WireID); err != nil {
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.endpoint, &body)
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
