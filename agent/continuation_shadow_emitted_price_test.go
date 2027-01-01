package agent

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"strconv"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"

	_ "primeradiant.com/evener/llm/providers/google" // the round prepares through the real Gemini builder
)

// responsesRouteOn returns a resolved Responses row with the strict-tools
// capability as given. The row is built here rather than taken from the live
// registry so the test does not depend on which instance happens to be
// configured.
func responsesRouteOn(instance string, strict bool) registry.Resolved {
	row := registry.Resolved{Instance: instance, ModelID: "test", WireID: "test"}
	row.Protocol = registry.ProtocolOpenAIResponses
	row.Caps.StrictTools = new(strict)
	return row
}

// budgetCapBetween returns an input cap strictly between two admissible input
// readings, settling the safety reserve the cap itself decides: the lower price
// fits and the upper one does not.
func budgetCapBetween(t *testing.T, lower, upper int) int {
	t.Helper()
	if upper <= lower {
		t.Fatalf("fixture does not straddle a cap: lower=%d upper=%d", lower, upper)
	}
	// The reserve grows with the cap, so walk the cap up until its own reserve
	// leaves room for the lower price and no room for the upper one.
	limit := lower
	for range 128 {
		next := lower + llm.SafetyReserveTokens(limit) + (upper-lower)/2
		if next == limit {
			break
		}
		limit = next
	}
	if safety := llm.SafetyReserveTokens(limit); lower+safety >= limit {
		t.Fatalf("cap %d does not admit the lower price %d (reserve %d)", limit, lower, safety)
	} else if upper+safety <= limit {
		t.Fatalf("cap %d does not refuse the upper price %d (reserve %d)", limit, upper, safety)
	}
	return limit
}

// parameterlessTools is a catalog whose tools declare no parameters, so the
// builder substitutes a schema for each and the emitted list is larger than the
// advertised one.
func parameterlessTools(n int) []llm.ToolDefinition {
	defs := make([]llm.ToolDefinition, n)
	for i := range defs {
		defs[i] = llm.ToolDefinition{Name: "probe_" + string(rune('a'+i%26)) + string(rune('0'+i/26))}
	}
	return defs
}

// preparedParameterlessTools is the same catalog in the form preparation leaves
// it: each declaration carries the open empty object the adapters put on the
// wire, so only the strict decision can replace it. A direct declaration has no
// schema at all, and every route synthesizes one for it, which would make a
// non-strict route grow here and stop this catalog from isolating the
// capability.
func preparedParameterlessTools(n int) []llm.ToolDefinition {
	defs := parameterlessTools(n)
	for i := range defs {
		defs[i] = defs[i].WithNoParametersDeclared()
	}
	return defs
}

