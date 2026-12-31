package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/model/vision"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

var errVisionSideChannelTimeout = errors.New("vision side-channel deadline")

func (s *Session) visionSideChannelDuration() time.Duration {
	if timeout := s.cfg.testOnly.visionSideChannelTimeout; timeout > 0 {
		return timeout
	}
	return 0
}

type visionSideChannelOutcome uint8

const (
	visionSideChannelSuccess visionSideChannelOutcome = iota
	visionSideChannelOwnedTimeout
	visionSideChannelParentCanceled
	visionSideChannelProviderFailure
	visionSideChannelUndeliverableDocument
	visionSideChannelUnsupportedImage
)

type visionSideChannelResult struct {
	description string
	elapsed     time.Duration
	usage       llm.Usage
	outcome     visionSideChannelOutcome
	// failureCause is structured provider metadata (provider, status, code),
	// never the provider's response text: it is safe to send to the session's
	// own provider in steering. Empty for an untyped error.
	failureCause string
}

// describeImage makes a side-channel API call with no tools to describe an image
// using the model's native vision. Returns the text description, or "" on error.
func (s *Session) describeImage(ctx context.Context, r tool.ExecResult) string {
	return s.describeImageCall(ctx, r).description
}

// visionSideChannelStats is the machine-readable accounting contract carried
// in successful image-description steering. Token fields are present only when
// the provider reported usage; usage_available distinguishes an unavailable
// report from a real report whose counters happen to be zero.
type visionSideChannelStats struct {
	ElapsedMS                int64 `json:"elapsed_ms"`
	UsageAvailable           bool  `json:"usage_available"`
	InputTokens              *int  `json:"input_tokens,omitempty"`
	OutputTokens             *int  `json:"output_tokens,omitempty"`
	ReasoningTokens          *int  `json:"reasoning_tokens,omitempty"`
	ReasoningTokensEstimated *int  `json:"reasoning_tokens_estimated,omitempty"`
	CacheReadTokens          *int  `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens         *int  `json:"cache_write_tokens,omitempty"`
	CacheWrite1hTokens       *int  `json:"cache_write_1h_tokens,omitempty"`
}

const (
	visionSideChannelStatsOpen  = "<evener:vision_side_channel_stats>"
	visionSideChannelStatsClose = "</evener:vision_side_channel_stats>"
	// visionStructuralClaims is the shared non-text hazard clause (#486): the
	// vision caveats must cover exact structural claims — piece placement, axis
	// values, wire connections — not rendered text alone.
	visionStructuralClaims = "structural claims (such as piece placement, axis values, or connections)"
	visionRequestContract  = "Observe the image faithfully and answer the caller's request. Vision is non-authoritative for exact text, bytes, or " + visionStructuralClaims + "; use OCR or inspect the source when exactness matters."
	visionConsumerReminder = "Vision output is model-generated and is not byte-exact OCR. It may omit, misread, or silently normalize rendered text, and may misread exact " + visionStructuralClaims + ", even when asked to transcribe them. Do not treat it as authoritative for exact-match, byte-exact transcription, or exact " + visionStructuralClaims + "; use a real OCR tool or inspect the source instead."
)

func visionUnavailableSteering(path string) string {
	if path == "" {
		return "Vision is unavailable. Use OCR or inspect the source data, or continue without vision."
	}
	return fmt.Sprintf("Vision is unavailable for %s. Use OCR or inspect the source data, or continue without vision.", strconv.Quote(path))
}

func visionFailureSteering(path string, result visionSideChannelResult) string {
	if result.outcome != visionSideChannelProviderFailure {
		return visionUnavailableSteering(path)
	}
	subject := "Vision is unavailable"
	if path != "" {
		subject += " for " + strconv.Quote(path)
	}
	cause := ""
	if result.failureCause != "" {
		cause = " (" + result.failureCause + ")"
	}
	return subject + " because the vision provider failed" + cause + ". Use OCR or inspect the source data, or continue without vision."
}

// visionFailureCause renders the diagnosable cause of a vision side-channel
// failure from a typed llm.Error's structured fields only — provider, status
// and error code. The provider's response text is deliberately excluded: a
// rejection can echo request or credential material, and this string rides
// steering into the session's own provider. An untyped error yields "", so
// arbitrary transport details stay suppressed too.
func visionFailureCause(err error) string {
	var le llm.Error
	if !errors.As(err, &le) {
		return ""
	}
	parts := make([]string, 0, 3)
	if provider := strings.TrimSpace(le.Provider()); provider != "" {
		parts = append(parts, provider)
	}
	if status := le.StatusCode(); status > 0 {
		parts = append(parts, "status "+strconv.Itoa(status))
	}
	if code := runetrim.OneLine(strings.TrimSpace(le.ErrorCode())); code != "" {
		parts = append(parts, "code "+runetrim.Cut(code, visionFailureCodeLimit))
	}
	return strings.Join(parts, ", ")
}

// visionFailureCodeLimit bounds the provider's error code in steering; a code
// is normally a short token, but it is provider-supplied text.
const visionFailureCodeLimit = 64

func formatVisionSideChannelStats(result visionSideChannelResult) string {
	stats := visionSideChannelStats{
		ElapsedMS:      result.elapsed.Milliseconds(),
		UsageAvailable: visionUsageAvailable(result.usage),
	}
	if stats.UsageAvailable {
		stats.InputTokens = new(result.usage.InputTokens)
		stats.OutputTokens = new(result.usage.OutputTokens)
		stats.ReasoningTokens = result.usage.ReasoningTokens
		stats.ReasoningTokensEstimated = result.usage.ReasoningTokensEstimated
		stats.CacheReadTokens = result.usage.CacheReadTokens
		stats.CacheWriteTokens = result.usage.CacheWriteTokens
		stats.CacheWrite1hTokens = result.usage.CacheWrite1hTokens
	}
	payload, err := json.Marshal(stats)
	if err != nil {
		return ""
	}
	return visionSideChannelStatsOpen + string(payload) + visionSideChannelStatsClose
}

func visionUsageAvailable(usage llm.Usage) bool {
	return usage.InputTokens != 0 ||
		usage.OutputTokens != 0 ||
		usage.TotalTokens != 0 ||
		usage.ReasoningTokens != nil ||
		usage.ReasoningTokensEstimated != nil ||
		usage.CacheReadTokens != nil ||
		usage.CacheWriteTokens != nil ||
		usage.CacheWrite1hTokens != nil
}

func (s *Session) seesToolResultMediaLocked(profile *provider.Profile, mediaType string) bool {
	return vision.SeesToolResultMedia(profile, mediaType, s.isNativeImageUnsupportedLocked(profile))
}

func (s *Session) isNativeImageUnsupported(profile *provider.Profile) bool {
	if s == nil || profile == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isNativeImageUnsupportedForLocked(profile.ID(), profile.Model())
}

func (s *Session) isNativeImageUnsupportedLocked(profile *provider.Profile) bool {
	return profile != nil && s.isNativeImageUnsupportedForLocked(profile.ID(), profile.Model())
}

func (s *Session) isNativeImageUnsupportedForLocked(providerName, modelID string) bool {
	return s != nil && s.mediaReplay.IsNativeImageUnsupportedFor(providerName, modelID)
}

func (s *Session) latchNativeImageUnsupported(providerName, modelID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key, latched := s.mediaReplay.LatchNativeImageUnsupported(providerName, modelID)
	if latched && s.profile != nil && strings.TrimSpace(s.profile.ID()) == key.Provider && strings.TrimSpace(s.profile.Model()) == key.Model {
		s.rebuildToolDefsCache()
	}
}

// runVisionSideChannelForResult executes describeImageCallFor for one media-bearing
// tool result and queues the resulting description or unavailable steering.
// Shared between persistToolResults and native-image rejection recovery.
func (s *Session) runVisionSideChannelForResult(ctx context.Context, path string, r tool.ExecResult, forRecovery bool) error {
	vision := s.describeImageCallFor(ctx, r, forRecovery)
	if vision.outcome == visionSideChannelOwnedTimeout || vision.outcome == visionSideChannelProviderFailure ||
		vision.outcome == visionSideChannelUndeliverableDocument || vision.outcome == visionSideChannelUnsupportedImage {
		s.mu.Lock()
		s.mediaReplay.MarkToolResultImageDescribed(r.CallID)
		s.mu.Unlock()
		owner := admission.NewTurnOwner()
		if abortErr := s.withResponseSideEffects(ctx, func() {
			s.trySteerTurnOwnedMessage(steeringMessage{Text: visionFailureSteering(path, vision), Kind: events.SteeringKindImageDescription}, owner)
		}); abortErr != nil {
			return abortErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	} else if vision.outcome == visionSideChannelParentCanceled {
		return ctx.Err()
	} else if vision.description != "" {
		s.mu.Lock()
		s.mediaReplay.MarkToolResultImageDescribed(r.CallID)
		s.mu.Unlock()
		// Include the file path so the agent can correlate descriptions to
		// specific files when multiple images/documents are read in one round.
		label := "Image description (from vision)"
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.ImageMediaType)), "application/pdf") {
			label = "Document description (from content analysis)"
		}
		if path != "" {
			label += " for " + path
		}
		// The path and the vision model's transcription of outside content are
		// the only text here the harness did not write, so they are escaped as
		// model prose; the stats and the closing reminder are the harness's own
		// framing, which the steer's replay escape keeps.
		described := sysmsg.EscapeModelAuthoredFrames(label + ": " + vision.description)
		var steerErr error
		if abortErr := s.withResponseSideEffects(ctx, func() {
			steerErr = s.steerKind(described+"\n"+formatVisionSideChannelStats(vision)+"\n"+sysmsg.Reminder(visionConsumerReminder),
				events.SteeringKindImageDescription)
		}); abortErr != nil {
			return abortErr
		}
		if steerErr != nil {
			return steerErr
		}
	}
	return nil
}

func (s *Session) describeImageCall(ctx context.Context, r tool.ExecResult) visionSideChannelResult {
	return s.describeImageCallFor(ctx, r, false)
}

func (s *Session) describeImageCallFor(ctx context.Context, r tool.ExecResult, forRecovery bool) visionSideChannelResult {
	if len(r.ImageData) == 0 {
		return visionSideChannelResult{outcome: visionSideChannelSuccess}
	}
	// Skip for explorer agents — they're just inventorying files, not analyzing images.
	if s.cfg.AgentName == "explorer" {
		return visionSideChannelResult{outcome: visionSideChannelSuccess}
	}

	// A concurrent SetModel must not split the route from its rejection state.
	s.mu.Lock()
	profile := s.profile
	visionSetting := s.cfg.VisionModel
	snapshot := vision.Snapshot{
		Profile:                 profile,
		ForRecovery:             forRecovery,
		SessionImageUnsupported: s.isNativeImageUnsupportedLocked(profile),
		Route:                   vision.Resolve(profile, visionSetting),
	}
	snapshot.RouteImageUnsupported = s.isNativeImageUnsupportedForLocked(snapshot.Route.Provider, snapshot.Route.Model)
	s.mu.Unlock()

	route, mediaPart, action := snapshot.Prepare(s.client, r.ImageMediaType, r.ImageData)
	switch action {
	case vision.Skip:
		return visionSideChannelResult{outcome: visionSideChannelSuccess}
	case vision.UnsupportedImage:
		return visionSideChannelResult{outcome: visionSideChannelUnsupportedImage}
	case vision.UndeliverableDocument:
		return visionSideChannelResult{outcome: visionSideChannelUndeliverableDocument}
	}

	// Use the caller's vision_prompt as the vision prompt. The calling LLM
	// knows what it needs — we just ask the vision model to answer that question
	// under one unconditional observation contract.
	prompt := visionPrompt(r.ImagePrompt)

	visionTimeout := s.visionSideChannelDuration()
	var visionCtx context.Context
	var cancel context.CancelFunc
	if visionTimeout > 0 {
		visionCtx, cancel = context.WithTimeoutCause(ctx, visionTimeout, errVisionSideChannelTimeout)
	} else {
		visionCtx, cancel = context.WithCancel(ctx)
	}
	idleTimeout, _ := ParseProviderIdleTimeout(s.cfg.ProviderIdleTimeout)
	defer cancel()
	req := llm.Request{
		Model:    profile.Model(),
		Provider: profile.ID(),
		Messages: []llm.Message{
			{
				Role: llm.RoleUser,
				Content: []llm.ContentPart{
					{Kind: llm.ContentText, Text: prompt},
					mediaPart,
				},
			},
		},
		// No tools — force text-only response.
		AdapterTimeout: &llm.AdapterTimeout{
			Connect:    10 * time.Second,
			Request:    visionTimeout,
			StreamRead: idleTimeout,
		},
	}
	req.ReasoningEffort = route.Effort(profile, s.client)
	s.applyModelRequestMetadata(&req)

	start := s.sclock().Now()
	completion, err := s.auxLLM.Complete(visionCtx, profile, singlecall.CompleteRequest{
		Request: req,
		Route:   route.Ref(),
	})
	if effort, retry := snapshot.RetrySession(visionCtx, mediaPart, err, completion.RanSessionModel); retry {
		req.ReasoningEffort = effort
		completion, err = s.auxLLM.Complete(visionCtx, profile, singlecall.CompleteRequest{
			Request: req,
			Route:   singlecall.RouteSession,
		})
	}
	resp := completion.Response
	elapsed := s.sclock().Now().Sub(start)
	elapsed = max(elapsed, 0)
	if err != nil {
		outcome := visionSideChannelProviderFailure
		cause := context.Cause(visionCtx)
		if errors.Is(cause, errVisionSideChannelTimeout) {
			outcome = visionSideChannelOwnedTimeout
		} else if ctx.Err() != nil {
			// Parent cancellation owns races with the side-channel deadline. This
			// prevents a stale unavailable steering message after a canceled turn.
			outcome = visionSideChannelParentCanceled
		} else if errors.Is(visionCtx.Err(), context.DeadlineExceeded) {
			outcome = visionSideChannelOwnedTimeout
		}
		if outcome != visionSideChannelParentCanceled {
			// Provider response text can echo request or credential material, so the
			// warning stays label-only and classifies the error through the shared
			// bare form (the same rule model-call warnings follow); only structured
			// provider metadata reaches steering.
			providerCause := ""
			if outcome == visionSideChannelProviderFailure {
				providerCause = visionFailureCause(err)
			}
			s.emit(delivery.BareWarningDataFromError("vision side-channel unavailable", err))
			return visionSideChannelResult{elapsed: elapsed, outcome: outcome, failureCause: providerCause}
		}
		return visionSideChannelResult{elapsed: elapsed, outcome: outcome}
	}

	return visionSideChannelResult{
		description: strings.TrimSpace(resp.Message.Text()),
		elapsed:     elapsed,
		usage:       resp.Usage,
		outcome:     visionSideChannelSuccess,
	}
}

func visionPrompt(intent string) string {
	intent = strings.TrimSpace(intent)
	if intent == "" {
		intent = "Describe what you see in this image in thorough detail."
	}
	return intent + "\n\n" + visionRequestContract
}
