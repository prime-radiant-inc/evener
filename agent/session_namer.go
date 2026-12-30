package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/model/replay"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

const (
	sessionNameSourcePrompt     = "prompt"
	sessionNameSourceCompaction = "compaction"
	sessionNameSourceUser       = "user"
	sessionNameMaxRunes         = 60
	sessionNameTimeout          = 15 * time.Second
)

// sessionName holds the session's display name and owns the decisions that gate
// automatic naming: source precedence, pending-attempt bookkeeping, fold
// publication staleness and the quota-exhaustion latch. Guarded by s.mu.
type sessionName struct {
	value          string    // display name ("" until assigned)
	source         string    // provenance tag (sessionNameSource*)
	updated        time.Time // when value last changed
	set            bool      // a name has been assigned
	promptPending  bool      // a naming LLM call is in flight
	pending        int       // registered naming attempts, including compaction refreshes
	quotaExhausted bool      // current model's allowance is spent; stop naming until SetModel
}

// acceptsSource reports whether a generated name from source may replace the
// current title. An untitled session accepts either source; a titled session
// accepts only a compaction refresh of a prompt- or compaction-derived title,
// never a user rename. Caller holds s.mu.
func (n *sessionName) acceptsSource(source string) bool {
	source = normalizeSessionNameSource(source)
	if strings.TrimSpace(n.value) == "" {
		return true
	}
	currentSource := strings.TrimSpace(n.source)
	return source == sessionNameSourceCompaction &&
		(currentSource == sessionNameSourcePrompt || currentSource == sessionNameSourceCompaction)
}

// acceptsGeneratedName reports whether a generated result from source may
// replace the current title: source precedence decides first, then a newer
// fold publication supersedes an older attempt, while an ungated attempt
// (initial prompt naming) passes the revision check. Caller holds s.mu.
func (n *sessionName) acceptsGeneratedName(source string, publishedRevision, newestPublishedFoldRevision int) bool {
	if !n.acceptsSource(source) {
		return false
	}
	return publishedRevision == ungatedFoldRevision || publishedRevision >= newestPublishedFoldRevision
}

// applyGenerated installs an accepted generated title and its provenance.
// Caller holds s.mu and has checked acceptsGeneratedName.
func (n *sessionName) applyGenerated(result sessionNameResult, now time.Time) {
	n.value = result.Name
	n.source = result.Source
	n.updated = now
	n.set = true
}

// applyUser installs a user-chosen title, which outranks every generated
// source. Caller holds s.mu.
func (n *sessionName) applyUser(name string, now time.Time) {
	n.value = name
	n.source = sessionNameSourceUser
	n.updated = now
	n.set = true
}

// beginPromptAttempt reports whether an initial-prompt naming attempt may start
// and, when it may, flags it pending and registers it. An assigned title, a
// sticky prompt attempt or in-flight prompt naming refuses a new attempt.
// Caller holds s.mu.
func (n *sessionName) beginPromptAttempt() bool {
	if n.set || n.promptPending || strings.TrimSpace(n.value) != "" {
		return false
	}
	n.promptPending = true
	n.pending++
	return true
}

// beginAttempt registers a compaction naming attempt as pending. Caller holds
// s.mu.
func (n *sessionName) beginAttempt() {
	n.pending++
}

// endAttempt releases one registered naming attempt. Caller holds s.mu.
func (n *sessionName) endAttempt() {
	n.pending--
}

// hasPendingAttempt reports whether any naming attempt is registered. Caller
// holds s.mu.
func (n *sessionName) hasPendingAttempt() bool {
	return n.pending != 0
}

// clearPromptPendingAfterAttempt clears the sticky prompt-attempt flag when
// the attempt failed or left no title; a successful naming that assigned a
// title keeps it set. Caller holds s.mu.
func (n *sessionName) clearPromptPendingAfterAttempt(err error) {
	if err != nil || strings.TrimSpace(n.value) == "" {
		n.promptPending = false
	}
}