// The budget a session uses to decide its warning has to price the tool list the
// route dispatches.
//
// A built-in builder substitutes a schema for a parameterless tool, and those
// bytes occupy context. Budgeting the catalog answers with fewer input tokens,
// so the admitted output comes out larger here than the client later admits:
// the user is warned about an allocation bigger than the one dispatched, or not
// warned at all when the larger reading hides the clamp.
func TestTheSessionBudgetPricesTheEmittedToolSchema(t *testing.T) {
	t.Parallel()
	row := responsesRouteOn("budget-emitted", false)
	defs := parameterlessTools(24)
	req := llm.Request{Messages: []llm.Message{llm.User("hello")}, Tools: defs}
	// Stamped with the catalog's count, as a caller that measured its own list
	// would.
	advertised := llm.ToolsJSONBytes(defs)
	req.ToolsJSONBytes = advertised

	profile := testOpenAICompatProfile("budget-emitted", "test", 0).WithResolved(row)
	sess := newSession(t, withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()

	// The budget function under test is the session's, so compare its reading
	// against the route's own price.
	want := llm.EstimateInputTokensForRoute(row, req, false).Tokens
	if want <= llm.EstimateInputTokensForResolved(row, req).Tokens {
		t.Fatalf("fixture does not distinguish the readings: the route's price %d is not above the catalog's",
			want)
	}
	budgeted, budget, err := sess.priceRoundRoute(profile, req).Admit(req)
	if err != nil {
		t.Fatalf("budgetModelDispatchRequestForSession: %v", err)
	}
	// The budget adds its own reserve on top of the reading, and it reports that
	// reserve, so the two halves pin the price without restating the rule.
	if budget.SafetyTokens <= 0 {
		t.Fatalf("budget reported no safety reserve: %+v", budget)
	}
	if got, wantTotal := budget.InputTokens, want+budget.SafetyTokens; got != wantTotal {
		t.Fatalf("session budget priced the input at %d, want the emitted list's %d plus the %d reserve = %d: "+
			"the warning it drives would describe an allocation the dispatch never had",
			got, want, budget.SafetyTokens, wantTotal)
	}
	// Admission is a measurement: the caller's catalog stamp survives it.
	if budgeted.ToolsJSONBytes != advertised {
		t.Fatalf("budgeted request carries ToolsJSONBytes = %d, want the caller's %d", budgeted.ToolsJSONBytes, advertised)
	}
}

// A strict route's schema has to change the price the session budgets with, and
// the route without the capability must be the unchanged control.
//
// This is the pair that shows the price follows the emitted bytes rather than
// growing every request: the same request, two routes, one capability apart.
func TestTheSessionBudgetPricesTheStrictProjectionOnlyOnACapableRoute(t *testing.T) {
	t.Parallel()
	// Prepared parameterless declarations, which is where the capability changes
	// these bytes: a certified schema projects without growing, so only the closed
	// empty object a strict route substitutes costs more than the open one every
	// route sends.
	defs := preparedParameterlessTools(24)
	req := llm.Request{Messages: []llm.Message{llm.User("hello")}, Tools: defs}
	advertised := llm.ToolsJSONBytes(defs)
	req.ToolsJSONBytes = advertised

	strictRow := responsesRouteOn("budget-emitted", true)
	strictProfile := testOpenAICompatProfile("budget-emitted", "test", 0).WithResolved(strictRow)
	strictSess := newSession(t, withProfile(strictProfile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer strictSess.Close()

	strictWant := llm.EstimateInputTokensForRoute(strictRow, req, false).Tokens
	if strictWant <= llm.EstimateInputTokensForResolved(strictRow, req).Tokens {
		t.Fatalf("fixture does not distinguish the readings: the projected price %d is not above the catalog's",
			strictWant)
	}
	_, strictBudget, err := strictSess.priceRoundRoute(strictProfile, req).Admit(req)
	if err != nil {
		t.Fatalf("budgetModelDispatchRequestForSession: %v", err)
	}
	if got, wantTotal := strictBudget.InputTokens, strictWant+strictBudget.SafetyTokens; got != wantTotal {
		t.Fatalf("strict budget priced the input at %d, want the projection's %d plus the %d reserve = %d",
			got, strictWant, strictBudget.SafetyTokens, wantTotal)
	}

	// The control: the same catalog on a route without the capability is sent
	// unchanged, so its price must be the catalog's count.
	relaxedRow := responsesRouteOn("budget-emitted", false)
	relaxedProfile := testOpenAICompatProfile("budget-emitted", "test", 0).WithResolved(relaxedRow)
	relaxedSess := newSession(t, withProfile(relaxedProfile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer relaxedSess.Close()

	relaxedWant := llm.EstimateInputTokensForRoute(relaxedRow, req, false).Tokens
	if relaxedWant >= strictWant {
		t.Fatalf("fixture does not separate the routes: relaxed=%d strict=%d", relaxedWant, strictWant)
	}
	_, relaxedBudget, err := relaxedSess.priceRoundRoute(relaxedProfile, req).Admit(req)
	if err != nil {
		t.Fatalf("budgetModelDispatchRequestForSession: %v", err)
	}
	if got, wantTotal := relaxedBudget.InputTokens, relaxedWant+relaxedBudget.SafetyTokens; got != wantTotal {
		t.Fatalf("route without strict enforcement priced the input at %d, want the catalog's %d plus the %d "+
			"reserve = %d: its builder sends this catalog unchanged",
			got, relaxedWant, relaxedBudget.SafetyTokens, wantTotal)
	}
}

// An override-served route must not be priced through a protocol's deriver.
//
// An override marshals the definition it was handed, so its received list is its
// wire list. Pricing it through a built-in deriver bills an emitted list the
// override never sends, and an input cap between that figure and the override's
// own estimate rejects a request the override could dispatch.
func TestTheSessionBudgetLeavesAnOverrideServedRouteUnpriced(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "budget-emitted"})
	row := responsesRouteOn("budget-emitted", true)
	profile := testOpenAICompatProfile("budget-emitted", "test", 0).WithResolved(row)
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()),
		withConfig(SessionConfig{}))
	defer sess.Close()

	if !sess.servesAnOverride(profile) {
		t.Fatal("the registered adapter does not read as serving this profile, so this test cannot see the " +
			"difference it exists to pin")
	}
	defs := parameterlessTools(8)
	req := llm.Request{Messages: []llm.Message{llm.User("hello")}, Tools: defs}
	advertised := llm.ToolsJSONBytes(defs)
	req.ToolsJSONBytes = advertised

	// The two routes have to price this request differently, or the assertion
	// below is invisible and the test passes for the wrong reason.
	overrideWant := llm.EstimateInputTokensForRoute(row, req, true).Tokens
	if projected := llm.EstimateInputTokensForRoute(row, req, false).Tokens; projected == overrideWant {
		t.Fatalf("fixture does not distinguish the routes: the deriver's %d equals the override's %d",
			projected, overrideWant)
	}

	budgeted, budget, err := sess.priceRoundRoute(profile, req).Admit(req)
	if err != nil {
		t.Fatalf("budgetModelDispatchRequestForSession: %v", err)
	}
	if got, wantTotal := budget.InputTokens, overrideWant+budget.SafetyTokens; got != wantTotal {
		t.Fatalf("override-served budget priced the input at %d, want the catalog's %d plus the %d reserve = %d: "+
			"an override marshals the definition it was handed, so a built-in deriver bills a list the wire never "+
			"carries", got, overrideWant, budget.SafetyTokens, wantTotal)
	}
	// Admission is a measurement: the caller's catalog stamp survives it.
	if budgeted.ToolsJSONBytes != advertised {
		t.Fatalf("budgeted request carries ToolsJSONBytes = %d, want the catalog's %d", budgeted.ToolsJSONBytes, advertised)
	}
}

// The full-history shadow is taken before the delta is built, and the reading it
// produces is carried past that build: admission takes the larger of the local
// estimate and this one. A route whose builder substitutes a schema therefore has
// to be billed over the emitted list here, or the full-history figure describes a
// catalog the builder has already replaced and the smaller reading is the one
// that governs.
//
// The estimator override is deliberately not installed: this test runs the
// production path, so a shadow that charged the declared catalog would fail
// here. The fixture is a catalog the builder really does grow, and the two
// readings are checked to differ before the assertion so a route that started
// emitting the catalog unchanged cannot make this pass for the wrong reason.
func TestContinuationShadowBillsTheSchemasTheRouteEmits(t *testing.T) {
	t.Parallel()
	row := responsesRouteOn("budget-emitted", false)
	profile := testOpenAICompatProfile("shadow-emitted", "test", 0).WithResolved(row)
	sess := newSession(t, withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()

	tools := parameterlessTools(24)
	req := llm.Request{
		Provider:    profile.ID(),
		Model:       profile.Model(),
		Messages:    []llm.Message{llm.User("hello")},
		Tools:       tools,
		HistoryMode: llm.HistoryModeResponsesDelta,
	}

	// The route's price and the catalog's are different numbers, which is what
	// makes the assertion below able to tell the two paths apart.
	emittedPrice := llm.EstimateInputTokensForRoute(profile.Resolved(), req, false).Tokens
	catalogPrice := llm.EstimateInputTokensForResolved(profile.Resolved(), req).Tokens
	if emittedPrice <= catalogPrice {
		t.Fatalf("fixture does not distinguish the readings: the route's price %d is not above the catalog's %d",
			emittedPrice, catalogPrice)
	}

	got := sess.applyResponsesContinuationShadowEstimate(sess.priceRoundRoute(profile, req), req)
	if got.FullHistoryInputTokensEstimate != emittedPrice {
		t.Fatalf("FullHistoryInputTokensEstimate = %d, want the emitted-list price %d (the catalog reads %d): "+
			"the shadow has to bill the schemas the serving builder emits",
			got.FullHistoryInputTokensEstimate, emittedPrice, catalogPrice)
	}
}

// The shadow is priced through a protocol's deriver only when a protocol serves
// the request.
//
// An override marshals the definition it was handed, so its received list is its
// wire list. Pricing it through a built-in deriver bills an emitted list the
// override never sends, and an input cap between that figure and the override's
// own estimate rejects a request the override could dispatch.
//
// The production path decides this, with no estimator override installed: the
// route's own builder would grow this catalog, and the assertion is that the
// override's reading does not.
func TestContinuationShadowLeavesAnOverrideServedRouteUnpriced(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "shadow-override"})
	row := responsesRouteOn("shadow-override", true)
	profile := testOpenAICompatProfile("shadow-override", "test", 0).WithResolved(row)
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()),
		withConfig(SessionConfig{}))
	defer sess.Close()

	if !sess.servesAnOverride(profile) {
		t.Fatalf("the registered adapter does not read as serving this profile, so this test cannot see the " +
			"difference it exists to pin")
	}
	tools := parameterlessTools(8)
	req := llm.Request{
		Provider:    profile.ID(),
		Model:       profile.Model(),
		Messages:    []llm.Message{llm.User("hello")},
		Tools:       tools,
		HistoryMode: llm.HistoryModeResponsesDelta,
	}
	// The guard has to be doing something: the same request priced through the
	// deriver is larger than the override's own wire list.
	overrideWant := llm.EstimateInputTokensForRoute(row, req, true).Tokens
	if projected := llm.EstimateInputTokensForRoute(row, req, false).Tokens; projected <= overrideWant {
		t.Fatalf("fixture does not distinguish the prices: the deriver's %d is not above the override's %d",
			projected, overrideWant)
	}

	got := sess.applyResponsesContinuationShadowEstimate(sess.priceRoundRoute(profile, req), req)

	if got.FullHistoryInputTokensEstimate != overrideWant {
		t.Fatalf("override-served shadow reading = %d, want the catalog's own %d: an override marshals the "+
			"definition it was handed", got.FullHistoryInputTokensEstimate, overrideWant)
	}
}

