package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/google" // the round prepares through the real Gemini builder
	"primeradiant.com/evener/llm/registry"
)

// ── Model budget allocation ──────────────────────────────────────────────────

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

// Resource regression and benchmark for the per-round request-history snapshot.
//
// A preparation expands s.history from locked snapshots taken while preparing
// it: one for each fold attempt, and the final HistoryExpand snapshot both paths
// take before expansion. It must not also clone the published history into a
// copy nothing reads. This file pins the request's contents and ordering across
// large text-only histories and holds the per-preparation allocation below a
// literal ceiling placed between a copy-free preparation and one that also makes
// that dead copy, so a publish pass that hands its caller the copy fails here.
//
// The fixture runs the real Session and the real preparation path against the
// scripted adapter already used by BenchmarkNewSession. No provider call is
// made and no session internals are mocked.

// requestHistoryBudgetTurns is the fixture size the allocation budget is
// calibrated on. Its text-only turns are large enough that one dead shallow
// copy of s.history is a measurable share of a preparation.
const requestHistoryBudgetTurns = 1024

var requestHistoryFixtureTurns = []int{256, requestHistoryBudgetTurns}

// maxRequestHistoryBytesPerPreparation is the frozen ceiling for one
// preparation of the 1,024-turn fixture. It must sit above the largest
// copy-free preparation and below the smallest copy-bearing one, so that
// reintroducing the dead shallow copy of s.history (1,024 turns *
// unsafe.Sizeof(schema.Turn{}) bytes) fails here while healthy preparations
// pass. The ceiling is PER LANE because the race detector's instrumentation
// adds real allocation to the same code path and moves the whole distribution
// up, so each build's ceiling must independently clear the required margins.
//
// Re-measured on 2026-11-22 with the minimum-of-rounds estimator, copy-free
// preparations are 1,148,776 on the plain lane and 1,218,568-1,225,720 under
// -race, and copy-bearing preparations are 2,008,936 and 2,082,232-2,084,968
// (the copy is 1,024 * unsafe.Sizeof(schema.Turn{}) = 860,160 bytes). The copy
// grew 16,384 from the 843,776 the fixture saw on 2026-11-17 because
// schema.Turn gained the 16-byte ResponseContextBoundary field (#6734 Path 4),
// and a copy-free preparation grows with the history slice the same way. Main
// had also drifted up from its 2026-11-17 reading in the meantime, so the
// previous 1,425,000 was already nearly spent: on origin/main at 2026-11-22 a
// 843,776-byte copy met copy-free readings of 1,206,296-1,207,512, only
// 6.5-7.8 KB above the quarter-copy minimum the test below requires.
// Both literals therefore move to the midpoint of their own lane's feasible
// band today: 1,575,000 sits 426,224 above the plain copy-free reading and
// 433,936 below its copy-bearing partner, while 1,650,000 sits 424,280 and
// 432,232 clear of the race lane's. Each ceiling keeps the half-copy margin
// this design wants on both sides, and the regression test still requires a
// quarter copy as its minimum.
//
// The two lanes are calibrated separately because they move separately: on
// 2026-11-22 the race detector's instrumentation put the race reading about
// 77,000 above the plain one. A change that moves one lane alone must not
// silently move the other.
//
// The margins are a fraction of the copy rather than the copy's own size
// because the gap between a copy-free preparation and its copy-bearing partner
// is 860,160 bytes (the copy itself): a ceiling at the midpoint of the two
// readings holds half a copy on each side, and the regression test below
// requires a quarter copy on each side as its minimum.
//
// Both literals are deliberate: do not derive them from the implementation
// under test.
const (
	maxRequestHistoryBytesPerPreparationPlain int64 = 1_575_000
	maxRequestHistoryBytesPerPreparationRace  int64 = 1_650_000
)

// maxRequestHistoryBytesPerPreparation is this lane's ceiling. -race is
// detected through the package's existing raceDetectorEnabled const so the
// two lanes cannot silently share one number again.
func maxRequestHistoryBytesPerPreparation() int64 {
	if raceDetectorEnabled {
		return maxRequestHistoryBytesPerPreparationRace
	}
	return maxRequestHistoryBytesPerPreparationPlain
}

// requestHistoryPayload is the unique body of fixture turn i. It survives
// expansion and request construction verbatim, so an in-order scan of the
// projected messages proves every turn reached the request.
func requestHistoryPayload(i int) string {
	return fmt.Sprintf("fixture-turn-%04d-payload", i)
}

// requestHistoryLane selects whether the fixture keeps the session's own
// context strategy, which is the only difference between the two lanes: with it
// every preparation runs the per-request fold pass, without it preparation takes
// the no-fold path.
type requestHistoryLane bool

const (
	requestHistoryNoFoldLane requestHistoryLane = false
	requestHistoryFoldLane   requestHistoryLane = true
)

// newRequestHistoryPreparationSession builds a real Session on an isolated
// temporary state directory and replaces its history with text-only fixture
// turns. The missing personal AGENTS.md keeps ambient instructions out of the
// fixture. One preparation runs before returning, so every measurement lane
// starts from a settled projection instead of each caller hand-rolling its own
// warm-up.
//
// On the fold lane that warm-up runs the per-request fold pass over a history
// nothing can fold. The pass must leave the resident history alone: publishing
// an unchanged fold would replace it and advance historyRevision, invalidating
// the very measurements and estimate memos this lane exists to bound.
func newRequestHistoryPreparationSession(tb testing.TB, turns int, lane requestHistoryLane) *Session {
	tb.Helper()
	s, err := NewSession(benchClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(tb.TempDir()), SessionConfig{
		StateDir:         tb.TempDir(),
		AgentsDocPath:    filepath.Join(tb.TempDir(), "no-personal-AGENTS.md"),
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		tb.Fatalf("NewSession: %v", err)
	}
	tb.Cleanup(s.Close)
	if !bool(lane) {
		s.strategy = nil
	} else if s.strategy == nil {
		tb.Fatalf("NewSession built no context strategy: the fold lane would measure the no-fold path")
	}
	s.mu.Lock()
	s.history = make([]schema.Turn, 0, turns)
	for i := range turns {
		s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(requestHistoryPayload(i))))
	}
	s.mu.Unlock()
	publicationsBefore := requestHistoryFoldPublications(tb, s)
	s.mu.Lock()
	revisionBefore := s.historyRevision
	s.mu.Unlock()
	prepareRequestHistoryRound(tb, s)
	if lane {
		if after := requestHistoryFoldPublications(tb, s); after != publicationsBefore {
			tb.Fatalf("fold lane published an unchanged preparation: publication revision %d before the warm-up preparation and %d after it", publicationsBefore, after)
		}
		s.mu.Lock()
		revisionAfter := s.historyRevision
		s.mu.Unlock()
		if revisionAfter != revisionBefore {
			tb.Fatalf("fold lane moved historyRevision across an unchanged preparation: %d before the warm-up preparation and %d after it", revisionBefore, revisionAfter)
		}
	}
	return s
}

// requestHistoryFoldPublications reports the revision of the newest fold
// publication, the counter publishFoldTransaction stamps under s.mu when a fold
// publishes. It is zero until a fold publishes.
func requestHistoryFoldPublications(tb testing.TB, s *Session) int {
	tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newestPublishedFoldRevision
}

// prepareRequestHistoryRound runs one real preparation and returns the
// projected history and the request it built.
func prepareRequestHistoryRound(tb testing.TB, s *Session) ([]llm.Message, llm.Request) {
	tb.Helper()
	var timings events.RoundTimings
	prepared, err := s.prepareModelRequestWithError(context.Background(), 0, &timings)
	history, req := prepared.history, prepared.request
	if err != nil {
		tb.Fatalf("prepareModelRequestWithError: %v", err)
	}
	return history, req
}

// requestHistorySourceTexts copies the live source history's message texts
// under the session lock.
func requestHistorySourceTexts(t *testing.T, s *Session) []string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return turnTexts(s.history)
}

// requestHistorySourceSnapshot captures a complete representation of the live
// source history under the session lock. Message text alone says nothing about
// turn kind, identity, provenance, timestamps, roles, tool-call IDs or
// content-part structure, so preservation is proved against these bytes.
func requestHistorySourceSnapshot(t *testing.T, s *Session) []byte {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot, err := json.Marshal(s.history)
	if err != nil {
		t.Fatalf("marshal source history: %v", err)
	}
	return snapshot
}

// assertRequestHistoryPayloadsInOrder requires every fixture payload to appear
// in fixture order in the projected messages.
func assertRequestHistoryPayloadsInOrder(t *testing.T, projected []llm.Message, turns int) {
	t.Helper()
	next := 0
	for _, message := range projected {
		if next == turns {
			break
		}
		if message.Text() == requestHistoryPayload(next) {
			next++
		}
	}
	if next != turns {
		t.Fatalf("projected messages reached fixture payload %d of %d: fixture turns are missing from the request or out of order", next, turns)
	}
}

// assertPreparedRequestHistory checks one preparation's outputs against the
// fixture and against the settled source history captured before it. It is
// shared by both fixture sizes and runs outside any allocation measurement.
func assertPreparedRequestHistory(t *testing.T, s *Session, history []llm.Message, req llm.Request, settledTexts []string, settledSnapshot []byte, turns int) {
	t.Helper()
	assertRequestHistoryPayloadsInOrder(t, history, turns)
	assertRequestHistoryPayloadsInOrder(t, req.Messages, turns)
	if got := requestHistorySourceTexts(t, s); !slices.Equal(got, settledTexts) {
		t.Fatalf("preparation mutated the source history text (len %d, want %d)", len(got), len(settledTexts))
	}
	if got := requestHistorySourceSnapshot(t, s); !bytes.Equal(got, settledSnapshot) {
		t.Fatalf("preparation mutated the complete source history: its text is unchanged, but turn kind, identity, provenance, timestamp, role or content structure changed")
	}
}