// quotaAllowsAttempt reports whether the naming model's allowance has not been
// learned spent. Caller holds s.mu.
func (n *sessionName) quotaAllowsAttempt() bool {
	return !n.quotaExhausted
}

// suppressQuotaExhausted latches a spent naming-model allowance and reports
// whether this attempt newly suppressed naming. Caller holds s.mu and has
// classified the attempt error as quota exhaustion.
func (n *sessionName) suppressQuotaExhausted() bool {
	if n.quotaExhausted {
		return false
	}
	n.quotaExhausted = true
	return true
}

// clearQuotaSuppression lets the namer try again after the session's model
// changes. Caller holds s.mu.
//
// The suppression latch records a fact about an allowance, not about the
// session: the exhausted allowance belongs to the account behind whichever
// provider the namer was calling. Switching providers is the very remedy the
// quota error pushes a user toward, so a latch that outlived the switch would
// leave naming dead on a provider with a perfectly good allowance.
//
// Any switch clears it, not just a cross-provider one. A same-provider switch
// usually shares the spent allowance, so clearing costs one round trip to
// relearn the fact -- cheaper than the alternative error of staying silent for
// a session that could have named itself, and it keeps the rule one sentence
// long instead of a per-provider special case.
func (n *sessionName) clearQuotaSuppression() {
	n.quotaExhausted = false
}

// sessionNameResult is the advisory output of the session namer.
type sessionNameResult struct {
	// Name is the sanitized session title generated by the model.
	Name string
	// Source is the normalized origin of the name ("prompt" or "compaction").
	Source string
	// Usage is the token usage reported for the naming LLM call.
	Usage llm.Usage
	// Unchanged reports that the existing title still names the session's goal
	// and must be preserved rather than overwritten.
	Unchanged bool
}

type sessionNamerOptions struct {
	timeout   *llm.AdapterTimeout
	taskActor *schema.SessionActor
}