// A fallback is priced for its own route before its history estimates are taken.
//
// The request arrives carrying the PRIMARY's tool count. When the primary's
// builder substitutes a schema and the fallback sends the same catalog unchanged,
// the two counts differ, and both fallback estimates are computed for the
// fallback's own route. A fallback priced by the primary's catalog would let a
// cap between the two prices refuse a fallback that fits.
func TestTheFallbackPricesItsOwnCatalogBeforeItsHistoryEstimates(t *testing.T) {
	t.Parallel()
	// The primary is a Responses row whose builder substitutes a schema for a
	// parameterless tool, so its count is the larger one.
	primaryRow := registry.Resolved{Instance: "fallback-priced", ModelID: "primary", WireID: "primary"}
	primaryRow.Protocol = registry.ProtocolOpenAIResponses
	primaryRow.Caps.StrictTools = new(false)
	primary := testOpenAICompatProfile("fallback-priced", "primary", 0).WithResolved(primaryRow)

	// The fallback is a Chat route with no strict enforcement, so it sends the
	// catalog exactly as advertised.
	fallbackRow := registry.Resolved{Instance: "fallback-priced", ModelID: "fallback", WireID: "fallback"}
	fallbackRow.Protocol = registry.ProtocolOpenAIChat
	fallbackRow.Caps.StrictTools = new(false)
	fallback := testOpenAICompatProfile("fallback-priced", "fallback", 0).WithResolved(fallbackRow)

	// Enough tools that the two routes' readings differ by more than the
	// minimum safety reserve, so a cap can admit one and refuse the other.
	tools := parameterlessTools(200)
	msgs := []llm.Message{llm.User("hello")}
	bare := llm.Request{Messages: msgs, Tools: tools}
	primaryPrice := llm.EstimateInputTokensForRoute(primaryRow, bare, false).Tokens
	fallbackPrice := llm.EstimateInputTokensForRoute(fallbackRow, bare, false).Tokens
	if primaryPrice <= fallbackPrice {
		t.Fatalf("fixture does not distinguish the two routes: primary=%d fallback=%d", primaryPrice, fallbackPrice)
	}

	// The request as the fallback loop receives it: the catalog the primary
	// priced, stamped by the primary.
	req := bare
	req.Provider = primary.ID()
	req.Model = primary.Model()

	uncapped := fallback
	sess := newSession(t, withProfile(uncapped), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()

	built, _, ok := sess.responsesContinuationFallbackRequest(uncapped, req, msgs, "")
	if !ok {
		t.Fatal("responsesContinuationFallbackRequest refused a request that carries full history")
	}
	// Both history estimates are the fallback route's own reading: the Chat
	// builder sends this catalog unchanged, so nothing of the primary's price
	// can reach them.
	if got, want := built.InputTokensEstimate, fallbackPrice; got != want {
		t.Fatalf("fallback InputTokensEstimate = %d, want its own route's %d (the primary reads %d)",
			got, want, primaryPrice)
	}
	if got, want := built.FullHistoryInputTokensEstimate, fallbackPrice; got != want {
		t.Fatalf("fallback FullHistoryInputTokensEstimate = %d, want its own route's %d (the primary reads %d)",
			got, want, primaryPrice)
	}
	// Admission is a measurement: the caller's stamp on the request survives it.
	if built.ToolsJSONBytes != req.ToolsJSONBytes {
		t.Fatalf("fallback carries ToolsJSONBytes = %d, want the caller's %d", built.ToolsJSONBytes, req.ToolsJSONBytes)
	}

	// A cap strictly between the two prices admits the fallback and would refuse
	// a dispatch billed at the primary's reading.
	applyCap := func(p *provider.Profile, limit int) *provider.Profile {
		res := p.Resolved()
		res.Caps.MaxInputTokens = new(limit)
		res.Caps.ContextWindow = new(1_000_000)
		return p.WithResolved(res)
	}
	limit := budgetCapBetween(t, fallbackPrice, primaryPrice)
	if _, _, err := sess.priceRoundRoute(applyCap(fallback, limit), built).Admit(built); err != nil {
		t.Fatalf("fallback refused under a cap between the two prices (%d): %v", limit, err)
	}
	// The fallback's own limit is still enforced: the same request under a cap
	// below its price is refused rather than dispatched.
	if _, _, err := sess.priceRoundRoute(applyCap(fallback, fallbackPrice-1), built).Admit(built); err == nil {
		t.Fatalf("fallback admitted under a cap of %d below its own price %d: the estimate stopped pricing the "+
			"catalog", fallbackPrice-1, fallbackPrice)
	}
}

// A fallback served by an override prices its own history estimates from the
// list the override marshals.
//
// The request arrives carrying the primary's tool count, which describes the
// schemas the primary's builder emits. An override sends the definitions it is
// handed, so that count describes bytes this route never emits — and both
// fallback history estimates must describe the override's list instead.
// Admission takes the maximum of the local estimate and the full-history one, so
// a history priced by the primary refuses a fallback that fits.
func TestTheFallbackToAnOverridePricesItsOwnCatalog(t *testing.T) {
	t.Parallel()
	// The primary is a Responses row whose builder substitutes a schema for a
	// parameterless tool, so its count is the larger one.
	primaryRow := responsesRouteOn("fallback-override", false)
	primary := testOpenAICompatProfile("fallback-override", "primary", 0).WithResolved(primaryRow)

	// The same instance serves the fallback through an override, so the request
	// it receives is the list it marshals.
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "fallback-override"})
	fallbackRow := responsesRouteOn("fallback-override", false)
	fallbackRow.ModelID, fallbackRow.WireID = "fallback", "fallback"
	fallback := testOpenAICompatProfile("fallback-override", "fallback", 0).WithResolved(fallbackRow)
	sess := newSession(t, withClient(client), withProfile(fallback), withDir(t.TempDir()),
		withConfig(SessionConfig{}))
	defer sess.Close()
	if !sess.servesAnOverride(fallback) {
		t.Fatal("the registered adapter does not read as serving this profile, so this test cannot see the " +
			"difference it exists to pin")
	}

	tools := parameterlessTools(24)
	msgs := []llm.Message{llm.User("hello")}
	primaryReq := llm.Request{
		Provider: primary.ID(),
		Model:    primary.Model(),
		Messages: msgs,
		Tools:    tools,
	}
	primaryPrice := llm.EstimateInputTokensForRoute(primaryRow, primaryReq, false).Tokens
	overridePrice := llm.EstimateInputTokensForRoute(fallbackRow, primaryReq, true).Tokens
	if overridePrice >= primaryPrice {
		t.Fatalf("fixture does not distinguish the routes: override=%d primary=%d", overridePrice, primaryPrice)
	}

	built, _, ok := sess.responsesContinuationFallbackRequest(fallback, primaryReq, msgs, "")
	if !ok {
		t.Fatal("responsesContinuationFallbackRequest refused a request that carries full history")
	}
	// Both history estimates are the override's own reading.
	if got := built.InputTokensEstimate; got != overridePrice {
		t.Fatalf("local estimate = %d, want the override's own %d (the primary reads %d)",
			got, overridePrice, primaryPrice)
	}
	if got := built.FullHistoryInputTokensEstimate; got != overridePrice {
		t.Fatalf("full-history estimate = %d, want the override's own %d (the primary reads %d)",
			got, overridePrice, primaryPrice)
	}
	// Admission is a measurement, so the request's own stamp is untouched.
	if built.ToolsJSONBytes != primaryReq.ToolsJSONBytes {
		t.Fatalf("fallback carries ToolsJSONBytes = %d, want the caller's %d",
			built.ToolsJSONBytes, primaryReq.ToolsJSONBytes)
	}
}

// geminiStrippedCatalog is a tool list Gemini's builder sends smaller than the
// catalog advertises.
//
// Every schema carries the JSON Schema document metadata and
// additionalProperties the Gemini Schema proto has no field for, so the
// sanitizer drops them and the wire list is smaller than the advertised one.
// The direction matters: a route that priced the catalog here overstates the
// request, and a window between the two readings then clamps output the
// dispatch never had to give up.
func geminiStrippedCatalog(n int) []llm.ToolDefinition {
	defs := make([]llm.ToolDefinition, n)
	for i := range defs {
		defs[i] = llm.ToolDefinition{
			Name:        "schema_probe_" + strconv.Itoa(i),
			Description: "a tool whose schema Gemini emits smaller than the catalog",
			Parameters: map[string]any{
				"$schema":              "https://json-schema.org/draft/2020-12/schema",
				"$id":                  "https://example.com/schema-probe/" + strconv.Itoa(i),
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "the file to read",
						"$comment":    "documented for readers of the schema",
					},
				},
				"required": []string{"path"},
			},
		}
	}
	return defs
}

// geminiBudgetRound prepares one round of a session on a built-in Gemini route
// whose window and output allocation are given, and returns the prepared
// request beside every event the session emitted while preparing.
//
// The tools go in through registerTool, the same lifecycle path a plugin or MCP
// server uses, and the session has no adapter for the google id: the round is
// priced by the built-in protocol's deriver, with no override to hand it a
// catalog it could mistake for a wire list.
func geminiBudgetRound(t *testing.T, window, output int, defs []llm.ToolDefinition) (llm.Request, []events.SessionEvent) {
	t.Helper()
	profile := newGeminiProfile("gemini-2.5-flash")
	res := profile.Resolved()
	res.Caps.ContextWindow = new(window)
	res.Caps.MaxOutputTokens = new(output)
	profile = profile.WithResolved(res)

	client := llm.NewClient()
	client.Register(newFakeAdapter("openai"))
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()),
		withConfig(minimalTestSessionConfig(t)))
	if sess.servesAnOverride(profile) {
		t.Fatalf("the round is served by an override for %q, so no built-in deriver prices it", profile.ID())
	}
	for _, def := range defs {
		sess.registerTool(def.Name, def.Description, def.Parameters,
			func(context.Context, any) (any, error) { return nil, nil })
	}
	eventsDone := captureSessionEvents(sess)
	// A fold would rewrite the history this round prices, and pressure is not
	// what is under test here.
	sess.strategy = nil
	sess.history = []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("task"))}

	prepared, err := sess.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	req := prepared.request
	if err != nil {
		sess.Close()
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	sess.Close()
	return req, <-eventsDone
}