// measureRequestHistoryBytesPerPreparation returns the smallest raw allocation
// observed across the measurement rounds of one preparation.
//
// TotalAlloc is a process-global counter, so in a full test binary on a loaded
// runner any concurrent background allocation lands inside a measured window.
// Background can only add bytes to a window: nothing outside the preparation
// makes a preparation allocate less. The minimum over several rounds is
// therefore the round least contaminated by background, and it is an upper
// bound on the bytes truly attributable to one preparation. Crucially it needs
// no assumption about the background's rate. The estimator this replaced
// subtracted a busy-waiting control window of the preparation's own length,
// which cancels a background only when that background delivers the same rate
// in both windows. It does not when another process competes for cores: the OS
// decides when a churner runs, so its delivered rate differs between the two
// windows and the subtraction leaves churn in the attributed figure. That was
// the flake in #6086, and no window length or control window can repair it,
// because the rate difference is not a property of this process.
//
// A background present in every round still contributes its share of the
// least-loaded round, since no estimator can subtract bytes it cannot
// distinguish from the preparation. Callers therefore keep this measurement
// serial (the // Serial: comments below) so the package's other tests inject no
// allocation into these windows, and the budget below keeps headroom for one
// round's share of a hostile background.
//
// The minimum is also the safe direction for the budget: it cannot understate a
// preparation, so a reintroduced dead copy cannot slip under the ceiling. Each
// ceiling's teeth are pinned separately, by
// TestPrepareModelRequestHistoryCeilingCatchesDeadCopy and
// TestPrepareModelRequestHistoryFoldCeilingCatchesHistoryCopy.

// requestHistoryMeasurementRounds is the round count the helper's minimum is
// designed around.
const requestHistoryMeasurementRounds = 5

func measureRequestHistoryBytesPerPreparation(t *testing.T, s *Session) int64 {
	t.Helper()
	return measureRequestHistoryBytesAttributableToPreparation(t, func(int) {
		prepareRequestHistoryRound(t, s)
	})
}

// measureRequestHistoryBytesAttributableToPreparation is the estimator over an
// injectable round. The seam exists so a test can pin the attribution with a
// round it pollutes itself, deterministically, instead of waiting for a loaded
// host to produce the same shape by chance; see
// TestPrepareModelRequestHistoryAttributionIgnoresSparseBackground.
func measureRequestHistoryBytesAttributableToPreparation(t *testing.T, round func(round int)) int64 {
	t.Helper()
	var quietest int64
	for i := range requestHistoryMeasurementRounds {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		round(i)
		runtime.ReadMemStats(&after)
		if delta := int64(after.TotalAlloc - before.TotalAlloc); i == 0 || delta < quietest {
			quietest = delta
		}
	}
	return quietest
}

// requestHistoryDeadCopyBytes is one shallow copy of the budget fixture's
// history: the bytes a preparation adds when it clones the resident slice and
// discards the clone unread.
func requestHistoryDeadCopyBytes() int64 {
	return int64(requestHistoryBudgetTurns) * int64(unsafe.Sizeof(schema.Turn{}))
}

// measureRequestHistoryBytesWithDeadCopy measures one preparation of the
// session's lane. With copyBearing the round also makes the dead copy a
// preparation must not make: s.history cloned under s.mu and discarded unread,
// one full resident-history copy rather than an arbitrary allocation of the same
// size.
func measureRequestHistoryBytesWithDeadCopy(t *testing.T, s *Session, copyBearing bool) int64 {
	t.Helper()
	return measureRequestHistoryBytesAttributableToPreparation(t, func(int) {
		prepareRequestHistoryRound(t, s)
		if copyBearing {
			s.mu.Lock()
			dead := append([]schema.Turn(nil), s.history...)
			s.mu.Unlock()
			_ = dead
		}
	})
}

// assertRequestHistoryCeilingHasTeeth requires a lane's ceiling to sit between a
// copy-free and a copy-bearing measurement of one preparation, with a quarter of
// the dead copy as margin on each side: the ceiling clears a healthy preparation
// and catches one that also makes the copy, and each gap is a real share of the
// copy rather than a few bytes of noise. A quarter copy is the minimum margin
// this requires, not the most a ceiling can hold: a lane's two readings sit one
// copy apart, so a ceiling at their midpoint leaves half a copy on each side.
func assertRequestHistoryCeilingHasTeeth(t *testing.T, free, bearing, ceiling, deadCopyBytes int64) {
	t.Helper()
	if free >= ceiling {
		t.Fatalf("copy-free preparation measured %d at or over the ceiling %d: the ceiling does not clear a healthy preparation in this lane", free, ceiling)
	}
	if bearing <= ceiling {
		t.Fatalf("copy-bearing preparation measured %d at or under the ceiling %d: reintroducing the dead copy would pass", bearing, ceiling)
	}
	minMargin := deadCopyBytes / 4
	if margin := bearing - ceiling; margin < minMargin {
		t.Fatalf("only %d bytes between the ceiling %d and the copy-bearing measurement %d, want at least %d (a quarter of the dead copy)", margin, ceiling, bearing, minMargin)
	}
	if margin := ceiling - free; margin < minMargin {
		t.Fatalf("only %d bytes between the copy-free measurement %d and the ceiling %d, want at least %d (a quarter of the dead copy)", margin, free, ceiling, minMargin)
	}
}

// TestPrepareModelRequestHistoryAllocationBudget pins that a preparation
// carries each fixture payload into the request in order and leaves the
// complete source history unchanged, then requires the 1,024-turn preparation
// to stay under a ceiling placed between the copy-free and copy-bearing
// implementations. Content assertions run before the budget assertion so a
// failing baseline demonstrates valid behavior alongside excess allocation.
// Serial: it measures process-global TotalAlloc, and allocations from
// concurrently running tests would land inside every window it measures.
func TestPrepareModelRequestHistoryAllocationBudget(t *testing.T) {
	for _, turns := range requestHistoryFixtureTurns {
		t.Run(fmt.Sprintf("%d turns", turns), func(t *testing.T) {
			s := newRequestHistoryPreparationSession(t, turns, requestHistoryNoFoldLane)

			// The session arrives settled; this is the assertion round: source
			// stability across the settle and this round, and this round's
			// outputs asserted, before measuring.
			settledTexts := requestHistorySourceTexts(t, s)
			settledSnapshot := requestHistorySourceSnapshot(t, s)
			history, req := prepareRequestHistoryRound(t, s)
			assertPreparedRequestHistory(t, s, history, req, settledTexts, settledSnapshot, turns)

			if turns != requestHistoryBudgetTurns {
				return
			}
			bytesPerPreparation := measureRequestHistoryBytesPerPreparation(t, s)
			removable := requestHistoryDeadCopyBytes()
			t.Logf("attributable bytes per preparation %d, removable dead copy %d, budget %d", bytesPerPreparation, removable, maxRequestHistoryBytesPerPreparation())
			if bytesPerPreparation >= maxRequestHistoryBytesPerPreparation() {
				t.Fatalf("bytes per preparation %d, budget %d", bytesPerPreparation, maxRequestHistoryBytesPerPreparation())
			}
		})
	}
}

// TestPrepareModelRequestHistoryCeilingCatchesDeadCopy pins the bound's
// teeth independently of the assertion that consumes it: a preparation that
// also makes the dead shallow copy of s.history must measure over this
// lane's ceiling, with real margin, while a copy-free preparation stays
// under it. The budget test itself can only fail when the copy is
// reintroduced into production code; this test fails if the ceiling is ever
// moved to where the copy would slip under it, or down past a healthy
// preparation. It measures both shapes back to back on one fixture, so the
// margin is a ratio of two readings from the same process rather than a
// comparison against a number in a comment.
// Serial: it measures process-global TotalAlloc, like its siblings.
func TestPrepareModelRequestHistoryCeilingCatchesDeadCopy(t *testing.T) {
	s := newRequestHistoryPreparationSession(t, requestHistoryBudgetTurns, requestHistoryNoFoldLane)
	deadCopyBytes := requestHistoryDeadCopyBytes()
	free := measureRequestHistoryBytesWithDeadCopy(t, s, false)
	bearing := measureRequestHistoryBytesWithDeadCopy(t, s, true)
	ceiling := maxRequestHistoryBytesPerPreparation()
	t.Logf("copy-free %d, copy-bearing %d, dead copy %d, ceiling %d, race %v", free, bearing, deadCopyBytes, ceiling, raceDetectorEnabled)
	assertRequestHistoryCeilingHasTeeth(t, free, bearing, ceiling, deadCopyBytes)
}