// nameSession generates a short human-readable title with one LLM call, routed
// to the configured cheap model when present or the active model otherwise.
// sleep is the backoff function used between the GenerateObject retries;
// production passes s.cfg.LLMSleep (nil, so GenerateObject uses the real
// DefaultSleep), while tests inject a no-op so a retryable provider error
// doesn't burn the full 1+2+4+8s backoff as real wall time.
// currentTitle is the session's existing title when refreshing from a
// compaction turn, or "" when naming from the initial prompt (no title yet).
func nameSession(ctx context.Context, client *llm.Client, profile *provider.Profile, source, text, currentTitle string, sleep llm.SleepFunc, options ...sessionNamerOptions) (sessionNameResult, error) {
	if client == nil {
		return sessionNameResult{}, errors.New("session namer: llm client is nil")
	}
	if profile == nil {
		return sessionNameResult{}, errors.New("session namer: profile is nil")
	}
	source = normalizeSessionNameSource(source)
	text = strings.TrimSpace(text)
	currentTitle = strings.TrimSpace(currentTitle)
	if text == "" {
		return sessionNameResult{}, errors.New("session namer: source text is empty")
	}
	callCtx, cancel := context.WithTimeout(ctx, sessionNameTimeout)
	defer cancel()

	model := sessionNamerModel(profile)
	if model == "" {
		return sessionNameResult{}, errors.New("session namer: model is empty")
	}
	// #834: gate temperature on the resolved cheap-model row. A Bedrock-style
	// wire id with no catalog row resolves synthesized; the protocol baseline
	// marks temperature send-by-default, so nothing prunes it and the provider
	// 400s — one dead request per session. Naming is deterministic decoration,
	// so omitting the parameter on doubt costs nothing.
	temp := sessionNamerTemperature(client, profile, model)
	// Ask the model not to reason. Reasoning models spend an output-token cap
	// on chain-of-thought before emitting the JSON title; under a small cap
	// they emit no content at all and the parse fails. The adapters send an
	// explicit off only for rows that list an off level and omit it otherwise,
	// so this is safe on every provider. The title budget itself is left
	// uncapped for the same reason: a model that cannot disable reasoning must
	// still be able to finish thinking and answer. sanitizeSessionName caps
	// titles locally because some providers reject schema length constraints.
	reasoningOff := llm.ReasoningEffortNone
	// Naming is best-effort decoration with its own short deadline. It opts out
	// of the turn retry wall budget so a naming storm does not add load while a
	// real turn waits on the same provider bucket.
	namerPolicy := llm.DefaultRetryPolicy()
	namerPolicy.RateLimitWallBudget = 0
	// A compaction refresh of an existing title asks whether the goal changed
	// rather than requiring a replacement title. Forcing a string invites the
	// model to paraphrase a title that still names the goal, or to echo a
	// schema/placeholder token. First-time naming (and compaction naming before
	// any title exists) still requires a real name.
	refresh := source == sessionNameSourceCompaction && currentTitle != ""
	nameSchema := sessionNameSchema()
	if refresh {
		nameSchema = compactionSessionNameSchema()
	}
	var config sessionNamerOptions
	if len(options) > 0 {
		config = options[0]
	}
	var prompt string
	if config.taskActor != nil && config.taskActor.Kind == "agent" {
		// Budget the task before framing so truncation cannot cut the boundary.
		prompt = replay.AgentSessionTaskFrame(config.taskActor, trimForSessionNamer(text))
	} else {
		prompt = sessionNamerUserPrompt(source, text, currentTitle)
	}
	opts := llm.GenerateObjectOptions{
		Client:          client,
		Provider:        profile.CheapProvider(),
		Model:           model,
		System:          new(sessionNamerSystemPrompt),
		Prompt:          &prompt,
		AdapterTimeout:  config.timeout,
		Temperature:     temp,
		ReasoningEffort: &reasoningOff,
		Sleep:           sleep,
		RetryPolicy:     &namerPolicy,
		Schema:          nameSchema,
	}
	res, err := llm.GenerateObject(callCtx, opts)
	if err != nil && temp != nil && isTemperatureUnsupported(err) {
		// Defense in depth: a row that vouches for temperature can still be
		// wrong (an id the catalog mis-knows). Retry exactly once with the
		// parameter dropped rather than failing the whole naming attempt.
		opts.Temperature = nil
		res, err = llm.GenerateObject(callCtx, opts)
	}
	if err != nil {
		return sessionNameResult{}, fmt.Errorf("session namer: %w", err)
	}

	obj, _ := res.Output.(map[string]any)
	name, _ := obj["name"].(string)
	name = sanitizeSessionName(name)
	changed, _ := obj["changed"].(bool)
	if refresh && (!changed || name == "" || strings.EqualFold(name, currentTitle)) {
		return sessionNameResult{Unchanged: true, Source: source, Usage: res.TotalUsage}, nil
	}
	if name == "" {
		return sessionNameResult{}, errors.New("session namer: generated name is empty")
	}
	return sessionNameResult{Name: name, Source: source, Usage: res.TotalUsage}, nil
}

func sessionNamerEnabled(profile *provider.Profile) bool {
	if profile == nil {
		return false
	}
	return sessionNamerModel(profile) != ""
}

// sessionNamerUsable reports whether a naming call is worth making at all: the
// session must outlive the current turn (one-shot TurnEndsProcess runs have no
// persistent UI listing a generated title), the profile must resolve a naming
// model, and the session must not already have learned that the current model
// choice's allowance is spent.
//
// Every launch path asks this one question, which is why the question has one
// name. sessionNamerEnabled answers only the model-resolution half and cannot
// see session state; a quota exhaustion is the same category of fact ("the
// namer cannot run") but is learned at runtime rather than read from config.
func (s *Session) sessionNamerUsable() bool {
	if s.cfg.TurnEndsProcess {
		return false
	}
	if !sessionNamerEnabled(s.currentProfile()) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.naming.quotaAllowsAttempt()
}