// contextBudgetWarnings filters the captured events down to the coded budget
// warnings, which is how a client decides to demote one; no phrasing is read.
func contextBudgetWarnings(captured []events.SessionEvent) []events.WarningData {
	var warnings []events.WarningData
	for _, warning := range warningEvents(captured) {
		if warning.Code == events.WarningCodeContextBudget {
			warnings = append(warnings, warning)
		}
	}
	return warnings
}

// The round's own preparation has to price the schemas the route emits, not the
// catalog it was handed.
//
// This runs the production path, prepareModelRequestWithError, on a built-in
// Gemini route with no override adapter: the sanitizer strips the document
// metadata and additionalProperties its Schema proto cannot hold, so the
// emitted list is smaller than the advertised one and the two prices differ.
//
// The window sits between them. Priced from the emitted list the request fits
// and the model keeps its whole output allocation; priced from the catalog it
// does not, and the round both clamps the allocation and raises the coded
// budget warning before dispatching, describing an allocation the dispatch
// never had to give up.
func TestThePreparedRoundPricesTheSchemasTheRouteEmits(t *testing.T) {
	t.Parallel()
	defs := geminiStrippedCatalog(16)
	const output = 1024

	// Measure the two readings on a request the production path actually built:
	// the window does not affect the estimate, so a wide one here is safe.
	measured, _ := geminiBudgetRound(t, 2_000_000, output, defs)
	profile := newGeminiProfile("gemini-2.5-flash")
	res := profile.Resolved()
	res.Caps.ContextWindow = new(2_000_000)
	res.Caps.MaxOutputTokens = new(output)

	catalogReading := llm.EstimateInputTokensForResolved(res, measured).Tokens
	emittedReading := llm.EstimateInputTokensForRoute(res, measured, false).Tokens
	if catalogReading <= emittedReading {
		t.Fatalf("fixture does not distinguish the readings: the catalog reads %d and the emitted list %d: the "+
			"sanitizer has to strip fields for this case to prove anything", catalogReading, emittedReading)
	}
	// The window has to leave the emitted reading room for the whole allocation
	// and give the catalog reading one token less. Admission's own reserve is
	// folded in, so the window is the fixed point of its own percentage.
	safety := 0
	window := 0
	for range 8 {
		next := catalogReading + safety + output - 1
		if next == window {
			break
		}
		window = next
		safety = llm.SafetyReserveTokens(window)
	}
	if emittedReading+safety+output > window {
		t.Fatalf("window %d does not leave the emitted reading %d room for the %d allocation plus the %d reserve",
			window, emittedReading, output, safety)
	}
	if catalogReading+safety+output <= window {
		t.Fatalf("window %d admits the catalog reading %d plus the %d allocation and %d reserve",
			window, catalogReading, output, safety)
	}

	req, captured := geminiBudgetRound(t, window, output, defs)
	if req.MaxTokens == nil {
		t.Fatal("prepared request carries no output allocation")
	}
	if got := *req.MaxTokens; got != output {
		t.Fatalf("prepared MaxTokens = %d, want the route's own %d under a window of %d that admits the emitted "+
			"reading %d (the catalog reads %d): the round priced a tool list the wire never carries",
			got, output, window, emittedReading, catalogReading)
	}
	if warnings := contextBudgetWarnings(captured); len(warnings) != 0 {
		t.Fatalf("preparation raised %d coded budget warnings under a window it fits: %+v", len(warnings), warnings)
	}
}

func TestSessionTokenBudgetPrimaryUsesFullHistoryEstimate(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := newFakeAdapter("budget-gw", func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	client.Register(adapter)

	profile := testOpenAICompatProfile("budget-gw", "test", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(524_288)
	resolved.Caps.MaxOutputTokens = new(131_072)
	profile = profile.WithResolved(resolved)

	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	sess.strategy = nil

	sess.history = []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("task"))}
	// The context manager's prior API measurement is the larger supplied estimate
	// the agent must carry into the newly built full-history request.
	sess.contextMgr.RecordInputTokens(500_000, len(sess.history), "")
	ctx := context.Background()
	prepared, err := sess.prepareModelRequestWithError(ctx, 0, new(events.RoundTimings))
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if req.MaxTokens == nil || *req.MaxTokens <= 0 || *req.MaxTokens > 19_045 {
		t.Fatalf("prepared MaxTokens = %v, want positive reduced allocation within total cap", req.MaxTokens)
	}
	if _, _, _, _, err := sess.callModelWithFallback(ctx, prepared); err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}

	requests := adapter.Requests()
	preparedMax, providerMax := 0, 0
	if req.MaxTokens != nil {
		preparedMax = *req.MaxTokens
	}
	if requests[0].MaxTokens != nil {
		providerMax = *requests[0].MaxTokens
	}
	t.Logf("caps: context=%d output=%d; prepared request: input=%d full=%d max=%d; provider request: input=%d full=%d max=%d", profile.ContextWindowSize(), profile.MaxOutputTokens(), req.InputTokensEstimate, req.FullHistoryInputTokensEstimate, preparedMax, requests[0].InputTokensEstimate, requests[0].FullHistoryInputTokensEstimate, providerMax)
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(requests))
	}
	if requests[0].MaxTokens == nil || *requests[0].MaxTokens <= 0 {
		t.Fatalf("provider MaxTokens = %v, want positive reduced allocation", requests[0].MaxTokens)
	}
	if *requests[0].MaxTokens > 19_045 {
		t.Fatalf("provider MaxTokens = %d, want positive allocation satisfying 524288 total cap", *requests[0].MaxTokens)
	}
}

func TestBudgetModelDispatchUsesEffectiveContextWindowOverride(t *testing.T) {
	t.Parallel()
	profile := testOpenAICompatProfile("budget-window-override", "test", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(10_000)
	profile = withContextWindow(profile.WithResolved(resolved), 2_000)
	sess := newSession(t, withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	req := llm.Request{
		Provider:            profile.ID(),
		Model:               profile.Model(),
		Messages:            []llm.Message{llm.User("task")},
		InputTokensEstimate: 1_000,
		MaxTokens:           new(1),
	}
	if _, _, err := sess.priceRoundRoute(profile, req).Admit(req); err == nil {
		t.Fatal("dispatch admission ignored the effective 2000-token context-window override")
	}
}

func TestSessionContinuationTokenBudgetShadowBlocksUnsafeDelta(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := newFakeAdapter("budget-gw", func(llm.Request) llm.Response { return agenttest.FinalResponse("unsafe") })
	client.Register(adapter)
	profile := testOpenAICompatProfile("budget-gw", "test", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(524_288)
	resolved.Caps.MaxOutputTokens = new(131_072)
	profile = profile.WithResolved(resolved)
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	sess.strategy = nil
	sess.cfg.testOnly.responsesContinuationShadowEstimateFunc = func(llm.Request) (int, bool) { return 1, true }
	req := llm.Request{
		Provider:                       profile.ID(),
		Model:                          profile.Model(),
		Messages:                       []llm.Message{llm.User("tiny delta")},
		MaxTokens:                      new(131_072),
		HistoryMode:                    llm.HistoryModeResponsesDelta,
		PreviousResponseID:             "resp-anchor",
		FullHistoryInputTokensEstimate: 524_000,
	}
	req = sess.applyResponsesContinuationShadowEstimate(sess.priceRoundRoute(profile, req), req)
	t.Logf("continuation request full=%d input=%d max=%d", req.FullHistoryInputTokensEstimate, req.InputTokensEstimate, *req.MaxTokens)
	if _, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, profile, req, nil, "")); err == nil {
		t.Fatal("unsafe continuation delta was accepted")
	}
	if requests := adapter.Requests(); len(requests) != 0 {
		t.Fatalf("unsafe continuation provider calls = %d, want 0", len(requests))
	}
}

func TestSessionContinuationTokenBudgetPreClientCarriesAdmittedShadow(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := newFakeAdapter("budget-cont-observe", func(llm.Request) llm.Response { return agenttest.FinalResponse("continuation") })
	client.Register(adapter)
	var mu sync.Mutex
	var observed []llm.Request
	client.Use(llm.MiddlewareFunc{Complete: func(ctx context.Context, req llm.Request, next llm.CompleteFunc) (llm.Response, error) {
		mu.Lock()
		observed = append(observed, req)
		mu.Unlock()
		return next(ctx, req)
	}})
	profile := testOpenAICompatProfile("budget-cont-observe", "test", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(524_288)
	resolved.Caps.MaxOutputTokens = new(131_072)
	profile = profile.WithResolved(resolved)
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	sess.cfg.testOnly.responsesContinuationShadowEstimateFunc = func(llm.Request) (int, bool) { return 400_000, true }
	req := llm.Request{Provider: profile.ID(), Model: profile.Model(), Messages: []llm.Message{llm.User("tiny delta")}, MaxTokens: new(131_072), HistoryMode: llm.HistoryModeResponsesDelta, PreviousResponseID: "resp-anchor"}
	req = sess.applyResponsesContinuationShadowEstimate(sess.priceRoundRoute(profile, req), req)
	if _, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, profile, req, nil, "")); err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(observed) != 1 {
		t.Fatalf("middleware observations = %d, want one admitted continuation request", len(observed))
	}
	got := observed[0]
	if got.HistoryMode != llm.HistoryModeResponsesDelta || got.FullHistoryInputTokensEstimate != 400_000 {
		t.Fatalf("continuation handoff = mode %q full=%d, want responses_delta/full=400000", got.HistoryMode, got.FullHistoryInputTokensEstimate)
	}
	if got.MaxTokens == nil || *got.MaxTokens <= 0 || *got.MaxTokens >= 131_072 {
		t.Fatalf("continuation admitted MaxTokens = %v, want positive reduction below primary cap", got.MaxTokens)
	}
}

