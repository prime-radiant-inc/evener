package vision

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

var errSideChannelTimeout = errors.New("vision side-channel deadline")

// SideChannelOutcome classifies the result of one side-channel description call.
type SideChannelOutcome uint8

const (
	SideChannelSuccess SideChannelOutcome = iota
	SideChannelOwnedTimeout
	SideChannelParentCanceled
	SideChannelProviderFailure
	SideChannelUndeliverableDocument
	SideChannelUnsupportedImage
)

// SideChannelResult captures the output, timing, usage, and structured failure
// cause of one side-channel description call.
type SideChannelResult struct {
	Description string
	Elapsed     time.Duration
	Usage       llm.Usage
	Outcome     SideChannelOutcome
	// FailureCause is structured provider metadata (provider, status, code),
	// never the provider's response text: it is safe to send to the session's
	// own provider in steering. Empty for an untyped error.
	FailureCause string
}

// SideChannelStats is the machine-readable accounting contract carried in
// successful image-description steering. Token fields are present only when
// the provider reported usage; usage_available distinguishes an unavailable
// report from a real report whose counters happen to be zero.
type SideChannelStats struct {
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
	StatsOpen  = "<evener:vision_side_channel_stats>"
	StatsClose = "</evener:vision_side_channel_stats>"
	// StructuralClaims is the shared non-text hazard clause (#486): the vision
	// caveats must cover exact structural claims — piece placement, axis
	// values, wire connections — not rendered text alone.
	StructuralClaims = "structural claims (such as piece placement, axis values, or connections)"
	RequestContract  = "Observe the image faithfully and answer the caller's request. Vision is non-authoritative for exact text, bytes, or " + StructuralClaims + "; use OCR or inspect the source when exactness matters."
	ConsumerReminder = "Vision output is model-generated and is not byte-exact OCR. It may omit, misread, or silently normalize rendered text, and may misread exact " + StructuralClaims + ", even when asked to transcribe them. Do not treat it as authoritative for exact-match, byte-exact transcription, or exact " + StructuralClaims + "; use a real OCR tool or inspect the source instead."
	// FailureCodeLimit bounds the provider's error code in steering; a code is
	// normally a short token, but it is provider-supplied text.
	FailureCodeLimit = 64
)

// CallDeps supplies the runtime collaborators required to execute a single
// side-channel description call without coupling vision to Session.
type CallDeps struct {
	Client        *llm.Client
	Complete      func(context.Context, *provider.Profile, singlecall.CompleteRequest) (singlecall.Completion, error)
	Now           func() time.Time
	Timeout       time.Duration
	IdleTimeout   time.Duration
	ApplyMetadata func(*llm.Request)
}

// MediaInput carries the tool-result media payload and optional caller intent.
type MediaInput struct {
	Data      []byte
	MediaType string
	Prompt    string
}

// UnavailableSteering renders the generic steering message when vision is unavailable.
func UnavailableSteering(path string) string {
	return formatUnavailable(path, "")
}

// FailureSteering renders steering for a non-success outcome, appending only
// structured provider metadata on provider failures.
func FailureSteering(path string, result SideChannelResult) string {
	reason := ""
	if result.Outcome == SideChannelProviderFailure {
		reason = " because the vision provider failed"
		if result.FailureCause != "" {
			reason += " (" + result.FailureCause + ")"
		}
	}
	return formatUnavailable(path, reason)
}

func formatUnavailable(path, reason string) string {
	subject := "Vision is unavailable"
	if path != "" {
		subject += " for " + strconv.Quote(path)
	}
	return subject + reason + ". Use OCR or inspect the source data, or continue without vision."
}

// FailureCause renders the diagnosable cause of a vision side-channel failure
// from a typed llm.Error's structured fields only — provider, status and error
// code. The provider's response text is deliberately excluded: a rejection can
// echo request or credential material, and this string rides steering into the
// session's own provider. An untyped error yields "", so arbitrary transport
// details stay suppressed too.
func FailureCause(err error) string {
	var le llm.Error
	if !errors.As(err, &le) {
		return ""
	}
	parts := make([]string, 0, 3)
	if prov := strings.TrimSpace(le.Provider()); prov != "" {
		parts = append(parts, prov)
	}
	if status := le.StatusCode(); status > 0 {
		parts = append(parts, "status "+strconv.Itoa(status))
	}
	if code := runetrim.OneLine(strings.TrimSpace(le.ErrorCode())); code != "" {
		parts = append(parts, "code "+runetrim.Cut(code, FailureCodeLimit))
	}
	return strings.Join(parts, ", ")
}

// FormatSideChannelStats encodes elapsed time and reported token usage in the
// machine-readable vision stats frame.
func FormatSideChannelStats(result SideChannelResult) string {
	stats := SideChannelStats{
		ElapsedMS:      result.Elapsed.Milliseconds(),
		UsageAvailable: usageAvailable(result.Usage),
	}
	if stats.UsageAvailable {
		stats.InputTokens = new(result.Usage.InputTokens)
		stats.OutputTokens = new(result.Usage.OutputTokens)
		stats.ReasoningTokens = result.Usage.ReasoningTokens
		stats.ReasoningTokensEstimated = result.Usage.ReasoningTokensEstimated
		stats.CacheReadTokens = result.Usage.CacheReadTokens
		stats.CacheWriteTokens = result.Usage.CacheWriteTokens
		stats.CacheWrite1hTokens = result.Usage.CacheWrite1hTokens
	}
	payload, err := json.Marshal(stats)
	if err != nil {
		return ""
	}
	return StatsOpen + string(payload) + StatsClose
}

