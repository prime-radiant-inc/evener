package singlecall

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

// ErrAllModelsRefused marks a request for which both the resolved fast model
// and the session model returned a permanent model-refusal error. Consumers may
// use this to choose a non-LLM fallback while retaining the underlying errors.
var ErrAllModelsRefused = errors.New("all auxiliary models refused")

// ErrSessionModelCannotTakeMedia marks a request that never reached the
// session model because it carries media the session model's row does not
// accept: a refusal fallback would have asked it to describe content it
// cannot see, which providers reject — and the ones that do not answer with
// a confident hallucinated description (#4213). The underlying route error,
// when one was observed, is joined in.
var ErrSessionModelCannotTakeMedia = errors.New("session model cannot take this request's media")

// AttemptFailure identifies the selected route and its own error, independent
// of another route's error in a joined failure. Err can contain private provider
// text; consumers must extract safe metadata rather than serialize this value.
type AttemptFailure struct {
	Provider string
	Model    string
	Err      error
}

// ResolutionError retains the terminal and previous route failures without
// changing the aggregate cause used for retry and refusal classification.
type ResolutionError struct {
	Terminal AttemptFailure
	Previous []AttemptFailure
	cause    error
}

func (e *ResolutionError) Error() string { return e.cause.Error() }
func (e *ResolutionError) Unwrap() error { return e.cause }

// CompleteRequest describes one auxiliary completion. Request carries the
// messages and generation controls; Route selects the tier.
type CompleteRequest struct {
	llm.Request

	// Route selects the model tier: RouteFast (the default when empty),
	// RouteSession, or an explicit "provider/model" reference.
	Route string
	// ConfiguredFast restricts the fast tier to an explicitly configured
	// cheap model, running the session model when none is configured. When
	// false the fast tier uses the profile's CheapModelRef, which falls
	// through to the provider's default cheap model.
	ConfiguredFast bool
}

// Completion reports the route provenance of one auxiliary completion.
type Completion struct {
	Response llm.Response
	// RanSessionModel reports that the resolution ran the session model,
	// either as the selected tier or as a fallback from the fast tier.
	RanSessionModel bool
	// Previous lists the fast-route failures a successful session-model
	// fallback displaced. It is empty when no fallback ran or the call failed.
	Previous []AttemptFailure
}

type modelRoute struct {
	provider string
	model    string
}

type probeCall struct {
	ready   chan struct{}
	err     error
	refused bool
	// fallbacks counts callers that joined this flight and have not yet
	// settled their fast-to-session resolution.
	fallbacks int
}

// auxState is the refusal learning shared by every completion a Caller runs.
type auxState struct {
	mu      sync.Mutex
	refused map[modelRoute]struct{}
	probes  map[modelRoute]*probeCall
}

func newAuxState() auxState {
	return auxState{
		refused: make(map[modelRoute]struct{}),
		probes:  make(map[modelRoute]*probeCall),
	}
}