func sessionNamerModel(profile *provider.Profile) string {
	if profile == nil {
		return ""
	}
	if model := configuredSessionNamerModel(profile); model != "" {
		return model
	}
	return strings.TrimSpace(profile.Model())
}

// sessionNamerTemperature returns the naming call's temperature setting: a
// pointer to 0.0 when the resolved cheap-model row vouches for the parameter,
// nil when it does not or cannot vouch. Unknown capability must read as "do
// not send" rather than "send": a wrong send is a provider 400 (issue #834),
// while a wrong omit only loses a determinism hint the naming prompt's
// low-stakes output barely uses. The voucher is registry.TemperatureSupported,
// which requires a catalog row (a live-only or synthesized row inherits the
// protocol's send-by-default baseline without any catalog fact) and reads the
// protocol-keyed temperature path, so Google rows are judged on
// generation_config.temperature.
func sessionNamerTemperature(client *llm.Client, profile *provider.Profile, model string) *float64 {
	if client == nil || profile == nil || model == "" {
		return nil
	}
	res, err := client.Resolve(profile.CheapProvider() + "/" + model)
	if err != nil || !registry.TemperatureSupported(res) {
		return nil
	}
	temp := 0.0
	return &temp
}

// isTemperatureUnsupported reports whether err is a rejected-request error
// naming the temperature parameter as the rejected one. It delegates to
// llm.RejectedParameter, which reads the structured error.param and the
// message shapes the classifier already recognizes — every provider phrasing
// (Bedrock's "Unsupported parameter: 'temperature'", OpenAI's "Unrecognized
// request argument supplied: temperature", the "unknown field temperature"
// form, structured unknown_parameter/unsupported_parameter codes) — instead of
// re-matching provider prose here. The comparison is against the rejected
// protocol's own temperature path: a Google-protocol rejection names the
// nested spelling (registry.TemperaturePath(registry.ProtocolGoogle)),
// everything else the plain one, and an error with no protocol attribution is
// compared against both.
func isTemperatureUnsupported(err error) bool {
	if llm.Kind(err) != llm.KindInvalidRequest {
		return false
	}
	param := llm.RejectedParameter(err)
	if param == "" {
		return false
	}
	googleTempPath := registry.TemperaturePath(registry.ProtocolGoogle)
	switch llm.ErrorProtocol(err) {
	case registry.ProtocolGoogle:
		return param == googleTempPath
	case "":
		return param == "temperature" || param == googleTempPath
	default:
		return param == "temperature"
	}
}

func configuredSessionNamerModel(profile *provider.Profile) string {
	if profile == nil {
		return ""
	}
	return profile.ConfiguredCheapModel()
}

const sessionNamerSystemPrompt = `You generate concise session titles for a developer assistant.
The title is a durable label a human uses to find this session in a list, so it
must name the session's overarching goal: the problem the user wants solved
across the whole session.
Return only JSON matching the requested schema.
Rules:
- 2 to 6 words.
- Maximum 60 characters.
- Use Title Case.
- No ending punctuation.
- No quotes or markdown.
- Name the overall goal, not what was happening at one moment. Do not title the
  session after the current activity, the file being edited, or the test being
  debugged.`

func sessionNamerUserPrompt(source, text, currentTitle string) string {
	currentTitle = strings.TrimSpace(currentTitle)
	var label string
	switch normalizeSessionNameSource(source) {
	case sessionNameSourceCompaction:
		label = "Use this compaction summary/checkpoint to refresh the session title. The title must still name the session's overarching goal, not the momentary activity. Keep the current title unless it no longer names the goal. Find the goal in the user's original request and the conversation timeline."
		if currentTitle != "" {
			// Some naming providers run in JSON mode without schema
			// enforcement, so the reply contract must also travel in the
			// prompt or the model cannot know the refresh schema's fields.
			label += " Reply with JSON: {\"changed\": true|false, \"name\": \"\"}. Set \"changed\" to false and leave \"name\" empty when the current title still names the goal. Set \"changed\" to true and give a 2-6 word Title Case replacement in \"name\" only when the goal genuinely changed."
		}
	default:
		label = "Use this initial user prompt to name the session"
	}
	prompt := label + ":\n\n"
	if currentTitle != "" {
		prompt += "Current title: " + currentTitle + "\n\n"
	}
	return prompt + trimForSessionNamer(text)
}

func sessionNameSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": "A short human-readable session title.",
			},
		},
		"required": []string{"name"},
	}
}

// compactionSessionNameSchema asks a compaction refresh whether the session's
// goal changed. Both properties are required because strict structured-output
// modes on several providers reject optional properties; an unchanged refresh
// answers changed=false with an empty name, which also removes the prompt
// pressure that made models fabricate a replacement title.
func compactionSessionNameSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"changed": map[string]any{
				"type":        "boolean",
				"description": "True only if the session's overarching goal genuinely changed and the current title is now misleading. Default false.",
			},
			"name": map[string]any{
				"type":        "string",
				"description": "Replacement title (2 to 6 words, Title Case, <=60 chars). Always present in the response; keep empty when changed is false.",
			},
		},
		"required": []string{"changed", "name"},
	}
}

func normalizeSessionNameSource(source string) string {
	switch strings.TrimSpace(source) {
	case sessionNameSourceCompaction:
		return sessionNameSourceCompaction
	default:
		return sessionNameSourcePrompt
	}
}

func trimForSessionNamer(text string) string {
	text = strings.TrimSpace(text)
	const maxRunes = 4000
	if utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	runes := []rune(text)
	return string(runes[:maxRunes]) + "\n...[truncated]"
}

func sanitizeSessionName(name string) string {
	const boundaryQuotes = "\"'`“”‘’"
	trimTrailingBoundary := func(r rune) bool {
		return unicode.IsPunct(r) || unicode.IsSpace(r) || strings.ContainsRune(boundaryQuotes, r)
	}
	trimLeadingBoundary := func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(boundaryQuotes, r)
	}

	name = strings.TrimSpace(name)
	name = strings.Trim(name, boundaryQuotes)
	name = strings.Join(strings.Fields(name), " ")
	name = strings.TrimLeftFunc(name, trimLeadingBoundary)
	name = strings.TrimRightFunc(name, trimTrailingBoundary)
	if utf8.RuneCountInString(name) > sessionNameMaxRunes {
		runes := []rune(name)
		name = strings.TrimSpace(string(runes[:sessionNameMaxRunes]))
		name = strings.TrimRightFunc(name, trimTrailingBoundary)
	}
	return name
}

//go:fix inline
func (s *Session) launchInitialPromptNamer(ctx context.Context, input string, taskActor ...*schema.SessionActor) {
	if s.stateDir == "" && !s.cfg.testOnly.forceSessionNamer {
		return
	}
	if !s.sessionNamerUsable() {
		return
	}
	if strings.TrimSpace(input) == "" {
		return
	}
	release, err := s.beginNamingRetirementMutation()
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.closingOrClosedLocked() || !s.naming.beginPromptAttempt() {
		s.mu.Unlock()
		release()
		return
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.finishSessionNamer(release)
		err := s.nameSessionFromText(ctx, sessionNameSourcePrompt, input, taskActor...)
		s.mu.Lock()
		s.naming.clearPromptPendingAfterAttempt(err)
		s.mu.Unlock()
	}()
}

// finishSessionNamer releases only after provider, advisory, event and autosave
// effects have settled. The pending count also represents work registered before
// process-controller attachment; promptPending retains its original sticky role.
func (s *Session) finishSessionNamer(release func()) {
	s.mu.Lock()
	s.naming.endAttempt()
	s.mu.Unlock()
	release()
	s.sendersWG.Done()
}