func usageAvailable(usage llm.Usage) bool {
	return usage.InputTokens != 0 ||
		usage.OutputTokens != 0 ||
		usage.TotalTokens != 0 ||
		usage.ReasoningTokens != nil ||
		usage.ReasoningTokensEstimated != nil ||
		usage.CacheReadTokens != nil ||
		usage.CacheWriteTokens != nil ||
		usage.CacheWrite1hTokens != nil
}

// Prompt builds the unconditional observation prompt around caller intent.
func Prompt(intent string) string {
	intent = strings.TrimSpace(intent)
	if intent == "" {
		intent = "Describe what you see in this image in thorough detail."
	}
	return intent + "\n\n" + RequestContract
}

// FormatDescriptionSteering frames a successful side-channel description with
// escaped model-authored text, accounting stats, and the consumer reminder.
func FormatDescriptionSteering(mediaType, path string, result SideChannelResult) string {
	// Include the file path so the agent can correlate descriptions to specific
	// files when multiple images/documents are read in one round.
	label := "Image description (from vision)"
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(mediaType)), "application/pdf") {
		label = "Document description (from content analysis)"
	}
	if path != "" {
		label += " for " + path
	}
	// The path and the vision model's transcription of outside content are the
	// only text here the harness did not write, so they are escaped as model
	// prose; the stats and the closing reminder are the harness's own framing,
	// which the steer's replay escape keeps.
	described := sysmsg.EscapeModelAuthoredFrames(label + ": " + result.Description)
	return described + "\n" + FormatSideChannelStats(result) + "\n" + sysmsg.Reminder(ConsumerReminder)
}

// Describe executes the side-channel model call (with at most one session-model
// retry) for input. It returns a non-nil warning error when the caller should
// emit a sanitized warning for a non-canceled failure.
func (s Snapshot) Describe(ctx context.Context, deps CallDeps, input MediaInput) (SideChannelResult, error) {
	route, mediaPart, action := s.Prepare(deps.Client, input.MediaType, input.Data)
	switch action {
	case Skip:
		return SideChannelResult{Outcome: SideChannelSuccess}, nil
	case UnsupportedImage:
		return SideChannelResult{Outcome: SideChannelUnsupportedImage}, nil
	case UndeliverableDocument:
		return SideChannelResult{Outcome: SideChannelUndeliverableDocument}, nil
	}

	var visionCtx context.Context
	var cancel context.CancelFunc
	if deps.Timeout > 0 {
		visionCtx, cancel = context.WithTimeoutCause(ctx, deps.Timeout, errSideChannelTimeout)
	} else {
		visionCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	req := llm.Request{
		Model:    s.Profile.Model(),
		Provider: s.Profile.ID(),
		Messages: []llm.Message{
			{
				Role: llm.RoleUser,
				Content: []llm.ContentPart{
					{Kind: llm.ContentText, Text: Prompt(input.Prompt)},
					mediaPart,
				},
			},
		},
		// No tools — force text-only response.
		AdapterTimeout: &llm.AdapterTimeout{
			Connect:    10 * time.Second,
			Request:    deps.Timeout,
			StreamRead: deps.IdleTimeout,
		},
	}
	req.ReasoningEffort = route.Effort(s.Profile, deps.Client)
	if deps.ApplyMetadata != nil {
		deps.ApplyMetadata(&req)
	}

	start := deps.Now()
	completion, err := deps.Complete(visionCtx, s.Profile, singlecall.CompleteRequest{
		Request: req,
		Route:   route.Ref(),
	})
	if effort, retry := s.RetrySession(visionCtx, mediaPart, err, completion.RanSessionModel); retry {
		req.ReasoningEffort = effort
		completion, err = deps.Complete(visionCtx, s.Profile, singlecall.CompleteRequest{
			Request: req,
			Route:   singlecall.RouteSession,
		})
	}
	elapsed := max(deps.Now().Sub(start), 0)
	if err != nil {
		outcome := SideChannelProviderFailure
		if errors.Is(context.Cause(visionCtx), errSideChannelTimeout) {
			outcome = SideChannelOwnedTimeout
		} else if ctx.Err() != nil {
			// Parent cancellation owns races with the side-channel deadline. This
			// prevents a stale unavailable steering message after a canceled turn.
			outcome = SideChannelParentCanceled
		} else if errors.Is(visionCtx.Err(), context.DeadlineExceeded) {
			outcome = SideChannelOwnedTimeout
		}
		if outcome != SideChannelParentCanceled {
			cause := ""
			if outcome == SideChannelProviderFailure {
				cause = FailureCause(err)
			}
			return SideChannelResult{Elapsed: elapsed, Outcome: outcome, FailureCause: cause}, err
		}
		return SideChannelResult{Elapsed: elapsed, Outcome: outcome}, nil
	}

	return SideChannelResult{
		Description: strings.TrimSpace(completion.Response.Message.Text()),
		Elapsed:     elapsed,
		Usage:       completion.Response.Usage,
		Outcome:     SideChannelSuccess,
	}, nil
}