// A fallback rebuild is estimated against the fallback's own row: the request it
// produces is the one the fallback model dispatches, so billing it by the names
// it carries would undercount exactly the rows whose adapter replays unsigned
// thinking while their names say nothing.
//
// The estimate is taken once, by the session, after it projects the messages for
// the fallback's row; the rebuild itself carries the identity and the history and
// clears the primary's shadows.
func TestContinuationFallbackRebuildEstimatesAgainstItsResolvedRow(t *testing.T) {
	t.Parallel()
	res := registry.Resolved{
		Instance: "thinking-gw", ModelID: "gateway-zz",
		Protocol: registry.ProtocolOpenAIChat,
		Caps:     registry.Caps{ThinkingAsText: new(true)},
	}
	req := llm.Request{
		Provider: "thinking-gw", Model: "gateway-zz", HistoryMode: llm.HistoryModeFullHistory,
		Messages: []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "the visible answer"},
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: strings.Repeat("unsigned reasoning text ", 40)}},
		}}},
	}
	profile := testOpenAICompatProfile(res.Instance, res.ModelID, 0).WithResolved(res)
	sess := newSession(t, withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	got, _, ok := sess.responsesContinuationFallbackRequest(profile, req, nil, "")
	if !ok {
		t.Fatal("model fallback rebuild refused a full-history request")
	}
	want := llm.EstimateInputTokensForResolved(res, req).Tokens
	if got.InputTokensEstimate != want || got.FullHistoryInputTokensEstimate != want {
		t.Fatalf("fallback estimates = input:%d full:%d, want %d from the fallback row",
			got.InputTokensEstimate, got.FullHistoryInputTokensEstimate, want)
	}
	if nameOnly := llm.EstimateInputTokens(req).Tokens; nameOnly >= want {
		t.Fatalf("control: the name rule must undercount this row (%d vs %d)", nameOnly, want)
	}
}

func TestSessionFallbackTokenBudgetUsesFallbackCap(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	primaryAdapter := newFakeErrAdapter("budget-gw", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-gw", 403, "primary rejected", nil, nil)
		},
	})
	fallbackAdapter := newFakeAdapter("budget-fallback", func(llm.Request) llm.Response { return agenttest.FinalResponse("fallback") })
	client.Register(primaryAdapter)
	client.Register(fallbackAdapter)

	primary := testOpenAICompatProfile("budget-gw", "primary", 0)
	primaryResolved := primary.Resolved()
	primaryResolved.Caps.ContextWindow = new(524_288)
	primaryResolved.Caps.MaxOutputTokens = new(131_072)
	primary = primary.WithResolved(primaryResolved)
	fallback := testOpenAICompatProfile("budget-fallback", "fallback", 0)
	fallbackResolved := fallback.Resolved()
	fallbackResolved.Caps.ContextWindow = new(65_536)
	fallbackResolved.Caps.MaxOutputTokens = new(8_192)
	fallback = fallback.WithResolved(fallbackResolved)

	sess := newSession(t, withClient(client), withProfile(primary), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	sess.strategy = nil
	sess.cfg.ModelFallbacks = []string{"budget-fallback/fallback"}
	sess.resolveProfile = func(string) (*provider.Profile, error) { return fallback, nil }

	req := llm.Request{
		Provider:  primary.ID(),
		Model:     primary.Model(),
		Messages:  []llm.Message{llm.User("task")},
		MaxTokens: new(131_072),
	}
	if _, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, primary, req, nil, "")); err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	requests := fallbackAdapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("fallback provider requests = %d, want 1", len(requests))
	}
	if requests[0].MaxTokens == nil || *requests[0].MaxTokens > 8_192 {
		t.Fatalf("fallback MaxTokens = %v, want <= 8192", requests[0].MaxTokens)
	}
	if requests[0].HistoryMode != llm.HistoryModeFullHistory || len(requests[0].Messages) != 1 || requests[0].Messages[0].Text() != "task" {
		t.Fatalf("fallback history = mode %q messages %+v, want original full-history task", requests[0].HistoryMode, requests[0].Messages)
	}
}

func TestSessionFallbackResponseUsageBelongsToFallbackTarget(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("usage-primary", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("usage-primary", 403, "primary rejected", nil, nil)
		},
	}))
	client.Register(newFakeAdapter("usage-fallback", func(llm.Request) llm.Response {
		resp := agenttest.FinalResponse("fallback")
		resp.Usage = llm.Usage{InputTokens: 77, OutputTokens: 3, TotalTokens: 80}
		return resp
	}))
	primary := testOpenAICompatProfile("usage-primary", "primary", 0)
	fallback := testOpenAICompatProfile("usage-fallback", "fallback", 0)
	sess, err := NewSession(client, primary, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	sess.strategy = nil
	sess.cfg.ModelFallbacks = []string{"usage-fallback/fallback"}
	sess.resolveProfile = func(string) (*provider.Profile, error) { return fallback, nil }
	sess.contextMgr.RecordInputTokens(42, 0, "")

	modelResp, usedReq, _, usedProfile, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, primary, llm.Request{
		Provider: primary.ID(),
		Model:    primary.Model(),
		Messages: []llm.Message{llm.User("task")},
	}, nil, ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	sess.recordResponseUsage(modelResp.Response, usedReq, usedProfile)
	if got := sess.contextMgr.LastInputTokens(); got != 77 {
		t.Fatalf("fallback input tokens = %d, want 77", got)
	}

	// Preparing the next primary attempt retargets the manager. The fallback's
	// exact measurement must be invalidated rather than reused as primary data.
	sess.history = []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("next task"))}
	if _, err := sess.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings)); err != nil {
		t.Fatalf("prepare next primary request: %v", err)
	}
	if got := sess.contextMgr.LastInputTokens(); got != 0 {
		t.Fatalf("primary retarget kept fallback input tokens = %d, want 0", got)
	}
}

func TestSessionDeltaWithoutFullHistoryDoesNotDispatchModelFallback(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	primaryAdapter := newFakeErrAdapter("delta-primary", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("delta-primary", 403, "primary rejected", nil, nil)
		},
	})
	fallbackAdapter := newFakeAdapter("delta-fallback", func(llm.Request) llm.Response { return agenttest.FinalResponse("unsafe fallback") })
	client.Register(primaryAdapter)
	client.Register(fallbackAdapter)
	primary := testOpenAICompatProfile("delta-primary", "primary", 0)
	fallback := testOpenAICompatProfile("delta-fallback", "fallback", 0)
	sess := newSession(t, withClient(client), withProfile(primary), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	sess.cfg.ModelFallbacks = []string{"delta-fallback/fallback"}
	sess.resolveProfile = func(string) (*provider.Profile, error) { return fallback, nil }
	req := llm.Request{
		Provider:           primary.ID(),
		Model:              primary.Model(),
		Messages:           []llm.Message{llm.User("delta only")},
		HistoryMode:        llm.HistoryModeResponsesDelta,
		PreviousResponseID: "resp-anchor",
	}
	if _, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, primary, req, nil, "")); err == nil {
		t.Fatal("callModelWithFallback succeeded by relabeling delta messages as full history")
	}
	if got := len(primaryAdapter.Requests()); got != 1 {
		t.Fatalf("primary provider requests = %d, want 1", got)
	}
	if got := len(fallbackAdapter.Requests()); got != 0 {
		t.Fatalf("fallback provider requests = %d, want 0 without full history", got)
	}
}

