// Package singlecall executes clean, zero-tool, routed single-shot LLM
// completions with optional closed-compiler JSON Schema validation.
package singlecall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"primeradiant.com/evener/agent/internal/cheapmodel"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

const (
	// MaxOutputTokensCap bounds every singlecall request's max_tokens.
	MaxOutputTokensCap = 16_384
	// RouteSession selects the active session model (or configured DefaultModel).
	RouteSession = "session"
	// RouteFast selects the active profile's cheap model with refusal fallback.
	RouteFast = "fast"

	schemaResourceURI = "urn:evener:singlecall:schema"
)

var (
	// ErrClientUnavailable reports a Caller with no configured LLM client.
	ErrClientUnavailable = errors.New("singlecall: llm client unavailable")
	// ErrProfileUnavailable reports a Caller with no active provider profile.
	ErrProfileUnavailable = errors.New("singlecall: active provider profile unavailable")
	// ErrEmptyPrompt reports a Request with an empty prompt.
	ErrEmptyPrompt = errors.New("singlecall: prompt is required")
	// ErrInvalidRoute reports a malformed or unresolvable model route.
	ErrInvalidRoute = errors.New("singlecall: invalid model route")
	// ErrOutputTruncated reports a text-only completion cut off at the
	// route's output token limit.
	ErrOutputTruncated = errors.New("singlecall: output truncated at token limit")
)

// SchemaValidationError reports a schema compilation, JSON parsing, or schema
// validation failure.
type SchemaValidationError struct {
	Stage string // "compile", "parse", or "validate"
	Err   error
}

func (e *SchemaValidationError) Error() string {
	if e == nil {
		return ""
	}
	if e.Stage == "" {
		return fmt.Sprintf("singlecall schema error: %v", e.Err)
	}
	return fmt.Sprintf("singlecall schema %s error: %v", e.Stage, e.Err)
}