// Complete executes one auxiliary completion for profile. Auxiliary callers
// never carry tools: Complete strips any caller-supplied tools, tool choice,
// and web search, and sets RequireNoTools so provider-injected native tools
// are rejected before send.
func (c *Caller) Complete(ctx context.Context, profile *provider.Profile, req CompleteRequest) (Completion, error) {
	if c == nil || c.client == nil {
		return Completion{}, ErrClientUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if profile == nil {
		return Completion{}, ErrProfileUnavailable
	}
	start, err := completeStartRoute(profile, req)
	if err != nil {
		return Completion{}, err
	}
	llmReq := req.Request
	llmReq.Tools, llmReq.ToolChoice, llmReq.WebSearch = nil, nil, false
	llmReq.RequireNoTools = true
	resp, ranSessionModel, previous, err := c.completeRouted(ctx, profile, start, llmReq)
	return Completion{Response: resp, RanSessionModel: ranSessionModel, Previous: previous}, err
}

// completeStartRoute resolves a CompleteRequest's tier to its initial route.
func completeStartRoute(profile *provider.Profile, req CompleteRequest) (modelRoute, error) {
	tier := strings.TrimSpace(req.Route)
	switch {
	case tier == "" || strings.EqualFold(tier, RouteFast):
		if req.ConfiguredFast {
			if model := profile.ConfiguredCheapModel(); model != "" {
				return modelRoute{provider: profile.CheapProvider(), model: model}, nil
			}
			return sessionModel(profile), nil
		}
		providerName, modelID := profile.CheapModelRef()
		return modelRoute{provider: providerName, model: modelID}, nil
	case strings.EqualFold(tier, RouteSession):
		return sessionModel(profile), nil
	default:
		providerName, modelID, ok := strings.Cut(tier, "/")
		providerName, modelID = strings.TrimSpace(providerName), strings.TrimSpace(modelID)
		if !ok || providerName == "" || modelID == "" {
			return modelRoute{}, fmt.Errorf("%w: %q", ErrInvalidRoute, tier)
		}
		return modelRoute{provider: providerName, model: modelID}, nil
	}
}

// completeRouted executes one resolution. Both the fast and the fallback
// attempt share one API-attempt group, reusing a group the caller already
// opened, so callers see a single logical attempt group covering the whole
// resolution. It hands back the bounded prior failed attempts of a successful
// internal fallback, for callers whose local validation can still reject the
// reply.
func (c *Caller) completeRouted(ctx context.Context, profile *provider.Profile, start modelRoute, req llm.Request) (llm.Response, bool, []AttemptFailure, error) {
	ctx, scope := llm.BeginAPIAttemptGroupScope(ctx)
	resp, ranSessionModel, previous, err := c.completeRoute(ctx, profile, start, req)
	scope.SettleResult(err)
	return resp, ranSessionModel, previous, err
}

func (c *Caller) completeRoute(ctx context.Context, profile *provider.Profile, fast modelRoute, req llm.Request) (llm.Response, bool, []AttemptFailure, error) {
	if req.AdapterTimeout == nil && c.adapterTimeout != nil {
		req.AdapterTimeout = c.adapterTimeout()
	}
	active := sessionModel(profile)
	if fast != active && strings.EqualFold(fast.provider, active.provider) && fast.model == active.model {
		// The client dispatches provider names case-insensitively, so a
		// route naming the session's own provider and model in different
		// case is the session route. Left verbatim it would run there
		// while reporting a separate route — the caller's retry would
		// duplicate the request, and the refusal cache would split the
		// entry.
		fast = active
	}
	if fast != active && !c.serves(fast) {
		if sessionModelCannotTakeMedia(profile, req) {
			// The chosen route is unservable or refusal-latched and the
			// reroute would land on a session model that cannot see the
			// request's media. The caller's own choice of the session route
			// is not gated — that is the try-the-session-model default, not a
			// fallback.
			return llm.Response{}, false, nil, ErrSessionModelCannotTakeMedia
		}
		fast = active
	}

	var refusedProbe *probeCall
	var resp llm.Response
	var err error
	if fast == active {
		req.Provider, req.Model = active.provider, active.model
		resp, err = c.client.Complete(ctx, req)
	} else {
		req.Provider, req.Model = fast.provider, fast.model
		var skipped bool
		resp, refusedProbe, skipped, err = c.probe(ctx, fast, req)
		if skipped {
			// The route was latched after the first serves check but before the
			// probe acquired the lock. Re-run this request on the active model —
			// unless that reroute would hand media to a model that cannot see it.
			if sessionModelCannotTakeMedia(profile, req) {
				return llm.Response{}, false, nil, ErrSessionModelCannotTakeMedia
			}
			fast = active
			req.Provider, req.Model = active.provider, active.model
			resp, err = c.client.Complete(ctx, req)
		}
	}
	refused := err != nil && refusesModel(err)
	images, docs := requestMediaKinds(req)
	toolsForbiddenFallback := err != nil && errors.Is(err, llm.ErrToolsForbidden) && !images && len(docs) == 0
	if err == nil || fast == active || (!refused && !toolsForbiddenFallback) {
		if err != nil {
			err = &ResolutionError{
				Terminal: AttemptFailure{Provider: fast.provider, Model: fast.model, Err: err},
				cause:    err,
			}
		}
		return resp, fast == active, nil, err
	}

	if sessionModelCannotTakeMedia(profile, req) {
		// The live refusal fallback would hand the session model a describe
		// request for media it cannot see: providers reject the content, and
		// the ones that do not answer with confident hallucinated
		// descriptions (#4213). Learn the route refusal — it is durable — and
		// report the request as one the session model cannot take. Text-only
		// aux callers never carry media, so the gate is inert for naming,
		// summarization and web fetch.
		if refused {
			c.finishProbe(fast, refusedProbe, true)
		}
		return llm.Response{}, false, nil, errors.Join(ErrSessionModelCannotTakeMedia, err)
	}
	fastFailure := AttemptFailure{Provider: fast.provider, Model: fast.model, Err: err}
	req.Provider, req.Model = active.provider, active.model
	fallbackResp, fallbackErr := c.client.Complete(ctx, req)
	if fallbackErr != nil {
		allModelsRefused := refused && refusesModel(fallbackErr)
		// Both failures matter to whoever reads this, so join them. The join
		// order does not settle classification: llm.Kind resolves a joined
		// error by a fixed precedence over the whole chain, under which the
		// refusal's KindInvalidRequest outranks a terminal KindServer. What is
		// load-bearing is WrapContextError, which lifts a bare context deadline
		// on the fallback attempt into a KindTimeout — a kind that does outrank
		// KindInvalidRequest — so a session model that ran out of time is not
		// reported as a bad request.
		fallbackErr = llm.WrapContextError(active.provider, fallbackErr)
		joinedErr := errors.Join(fallbackErr, err)
		if allModelsRefused {
			joinedErr = errors.Join(ErrAllModelsRefused, joinedErr)
		}
		if refused {
			c.finishProbe(fast, refusedProbe, false)
		}
		return llm.Response{}, true, nil, &ResolutionError{
			Terminal: AttemptFailure{Provider: active.provider, Model: active.model, Err: fallbackErr},
			Previous: []AttemptFailure{fastFailure},
			cause:    joinedErr,
		}
	}
	if refused {
		c.finishProbe(fast, refusedProbe, true)
	}
	return fallbackResp, true, []AttemptFailure{fastFailure}, nil
}

// sessionModelCannotTakeMedia reports whether routing this request onto the
// session model would hand it media it cannot see: an image part needs image
// input on the row, and a document part needs document input — the row
// declares pdf and its adapter represents that user-message document (the
// Responses builder writes input_file, the Anthropic builder writes a
// document content block, Google writes inlineData/fileData, and the Chat
// builder writes a file part for inline bytes).
func sessionModelCannotTakeMedia(profile *provider.Profile, req llm.Request) bool {
	images, documents := requestMediaKinds(req)
	for _, doc := range documents {
		if !profile.AcceptsDocumentInput(doc) {
			return true
		}
	}
	return images && !profile.AcceptsImageInput()
}

// requestMediaKinds reports whether any message part is an image, and
// collects the document parts — content only a model with the matching
// input modality can actually see.
func requestMediaKinds(req llm.Request) (images bool, documents []*llm.DocumentData) {
	for _, m := range req.Messages {
		for _, p := range m.Content {
			switch p.Kind {
			case llm.ContentImage:
				images = true
			case llm.ContentDocument:
				documents = append(documents, p.Document)
			}
		}
	}
	return images, documents
}

// probe runs one request on a fast route. Successful and ordinary failed
// requests are never shared: callers need their own response and error. Only a
// model refusal is shared, because that result is a route property and is safe
// to reuse for different auxiliary prompts. A refusal call stays registered
// until its first fallback succeeds or every fallback participant settles
// without success, so a caller arriving during the fallback wave cannot send a
// second fast probe.
func (c *Caller) probe(ctx context.Context, r modelRoute, req llm.Request) (llm.Response, *probeCall, bool, error) {
	c.aux.mu.Lock()
	if _, refused := c.aux.refused[r]; refused {
		c.aux.mu.Unlock()
		return llm.Response{}, nil, true, nil
	}
	call, waiting := c.aux.probes[r]
	if !waiting {
		call = &probeCall{ready: make(chan struct{}), fallbacks: 1}
		c.aux.probes[r] = call
	} else {
		call.fallbacks++
	}
	c.aux.mu.Unlock()

	if waiting {
		if err := ctx.Err(); err != nil {
			c.releaseProbeWaiter(r, call)
			return llm.Response{}, nil, false, err
		}
		select {
		case <-call.ready:
			if err := ctx.Err(); err != nil {
				c.releaseProbeWaiter(r, call)
				return llm.Response{}, nil, false, err
			}
			c.aux.mu.Lock()
			refused := call.refused
			callErr := call.err
			if !refused {
				c.releaseProbeWaiterLocked(r, call)
			}
			c.aux.mu.Unlock()
			if refused {
				return llm.Response{}, call, false, callErr
			}
			// The leader's response is not valid for this request. Execute
			// this request independently instead of electing another
			// serialized probe leader.
			resp, err := c.client.Complete(ctx, req)
			return resp, nil, false, err
		case <-ctx.Done():
			c.releaseProbeWaiter(r, call)
			return llm.Response{}, nil, false, ctx.Err()
		}
	}

	resp, err := c.client.Complete(ctx, req)
	refused := err != nil && refusesModel(err)
	c.aux.mu.Lock()
	call.err = err
	call.refused = refused
	close(call.ready)
	if !refused {
		delete(c.aux.probes, r)
	}
	c.aux.mu.Unlock()
	if refused {
		return resp, call, false, err
	}
	return resp, nil, false, err
}

func (c *Caller) releaseProbeWaiter(r modelRoute, call *probeCall) {
	c.aux.mu.Lock()
	defer c.aux.mu.Unlock()
	c.releaseProbeWaiterLocked(r, call)
}

func (c *Caller) releaseProbeWaiterLocked(r modelRoute, call *probeCall) {
	if c.aux.probes[r] != call {
		return
	}
	call.fallbacks--
	if call.fallbacks == 0 {
		delete(c.aux.probes, r)
	}
}

func (c *Caller) finishProbe(r modelRoute, call *probeCall, succeeded bool) {
	c.aux.mu.Lock()
	defer c.aux.mu.Unlock()
	if succeeded {
		c.aux.refused[r] = struct{}{}
		if call != nil && c.aux.probes[r] == call {
			delete(c.aux.probes, r)
		}
		return
	}
	if call != nil && c.aux.probes[r] == call {
		call.fallbacks--
		if call.fallbacks != 0 {
			return
		}
		delete(c.aux.probes, r)
	}
}

func sessionModel(profile *provider.Profile) modelRoute {
	return modelRoute{provider: profile.ID(), model: profile.Model()}
}

func (c *Caller) serves(r modelRoute) bool {
	c.aux.mu.Lock()
	_, refused := c.aux.refused[r]
	c.aux.mu.Unlock()
	return !refused && c.client.CanServe(r.provider, r.model)
}

// refusesModel reports whether err is the provider saying it will not serve the
// requested model at all, rather than rejecting this particular request.
//
// The two substrings are wordings observed in the field (Codex on a ChatGPT
// account, and Bedrock). Matching them conservatively is deliberate: a broader
// match would cost a session its fast model over an ordinary bad request. The
// price of that conservatism is maintenance — if a provider rewords its refusal
// this reactive path silently stops firing and auxiliary calls fail instead of
// falling back. That degradation is bounded because the proactive half of the
// pair, serves(), already skips routes the client says it cannot serve
// (CanServe), so a new wording costs the fallback, not the session.
func refusesModel(err error) bool {
	if llm.Classify(err) != llm.ErrorClassPermanent {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "model is not supported when using codex with a chatgpt account") ||
		strings.Contains(message, "provided model identifier is invalid")
}