func TestSessionContextBudgetCompactRetry(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := newFakeAdapter("budget-gw", func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "recovered") })
	client.Register(adapter)
	profile := testOpenAICompatProfile("budget-gw", "test", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(524_288)
	resolved.Caps.MaxOutputTokens = new(131_072)
	profile = profile.WithResolved(resolved)
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	drainSessionEvents(sess)
	sess.strategy = nil
	sess.contextMgr.RecordInputTokens(500_000, 0, "")
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if requests := adapter.Requests(); len(requests) != 1 {
		t.Fatalf("provider requests = %d, want 1 after one local recovery", len(requests))
	}
}

func TestSessionContextBudgetCompactRetryTerminalNoProgress(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := newFakeAdapter("budget-gw", func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "unexpected") })
	client.Register(adapter)
	profile := testOpenAICompatProfile("budget-gw", "test", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(100)
	resolved.Caps.MaxOutputTokens = new(8)
	profile = profile.WithResolved(resolved)
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	drainSessionEvents(sess)
	sess.strategy = nil
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded despite unrecoverable local budget")
	}
	if requests := adapter.Requests(); len(requests) != 0 {
		t.Fatalf("provider requests = %d, want 0 when both preparations fail", len(requests))
	}
}

func TestForceCompactForModelRecoveryAdjustsTurnHistoryBaseline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		baseline int
	}{
		{name: "subtracts shrink", baseline: 2},
		{name: "clamps at zero", baseline: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := compactSession(t)
			defer sess.Close()
			before := len(sess.history)
			sess.turnBoundaries.InFlight = tc.baseline

			sess.forceCompactForModelRecovery(context.Background())

			after := len(sess.history)
			shrink := before - after
			if shrink <= 0 {
				t.Fatalf("recovery compaction did not shrink history: %d -> %d", before, after)
			}
			want := max(0, tc.baseline-shrink)
			if got := sess.turnBoundaries.InFlight; got != want {
				t.Fatalf("replay.Boundaries.InFlight = %d after history shrank %d -> %d, want %d", got, before, after, want)
			}
		})
	}
}

func TestSessionContextBudgetProviderContextRetry(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := newFakeErrAdapter("budget-gw", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-gw", 413, "context length exceeded", nil, nil)
		},
		func(llm.Request) (llm.Response, error) { return agenttest.CommunicateResponse(true, "recovered"), nil },
	})
	client.Register(adapter)
	profile := testOpenAICompatProfile("budget-gw", "test", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(524_288)
	resolved.Caps.MaxOutputTokens = new(8_192)
	profile = profile.WithResolved(resolved)
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	drainSessionEvents(sess)
	sess.strategy = nil
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if requests := adapter.Requests(); len(requests) != 2 {
		t.Fatalf("provider requests = %d, want exactly one compacted retry", len(requests))
	}
}

func TestSessionContextBudgetProviderContextTerminal(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := newFakeErrAdapter("budget-gw", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-gw", 413, "context length exceeded", nil, nil)
		},
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-gw", 413, "context length exceeded", nil, nil)
		},
	})
	client.Register(adapter)
	profile := testOpenAICompatProfile("budget-gw", "test", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(524_288)
	resolved.Caps.MaxOutputTokens = new(8_192)
	profile = profile.WithResolved(resolved)
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	drainSessionEvents(sess)
	sess.strategy = nil
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded after second provider context error")
	}
	if requests := adapter.Requests(); len(requests) != 2 {
		t.Fatalf("provider requests = %d, want exactly one retry then terminal", len(requests))
	}
}

func TestSessionProviderContextRecoveryPrecedesConfiguredFallback(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	primary := newFakeErrAdapter("budget-primary", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-primary", 413, "context length exceeded", nil, nil)
		},
		func(llm.Request) (llm.Response, error) { return agenttest.CommunicateResponse(true, "recovered"), nil },
	})
	fallback := newFakeAdapter("budget-fallback", func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "fallback") })
	client.Register(primary)
	client.Register(fallback)
	profile := testOpenAICompatProfile("budget-primary", "primary", 0)
	fbProfile := testOpenAICompatProfile("budget-fallback", "fallback", 0)
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	drainSessionEvents(sess)
	sess.strategy = nil
	sess.cfg.ModelFallbacks = []string{"budget-fallback/fallback"}
	sess.resolveProfile = func(string) (*provider.Profile, error) { return fbProfile, nil }
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := len(primary.Requests()); got != 2 {
		t.Fatalf("primary requests = %d, want one context retry", got)
	}
	if got := len(fallback.Requests()); got != 0 {
		t.Fatalf("fallback requests = %d, want zero before primary recovery", got)
	}
}

func TestSessionProviderContextRecoverySecondErrorSkipsConfiguredFallback(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	primary := newFakeErrAdapter("budget-primary-terminal", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-primary-terminal", 413, "context length exceeded", nil, nil)
		},
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-primary-terminal", 413, "context length exceeded", nil, nil)
		},
	})
	fallback := newFakeAdapter("budget-fallback-terminal", func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "unexpected fallback") })
	client.Register(primary)
	client.Register(fallback)
	profile := testOpenAICompatProfile("budget-primary-terminal", "primary", 0)
	fbProfile := testOpenAICompatProfile("budget-fallback-terminal", "fallback", 0)
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	drainSessionEvents(sess)
	sess.strategy = nil
	sess.cfg.ModelFallbacks = []string{"budget-fallback-terminal/fallback"}
	sess.resolveProfile = func(string) (*provider.Profile, error) { return fbProfile, nil }
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded after second provider context error")
	}
	if got := len(primary.Requests()); got != 2 {
		t.Fatalf("primary requests = %d, want one retry then terminal", got)
	}
	if got := len(fallback.Requests()); got != 0 {
		t.Fatalf("fallback requests = %d, want zero after terminal primary context error", got)
	}
}

func TestSessionFallbackBudgetObservationBeforeClientAdmission(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	primary := newFakeErrAdapter("budget-observe-primary", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-observe-primary", 403, "primary rejected", nil, nil)
		},
	})
	fallback := newFakeAdapter("budget-observe-fallback", func(llm.Request) llm.Response { return agenttest.FinalResponse("fallback") })
	client.Register(primary)
	client.Register(fallback)
	var mu sync.Mutex
	var observed []llm.Request
	client.Use(llm.MiddlewareFunc{Complete: func(ctx context.Context, req llm.Request, next llm.CompleteFunc) (llm.Response, error) {
		mu.Lock()
		observed = append(observed, req)
		mu.Unlock()
		return next(ctx, req)
	}})
	primaryProfile := testOpenAICompatProfile("budget-observe-primary", "primary", 0)
	fallbackProfile := testOpenAICompatProfile("budget-observe-fallback", "fallback", 0)
	fallbackResolved := fallbackProfile.Resolved()
	fallbackResolved.Caps.ContextWindow = new(65_536)
	fallbackResolved.Caps.MaxOutputTokens = nil
	fallbackProfile = fallbackProfile.WithResolved(fallbackResolved)
	sess := newSession(t, withClient(client), withProfile(primaryProfile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	sess.strategy = nil
	sess.cfg.ModelFallbacks = []string{"budget-observe-fallback/fallback"}
	sess.resolveProfile = func(string) (*provider.Profile, error) { return fallbackProfile, nil }
	req := llm.Request{Provider: primaryProfile.ID(), Model: primaryProfile.Model(), Messages: []llm.Message{llm.User("task")}, MaxTokens: new(131_072)}
	if _, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, primaryProfile, req, nil, "")); err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(observed) != 2 {
		t.Fatalf("middleware observations = %d, want primary and fallback", len(observed))
	}
	got := observed[1]
	if got.Provider != fallbackProfile.ID() || got.Model != fallbackProfile.Model() {
		t.Fatalf("fallback handoff target = %s/%s, want %s/%s", got.Provider, got.Model, fallbackProfile.ID(), fallbackProfile.Model())
	}
	if got.MaxTokens == nil || *got.MaxTokens <= 0 || *got.MaxTokens > 65_536 {
		t.Fatalf("fallback handoff MaxTokens = %v, want positive allocation within fallback context", got.MaxTokens)
	}
}