// TestPrepareModelRequestHistoryAttributionIgnoresSparseBackground pins the
// estimator's attribution against #6086's mechanism deterministically, with no
// dependence on how a loaded host schedules a churner.
//
// The measurement's job is to report the bytes one preparation allocates. It
// cannot see who allocated them, so background that lands inside a measured
// round is indistinguishable from the preparation's own bytes. The estimator
// this test was written against subtracted an equal-length busy-waiting control
// window and took the median of the differences, which cancels a background
// only when the background delivers the same rate in both windows. When another
// process competes for cores, the OS decides when the churner runs, so the rate
// differs window to window and the subtraction leaves churn in the figure.
//
// The round below is a stand-in for a preparation, not the preparation itself
// (the budget test measures that): it allocates a fixed, known number of bytes,
// and in three of the five rounds it also allocates a fixed, known background
// block, synchronously inside the round, so the pollution is a certainty rather
// than a scheduler outcome. Because the block lands inside the round, the control
// window the old estimator measured afterwards is clean and subtracts nothing:
// that estimator reports the polluted majority, which is exactly the recorded
// failure's shape (1,810,064 over a quiet 1,614,848). Three of five rounds is
// the majority a median lands on; the estimator's minimum has two clean rounds
// to report instead.
//
// Serial: it measures process-global TotalAlloc, like its siblings.
func TestPrepareModelRequestHistoryAttributionIgnoresSparseBackground(t *testing.T) {
	const (
		preparationBytes = 1 << 20
		backgroundBytes  = 512 << 10
		// backgroundFromRound is the first round that carries background. The
		// three polluted rounds are a majority of requestHistoryMeasurementRounds.
		backgroundFromRound = 2
	)
	attributed := measureRequestHistoryBytesAttributableToPreparation(t, func(round int) {
		size := preparationBytes
		if round >= backgroundFromRound {
			size += backgroundBytes
		}
		sink = make([]byte, size)
	})
	t.Logf("attributed %d for a %d-byte preparation with %d bytes of background in rounds %d onward of %d, race %v",
		attributed, preparationBytes, backgroundBytes, backgroundFromRound, requestHistoryMeasurementRounds, raceDetectorEnabled)
	// The attribution must be a clean round's figure, so background that lands
	// in most rounds cannot inflate it. An estimator that reports the polluted
	// majority reads preparationBytes+backgroundBytes here. The bound sits
	// halfway between the clean and the polluted reading rather than at the
	// polluted one, because memstats-read jitter moves a reading by tens to
	// hundreds of bytes: a bound at the polluted value would let a slightly
	// under-reading polluted estimator pass.
	if attributed >= preparationBytes+backgroundBytes/2 {
		t.Fatalf("attributed %d bytes to a %d-byte preparation: %d bytes of background from %d of %d rounds were counted as the preparation's own",
			attributed, preparationBytes, backgroundBytes, requestHistoryMeasurementRounds-backgroundFromRound, requestHistoryMeasurementRounds)
	}
	// It must also not understate: every round held at least the preparation.
	if attributed < preparationBytes {
		t.Fatalf("attributed %d bytes to a %d-byte preparation: the estimator reported less than the preparation allocated", attributed, preparationBytes)
	}
}

// sink gives the estimator test's buffers a package-level home so each
// allocation escapes to the heap and reaches the allocator; a buffer the
// compiler could keep on the stack would add nothing to TotalAlloc.
var sink []byte

// BenchmarkPrepareModelRequestHistory measures one real preparation for both
// fixture sizes, including expansion, request construction, continuation
// planning and token budgeting.
func BenchmarkPrepareModelRequestHistory(b *testing.B) {
	for _, turns := range requestHistoryFixtureTurns {
		b.Run(strconv.Itoa(turns), func(b *testing.B) {
			s := newRequestHistoryPreparationSession(b, turns, requestHistoryNoFoldLane)
			var timings events.RoundTimings
			b.ReportAllocs()
			for b.Loop() {
				if _, err := s.prepareModelRequestWithError(context.Background(), 0, &timings); err != nil {
					b.Fatalf("prepareModelRequestWithError: %v", err)
				}
			}
		})
	}
}

// BenchmarkPrepareModelRequestHistoryFold measures one real preparation with
// the fold pass enabled, the lane a configured strategy runs. Pressure stays far
// below the checkpoint threshold, so the fold folds nothing and makes no
// summarizer call: what remains is the pass this lane measures — the history
// snapshot, the hydration of its stubs (none in this fixture), and the decision
// that there is nothing to install.
func BenchmarkPrepareModelRequestHistoryFold(b *testing.B) {
	for _, turns := range requestHistoryFixtureTurns {
		b.Run(strconv.Itoa(turns), func(b *testing.B) {
			s := newRequestHistoryPreparationSession(b, turns, requestHistoryFoldLane)
			var timings events.RoundTimings
			b.ReportAllocs()
			for b.Loop() {
				if _, err := s.prepareModelRequestWithError(context.Background(), 0, &timings); err != nil {
					b.Fatalf("prepareModelRequestWithError: %v", err)
				}
			}
		})
	}
}

// maxRequestFoldHistoryBytesPerPreparation* is the frozen ceiling for one
// fold-lane preparation of the 1,024-turn fixture, the lane a session with a
// configured context strategy runs. It must sit above the copy-free preparation
// and below the copy-bearing one by at least a quarter of the copy itself, so
// reintroducing the copy fails here while a healthy preparation passes. Its
// teeth are pinned directly by
// TestPrepareModelRequestHistoryFoldCeilingCatchesHistoryCopy; do not derive
// the literal from the implementation under test.
//
// Measured on 2026-11-21 with the minimum-of-rounds estimator, after the fold
// path's own allocation had grown past the 2026-11-18 calibration: copy-free
// preparations are 1,978,104 on the plain lane and 2,058,168 under -race on a
// loaded shard, and copy-bearing preparations are 2,821,880 and 2,895,840.
// Each literal sits at its lane's midpoint, leaving about half a copy on each
// side: plain clears copy-free by 421,896 and stays 421,880 below copy-bearing,
// while -race clears the loaded copy-free reading by 418,832 and stays 418,840
// below copy-bearing. A reintroduced resident-history copy therefore still fails both
// bounds.
const maxRequestFoldHistoryBytesPerPreparationPlain int64 = 2_400_000

// maxRequestFoldHistoryBytesPerPreparationRace is the same bound for the race
// lane. The literals stay separate for the same per-lane reason as
// maxRequestHistoryBytesPerPreparation*: a change that moves one lane cannot
// silently move the other.
const maxRequestFoldHistoryBytesPerPreparationRace int64 = 2_477_000

// maxRequestFoldHistoryBytesPerPreparation is this lane's ceiling; -race is
// detected through the package's existing raceDetectorEnabled const.
func maxRequestFoldHistoryBytesPerPreparation() int64 {
	if raceDetectorEnabled {
		return maxRequestFoldHistoryBytesPerPreparationRace
	}
	return maxRequestFoldHistoryBytesPerPreparationPlain
}

// TestPrepareModelRequestHistoryFoldAllocationBudget pins that a preparation on
// the fold lane carries every fixture payload into the request in order, leaves
// the complete source history unchanged, and stays under a ceiling placed between
// a copy-free preparation and one that also clones the resident history. The
// fixture's warm-up asserts the lane's unchanged history stays unpublished, so a
// stray publication cannot leave this test measuring work the pass must not do.
// Serial: it measures process-global TotalAlloc, and allocations from
// concurrently running tests would land inside every window it measures.
func TestPrepareModelRequestHistoryFoldAllocationBudget(t *testing.T) {
	s := newRequestHistoryPreparationSession(t, requestHistoryBudgetTurns, requestHistoryFoldLane)

	// The session arrives settled; this is the assertion round: source stability
	// across the settle and this round, and this round's outputs asserted, before
	// measuring.
	settledTexts := requestHistorySourceTexts(t, s)
	settledSnapshot := requestHistorySourceSnapshot(t, s)
	history, req := prepareRequestHistoryRound(t, s)
	assertPreparedRequestHistory(t, s, history, req, settledTexts, settledSnapshot, requestHistoryBudgetTurns)

	bytesPerPreparation := measureRequestHistoryBytesPerPreparation(t, s)
	removable := requestHistoryDeadCopyBytes()
	t.Logf("fold-lane bytes per preparation %d, dead history copy %d, budget %d, race %v",
		bytesPerPreparation, removable, maxRequestFoldHistoryBytesPerPreparation(), raceDetectorEnabled)
	if bytesPerPreparation >= maxRequestFoldHistoryBytesPerPreparation() {
		t.Fatalf("fold-lane bytes per preparation %d, budget %d", bytesPerPreparation, maxRequestFoldHistoryBytesPerPreparation())
	}
}

// TestPrepareModelRequestHistoryFoldCeilingCatchesHistoryCopy pins the bound's
// teeth independently of the assertion that consumes it: a preparation that also
// makes the dead shallow copy of the resident history must measure over this
// lane's ceiling, with real margin, while a copy-free preparation stays under
// it. The copy reproduced here is one full resident-history clone, discarded
// unread, so the margin is a ratio of two readings from one process rather than
// a number in a comment. The budget test itself can only fail when such a copy
// is reintroduced into production code; this test fails if the ceiling is ever
// moved to where that copy would slip under it.
// Serial: it measures process-global TotalAlloc, like its siblings.
func TestPrepareModelRequestHistoryFoldCeilingCatchesHistoryCopy(t *testing.T) {
	s := newRequestHistoryPreparationSession(t, requestHistoryBudgetTurns, requestHistoryFoldLane)
	deadCopyBytes := requestHistoryDeadCopyBytes()
	free := measureRequestHistoryBytesWithDeadCopy(t, s, false)
	bearing := measureRequestHistoryBytesWithDeadCopy(t, s, true)
	ceiling := maxRequestFoldHistoryBytesPerPreparation()
	t.Logf("fold-lane copy-free %d, copy-bearing %d, dead copy %d, ceiling %d, race %v",
		free, bearing, deadCopyBytes, ceiling, raceDetectorEnabled)
	assertRequestHistoryCeilingHasTeeth(t, free, bearing, ceiling, deadCopyBytes)
}