func (e *SchemaValidationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Request describes one zero-tool, single-shot completion.
type Request struct {
	Prompt                  string
	System                  string
	Model                   string
	ReasoningEffort         string
	DefaultLowEffort        bool
	Schema                  map[string]any
	MaxTokens               int
	MaxSchemaRepairs        int
	AutoFastForSimpleSchema bool
	QueryID                 string
	CellID                  string
	ParentCallID            string
}

// Result holds the outcome, parsed data, route provenance, attempt-group ID,
// token usage, and timing of one single-shot completion.
type Result struct {
	Text           string
	Data           any
	RequestedRoute string
	ActualRoute    string
	AttemptGroupID string
	Usage          llm.Usage
	DurationMS     int64
	Err            error
}

// RouteResolver resolves an explicit model reference ("provider/model" or bare
// "model") relative to the active session profile.
type RouteResolver func(ctx context.Context, base *provider.Profile, ref string) (*provider.Profile, error)

// AttemptReserver optionally reserves token/query budget against an assembled
// single-shot request right before dispatch. fallbackProvider and
// fallbackModel name the route a fast-tier refusal can fall back to, or are
// empty when the attempt has no fallback. When explicitMaxTokens is false, the
// reserver may tighten req.MaxTokens to fit inside remaining budget. isRepair
// is true on the 1-shot schema-repair follow-up so callers can charge tokens
// without burning a second logical query slot.
type AttemptReserver func(req *llm.Request, fallbackProvider, fallbackModel string, explicitMaxTokens bool, isRepair bool) (reconcile func(llm.Usage), err error)

// Config configures a singlecall Caller.
type Config struct {
	Client         *llm.Client
	Profile        func() *provider.Profile
	Cheap          *cheapmodel.Caller
	DefaultModel   string
	ResolveRoute   RouteResolver
	ReserveAttempt AttemptReserver
	AdapterTimeout func() *llm.AdapterTimeout
	ApplyMetadata  func(req *llm.Request)
	Now            func() time.Time
}

// Caller executes clean, zero-tool, routed single-shot completions.
type Caller struct {
	defaultModel   string
	client         *llm.Client
	profileFn      func() *provider.Profile
	cheap          *cheapmodel.Caller
	resolveRoute   RouteResolver
	reserveAttempt AttemptReserver
	adapterTimeout func() *llm.AdapterTimeout
	applyMetadata  func(*llm.Request)
	now            func() time.Time
}

// New returns a configured singlecall Caller.
func New(cfg Config) *Caller {
	cheap := cfg.Cheap
	if cheap == nil && cfg.Client != nil {
		cheap = cheapmodel.New(cfg.Client)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Caller{
		defaultModel:   cfg.DefaultModel,
		client:         cfg.Client,
		profileFn:      cfg.Profile,
		cheap:          cheap,
		resolveRoute:   cfg.ResolveRoute,
		reserveAttempt: cfg.ReserveAttempt,
		adapterTimeout: cfg.AdapterTimeout,
		applyMetadata:  cfg.ApplyMetadata,
		now:            nowFn,
	}
}

// StatusForError maps a single-shot completion error to its canonical
// telemetry/evidence status string ("ok", "canceled", "schema_error", "error").
func StatusForError(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		if _, ok := errors.AsType[*SchemaValidationError](err); ok {
			return "schema_error"
		}
		return "error"
	}
}

type resolvedRoute struct {
	provider                          string
	model                             string
	fast                              bool
	maxOutputTokens                   int
	supportsReasoning                 bool
	effortLevels                      []string
	structuredFallbackNeedsObjectRoot bool
}

// Query executes one zero-tool, history-free single-shot completion.
func (c *Caller) Query(ctx context.Context, req Request) Result {
	if c == nil || c.client == nil {
		return Result{Err: ErrClientUnavailable}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var base *provider.Profile
	if c.profileFn != nil {
		base = c.profileFn()
	}
	if base == nil {
		return Result{Err: ErrProfileUnavailable}
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return Result{Err: ErrEmptyPrompt}
	}

	normalizedEffort := llm.NormalizeReasoningEffort(req.ReasoningEffort)
	if normalizedEffort != "" {
		if err := llm.ValidateReasoningEffort(normalizedEffort); err != nil {
			return Result{Err: err}
		}
	}

	compiledSchema, wireSchema, err := compileSchema(req.Schema)
	if err != nil {
		return Result{Err: err}
	}

	rawModel := strings.TrimSpace(req.Model)
	effectiveModel := rawModel
	if effectiveModel == "" || strings.EqualFold(effectiveModel, RouteSession) {
		effectiveModel = strings.TrimSpace(c.defaultModel)
	}
	if effectiveModel == "" && rawModel == "" && req.AutoFastForSimpleSchema && IsSimpleOutputSchema(req.Schema) {
		effectiveModel = RouteFast
	}
	target, err := c.resolveTarget(ctx, base, effectiveModel)
	if err != nil {
		return Result{RequestedRoute: effectiveModel, Err: err}
	}
	requestedRoute := target.provider + "/" + target.model
	llmReq := c.buildAllowlistRequest(req, target, normalizedEffort, wireSchema)

	start := c.now()
	explicitMaxTokens := req.MaxTokens > 0
	fallbackProvider, fallbackModel := "", ""
	if target.fast && (target.provider != base.ID() || target.model != base.Model()) {
		fallbackProvider, fallbackModel = base.ID(), base.Model()
	}
	var reconcileAttempt func(llm.Usage)
	if c.reserveAttempt != nil {
		var rErr error
		reconcileAttempt, rErr = c.reserveAttempt(&llmReq, fallbackProvider, fallbackModel, explicitMaxTokens, false)
		if rErr != nil {
			return Result{RequestedRoute: requestedRoute, Err: rErr}
		}
	}
	// One logical group spans the query and its optional schema repair, so the
	// canonical attempt log links both dispatches to the combined usage.
	groupID := identifier.MustNewAgentCallID()
	group := llm.NewAPIAttemptGroup(groupID)
	callCtx := llm.WithAPIAttemptGroup(ctx, group)
	var lastAPIErr error
	defer func() { group.SettleResult(callCtx, lastAPIErr) }()

	resp, actualRoute, callErr := c.executeAttempt(callCtx, base, target, requestedRoute, llmReq)
	lastAPIErr = callErr
	if reconcileAttempt != nil {
		reconcileAttempt(resp.Usage)
	}

	res := Result{
		RequestedRoute: requestedRoute,
		ActualRoute:    actualRoute,
		AttemptGroupID: groupID,
		Usage:          resp.Usage,
		DurationMS:     max(c.now().Sub(start).Milliseconds(), 0),
	}
	if callErr != nil {
		res.Err = callErr
		return res
	}
	res.Text = resp.Text()
	if compiledSchema == nil && resp.Finish.Reason == llm.FinishReasonLength {
		res.Err = ErrOutputTruncated
		return res
	}
	if compiledSchema != nil {
		data, valErr := validateResponseJSON(res.Text, compiledSchema, wireSchema)
		if valErr != nil && req.MaxSchemaRepairs > 0 && ctx.Err() == nil {
			repairReq := llmReq
			repairMsgs := make([]llm.Message, 0, len(llmReq.Messages)+2)
			repairMsgs = append(repairMsgs, llmReq.Messages...)
			repairMsgs = append(repairMsgs,
				llm.Assistant(clipRepairReply(res.Text)),
				llm.User(fmt.Sprintf("Your previous reply failed JSON Schema validation (%s). Reply with ONLY valid JSON matching the schema.", valErr.Error())),
			)
			repairReq.Messages = repairMsgs

			var reconcileRepair func(llm.Usage)
			if c.reserveAttempt != nil {
				var rErr error
				reconcileRepair, rErr = c.reserveAttempt(&repairReq, fallbackProvider, fallbackModel, explicitMaxTokens, true)
				if rErr != nil {
					res.Err = rErr
					return res
				}
			}
			repairResp, repairRoute, repairErr := c.executeAttempt(callCtx, base, target, requestedRoute, repairReq)
			if reconcileRepair != nil {
				reconcileRepair(repairResp.Usage)
			}
			lastAPIErr = repairErr
			res.Usage = res.Usage.Add(repairResp.Usage)
			res.DurationMS = max(c.now().Sub(start).Milliseconds(), 0)
			if repairRoute != "" {
				res.ActualRoute = repairRoute
			}
			if repairErr != nil {
				res.Err = repairErr
				return res
			}
			res.Text = repairResp.Text()
			data, valErr = validateResponseJSON(res.Text, compiledSchema, wireSchema)
		}
		if valErr != nil {
			res.Err = valErr
			return res
		}
		res.Data = data
	}
	return res
}

func (c *Caller) executeAttempt(ctx context.Context, base *provider.Profile, target resolvedRoute, requestedRoute string, llmReq llm.Request) (llm.Response, string, error) {
	var (
		resp        llm.Response
		actualRoute = requestedRoute
		callErr     error
	)
	if target.fast {
		var ranSession bool
		resp, ranSession, callErr = c.cheap.CompleteRouted(ctx, base, target.provider, target.model, llmReq)
		if ranSession {
			actualRoute = base.ID() + "/" + base.Model()
		}
	} else {
		resp, callErr = c.client.Complete(ctx, llmReq)
	}
	return resp, actualRoute, callErr
}

func compileSchema(schema map[string]any) (*jsonschema.Schema, map[string]any, error) {
	if schema == nil {
		return nil, nil, nil
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, nil, &SchemaValidationError{Stage: "compile", Err: err}
	}
	compiled, err := llm.CompileUntrustedJSONSchema(schemaResourceURI, raw)
	if err != nil {
		return nil, nil, &SchemaValidationError{Stage: "compile", Err: err}
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, nil, &SchemaValidationError{Stage: "compile", Err: err}
	}
	return compiled, wire, nil
}

func validateResponseJSON(text string, compiled *jsonschema.Schema, wireSchema map[string]any) (any, error) {
	var parsed any
	if err := json.Unmarshal([]byte(stripSingleJSONFence(text)), &parsed); err != nil {
		return nil, &SchemaValidationError{Stage: "parse", Err: err}
	}
	if err := compiled.Validate(parsed); err != nil {
		if coerced, changed := coerceLosslessToSchema(parsed, wireSchema); changed {
			if err2 := compiled.Validate(coerced); err2 == nil {
				return coerced, nil
			}
		}
		return nil, &SchemaValidationError{Stage: "validate", Err: err}
	}
	return parsed, nil
}

func (c *Caller) resolveTarget(ctx context.Context, base *provider.Profile, effective string) (resolvedRoute, error) {
	if effective == "" || strings.EqualFold(effective, RouteSession) {
		r := routeFromProfile(base)
		r.structuredFallbackNeedsObjectRoot = c.routeRequiresObjectForJSONSchema(r.provider, r.model)
		return r, nil
	}
	if strings.EqualFold(effective, RouteFast) {
		cheapProvider, cheapModel := base.CheapModelRef()
		r := c.routeCapabilities(base, cheapProvider, cheapModel)
		r.fast = true
		if c.routeRequiresObjectForJSONSchema(base.ID(), base.Model()) {
			r.structuredFallbackNeedsObjectRoot = true
		}
		return r, nil
	}
	if prov, model, ok := strings.Cut(effective, "/"); ok && (strings.TrimSpace(prov) == "" || strings.TrimSpace(model) == "") {
		return resolvedRoute{}, fmt.Errorf("%w: %q", ErrInvalidRoute, effective)
	}
	var (
		resolved *provider.Profile
		err      error
	)
	if c.resolveRoute != nil {
		resolved, err = c.resolveRoute(ctx, base, effective)
	} else {
		return resolvedRoute{}, fmt.Errorf("%w: %q", ErrInvalidRoute, effective)
	}
	if err != nil {
		return resolvedRoute{}, err
	}
	if resolved == nil {
		return resolvedRoute{}, fmt.Errorf("%w: %q", ErrInvalidRoute, effective)
	}
	r := routeFromProfile(resolved)
	r.structuredFallbackNeedsObjectRoot = c.routeRequiresObjectForJSONSchema(r.provider, r.model)
	return r, nil
}

func routeFromProfile(p *provider.Profile) resolvedRoute {
	return resolvedRoute{
		provider:          p.ID(),
		model:             p.Model(),
		maxOutputTokens:   p.MaxOutputTokens(),
		supportsReasoning: p.SupportsReasoning(),
		effortLevels:      p.ReasoningEffortLevels(),
	}
}

func (c *Caller) routeCapabilities(base *provider.Profile, providerName, modelID string) resolvedRoute {
	if providerName == base.ID() && modelID == base.Model() {
		r := routeFromProfile(base)
		r.structuredFallbackNeedsObjectRoot = c.routeRequiresObjectForJSONSchema(providerName, modelID)
		return r
	}
	r := resolvedRoute{provider: providerName, model: modelID}
	if res, err := c.client.Resolve(providerName + "/" + modelID); err == nil {
		if res.Caps.MaxOutputTokens != nil {
			r.maxOutputTokens = *res.Caps.MaxOutputTokens
		}
		r.supportsReasoning = res.Caps.ReasoningEnabled()
		r.effortLevels = res.Caps.EffortValues
		r.structuredFallbackNeedsObjectRoot = requiresObjectForStructuredFallback(res)
	}
	return r
}

// routeRequiresObjectForJSONSchema reports whether the route's Chat Completions
// or Responses adapter downgrades json_schema to json_object and therefore
// rejects roots that cannot be a JSON object before dispatch.
func (c *Caller) routeRequiresObjectForJSONSchema(providerName, modelID string) bool {
	if c == nil || c.client == nil || providerName == "" || modelID == "" {
		return false
	}
	res, err := c.client.Resolve(providerName + "/" + modelID)
	if err != nil {
		return false
	}
	return requiresObjectForStructuredFallback(res)
}

func requiresObjectForStructuredFallback(res registry.Resolved) bool {
	return (res.Protocol == registry.ProtocolOpenAIChat || res.Protocol == registry.ProtocolOpenAIResponses) &&
		res.Caps.StructuredOutput != nil && !*res.Caps.StructuredOutput
}

func (c *Caller) buildAllowlistRequest(req Request, target resolvedRoute, normalizedEffort string, wireSchema map[string]any) llm.Request {
	messages := make([]llm.Message, 0, 2)
	if strings.TrimSpace(req.System) != "" {
		messages = append(messages, llm.System(req.System))
	}
	messages = append(messages, llm.User(req.Prompt))

	maxTokens := MaxOutputTokensCap
	if req.MaxTokens > 0 && req.MaxTokens < maxTokens {
		maxTokens = req.MaxTokens
	}
	if target.maxOutputTokens > 0 && target.maxOutputTokens < maxTokens {
		maxTokens = target.maxOutputTokens
	}
	llmReq := llm.Request{
		Provider:       target.provider,
		Model:          target.model,
		Messages:       messages,
		MaxTokens:      &maxTokens,
		RequireNoTools: true,
	}
	if wireSchema != nil {
		if target.structuredFallbackNeedsObjectRoot && !llm.SchemaAllowsObjectRoot(wireSchema) {
			llmReq.Messages = appendSchemaInstruction(llmReq.Messages, wireSchema)
		} else {
			llmReq.ResponseFormat = &llm.ResponseFormat{
				Type:            "json_schema",
				JSONSchema:      wireSchema,
				NegotiateStrict: true,
			}
		}
	}
	if normalizedEffort != "" && target.supportsReasoning {
		clamped := llm.ClampReasoningEffort(normalizedEffort, target.effortLevels)
		llmReq.ReasoningEffort = &clamped
	} else if req.DefaultLowEffort && target.supportsReasoning {
		if chosen := pickLowEffortWithoutUpscaling(target.effortLevels); chosen != "" {
			llmReq.ReasoningEffort = &chosen
		}
	}
	if c.adapterTimeout != nil {
		llmReq.AdapterTimeout = c.adapterTimeout()
	}
	if c.applyMetadata != nil {
		c.applyMetadata(&llmReq)
	}
	llmReq.Tools, llmReq.ToolChoice, llmReq.WebSearch, llmReq.RequireNoTools = nil, nil, false, true
	llmReq.PreviousResponseID, llmReq.ConversationID = "", ""
	return llmReq
}

const schemaInstructionPrefix = "Output only a valid JSON value matching this JSON Schema. Do not include any extra text.\n\nJSON Schema:\n"

// appendSchemaInstruction carries a non-object JSON Schema to a route whose
// structured-output fallback can only request a JSON object. The schema rides
// the system prompt instead of response_format, and local validation still
// enforces it on the reply.
func appendSchemaInstruction(messages []llm.Message, schema map[string]any) []llm.Message {
	raw, err := json.Marshal(schema)
	if err != nil {
		return messages
	}
	instruction := schemaInstructionPrefix + string(raw)
	for i := range messages {
		if messages[i].Role == llm.RoleSystem {
			messages[i] = llm.System(messages[i].Text() + "\n\n" + instruction)
			return messages
		}
	}
	return append([]llm.Message{llm.System(instruction)}, messages...)
}

// pickLowEffortWithoutUpscaling returns "low" or "minimal" when the target
// route explicitly supports that level (or lists no ladder, e.g. budget-only
// reasoning routes), and "" otherwise so callers never round effort upward.
func pickLowEffortWithoutUpscaling(supported []string) string {
	if len(supported) == 0 {
		return "low"
	}
	hasMinimal := false
	for _, lvl := range supported {
		switch strings.ToLower(strings.TrimSpace(lvl)) {
		case "low":
			return "low"
		case "minimal":
			hasMinimal = true
		}
	}
	if hasMinimal {
		return "minimal"
	}
	return ""
}

// stripSingleJSONFence removes at most one wrapping ``` or ```json fence.
func stripSingleJSONFence(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	header, rest, ok := strings.Cut(s[3:], "\n")
	if !ok {
		return s
	}
	if info := strings.TrimSpace(header); info != "" && !strings.EqualFold(info, "json") {
		return s
	}
	var body, tail string
	if before, after, hasNL := strings.CutLast(rest, "\n"); hasNL {
		body, tail = before, strings.TrimSpace(after)
	} else {
		tail = strings.TrimSpace(rest)
	}
	if tail != "```" {
		return s
	}
	return strings.TrimSpace(body)
}