func TestSessionFallbackRecomputesProviderSensitiveFullHistoryEstimate(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	primary := newFakeErrAdapter("budget-media-primary", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-media-primary", 403, "primary rejected", nil, nil)
		},
	})
	fallback := newFakeAdapter("budget-gemini", func(llm.Request) llm.Response { return agenttest.FinalResponse("fallback") })
	client.Register(primary)
	client.Register(fallback)
	primaryProfile := testOpenAICompatProfile("budget-media-primary", "gpt-primary", 0)
	fallbackProfile := testOpenAICompatProfile("budget-gemini", "gemini-test", 0)
	fallbackResolved := fallbackProfile.Resolved()
	fallbackResolved.Caps.ContextWindow = new(65_536)
	fallbackResolved.Caps.MaxOutputTokens = nil
	fallbackProfile = fallbackProfile.WithResolved(fallbackResolved)
	sess := newSession(t, withClient(client), withProfile(primaryProfile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	sess.strategy = nil
	sess.cfg.ModelFallbacks = []string{"budget-gemini/gemini-test"}
	sess.resolveProfile = func(string) (*provider.Profile, error) { return fallbackProfile, nil }
	fullHistory := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentImage, Image: &llm.ImageData{Data: task4LargePNG()}}}}}
	req := llm.Request{Provider: primaryProfile.ID(), Model: primaryProfile.Model(), Messages: fullHistory, MaxTokens: new(131_072), FullHistoryInputTokensEstimate: 100_000}
	if _, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, primaryProfile, req, fullHistory, "")); err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	requests := fallback.Requests()
	if len(requests) != 1 {
		t.Fatalf("fallback requests = %d, want one", len(requests))
	}
	if requests[0].FullHistoryInputTokensEstimate <= 0 || requests[0].FullHistoryInputTokensEstimate >= req.FullHistoryInputTokensEstimate {
		t.Fatalf("fallback full-history estimate = %d, want recomputed value below stale primary estimate %d", requests[0].FullHistoryInputTokensEstimate, req.FullHistoryInputTokensEstimate)
	}
	if requests[0].InputTokensEstimate != requests[0].FullHistoryInputTokensEstimate {
		t.Fatalf("fallback input/full estimates = %d/%d, want consistent full-history values", requests[0].InputTokensEstimate, requests[0].FullHistoryInputTokensEstimate)
	}
}

// The fallback request belongs to the fallback's row, so it carries that row's
// identity before anything prices it: the estimator keys on the resolved row
// together with the names the request carries, and the primary's names would
// claim a media family (here Google's 1032-token tile rule) the fallback never
// speaks and the generic fallback (258) does not.
func TestTheFallbackRequestStampsTheFallbacksIdentity(t *testing.T) {
	t.Parallel()
	fullHistory := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: task4LargePNG(), MediaType: "image/png"}},
	}}}
	primary := llm.Request{
		Provider: "google", Model: "gemini-3-pro", Messages: fullHistory,
		HistoryMode: llm.HistoryModeResponsesDelta,
	}
	fallback := registry.Resolved{Instance: "gateway", ModelID: "gateway-zz"}
	profile := testOpenAICompatProfile(fallback.Instance, fallback.ModelID, 0).WithResolved(fallback)
	sess := newSession(t, withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()

	got, _, ok := sess.responsesContinuationFallbackRequest(profile, primary, fullHistory, "")
	if !ok {
		t.Fatal("the round retained its full history, so the fallback request is constructible")
	}
	if got.Provider != fallback.Instance || got.Model != fallback.ModelID {
		t.Fatalf("fallback request identity = %s/%s, want %s/%s", got.Provider, got.Model, fallback.Instance, fallback.ModelID)
	}
	if got.InputTokensEstimate != 258 || got.FullHistoryInputTokensEstimate != 258 {
		t.Fatalf("fallback estimates = %d/%d, want 258/258: the fallback's own row carries no vendor facts, so the generic media fallback prices its image",
			got.InputTokensEstimate, got.FullHistoryInputTokensEstimate)
	}
}

func TestSessionAnchorRejectionRebudgetsFullHistoryRequest(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := newFakeErrAdapter("budget-anchor", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-anchor", 404, "previous response not found", map[string]any{"code": "previous_response_not_found"}, nil)
		},
		func(llm.Request) (llm.Response, error) { return agenttest.CommunicateResponse(true, "recovered"), nil },
	})
	client.Register(adapter)
	profile := testOpenAICompatProfile("budget-anchor", "gpt-anchor", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(20_000)
	resolved.Caps.MaxOutputTokens = new(1_000)
	profile = profile.WithResolved(resolved)
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	req := llm.Request{Provider: profile.ID(), Model: profile.Model(), Messages: []llm.Message{llm.User("delta")}, MaxTokens: new(1_000), HistoryMode: llm.HistoryModeResponsesDelta, PreviousResponseID: "resp-anchor", FullHistoryInputTokensEstimate: 18_000}
	fullHistory := []llm.Message{llm.User("small history")}
	if _, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, profile, req, fullHistory, "")); err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("anchor requests = %d, want rejected anchor plus recovery", len(requests))
	}
	if requests[0].HistoryMode != llm.HistoryModeResponsesDelta {
		t.Fatalf("primary HistoryMode = %q, want responses_delta", requests[0].HistoryMode)
	}
	if requests[1].HistoryMode != llm.HistoryModeFullHistoryFallback || requests[1].MaxTokens == nil || *requests[1].MaxTokens != 1_000 {
		t.Fatalf("anchor recovery request = mode %q max %v, want full-history fallback with max 1000", requests[1].HistoryMode, requests[1].MaxTokens)
	}
}

func TestSessionUnsafeFallbackSkippedBeforeLaterFallbackSucceeds(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	primary := newFakeErrAdapter("budget-chain-primary", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-chain-primary", 403, "primary rejected", nil, nil)
		},
	})
	unsafe := newFakeAdapter("budget-chain-unsafe", func(llm.Request) llm.Response { return agenttest.FinalResponse("must not run") })
	later := newFakeAdapter("budget-chain-later", func(llm.Request) llm.Response { return agenttest.FinalResponse("later fallback") })
	client.Register(primary)
	client.Register(unsafe)
	client.Register(later)
	primaryProfile := testOpenAICompatProfile("budget-chain-primary", "primary", 0)
	unsafeProfile := testOpenAICompatProfile("budget-chain-unsafe", "unsafe", 0)
	unsafeResolved := unsafeProfile.Resolved()
	unsafeResolved.Caps.ContextWindow = new(100)
	unsafeResolved.Caps.MaxOutputTokens = new(8)
	unsafeProfile = unsafeProfile.WithResolved(unsafeResolved)
	laterProfile := testOpenAICompatProfile("budget-chain-later", "later", 0)
	sess := newSession(t, withClient(client), withProfile(primaryProfile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	sess.cfg.ModelFallbacks = []string{"budget-chain-unsafe/unsafe", "budget-chain-later/later"}
	sess.resolveProfile = func(ref string) (*provider.Profile, error) {
		if strings.Contains(ref, "unsafe") {
			return unsafeProfile, nil
		}
		return laterProfile, nil
	}
	req := llm.Request{Provider: primaryProfile.ID(), Model: primaryProfile.Model(), Messages: []llm.Message{llm.User("task")}, MaxTokens: new(131_072)}
	if _, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, primaryProfile, req, nil, "")); err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	if got := len(unsafe.Requests()); got != 0 {
		t.Fatalf("unsafe fallback requests = %d, want zero", got)
	}
	if got := len(later.Requests()); got != 1 {
		t.Fatalf("later fallback requests = %d, want one", got)
	}
}