// Benchmark for the per-round request build (#6442). prepareModelRequestWithError
// used to build the primary request and, unconditionally, an untrimmed fallback
// request that most rounds never dispatch: every round paid for a message slice
// over the projected history and another over the unprojected one. The fallback
// now lays its own messages out from the unprojected source when a fallback
// actually runs, so a round that never falls back builds one request.
//
// Both sub-benchmarks are built from buildModelRequest alone, so they compile
// and measure identically on the pre-fix and post-fix trees: "one" is a single
// build, "pair" is the eager pair a round used to pay. The round-level result
// is read from BenchmarkPrepareModelRequestHistory, which drives one real
// preparation and therefore includes the removed build on the pre-fix tree.

// requestBuildBenchTurns is the history size the audit's envelope is quoted at.
const requestBuildBenchTurns = 1024

// newRequestBuildBenchSession returns a session whose history holds the
// benchmark's turns, and returns that history as one request expands it.
func newRequestBuildBenchSession(tb testing.TB) (*Session, []llm.Message) {
	tb.Helper()
	s := newRequestHistoryPreparationSession(tb, requestBuildBenchTurns, requestHistoryNoFoldLane)
	s.mu.Lock()
	turns := append([]schema.Turn{}, s.history...)
	s.mu.Unlock()
	return s, replay.Expand(turns, replay.Scope{})
}

// BenchmarkBuildModelRequest measures one build against a 1,024-message
// history, and the pair the round used to pay before the fallback build moved
// behind the fallback chain.
func BenchmarkBuildModelRequest(b *testing.B) {
	s, history := newRequestBuildBenchSession(b)
	profile := s.currentProfile()
	b.Run("one", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			req := s.buildModelRequest(profile, "system prompt", history, nil, "", 0)
			if len(req.Messages) != len(history)+1 {
				b.Fatalf("built %d messages, want %d", len(req.Messages), len(history)+1)
			}
		}
	})
	b.Run("pair", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			primary := s.buildModelRequest(profile, "system prompt", history, nil, "", 0)
			fallback := s.buildModelRequest(profile, "system prompt", history, nil, "", 0)
			if len(primary.Messages) != len(fallback.Messages) {
				b.Fatalf("primary and fallback message counts differ: %d and %d", len(primary.Messages), len(fallback.Messages))
			}
		}
	})
}

// ── Fallback effort selection ────────────────────────────────────────────────

// runFallbackEffort builds a session whose primary call is refused by the
// provider and whose same-provider fallback answers, then returns the request
// the fallback received. Every test here pins the effort a fallback route is
// asked for, so the helper fails when the fallback is never invoked.
func runFallbackEffort(t *testing.T, primary *provider.Profile, fallback, effort string) llm.Request {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	permErr := llm.ErrorFromHTTPStatus(primary.ID(), 403, "primary denied", nil, nil)
	adapter := &agenttest.ModelTrackingAdapter{Provider: primary.ID()}
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		if req.Model == fallback {
			return agenttest.FinalResponse("fallback answered"), nil
		}
		return llm.Response{}, permErr
	}
	c.Register(adapter)
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, primary), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:        dir,
		LLMRetryPolicy:  &policy,
		ModelFallbacks:  []string{fallback},
		ReasoningEffort: effort,
		testOnly:        testConfig{metaFS: afero.NewMemMapFs()},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v (fallback should succeed)", err)
	}
	invoked := false
	var fallbackReq llm.Request
	for _, req := range adapter.Requests() {
		switch req.Model {
		case fallback:
			invoked = true
			fallbackReq = req
		case primary.Model():
		default:
			t.Errorf("unexpected model %q", req.Model)
		}
	}
	if !invoked {
		t.Fatal("fallback model was not invoked")
	}
	return fallbackReq
}

func fallbackRequestEffort(req llm.Request) string {
	if req.ReasoningEffort == nil {
		return ""
	}
	return *req.ReasoningEffort
}

// When the primary fails over to a same-provider fallback whose model supports
// FEWER effort levels, the fallback request must clamp to the FALLBACK model's
// levels — not the primary's. WithModel keeps the primary's levels for anthropic,
// so the clamp consults the catalog for the fallback model.
//
// Primary claude-opus-4-6 supports "max"; the fallbacks top out at "high" (per
// the embedded catalog), so a "max" request must reach each fallback as "high".
// The cases also exercise the [1m] 1M-context suffix (stripped before catalog
// lookup) and a date-versioned ID (inherits the family's catalog levels).
func TestFallbackChain_ClampsToFallbackModelLevels(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		fallback      string
		sessionEffort string
		want          string
		wantEffortMsg string
	}{
		{
			name:          "PlainFallbackModel",
			fallback:      "claude-opus-4-5",
			sessionEffort: "max",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (max clamped to the fallback model's catalog levels)",
		},
		{
			name:          "1MSuffix",
			fallback:      "claude-opus-4-5[1m]",
			sessionEffort: "max",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (max clamped to opus-4-5 catalog levels after stripping [1m])",
		},
		{
			name:          "DatedFallbackToFamilyLevels",
			fallback:      "claude-opus-4-5-20251101[1m]",
			sessionEffort: "max",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (max clamped to the opus-4-5 family levels for the dated [1m] fallback)",
		},
		{
			// The fallback applies the same rule as the primary path: with
			// no effort configured, a reasoning model gets the default,
			// clamped to its own levels, rather than a reasoning-less request.
			name:          "UnsetGetsDefault",
			fallback:      "claude-opus-4-5",
			sessionEffort: "",
			want:          "medium",
			wantEffortMsg: "fallback effort = %q, want medium (the default, within opus-4-5's levels)",
		},
		{
			name:          "ConfiguredLow",
			fallback:      "claude-opus-4-5",
			sessionEffort: "low",
			want:          "low",
			wantEffortMsg: "fallback effort = %q, want low (a configured low effort is within opus-4-5's levels)",
		},
		{
			name:          "ConfiguredMedium",
			fallback:      "claude-opus-4-5",
			sessionEffort: "medium",
			want:          "medium",
			wantEffortMsg: "fallback effort = %q, want medium (a configured medium effort is within opus-4-5's levels)",
		},
		{
			name:          "ConfiguredHigh",
			fallback:      "claude-opus-4-5",
			sessionEffort: "high",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (a configured high effort is within opus-4-5's levels)",
		},
		{
			name:          "ConfiguredXhighClamps",
			fallback:      "claude-opus-4-5",
			sessionEffort: "xhigh",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (xhigh clamped to opus-4-5's levels)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := runFallbackEffort(t, newAnthropicProfile("claude-opus-4-6"), tc.fallback, tc.sessionEffort)
			if got := fallbackRequestEffort(req); got != tc.want {
				t.Fatalf(tc.wantEffortMsg, got)
			}
		})
	}
}

// A fallback carrying both a dated snapshot and the "[1m]" suffix
// ("claude-opus-4-5-20251101[1m]") must still resolve the opus-4-5 family's
// effort ladder — the registry folds the dated suffix onto the base row and
// the "[1m]" row is an alias of it — otherwise a "max" request reaches the
// 4.5 fallback unclamped.
func TestFallbackChain_ClampsQualifiedDatedFallbackToFamilyLevels(t *testing.T) {
	t.Parallel()
	req := runFallbackEffort(t, newAnthropicProfile("claude-opus-4-6"), "claude-opus-4-5-20251101[1m]", "max")
	if fbEffort := fallbackRequestEffort(req); fbEffort != "high" {
		t.Fatalf("fallback effort = %q for model %q, want high (max clamped to the opus-4-5 family the dated/[1m] ref resolves to)", fbEffort, req.Model)
	}
}

// When the fallback chain switches to a same-provider model explicitly
// declared non-reasoning, the fallback request must not carry
// reasoning_effort either — the guard on the primary path in
// buildModelRequest does not cover the separately-constructed fallback
// request in callModelWithFallback. Cross-provider fallbacks are rejected by
// validateModelFallbacks, so both the primary ("glm-5.2-nvfp4") and the
// fallback ("tiny-chat") live on the same "lunaroute" instance.
func TestFallbackChain_OmitsEffortWhenFallbackProfileDoesNotSupportReasoning(t *testing.T) {
	t.Parallel()
	primary := resolveTestProfile("lunaroute", lunarouteInstance(map[string]registry.Model{
		"tiny-chat": {Caps: registry.Caps{Reasoning: new(false)}},
	}), "glm-5.2-nvfp4")
	req := runFallbackEffort(t, primary, "tiny-chat", "max")
	if req.ReasoningEffort != nil {
		t.Fatal("fallback request set ReasoningEffort, want nil (fallback profile declared non-reasoning)")
	}
}

// Explicit providers.toml thinking_levels on the fallback model are
// authoritative: the fallback clamp must not replace them with catalog levels
// for the same model id. glm-5.2 ships catalog levels [high, max]; the
// instance here restricts it to [low, medium], so a session effort of "max"
// must clamp DOWN to medium — with the old catalog-first behavior it would
// stay at the catalog's "max".
func TestFallbackChain_ConfiguredLevelsBeatCatalog(t *testing.T) {
	t.Parallel()
	primary := resolveTestProfile("lunaroute", lunarouteInstance(map[string]registry.Model{
		"glm-5.2": {Caps: registry.Caps{EffortValues: []string{"low", "medium"}}},
	}), "glm-5.2-nvfp4")
	req := runFallbackEffort(t, primary, "glm-5.2", "max")
	if got := fallbackRequestEffort(req); got != "medium" {
		t.Fatalf("fallback ReasoningEffort = %q, want %q (configured levels beat catalog)", got, "medium")
	}
}

// An ollama fallback model whose local name collides with another provider's
// catalog id must clamp against its OWN instance's ladder: the registry never
// crosses providers, so "glm-5.2" on an ollama instance is an uncatalogued row
// with no ladder and effort "low" passes through unchanged (spec §7.4).
func TestFallbackChain_OllamaSkipsCatalogLevels(t *testing.T) {
	t.Parallel()
	primary := resolveTestProfile("local", map[string]registry.Provider{
		"local": {Base: "ollama"},
	}, "llama3:8b")
	req := runFallbackEffort(t, primary, "glm-5.2", "low")
	if got := fallbackRequestEffort(req); got != "low" {
		t.Fatalf("fallback ReasoningEffort = %q, want %q (ollama must not inherit catalog levels)", got, "low")
	}
}

// ── Model switch: late/concurrent picks and boundary checks ──────────────────

// TestLateOlderPickAppliesWhenTheNewerPickFailsAtTheBoundary pins the queue's
// ordering under the interleaving roborev found on #6683: pick A (older) has a
// slow preflight, pick B (newer) stores first, then A's preflight finishes. An
// implementation that lets the newer store stop the older pick from queueing
// reproduces #6621 exactly - if B then fails the boundary's deferred history
// check, neither pick applies.
//
// The queue must instead keep both and let the pop choose. B's target cannot
// carry the content the turn adds before the boundary, so B is rejected there
// and A, still queued, must be what the next turn runs on.
func TestLateOlderPickAppliesWhenTheNewerPickFailsAtTheBoundary(t *testing.T) {
	dir := t.TempDir()
	openaiAdapter := &gatedListingAdapter{name: "openai"}
	glmAdapter := &gatedListingAdapter{name: "glm"}
	s := newSession(t,
		withAdapter(openaiAdapter),
		withAdapter(glmAdapter),
		withDir(dir),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			ResolveProfile:   testResolver,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}))
	// B's target speaks the Chat protocol (unrepresentable for a non-user
	// document); A's target is OpenAI Responses and can carry it. That
	// asymmetry is what makes B fail at the boundary while A survives.
	doc := documentTurn()
	doc.Message.Role = llm.RoleAssistant
	if len(model.UnrepresentableHistoryKinds([]schema.Turn{doc}, registry.ProtocolOpenAIChat)) == 0 {
		t.Fatal("pre-condition: a non-user document must be unrepresentable for B's target")
	}
	if got := len(model.UnrepresentableHistoryKinds([]schema.Turn{doc}, NewOpenAIProfile("gpt-5.4").Protocol())); got != 0 {
		t.Fatalf("pre-condition: A's target must carry the document, got %d offending kinds", got)
	}

	releaseA := make(chan struct{})
	aListingCalled := make(chan struct{}, 1)
	openaiAdapter.models = []func() ([]registry.Model, error){
		// A's preflight: parked until B has stored, so A arrives last.
		func() ([]registry.Model, error) {
			aListingCalled <- struct{}{}
			<-releaseA
			return []registry.Model{{ID: "gpt-5.2"}, {ID: "gpt-5.4"}}, nil
		},
	}
	glmAdapter.models = []func() ([]registry.Model, error){
		// B's preflight: resolves and queues immediately.
		func() ([]registry.Model, error) { return []registry.Model{{ID: "glm-test"}}, nil },
	}

	aDone, bDone := make(chan error, 1), make(chan error, 1)
	openaiAdapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			go func() { aDone <- s.SetModel("", "gpt-5.4") }()
			// B enters its own preflight only once A has claimed its parked
			// listing, so the two route deterministically.
			go func() {
				<-aListingCalled
				bDone <- s.SetModel("", "glm/glm-test")
			}()
			return agenttest.CommunicateResponse(true, "first turn done")
		},
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
	})
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-late-older-pick", "the queued message")
	// The boundary hook is the rendezvous: B has stored by now, so releasing
	// A here makes A the late arrival. The content B cannot carry is added
	// before A finishes, so it is settled history when the boundary runs.
	hookOnce := make(chan struct{}, 1)
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.afterCommunicateBoundary = func(*Session) {
			select {
			case hookOnce <- struct{}{}:
				if err := <-bDone; err != nil {
					t.Errorf("newer pick: %v", err)
				}
				s.appendTurn(schema.TurnAssistant, doc.Message)
				close(releaseA)
				if err := <-aDone; err != nil {
					t.Errorf("older pick: %v", err)
				}
			default:
			}
		}
	})

	if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := openaiAdapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
	}
	if requests[1].Model != "gpt-5.4" {
		t.Fatalf("the queued message ran on model %q; the newer pick fails its deferred history check, so the older still-queued pick must apply (%q)", requests[1].Model, "gpt-5.4")
	}
	if got := s.Profile().Model(); got != "gpt-5.4" {
		t.Fatalf("selected model = %q; the older pick must be selected once the newer one is rejected (%q)", got, "gpt-5.4")
	}
}

