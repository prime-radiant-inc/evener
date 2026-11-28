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
	Prompt          string
	System          string
	Model           string
	ReasoningEffort string
	Schema          map[string]any
	MaxTokens       int
	QueryID         string
	CellID          string
	ParentCallID    string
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

// Config configures a singlecall Caller.
type Config struct {
	Client         *llm.Client
	Profile        func() *provider.Profile
	StaticProfile  *provider.Profile
	Cheap          *cheapmodel.Caller
	DefaultModel   string
	ResolveRoute   RouteResolver
	AdapterTimeout func() *llm.AdapterTimeout
	ApplyMetadata  func(req *llm.Request)
	Now            func() time.Time
}

// Caller executes clean, zero-tool, routed single-shot completions.
type Caller struct {
	// DefaultModel optionally overrides the active session profile when
	// Request.Model is "" or "session". Set via Config.DefaultModel before use.
	DefaultModel string

	client         *llm.Client
	profileFn      func() *provider.Profile
	cheap          *cheapmodel.Caller
	resolveRoute   RouteResolver
	adapterTimeout func() *llm.AdapterTimeout
	applyMetadata  func(*llm.Request)
	now            func() time.Time
}

// New returns a configured singlecall Caller.
func New(cfg Config) *Caller {
	profileFn := cfg.Profile
	if profileFn == nil && cfg.StaticProfile != nil {
		static := cfg.StaticProfile
		profileFn = func() *provider.Profile { return static }
	}
	cheap := cfg.Cheap
	if cheap == nil && cfg.Client != nil {
		cheap = cheapmodel.New(cfg.Client)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Caller{
		DefaultModel:   cfg.DefaultModel,
		client:         cfg.Client,
		profileFn:      profileFn,
		cheap:          cheap,
		resolveRoute:   cfg.ResolveRoute,
		adapterTimeout: cfg.AdapterTimeout,
		applyMetadata:  cfg.ApplyMetadata,
		now:            nowFn,
	}
}

type resolvedRoute struct {
	provider          string
	model             string
	fast              bool
	maxOutputTokens   int
	supportsReasoning bool
	effortLevels      []string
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

	effectiveModel := strings.TrimSpace(req.Model)
	if effectiveModel == "" || strings.EqualFold(effectiveModel, RouteSession) {
		effectiveModel = strings.TrimSpace(c.DefaultModel)
	}
	target, err := c.resolveTarget(ctx, base, effectiveModel)
	if err != nil {
		return Result{RequestedRoute: effectiveModel, Err: err}
	}
	requestedRoute := target.provider + "/" + target.model
	llmReq := c.buildAllowlistRequest(req, target, normalizedEffort, wireSchema)

	// Detach any inherited APIAttemptGroup so concurrent queries get distinct
	// attempt groups and never settle a parent turn's group.
	groupID := identifier.MustNewAgentCallID()
	group := llm.NewAPIAttemptGroup(groupID)
	callCtx := llm.WithAPIAttemptGroup(ctx, group)

	start := c.now()
	var (
		resp        llm.Response
		actualRoute = requestedRoute
		callErr     error
	)
	if target.fast {
		var ranSession bool
		resp, ranSession, callErr = c.cheap.CompleteRouted(callCtx, base, target.provider, target.model, llmReq)
		if ranSession {
			actualRoute = base.ID() + "/" + base.Model()
		}
	} else {
		resp, callErr = c.client.Complete(callCtx, llmReq)
	}
	group.SettleResult(callCtx, callErr)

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
	if compiledSchema != nil {
		data, err := validateResponseJSON(res.Text, compiledSchema)
		if err != nil {
			res.Err = err
			return res
		}
		res.Data = data
	}
	return res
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

func validateResponseJSON(text string, compiled *jsonschema.Schema) (any, error) {
	var parsed any
	if err := json.Unmarshal([]byte(stripSingleJSONFence(text)), &parsed); err != nil {
		return nil, &SchemaValidationError{Stage: "parse", Err: err}
	}
	if err := compiled.Validate(parsed); err != nil {
		return nil, &SchemaValidationError{Stage: "validate", Err: err}
	}
	return parsed, nil
}

func (c *Caller) resolveTarget(ctx context.Context, base *provider.Profile, effective string) (resolvedRoute, error) {
	if effective == "" || strings.EqualFold(effective, RouteSession) {
		return routeFromProfile(base), nil
	}
	if strings.EqualFold(effective, RouteFast) {
		cheapProvider, cheapModel := base.CheapModelRef()
		r := c.routeCapabilities(base, cheapProvider, cheapModel)
		r.fast = true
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
		resolved, err = c.defaultResolveRoute(base, effective)
	}
	if err != nil {
		return resolvedRoute{}, err
	}
	if resolved == nil {
		return resolvedRoute{}, fmt.Errorf("%w: %q", ErrInvalidRoute, effective)
	}
	return routeFromProfile(resolved), nil
}

func (c *Caller) defaultResolveRoute(base *provider.Profile, ref string) (*provider.Profile, error) {
	if base.CrossProviderRef(ref) {
		if res, err := c.client.Resolve(ref); err == nil {
			return provider.FromResolved(res, c.client.Registry()), nil
		}
		if prov, model, ok := strings.Cut(ref, "/"); ok && prov != "" && model != "" && c.client.ServesOverride(prov) {
			return provider.FromResolved(registry.Resolved{Instance: prov, ModelID: model, WireID: model}, c.client.Registry()), nil
		}
		return nil, fmt.Errorf("%w: %q", ErrInvalidRoute, ref)
	}
	resolved := base.WithModel(ref)
	if !c.client.CanServe(resolved.ID(), resolved.Model()) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidRoute, resolved.ID()+"/"+resolved.Model())
	}
	return resolved, nil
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
		return routeFromProfile(base)
	}
	r := resolvedRoute{provider: providerName, model: modelID}
	if res, err := c.client.Resolve(providerName + "/" + modelID); err == nil {
		if res.Caps.MaxOutputTokens != nil {
			r.maxOutputTokens = *res.Caps.MaxOutputTokens
		}
		r.supportsReasoning = res.Caps.ReasoningEnabled()
		r.effortLevels = res.Caps.EffortValues
	}
	return r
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
		llmReq.ResponseFormat = &llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      wireSchema,
			NegotiateStrict: true,
		}
	}
	if normalizedEffort != "" && target.supportsReasoning {
		clamped := llm.ClampReasoningEffort(normalizedEffort, target.effortLevels)
		llmReq.ReasoningEffort = &clamped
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