func TestSessionStreamTokenBudgetAdmissionMatchesComplete(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := &streamingAdapter{name: "budget-stream", streamErr: llm.ErrStreamUnsupported, completeResult: agenttest.FinalResponse("unexpected")}
	client.Register(adapter)
	profile := testOpenAICompatProfile("budget-stream", "glm-5", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(100)
	resolved.Caps.MaxOutputTokens = new(8)
	profile = profile.WithResolved(resolved)
	sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	req := llm.Request{Provider: profile.ID(), Model: profile.Model(), Messages: []llm.Message{llm.User("task")}, InputTokensEstimate: 100, MaxTokens: new(8)}
	if _, err := sess.callModel(context.Background(), llm.DefaultRetryPolicy(), sess.priceRoundRoute(profile, req), req, &model.Group{}); err == nil {
		t.Fatal("Stream succeeded despite local token-budget overflow")
	}
	if complete, stream := adapter.Counts(); complete != 0 || stream != 0 {
		t.Fatalf("adapter calls = complete %d stream %d, want zero", complete, stream)
	}
}

func TestSessionFallbackContextRecoveryPrecedesLaterFallback(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	primary := newFakeErrAdapter("budget-round2-primary", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-round2-primary", 403, "primary rejected", nil, nil)
		},
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-round2-primary", 403, "primary rejected", nil, nil)
		},
	})
	fallbackA := newFakeErrAdapter("budget-round2-fallback-a", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-round2-fallback-a", 413, "context length exceeded", nil, nil)
		},
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-round2-fallback-a", 413, "context length exceeded", nil, nil)
		},
	})
	fallbackB := newFakeAdapter("budget-round2-fallback-b", func(llm.Request) llm.Response { return agenttest.FinalResponse("must not bypass context recovery") })
	client.Register(primary)
	client.Register(fallbackA)
	client.Register(fallbackB)
	primaryProfile := testOpenAICompatProfile("budget-round2-primary", "primary", 0)
	fallbackAProfile := testOpenAICompatProfile("budget-round2-fallback-a", "fallback-a", 0)
	fallbackBProfile := testOpenAICompatProfile("budget-round2-fallback-b", "fallback-b", 0)
	sess := newSession(t, withClient(client), withProfile(primaryProfile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	drainSessionEvents(sess)
	sess.strategy = nil
	sess.cfg.ModelFallbacks = []string{"budget-round2-fallback-a/fallback-a", "budget-round2-fallback-b/fallback-b"}
	sess.resolveProfile = func(ref string) (*provider.Profile, error) {
		switch {
		case strings.Contains(ref, "fallback-a"):
			return fallbackAProfile, nil
		case strings.Contains(ref, "fallback-b"):
			return fallbackBProfile, nil
		default:
			return primaryProfile, nil
		}
	}
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded after second fallback context error")
	}
	if got := len(primary.Requests()); got != 2 {
		t.Fatalf("primary requests = %d, want two primary attempts around one outer recovery", got)
	}
	if got := len(fallbackA.Requests()); got != 2 {
		t.Fatalf("fallback A requests = %d, want one per bounded primary attempt", got)
	}
	if got := len(fallbackB.Requests()); got != 0 {
		t.Fatalf("fallback B requests = %d, want zero after fallback A context errors", got)
	}
}

func TestSessionFallbackNonContextErrorContinuesConfiguredChain(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	primary := newFakeErrAdapter("budget-round2-chain-primary", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-round2-chain-primary", 403, "primary rejected", nil, nil)
		},
	})
	fallbackA := newFakeErrAdapter("budget-round2-chain-a", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("budget-round2-chain-a", 404, "fallback unavailable", nil, nil)
		},
	})
	fallbackB := newFakeAdapter("budget-round2-chain-b", func(llm.Request) llm.Response { return agenttest.FinalResponse("ordinary fallback") })
	client.Register(primary)
	client.Register(fallbackA)
	client.Register(fallbackB)
	primaryProfile := testOpenAICompatProfile("budget-round2-chain-primary", "primary", 0)
	fallbackAProfile := testOpenAICompatProfile("budget-round2-chain-a", "fallback-a", 0)
	fallbackBProfile := testOpenAICompatProfile("budget-round2-chain-b", "fallback-b", 0)
	sess := newSession(t, withClient(client), withProfile(primaryProfile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	sess.strategy = nil
	sess.cfg.ModelFallbacks = []string{"budget-round2-chain-a/fallback-a", "budget-round2-chain-b/fallback-b"}
	sess.resolveProfile = func(ref string) (*provider.Profile, error) {
		if strings.Contains(ref, "chain-a") {
			return fallbackAProfile, nil
		}
		return fallbackBProfile, nil
	}
	req := llm.Request{Provider: primaryProfile.ID(), Model: primaryProfile.Model(), Messages: []llm.Message{llm.User("task")}, MaxTokens: new(131_072)}
	if _, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, primaryProfile, req, nil, "")); err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	if got := len(fallbackA.Requests()); got != 1 {
		t.Fatalf("fallback A requests = %d, want one ordinary permanent-error attempt", got)
	}
	if got := len(fallbackB.Requests()); got != 1 {
		t.Fatalf("fallback B requests = %d, want one after ordinary fallback A error", got)
	}
}

func task4LargePNG() []byte {
	var out bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 1024, 1024))
	if err := png.Encode(&out, img); err != nil {
		panic(err)
	}
	return out.Bytes()
}

// The continuation estimates ride the request into admission and pressure
// accounting, so they must bill the target the request will actually dispatch
// to. A gateway instance whose resolved row replays unsigned thinking text has no
// name marker for the name rule to read, so the name-based estimator undercounts
// every request the session plans; and the planning pass hands over the profile it
// built the request with, so a model switch landing between planning and dispatch
// cannot pair one model's request with another model's billing rules.
func TestSessionContinuationShadowEstimateUsesTheHandedProfile(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "thinking-gw"})
	requestProfile := testOpenAICompatProfile("thinking-gw", "gateway-zz", 0)
	resolved := requestProfile.Resolved()
	resolved.Protocol = registry.ProtocolOpenAIChat
	resolved.Caps.ThinkingAsText = new(true)
	requestProfile = requestProfile.WithResolved(resolved)

	// The session's live profile is the row that does NOT replay unsigned
	// thinking: the estimate has to follow the handed profile, not this one.
	sessionProfile := testOpenAICompatProfile("thinking-gw", "gateway-zz", 0)
	liveRow := sessionProfile.Resolved()
	liveRow.Caps.ThinkingAsText = nil
	liveRow.Caps.Reasoning = new(false)
	sessionProfile = sessionProfile.WithResolved(liveRow)
	sess := newSession(t, withClient(client), withProfile(sessionProfile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()

	req := llm.Request{
		Provider: requestProfile.ID(),
		Model:    requestProfile.Model(),
		Messages: []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "the visible answer"},
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: strings.Repeat("unsigned reasoning text ", 40)}},
		}}},
	}
	// Control: the three rules disagree here, so the assertion below can only pass
	// when the handed row decided. The name rule sees no vendor marker and bills
	// the thinking part at nothing, and the live row's adapter drops it.
	resolvedTokens := llm.EstimateInputTokensForResolved(resolved, req).Tokens
	nameTokens := llm.EstimateInputTokens(req).Tokens
	liveTokens := llm.EstimateInputTokensForResolved(liveRow, req).Tokens
	if resolvedTokens <= nameTokens || resolvedTokens == liveTokens {
		t.Fatalf("control: handed row %d must exceed the name rule %d and the live row %d", resolvedTokens, nameTokens, liveTokens)
	}

	got := sess.applyResponsesContinuationShadowEstimate(sess.priceRoundRoute(requestProfile, req), req)
	if got.InputTokensEstimate != resolvedTokens {
		t.Fatalf("InputTokensEstimate = %d, want the handed profile's estimate %d (the name rule would bill %d, the live row %d)",
			got.InputTokensEstimate, resolvedTokens, nameTokens, liveTokens)
	}
	// The shadow estimate feeds the full-history reading, so it has to follow the
	// same handed profile: it is the reading admission compares against.
	if got.FullHistoryInputTokensEstimate != resolvedTokens {
		t.Fatalf("FullHistoryInputTokensEstimate = %d, want the handed profile's estimate %d",
			got.FullHistoryInputTokensEstimate, resolvedTokens)
	}
}