// TestBusyRequeueDoesNotCancelAnOlderPickItMightStillFail pins the re-queue's
// acceptance rule: a pick that finds a turn in flight queues for that turn's
// boundary, where the history check runs again against what the turn appended.
// Queuing therefore must not mark the pick accepted, or it cancels an older
// pick that would still have been valid.
func TestBusyRequeueDoesNotCancelAnOlderPickItMightStillFail(t *testing.T) {
	dir := t.TempDir()
	openaiAdapter := &gatedListingAdapter{name: "openai"}
	glmAdapter := &gatedListingAdapter{name: "glm"}
	s := newSession(t,
		withAdapter(openaiAdapter),
		withAdapter(glmAdapter),
		withDir(dir),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			ResolveProfile:   testResolver,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}))
	doc := documentTurn()
	doc.Message.Role = llm.RoleAssistant
	if len(model.UnrepresentableHistoryKinds([]schema.Turn{doc}, registry.ProtocolOpenAIChat)) == 0 {
		t.Fatal("pre-condition: a non-user document must be unrepresentable for B's target")
	}

	releaseB, releaseA := make(chan struct{}), make(chan struct{})
	bListingCalled, aListingCalled := make(chan struct{}, 1), make(chan struct{}, 1)
	glmAdapter.models = []func() ([]registry.Model, error){
		func() ([]registry.Model, error) {
			bListingCalled <- struct{}{}
			<-releaseB
			return []registry.Model{{ID: "glm-test"}}, nil
		},
	}
	openaiAdapter.models = []func() ([]registry.Model, error){
		func() ([]registry.Model, error) {
			aListingCalled <- struct{}{}
			<-releaseA
			return []registry.Model{{ID: "gpt-5.2"}, {ID: "gpt-5.4"}}, nil
		},
	}

	// Both picks are admitted at rest, before any turn runs, so each takes the
	// at-rest path and reaches the busy re-queue once the turn starts. A is
	// admitted first, so it owns the older issue; B is admitted second and
	// finishes first, which is the interleaving the re-queue rule is about.
	bDone, aDone := make(chan error, 1), make(chan error, 1)
	go func() { aDone <- s.SetModel("", "gpt-5.4") }()
	<-aListingCalled
	go func() { bDone <- s.SetModel("", "glm/glm-test") }()
	<-bListingCalled

	openaiAdapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			// The turn is in flight now: release B, which re-queues, adding
			// history the boundary's check will reject.
			close(releaseB)
			if err := <-bDone; err != nil {
				t.Errorf("newer pick: %v", err)
			}
			s.appendTurn(schema.TurnAssistant, doc.Message)
			// Then release A: it finds a turn in flight and re-queues too.
			close(releaseA)
			if err := <-aDone; err != nil {
				t.Errorf("older pick: %v", err)
			}
			return agenttest.CommunicateResponse(true, "first turn done")
		},
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
	})
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-busy-requeue", "the queued message")

	if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := openaiAdapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
	}
	if requests[1].Model != "gpt-5.4" {
		t.Fatalf("the queued message ran on model %q; the re-queued newer pick fails its deferred history check, so the older re-queued pick must apply (%q)", requests[1].Model, "gpt-5.4")
	}
	if got := s.Profile().Model(); got != "gpt-5.4" {
		t.Fatalf("selected model = %q; the older pick must be selected once the newer one is rejected (%q)", got, "gpt-5.4")
	}
}

// TestRejectedPickDoesNotCancelAnEarlierQueuedPick pins the watermark's
// acceptance rule: a pick that fails validation (here, an unresolvable ref)
// must not advance it, or the switch queued before it would drop as superseded
// at the boundary.
func TestRejectedPickDoesNotCancelAnEarlierQueuedPick(t *testing.T) {
	dir := t.TempDir()
	listModels := attemptRecordingLiveModels("openai", "gpt-5.2", "gpt-5.4")
	adapter := &fakeAdapter{
		name:       "openai",
		liveModels: func(ctx context.Context) ([]registry.Model, error) { return listModels(ctx) },
	}
	s := newSession(t, withAdapter(adapter), withDir(dir), withConfig(SessionConfig{
		StateDir:         dir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			if err := s.SetModel("", "gpt-5.4"); err != nil {
				t.Errorf("accepted pick: %v", err)
			}
			if err := s.SetModel("", "bogus/no-such-model"); err == nil {
				t.Error("the bogus pick was accepted; its validation must fail")
			}
			return agenttest.CommunicateResponse(true, "first turn done")
		},
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
	})
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-rejected-pick", "the queued message")

	if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
	}
	if requests[1].Model != "gpt-5.4" {
		t.Fatalf("the queued message ran on model %q; a rejected later pick must not cancel the accepted queued switch (%q)", requests[1].Model, "gpt-5.4")
	}
}