// suppressSessionNamerIfQuotaExhausted disables naming for the rest of this
// session when err says the resolved naming model's allowance is spent, and
// reports whether it did.
//
// Only a quota exhaustion earns this. An ordinary rate limit shares its HTTP
// status but clears in seconds, so retrying it on a later turn is exactly
// right; a spent allowance can be days from returning, and re-dispatching it
// every turn buys nothing but a wasted round trip and a duplicate advisory.
//
// The error arrives wrapped (nameSession adds "session namer: %w"), so this
// reads it with llm.Kind, which walks the chain, rather than llm.DeclaredKind.
// That is safe here and not in the API-log capture path: this error came from
// this process's own llm client, not from an adapter of unverified provenance.
func (s *Session) suppressSessionNamerIfQuotaExhausted(err error) bool {
	if llm.Kind(err) != llm.KindQuotaExceeded {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.naming.suppressQuotaExhausted()
}

// ungatedFoldRevision, as a publishedRevision, marks a naming attempt that
// carries no fold-publication staleness gate: applySessionNameResult applies
// it unconditionally. Real publication revisions are historyRevision values,
// always positive.
const ungatedFoldRevision = -1

// launchCompactionNamerGated launches the async naming goroutine, threading the
// launching fold's publication revision into it for the completion-side
// staleness comparison inside applySessionNameResult's locked apply. A caller
// outside a fold flush passes ungatedFoldRevision.
func (s *Session) launchCompactionNamerGated(ctx context.Context, turn schema.Turn, publishedRevision int) {
	if s.stateDir == "" {
		return
	}
	if !s.sessionNamerUsable() {
		return
	}
	if !turn.Kind.IsCompaction() || strings.TrimSpace(turn.Message.Text()) == "" {
		return
	}
	if !s.shouldNameFromCompaction() {
		return
	}
	release, err := s.beginNamingRetirementMutation()
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		release()
		return
	}
	s.naming.beginAttempt()
	s.sendersWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.finishSessionNamer(release)
		_ = s.nameSessionFromCompactionTurnGated(ctx, turn, publishedRevision)
	}()
}

func (s *Session) nameSessionFromCompactionTurnGated(ctx context.Context, turn schema.Turn, publishedRevision int) error {
	if !turn.Kind.IsCompaction() {
		return nil
	}
	text := strings.TrimSpace(turn.Message.Text())
	if text == "" {
		return nil
	}
	if !s.shouldNameFromCompaction() {
		return nil
	}
	return s.nameSessionFromTextGated(ctx, sessionNameSourceCompaction, text, publishedRevision)
}

func (s *Session) handleCompactionTurn(t schema.Turn) {
	s.mu.Lock()
	publishedRevision := s.newestPublishedFoldRevision
	s.mu.Unlock()
	s.attentionMu.Lock()
	writeErr := s.writeTranscriptLocked(t)
	if t.Kind.IsCompaction() {
		s.mu.Lock()
		changed := s.resetEnvContextTrackerLocked()
		s.mu.Unlock()
		s.attentionMu.Unlock()
		if changed {
			s.maybeAutoSave()
		}
	} else {
		s.attentionMu.Unlock()
	}
	s.handleCompactionTurnEffects(t, writeErr, false, publishedRevision, false)
	if t.Kind.IsCompaction() {
		s.steerCompactionTaskReminderForFold(publishedRevision)
	}
	// A retained compaction-turn write (whole line landed, sync failed) returns
	// nil and queues its diagnostic; surface it now, outside the door.
	s.surfaceTranscriptWarnings()
}