// TestSupersededLoopTopApplicationAppliesTheNewerQueuedPick pins the loop's
// re-drain: when the pending application the loop popped is superseded while
// it refetches, the newer pick queued in the meantime must still apply before
// the turn the loop is about to admit.
func TestSupersededLoopTopApplicationAppliesTheNewerQueuedPick(t *testing.T) {
	dir := t.TempDir()
	adapter := &gatedListingAdapter{name: "openai"}
	releaseLoopFetch := make(chan struct{})
	loopFetchCalled := make(chan struct{}, 1)
	s := newSession(t, withAdapter(adapter), withDir(dir), withConfig(SessionConfig{
		StateDir:         dir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	adapter.models = []func() ([]registry.Model, error){
		// The queued pick's preflight fails open, so the loop-top application
		// must refetch.
		func() ([]registry.Model, error) { return nil, errors.New("pick-time listing unavailable") },
		// The loop-top refetch, parked while the newer pick queues.
		func() ([]registry.Model, error) {
			loopFetchCalled <- struct{}{}
			<-releaseLoopFetch
			return nil, errors.New("loop listing unavailable")
		},
		// The newer pick's preflight.
		func() ([]registry.Model, error) { return nil, errors.New("newer pick listing unavailable") },
	}
	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			if err := s.SetModel("", "gpt-5.4"); err != nil {
				t.Errorf("queued pick: %v", err)
			}
			return agenttest.CommunicateResponse(true, "first turn done")
		},
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
	})
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-loop-superseded", "the queued message")
	// While the loop-top application's refetch is parked, a newer pick queues
	// from its own goroutine and releases the refetch once it has stored.
	go func() {
		<-loopFetchCalled
		if err := s.SetModel("", "gpt-4.1-mini"); err != nil {
			t.Errorf("newer pick: %v", err)
		}
		close(releaseLoopFetch)
	}()

	if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
	}
	if requests[1].Model != "gpt-4.1-mini" {
		t.Fatalf("the queued message ran on model %q; a newer pick queued while the loop's application refetched must apply before the turn it admits (%q)", requests[1].Model, "gpt-4.1-mini")
	}
}

// TestCommittedSwitchPublicationsLandInCommitOrder pins the publication lock's
// span: a queued application that committed its swap publishes before a newer
// at-rest pick that arrives while the older application sits between its swap
// and its publication. The newer pick's application cannot commit inside that
// window, so both publications land - the older first, the newer last - and
// subscribers end on the newer model without the older one ever publishing
// over it.
func TestCommittedSwitchPublicationsLandInCommitOrder(t *testing.T) {
	dir := t.TempDir()
	listModels := attemptRecordingLiveModels("openai", "gpt-5.2", "gpt-5.4", "gpt-4.1-mini")
	adapter := &fakeAdapter{
		name:       "openai",
		liveModels: func(ctx context.Context) ([]registry.Model, error) { return listModels(ctx) },
	}
	s := newSession(t, withAdapter(adapter), withDir(dir), withConfig(SessionConfig{
		StateDir:         dir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			// The queued pick: mid-turn, so it stores and the idle tail
			// applies it.
			if err := s.SetModel("", "gpt-5.4"); err != nil {
				t.Errorf("queued pick: %v", err)
			}
			return agenttest.CommunicateResponse(true, "first turn done")
		},
	})
	// Gate the queued application between its swap and its publication: the
	// newer pick's application then waits on the publication lock until the
	// older application has told its story. One-shot: the newer pick's own
	// publication passes the gate without parking.
	releaseAPublish := make(chan struct{})
	aPublishEntered := make(chan struct{}, 1)
	hookOnce := make(chan struct{}, 1)
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeModelSwitchPublish = func() {
			select {
			case hookOnce <- struct{}{}:
				aPublishEntered <- struct{}{}
				<-releaseAPublish
			default:
			}
		}
	})

	evs, stop := captureEvents(s)
	newerDone := make(chan error, 1)
	go func() {
		<-aPublishEntered
		// Release the older application first: its publication owns the lock,
		// and the newer pick's application waits behind it.
		close(releaseAPublish)
		newerDone <- s.SetModel("", "gpt-4.1-mini")
	}()

	if _, err := s.ProcessInput(context.Background(), "the only turn", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if err := <-newerDone; err != nil {
		t.Fatalf("newer pick: %v", err)
	}
	stop()

	var order []string
	for _, ev := range *evs {
		if d, ok := ev.Data.(events.ModelChangedData); ok {
			order = append(order, d.NewModel)
		}
	}
	want := []string{"gpt-5.4", "gpt-4.1-mini"}
	if len(order) != 2 || order[0] != want[0] || order[1] != want[1] {
		t.Fatalf("model-changed publications = %v, want the committed switch's publication to land before the newer pick's (%v)", order, want)
	}
	if got := s.Profile().Model(); got != "gpt-4.1-mini" {
		t.Fatalf("profile model = %q, want the newer pick (%q)", got, "gpt-4.1-mini")
	}
}

// TestNewerPickReconcilesToolsAgainstTheProfileItActuallyReplaces pins the
// commit path's transition facts: a pick classifies its switch against the
// profile current when it validated, but commits later, and an older pick's
// application can move the session through another provider while this one
// sat parked in its live-listing preflight. The commit must reconcile the
// provider-specific tools against the profile it actually replaces, so a
// same-provider pick landing past an intervening cross-provider switch still
// re-registers the tools that switch removed.
func TestNewerPickReconcilesToolsAgainstTheProfileItActuallyReplaces(t *testing.T) {
	dir := t.TempDir()
	googleAdapter := &gatedListingAdapter{name: "google"}
	openaiAdapter := &gatedListingAdapter{name: "openai"}
	s := newSession(t,
		withAdapter(googleAdapter),
		withAdapter(openaiAdapter),
		withProfile(newGeminiProfile("gemini-2.5-pro")),
		withDir(dir),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}))
	hasWireTool := func(name string) bool {
		for _, td := range s.ToolDefinitions() {
			if td.Name == name {
				return true
			}
		}
		return false
	}
	if s.reg.Get("web_search") != nil {
		t.Fatal("pre-condition: google session must not register legacy web_search function tool")
	}
	if !hasWireTool("run_shell_command") || hasWireTool("shell") {
		t.Fatal("pre-condition: the session must start with google wire tool aliases")
	}
	// The fixture session carries no cross-instance resolver; production wires
	// cfg.ResolveProfile to the client's registry, so wire the same here and the
	// openai pick resolves as the cross-provider switch it is.
	s.resolveProfile = func(ref string) (*provider.Profile, error) {
		res, err := s.client.Resolve(ref)
		if err != nil {
			return nil, err
		}
		return provider.FromResolved(res, s.client.Registry()), nil
	}
	// Armed after construction: NewSession's startup resolve must not consume
	// the picks' scripted listing calls.
	releaseOlder, releaseNewer := make(chan struct{}), make(chan struct{})
	olderCalled, newerCalled := make(chan struct{}, 1), make(chan struct{}, 1)
	openaiAdapter.models = []func() ([]registry.Model, error){
		func() ([]registry.Model, error) {
			olderCalled <- struct{}{}
			<-releaseOlder
			return []registry.Model{{ID: "gpt-5.2"}}, nil
		},
	}
	googleAdapter.models = []func() ([]registry.Model, error){
		func() ([]registry.Model, error) {
			newerCalled <- struct{}{}
			<-releaseNewer
			return []registry.Model{{ID: "gemini-2.5-pro"}}, nil
		},
	}

	// The older pick (openai) is admitted first and parks in its enumeration
	// after classifying its cross-provider switch against the google profile.
	olderDone := make(chan error, 1)
	go func() { olderDone <- s.SetModel("", "openai/gpt-5.2") }()
	<-olderCalled
	// The newer pick (google) is admitted second: it classifies itself
	// same-provider against the still-google profile, then parks in its own
	// enumeration. Its commit lands after the older pick's, which the
	// acceptance watermark permits: neither application superseded the other.
	newerDone := make(chan error, 1)
	go func() { newerDone <- s.SetModel("", "gemini-2.5-pro") }()
	<-newerCalled

	// The older pick's enumeration returns and its commit lands while the
	// newer pick is still parked: google -> openai, wire tools updated.
	close(releaseOlder)
	if err := <-olderDone; err != nil {
		t.Fatalf("older pick: %v", err)
	}
	if !hasWireTool("shell") || hasWireTool("run_shell_command") {
		t.Fatal("pre-condition: the intervening openai switch must update wire tool aliases")
	}

	// The newer pick's enumeration returns and its commit lands on the openai
	// profile: the transition it actually replaces is openai -> google, and
	// the google wire tool aliases must be restored.
	close(releaseNewer)
	if err := <-newerDone; err != nil {
		t.Fatalf("newer pick: %v", err)
	}
	if !hasWireTool("run_shell_command") || hasWireTool("shell") {
		t.Fatal("google wire tool aliases missing after a same-provider pick landed past an intervening cross-provider switch")
	}
	if got := s.Profile().Model(); got != "gemini-2.5-pro" {
		t.Fatalf("profile model = %q; the newer pick must own the outcome (%q)", got, "gemini-2.5-pro")
	}
}

// TestACommittedSwitchPublishesEvenWhenANewerQueuedPickLaterFails pins the
// publication contract behind supersession: a newer pick can queue while an
// older switch is committing, and that queued pick can still fail its deferred
// validation at the boundary it was waiting for. Suppressing an already
// committed switch's publication because a newer pick queued would then leave
// the session running a model no marker or event ever named - subscribers
// keep showing the previous model with nothing to correct them. A switch that
// has committed its swap must publish; supersession belongs before the swap,
// never after it.
func TestACommittedSwitchPublishesEvenWhenANewerQueuedPickLaterFails(t *testing.T) {
	dir := t.TempDir()
	openaiAdapter := &fakeAdapter{
		name: "openai",
		liveModels: func(context.Context) ([]registry.Model, error) {
			return []registry.Model{{ID: "gpt-5.2"}, {ID: "gpt-5.4"}}, nil
		},
	}
	glmAdapter := &fakeAdapter{
		name: "glm",
		liveModels: func(context.Context) ([]registry.Model, error) {
			return []registry.Model{{ID: "glm-test"}}, nil
		},
	}
	s := newSession(t,
		withAdapter(openaiAdapter),
		withAdapter(glmAdapter),
		withDir(dir),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			ResolveProfile:   testResolver,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}))
	// Pre-condition: the newer queued pick's target must fail the deferred
	// history check. OpenAIChat carries USER documents as file parts (#5485)
	// but still drops non-user ones, so the seeded history carries an
	// assistant-role document.
	doc := documentTurn()
	doc.Message.Role = llm.RoleAssistant
	if len(model.UnrepresentableHistoryKinds([]schema.Turn{doc}, registry.ProtocolOpenAIChat)) == 0 {
		t.Fatal("pre-condition: a non-user document must be unrepresentable for the queued pick's OpenAIChat target")
	}
	s.appendTurn(schema.TurnAssistant, doc.Message)

	releaseAPublish := make(chan struct{})
	aPublishEntered := make(chan struct{}, 1)
	hookOnce := make(chan struct{}, 1)
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeModelSwitchPublish = func() {
			select {
			case hookOnce <- struct{}{}:
				aPublishEntered <- struct{}{}
				<-releaseAPublish
			default:
			}
		}
	})
	openaiAdapter.setSteps([]func(llm.Request) llm.Response{
		// Turn 1: pick A mid-turn; the pick queues for this turn's boundary.
		func(llm.Request) llm.Response {
			if err := s.SetModel("", "gpt-5.4"); err != nil {
				t.Errorf("mid-turn pick of A: %v", err)
			}
			return agenttest.CommunicateResponse(true, "first turn done")
		},
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
	})
	// Serve the session through this test's own lossless consumer: one drain
	// owns the events, so nothing races the capture for them.
	var evMu sync.Mutex
	evs := []events.SessionEvent{}
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		evMu.Lock()
		evs = append(evs, ev)
		evMu.Unlock()
	}, func() { close(drained) })
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	queueOneMutation(t, s, "cm-committed-publish", "the message queued behind the first turn")

	// The RPC-side goroutine: while A's application sits between its swap and
	// its publication, the newer pick arrives and queues for the next
	// boundary. One-shot hook: A's own publication is the one parked.
	go func() {
		<-aPublishEntered
		if err := s.SetModel("", "glm/glm-test"); err != nil {
			t.Errorf("queued pick of B: %v", err)
		}
		close(releaseAPublish)
	}()

	// The one input drains turn 1, applies A at the boundary (parked, then
	// released past B's queueing), runs the queued message on A's model, and
	// at its tail pops B - whose deferred history check fails there, so the
	// pick is dropped with a warning, not a switch.
	if _, err := s.ProcessInput(context.Background(), "the first message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	s.Close()
	<-drained

	var last events.ModelChangedData
	sawModelChanged := false
	var nextModel []events.NextModelChangedData
	evMu.Lock()
	for _, ev := range evs {
		if d, ok := ev.Data.(events.ModelChangedData); ok {
			last = d
			sawModelChanged = true
		}
		if d, ok := ev.Data.(events.NextModelChangedData); ok {
			nextModel = append(nextModel, d)
		}
	}
	evMu.Unlock()
	if !sawModelChanged || last.NewModel != "gpt-5.4" {
		t.Fatalf("the last thread/model/changed named %q (seen any = %t); the session runs the committed switch's model %q even though the newer queued pick failed its deferred history check, so the committed switch's publication must not be suppressed", last.NewModel, sawModelChanged, "gpt-5.4")
	}
	if got := s.Profile().Model(); got != "gpt-5.4" {
		t.Fatalf("profile model = %q, want the committed switch's model %q; the failed queued pick must not swap", got, "gpt-5.4")
	}
	// The acceptance publications must keep a subscriber's label truthful
	// throughout: A's pick is announced when it queues, B's pick is announced
	// when it queues, A's commit re-asserts B (the commit frame names the model
	// the session runs now, so the newer accepted pick must follow it), and
	// B's deferred rejection must retract its announcement back to the model
	// the session actually runs — the last acceptance names A again, never B,
	// so no surface keeps showing a pick that failed.
	wantNext := []struct{ provider, model string }{
		{"openai", "gpt-5.4"},
		{"glm", "glm-test"},
		{"glm", "glm-test"},
		{"openai", "gpt-5.4"},
	}
	if len(nextModel) != len(wantNext) {
		t.Fatalf("next-model announcements = %+v, want %d: A accepted, B accepted, B re-asserted at A's commit, B's failed deferred check reverting to A", nextModel, len(wantNext))
	}
	for i, want := range wantNext {
		if nextModel[i].Provider != want.provider || nextModel[i].Model != want.model {
			t.Fatalf("next-model announcement %d = %s/%s, want %s/%s", i, nextModel[i].Provider, nextModel[i].Model, want.provider, want.model)
		}
	}
	// Commit-relative order: B's acceptance precedes A's commit publication,
	// and the re-assertion follows it - the commit frame names the model the
	// session runs now, so the re-assertion is what keeps a subscriber's
	// label from resting on the committed model until B's own boundary.
	evMu.Lock()
	bAccept, aCommit, bReassert := -1, -1, -1
	for i, ev := range evs {
		if d, ok := ev.Data.(events.NextModelChangedData); ok && d.Model == "glm-test" {
			if bAccept < 0 {
				bAccept = i
			} else if aCommit >= 0 && bReassert < 0 {
				bReassert = i
			}
		}
		if d, ok := ev.Data.(events.ModelChangedData); ok && d.NewModel == "gpt-5.4" {
			aCommit = i
		}
	}
	evMu.Unlock()
	if bAccept < 0 || aCommit <= bAccept || bReassert <= aCommit {
		t.Fatalf("commit-relative order = B accepted at %d, A committed at %d, B re-asserted at %d; the acceptance must precede the commit that would bury it and the re-assertion must follow that commit", bAccept, aCommit, bReassert)
	}
}

// stagedLadderProtocol is an instance whose live listing names the target's
// effort tiers only from its second listing on: the session's startup capture
// saw the model reason without naming tiers, and the pick's own fetch is what
// carries them. The listing must run through the transport protocol - a
// registered adapter override's rows are never applied to the registry's live
// layer - for the tiers to reach a later resolve. The transport stubs come
// from windowListingProtocol; only the staged ListModels is this test's own.
type stagedLadderProtocol struct {
	windowListingProtocol
	instance string
	mu       sync.Mutex
	calls    int
}

func (p *stagedLadderProtocol) ListModels(_ context.Context, res registry.Resolved) ([]registry.Model, error) {
	if res.Instance != p.instance {
		return []registry.Model{{ID: "gpt-launch"}}, nil
	}
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	if call < 2 {
		return []registry.Model{{ID: "gpt-tier", Caps: registry.Caps{Reasoning: new(true)}}}, nil
	}
	return []registry.Model{{ID: "gpt-tier", Caps: registry.Caps{Reasoning: new(true), EffortValues: []string{"low", "high"}}}}, nil
}

// newStagedLadderProtocol returns the id's registered ladder protocol,
// resetting its listing counter for a repeated test run, or registers a new
// one serving instance.
func newStagedLadderProtocol(id, instance string) *stagedLadderProtocol {
	if existing, ok := llm.ProtocolFor(id); ok {
		p, ok := existing.(*stagedLadderProtocol)
		if !ok {
			panic("staged ladder protocol registered with another type")
		}
		p.mu.Lock()
		p.calls = 0
		p.mu.Unlock()
		return p
	}
	p := &stagedLadderProtocol{instance: instance}
	p.id = id
	llm.RegisterProtocol(p)
	return p
}