// handleCompactionTurnEffects runs a compaction turn's post-write side
// effects. writeErr is the outcome of the turn's transcript append in the
// OnCompactionTurn fallback path above. A fold publisher records its turns in
// its publication transaction's one commit (under attentionMu, where emitting
// is unsafe), reports that commit's failure itself and hands nil here. The one sanctioned emission under that door is
// appendEnvironmentContext's EventEnvironment, which publishes under the door
// so the entry is in history before the event exists, and pays a single emit
// for it; the effects this function runs stay outside because they are
// unbounded work that re-enters the locks the door holds.
// superseded reports that a NEWER fold publication has
// already flushed its deferred effects: the last-write-wins compaction naming
// is skipped so a stale parked flush cannot overwrite the newer fold's; the
// compaction-turn event still runs because it describes published work.
// withheld marks a turn whose marker the fold's failed commit left out of the
// transcript: the in-memory fold still stands, so the notes and memory projection
// resets still run — the turns the fold folded away are gone from what the
// model sees, and the change gates must forget the last projected state so
// the next request re-emits it — while the compaction-turn event and the
// session namer stay suppressed: they announce a marker the transcript
// never received.
// publishedRevision is the launching fold's publication sequence
// (historyRevision at its publish; the fallback path passes the newest
// published fold revision), re-checked at naming COMPLETION against
// newestPublishedFoldRevision so an async namer launched before a newer
// fold published cannot finish later and overwrite the newer fold's name.
func (s *Session) handleCompactionTurnEffects(t schema.Turn, writeErr error, superseded bool, publishedRevision int, withheld bool) {
	s.reportCompactionTranscriptAppend(writeErr)
	if t.Kind.IsCompaction() {
		// The projection resets are fold-dependent, not marker-dependent: the
		// change gate must forget the last projected block and re-emit the
		// current state (see resetNotesProjectionAfterCompaction), whether or
		// not the marker announcing the fold survived its staged writes.
		s.resetNotesProjectionAfterCompaction()
		s.resetMemoryProjectionAfterCompaction()
		if !withheld {
			s.emit(events.CompactionTurnData{Kind: string(t.Kind), Text: t.Message.Text()})
		}
	}
	if withheld || superseded {
		return
	}
	s.launchCompactionNamerGated(s.sessionCtx, t, publishedRevision)
}

// steerCompactionTaskReminderForFold injects the full task list once for a
// compaction published at publishedRevision; refused at enqueue time if a newer
// fold has published since this flush's supersession check.
func (s *Session) steerCompactionTaskReminderForFold(publishedRevision int) {
	if s.taskStore == nil {
		return
	}
	if reminder := taskReminderFull(s.taskStore); reminder != "" {
		if err := s.steerKindForFold(reminder, events.SteeringKindTaskList, publishedRevision); err != nil {
			s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("steering admission failed: %v", err)})
		}
	}
}

func (s *Session) reportCompactionTranscriptAppend(err error) {
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("transcript compaction write: %v", err)})
	}
}

func (s *Session) shouldNameFromCompaction() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.naming.acceptsSource(sessionNameSourceCompaction)
}

// currentSessionName returns the session's existing title, or "" when none is
// set. The compaction namer passes it into the naming prompt so a refresh can
// preserve a goal-level title instead of re-deriving one from text that may
// have lost the original goal to compaction truncation or shedding.
func (s *Session) currentSessionName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.naming.value
}

func (s *Session) nameSessionFromText(ctx context.Context, source, text string, taskActor ...*schema.SessionActor) error {
	return s.nameSessionFromTextGated(ctx, source, text, ungatedFoldRevision, taskActor...)
}

// nameSessionFromTextGated is nameSessionFromText threading the launching
// fold's publication revision through to the completion-side staleness
// comparison in applySessionNameResult. The nameSessionFromTextFunc test
// seam replaces the naming wholesale and bypasses the gate; gated
// production callers exercise it on the real path.
func (s *Session) nameSessionFromTextGated(ctx context.Context, source, text string, publishedRevision int, taskActor ...*schema.SessionActor) error {
	source = normalizeSessionNameSource(source)
	if !s.shouldApplySessionName(source) {
		return nil
	}
	ctx = s.apiLogContext(ctx)
	if s.nameSessionFromTextFunc != nil {
		return s.nameSessionFromTextFunc(ctx, source, text)
	}

	namerClient := s.client
	if s.cfg.testOnly.namerClient != nil {
		namerClient = s.cfg.testOnly.namerClient
	}
	options := sessionNamerOptions{timeout: s.providerAdapterTimeout()}
	if len(taskActor) > 0 {
		options.taskActor = taskActor[0]
	}
	result, err := nameSession(ctx, namerClient, s.currentProfile(), source, text, s.currentSessionName(), s.cfg.LLMSleep, options)
	if err != nil {
		// Record the suppression before writing the advisory: the advisory is
		// the only externally observable marker that this attempt finished, so
		// anything that waits on it must find the decision already made.
		suppressed := s.suppressSessionNamerIfQuotaExhausted(err)
		summary := fmt.Sprintf("Failed to generate %s-derived session name", sessionNameSourceLabel(source))
		if suppressed {
			summary += "; session naming disabled for this session (provider allowance spent)"
		}
		s.appendSessionNamerLog(sessionlog.SessionLogEntry{
			Kind:     "advisory",
			Action:   "session_namer",
			Summary:  summary,
			Outcome:  "failure",
			Failures: []string{err.Error()},
		})
		return err
	}
	return s.applySessionNameResult(result, publishedRevision)
}

// applySessionNameResult applies a naming outcome, with a completion-side
// staleness comparison for fold-derived names: a naming attempt launched for
// publication revision publishedRevision is dropped when a newer fold has
// published since, so an asynchronous naming goroutine that finishes late
// cannot overwrite a name derived from a newer publication.
// ungatedFoldRevision applies unconditionally. The
// newestPublishedFoldRevision read happens HERE,
// lexically inside the same s.mu hold that applies the name — a closure
// evaluated under this hold could not lock s.mu itself without deadlocking,
// and a read outside it would race the publish-time write.
func (s *Session) applySessionNameResult(result sessionNameResult, publishedRevision int) error {
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return context.Canceled
	}
	if !s.naming.acceptsGeneratedName(result.Source, publishedRevision, s.newestPublishedFoldRevision) {
		s.mu.Unlock()
		return nil
	}
	if result.Unchanged {
		s.mu.Unlock()
		s.appendSessionNamerLog(sessionlog.SessionLogEntry{
			Kind:    "advisory",
			Action:  "session_namer",
			Summary: fmt.Sprintf("Kept existing session name after %s refresh", sessionNameSourceLabel(result.Source)),
			Outcome: "success",
		})
		return nil
	}
	s.naming.applyGenerated(result, s.sclock().Now().UTC())
	s.mu.Unlock()
	// The hub can reread metadata as soon as it sees the new name. A user
	// rename during the save takes precedence over this announcement.
	s.maybeAutoSave()
	if s.currentSessionName() == result.Name {
		s.emit(events.SessionNameChangedData{Name: result.Name, Source: result.Source})
	}

	s.appendSessionNamerLog(sessionlog.SessionLogEntry{
		Kind:    "advisory",
		Action:  "session_namer",
		Summary: fmt.Sprintf("Suggested %s-derived session name: %s", sessionNameSourceLabel(result.Source), result.Name),
		Outcome: "success",
	})
	return nil
}

func (s *Session) shouldApplySessionName(source string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.naming.acceptsSource(source)
}

func (s *Session) appendSessionNamerLog(entry sessionlog.SessionLogEntry) {
	if s.stateDir == "" {
		return
	}
	entry.Kind = "advisory"
	entry.Action = "session_namer"
	logPath := schema.SessionLogPath(s.stateDir, s.id)
	s.reportSessionNamerLogAppend(sessionlog.AppendEntry(logPath, entry))
}

func (s *Session) reportSessionNamerLogAppend(err error) {
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("session namer log append failed: %v", err)})
	}
}

func sessionNameSourceLabel(source string) string {
	switch normalizeSessionNameSource(source) {
	case sessionNameSourceCompaction:
		return "compaction"
	default:
		return "prompt"
	}
}