func (p *stagedLadderProtocol) listingCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// TestQueuedPickAnnouncementCarriesTheLiveListedReasoningLadder pins the
// acceptance against the profile the pick-time enumeration enriched: the
// target's static registry row reasons but names no effort tiers, and the
// instance's live listing is the only place the tiers appear. The acceptance
// must publish the enriched ladder - what the boundary's commit frame already
// carries - or the composer's effort ladder is empty between the pick and its
// boundary.
func TestQueuedPickAnnouncementCarriesTheLiveListedReasoningLadder(t *testing.T) {
	const protocolID = "test-proto-agent-queue-ladder"
	proto := newStagedLadderProtocol(protocolID, "lunaroute")
	dir := t.TempDir()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"home": {
				Base: "openai-compatible", APIKey: "test",
				Transport: registry.Transport{BaseURL: "https://home.example.com/v1"},
				Models:    map[string]registry.Model{"gpt-launch": {}},
			},
			"lunaroute": {
				Base: "openai-compatible", APIKey: "test",
				Transport: registry.Transport{BaseURL: "https://lunaroute.example.com/v1"},
				Protocol:  protocolID,
				Models: map[string]registry.Model{
					// The static row reasons but names no ladder; only the
					// instance's live listing carries the tiers.
					"gpt-tier": {Caps: registry.Caps{Reasoning: new(true)}},
				},
			},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	homeAdapter := &fakeAdapter{
		name:       "home",
		liveModels: func(context.Context) ([]registry.Model, error) { return []registry.Model{{ID: "gpt-launch"}}, nil },
	}
	client.Register(homeAdapter)
	// Every other instance gets a scripted adapter so the session's startup
	// enumeration stays offline; lunaroute keeps none, so its listings run
	// through the staged transport protocol.
	for _, inst := range r.Instances() {
		if inst.Name != "home" && inst.Name != "lunaroute" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	launch, err := provider.Resolve(r, "home/gpt-launch")
	if err != nil {
		t.Fatalf("launch profile: %v", err)
	}
	s := newSession(t,
		withClient(client),
		withProfile(launch),
		withDir(dir),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(r, ref)
			},
			testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}))
	var pickUsage ContextMetrics
	var pickPressure float64
	homeAdapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			if err := s.SetModel("", "lunaroute/gpt-tier"); err != nil {
				t.Errorf("mid-turn pick: %v", err)
			}
			// Sampled in the same step as the pick: the acceptance frame
			// describes this same session state, so what thread/read would
			// answer here is what the frame must carry.
			pickUsage, pickPressure = s.ContextStatus()
			return agenttest.CommunicateResponse(true, "first turn done")
		},
	})

	var evMu sync.Mutex
	evs := []events.SessionEvent{}
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		evMu.Lock()
		evs = append(evs, ev)
		evMu.Unlock()
	}, func() { close(drained) })
	if _, err := s.ProcessInput(context.Background(), "the only turn", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	s.Close()
	<-drained

	var acceptance *events.NextModelChangedData
	evMu.Lock()
	for _, ev := range evs {
		if d, ok := ev.Data.(events.NextModelChangedData); ok {
			acceptance = &d
		}
	}
	evMu.Unlock()
	if acceptance == nil {
		t.Fatal("no acceptance announcement for the queued pick")
	}
	if acceptance.Provider != "lunaroute" || acceptance.Model != "gpt-tier" {
		t.Fatalf("acceptance = %s/%s, want lunaroute/gpt-tier", acceptance.Provider, acceptance.Model)
	}
	if len(acceptance.ReasoningEffortLevels) != 2 || acceptance.ReasoningEffortLevels[0] != "low" || acceptance.ReasoningEffortLevels[1] != "high" {
		t.Fatalf("acceptance ladder = %v, want the live listing's [low high]", acceptance.ReasoningEffortLevels)
	}
	// The frame's context figures are the status sample's for this same
	// state: a subscriber's meter and thread/read must never disagree about
	// the running model's context.
	if acceptance.ContextUsed != pickUsage.Used ||
		acceptance.ContextWindow != pickUsage.Window ||
		acceptance.ContextPressure != pickPressure ||
		acceptance.ContextAssumed != pickUsage.Assumed ||
		acceptance.CompactionThreshold != pickUsage.CompactionThreshold {
		t.Fatalf("acceptance context = used %d window %d pressure %.4f assumed %t threshold %d, want the status sample's used %d window %d pressure %.4f assumed %t threshold %d",
			acceptance.ContextUsed, acceptance.ContextWindow, acceptance.ContextPressure, acceptance.ContextAssumed, acceptance.CompactionThreshold,
			pickUsage.Used, pickUsage.Window, pickPressure, pickUsage.Assumed, pickUsage.CompactionThreshold)
	}
	if got := proto.listingCount(); got < 2 {
		t.Fatalf("lunaroute listed %d times, want the pick's fetch among them", got)
	}
}

// TestRejectedDeferredPickDoesNotCancelAnEarlierValidPick pins the ordering in
// issue #6621: pick A is valid, pick B is later and fails only the boundary's
// deferred history check. B's rejection must not take A's accepted choice with
// it.
//
// The pair is the whole matrix the store and the commit check must agree on:
//   - valid then invalid: A applies even though B was picked later.
//   - invalid then valid: B's rejection leaves nothing queued, so A applies.
//
// The assertions are behavioral: the model each turn actually ran on and the
// session's selected model. B's pick is shown to pass pick-time validation
// (SetModel returns nil for it) while its target cannot carry the settled
// history, so the only place it can fail is the boundary - which is the path
// that used to cancel A.
func TestRejectedDeferredPickDoesNotCancelAnEarlierValidPick(t *testing.T) {
	t.Run("valid then invalid", func(t *testing.T) {
		dir := t.TempDir()
		listModels := attemptRecordingLiveModels("openai", "gpt-5.2", "gpt-5.4")
		openaiAdapter := &fakeAdapter{
			name:       "openai",
			liveModels: func(ctx context.Context) ([]registry.Model, error) { return listModels(ctx) },
		}
		glmAdapter := &fakeAdapter{
			name: "glm",
			liveModels: func(context.Context) ([]registry.Model, error) {
				return []registry.Model{{ID: "glm-test"}}, nil
			},
		}
		s := newSession(t,
			withAdapter(openaiAdapter),
			withAdapter(glmAdapter),
			withDir(dir),
			withConfig(SessionConfig{
				StateDir:         dir,
				MaxSubagentDepth: 1,
				ResolveProfile:   testResolver,
				testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}))
		// B's target speaks the Chat protocol, which cannot carry a non-user
		// document, while A's target (OpenAI Responses) can. That asymmetry is
		// what makes B fail at the boundary and A survive it.
		doc := documentTurn()
		doc.Message.Role = llm.RoleAssistant
		if len(model.UnrepresentableHistoryKinds([]schema.Turn{doc}, registry.ProtocolOpenAIChat)) == 0 {
			t.Fatal("pre-condition: a non-user document must be unrepresentable for B's target")
		}
		if got := len(model.UnrepresentableHistoryKinds([]schema.Turn{doc}, NewOpenAIProfile("gpt-5.4").Protocol())); got != 0 {
			t.Fatalf("pre-condition: A's target must carry the document, got %d offending kinds", got)
		}

		openaiAdapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				// A is valid: it resolves, passes membership, and queues.
				if err := s.SetModel("", "gpt-5.4"); err != nil {
					t.Errorf("valid pick: %v", err)
				}
				// The content B cannot carry arrives after A queued, so only
				// B's deferred check sees it.
				s.appendTurn(schema.TurnAssistant, doc.Message)
				// B passes pick-time resolution and membership; only the
				// boundary rejects it.
				if err := s.SetModel("", "glm/glm-test"); err != nil {
					t.Errorf("B must pass pick-time validation and fail only at the boundary, got: %v", err)
				}
				return agenttest.CommunicateResponse(true, "first turn done")
			},
			func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
		})
		serveSessionWithMutationStore(t, s)
		queueOneMutation(t, s, "cm-valid-then-invalid", "the queued message")

		if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}

		requests := openaiAdapter.Requests()
		if len(requests) != 2 {
			t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
		}
		if requests[1].Model != "gpt-5.4" {
			t.Fatalf("the queued message ran on model %q; the rejected later pick must not cancel the earlier valid pick (%q)", requests[1].Model, "gpt-5.4")
		}
		if got := s.Profile().Model(); got != "gpt-5.4" {
			t.Fatalf("selected model = %q after the later pick's deferred rejection; the earlier valid pick must still be selected (%q)", got, "gpt-5.4")
		}
	})

	t.Run("invalid then valid", func(t *testing.T) {
		dir := t.TempDir()
		listModels := attemptRecordingLiveModels("openai", "gpt-5.2", "gpt-5.4")
		openaiAdapter := &fakeAdapter{
			name:       "openai",
			liveModels: func(ctx context.Context) ([]registry.Model, error) { return listModels(ctx) },
		}
		s := newSession(t,
			withAdapter(openaiAdapter),
			withDir(dir),
			withConfig(SessionConfig{
				StateDir:         dir,
				MaxSubagentDepth: 1,
				testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}))
		openaiAdapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				if err := s.SetModel("", "bogus/no-such-model"); err == nil {
					t.Error("the invalid pick was accepted; it must be rejected")
				}
				// The rejection must not change the selection on its own.
				if got := s.Profile().Model(); got != "gpt-5.2" {
					t.Fatalf("the rejected pick changed the selected model to %q; a rejection selects nothing (%q)", got, "gpt-5.2")
				}
				if err := s.SetModel("", "gpt-5.4"); err != nil {
					t.Errorf("the valid pick after a rejection: %v", err)
				}
				return agenttest.CommunicateResponse(true, "first turn done")
			},
			func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
		})
		serveSessionWithMutationStore(t, s)
		queueOneMutation(t, s, "cm-invalid-then-valid", "the queued message")

		if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}

		requests := openaiAdapter.Requests()
		if len(requests) != 2 {
			t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
		}
		if requests[1].Model != "gpt-5.4" {
			t.Fatalf("the queued message ran on model %q; the valid pick after a rejection must apply (%q)", requests[1].Model, "gpt-5.4")
		}
		if got := s.Profile().Model(); got != "gpt-5.4" {
			t.Fatalf("selected model = %q, want the later valid pick (%q)", got, "gpt-5.4")
		}
	})
}

// TestSetModelDropsWhenSessionStartsClosingDuringListing pins the commit
// window after a pick's live listing: a session that starts closing while the
// listing is in flight keeps its model, and the pick is not an error.
func TestSetModelDropsWhenSessionStartsClosingDuringListing(t *testing.T) {
	t.Parallel()
	adapter := &gatedListingAdapter{name: "openai"}
	s := newSession(t, withAdapter(adapter))
	// Armed after construction so NewSession's own startup listing does not
	// consume the gate.
	listingEntered := make(chan struct{})
	releaseListing := make(chan struct{})
	adapter.models = []func() ([]registry.Model, error){
		func() ([]registry.Model, error) {
			close(listingEntered)
			<-releaseListing
			return []registry.Model{{ID: "gpt-5.4"}}, nil
		},
	}
	before := s.currentProfile().Model()

	pickDone := make(chan error, 1)
	go func() { pickDone <- s.SetModel("", "gpt-5.4") }()
	<-listingEntered
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	close(releaseListing)

	if err := <-pickDone; err != nil {
		t.Fatalf("SetModel on a closing session: %v", err)
	}
	if got := s.currentProfile().Model(); got != before {
		t.Fatalf("closing session changed model from %q to %q", before, got)
	}
}
