package contextmgr

import (
	"fmt"
	"math"
	"slices"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// RecordInputTokens stores the exact input token count from an API response, the
// history length at that point, and the anchor fingerprinting the turn at
// historyLen-1, so subsequent turns price from the count instead of char/4. An
// empty anchor stands as counts did before anchors existed.
func (cm *Manager) RecordInputTokens(tokens int, historyLen int, anchor string) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.recordInputTokensLocked(tokens, historyLen, anchor)
}

// RecordInputTokensFor records an API measurement only when the manager still
// holds the profile that produced it. A SetProfile landing while the request was
// in flight already invalidated it, and the estimator reads the target, so such a
// count would be wrong under the new rules too.
func (cm *Manager) RecordInputTokensFor(profile *provider.Profile, tokens int, historyLen int, anchor string) bool {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if !sameProfileTarget(cm.profile, profile) {
		return false
	}
	cm.recordInputTokensLocked(tokens, historyLen, anchor)
	return true
}

func (cm *Manager) recordInputTokensLocked(tokens int, historyLen int, anchor string) {
	if cm.cycleInputTokens == 0 && tokens > 0 {
		cm.cycleInputTokens = tokens
	}
	cm.lastInputTokens = tokens
	cm.historyLenAtMeasure = historyLen
	cm.measuredAnchor = anchor
	cm.measuredTarget = measurementTarget(cm.profile)
}

// EarlyCompactBaseline returns the first request size for this cycle. Without
// usage, discount the same system prompt estimate included in the total.
func (cm *Manager) EarlyCompactBaseline(profile *provider.Profile, sysPromptChars int) (int, bool) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.profile != profile {
		return 0, false
	}
	if cm.cycleInputTokens == 0 {
		return sysPromptChars / 4, true
	}
	return cm.cycleInputTokens, true
}

// ResetAfterCompaction starts a new cycle when the session publishes a fold.
func (cm *Manager) ResetAfterCompaction() {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.clearMeasurementLocked()
	cm.cycleInputTokens = 0
}

// ClearInputMeasurement invalidates the measured prefix between compaction
// layers. Keep the cycle baseline: a staged pass may not publish a fold.
func (cm *Manager) ClearInputMeasurement() {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.clearMeasurementLocked()
}

// clearMeasurementLocked drops the count together with its prefix identity and
// producing target. Callers hold cm.mu.
func (cm *Manager) clearMeasurementLocked() {
	cm.lastInputTokens = 0
	cm.historyLenAtMeasure = 0
	cm.measuredAnchor = ""
	cm.measuredTarget = ""
}

// measurementTarget names the instance, model, and protocol a count belongs to.
func measurementTarget(profile *provider.Profile) string {
	if profile == nil {
		return ""
	}
	return profile.ID() + "/" + profile.Model() + "/" + profile.Protocol()
}

// SetProfile replaces the provider profile so that ContextWindowSize() and
// other profile-derived values stay current after a model change. An exact
// token count belongs only to the instance, model, and protocol that produced
// it, so changing any part of that target invalidates the measurement.
func (cm *Manager) SetProfile(profile *provider.Profile) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if !sameProfileTarget(cm.profile, profile) {
		cm.clearMeasurementLocked()
		// The unknown-window disclosure names the model it assumed for, so
		// it belongs to the outgoing target: a different model — still
		// unknown — discloses its own assumption on its first fold.
		cm.assumedWindowDisclosed = false
	} else if (cm.profile.CompactionThreshold() > 0) != (profile.CompactionThreshold() > 0) {
		cm.assumedWindowDisclosed = false
	}
	cm.profile = profile
	// Any change to the profile can change what the estimator reads (the
	// replay rule, and every resolved field the estimator bills against), and
	// the memo cannot afford a deep compare of the resolved row on its hot path.
	// A generation counter makes any swap a miss, including a swap to a profile
	// that compares equal.
	cm.profileGen++
}

func sameProfileTarget(a, b *provider.Profile) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.ID() != b.ID() || a.Model() != b.Model() || a.Protocol() != b.Protocol() {
		return false
	}
	// The estimator reads more of the row than its identity (see
	// EstimatorTargetsEquivalent), so every field it reads has to match before a
	// measurement may survive: the count was taken under the old rules.
	return sameEstimatorTarget(a.Resolved(), b.Resolved())
}

// sameEstimatorTarget compares the resolved fields the token estimator reads. The
// rules belong to the estimator, so the comparison lives with them
// (llm.EstimatorTargetsEquivalent) and this only names what it is for here.
func sameEstimatorTarget(a, b registry.Resolved) bool {
	return llm.EstimatorTargetsEquivalent(a, b)
}

// currentProfile returns the active profile under cm.mu so reads do not race
// SetProfile (called from Session.SetModel). The profile pointer is swapped
// atomically; a caller uses the returned value for the duration of one operation.
func (cm *Manager) currentProfile() *provider.Profile {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return cm.profile
}

// LastInputTokens returns the most recently recorded input token count.
func (cm *Manager) LastInputTokens() int {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return cm.lastInputTokens
}

// LastInputMeasurement returns the count with the measured length, its prefix
// anchor, and the target that produced it, for persistence. It answers zeros
// unless configured is that target: a --model-fallback count belongs to the
// fallback, which a resume under the configured model must not inherit.
func (cm *Manager) LastInputMeasurement(configured *provider.Profile) (tokens, measuredLen int, anchor, target string) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.lastInputTokens <= 0 || cm.measuredTarget == "" || cm.measuredTarget != measurementTarget(configured) {
		return 0, 0, "", ""
	}
	return cm.lastInputTokens, cm.historyLenAtMeasure, cm.measuredAnchor, cm.measuredTarget
}

// RestoreInputMeasurement seeds a persisted count only when this manager's
// profile is the target that produced it and history still carries the measured
// prefix, whose last turn must fingerprint to anchor. A missing target or anchor
// is a meta written before they existed, and such a count is not trusted.
func (cm *Manager) RestoreInputMeasurement(tokens int, measuredLen int, anchor string, target string, history []schema.Turn) bool {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if tokens <= 0 || target == "" || target != measurementTarget(cm.profile) {
		return false
	}
	if anchor == "" || measuredLen <= 0 || !prefixAnchorHolds(anchor, history, measuredLen) {
		return false
	}
	cm.recordInputTokensLocked(tokens, measuredLen, anchor)
	return true
}

// Pressure returns the current context pressure as a fraction of the window.
// It may exceed 1.0 when the estimated usage is larger than the window.
func (cm *Manager) Pressure(history []schema.Turn, sysPromptChars int) float64 {
	return cm.estimatePressure(history, sysPromptChars)
}

// estimatePressure calculates what fraction of the context window is in use.
// Uses actual API-reported token counts when available, falling back to char/4.
// One profile snapshot covers the window, the measurement, and the estimate, so
// a model switch (SetProfile) cannot pair one model's window with another's
// tokens.
func (cm *Manager) estimatePressure(history []schema.Turn, sysPromptChars int) float64 {
	prof, lastTokens, measuredLen, anchor, _ := cm.profileSnapshot()
	return cm.pressureFromSnapshot(prof, lastTokens, measuredLen, anchor, history, sysPromptChars)
}

// pressureWithProfile reads pressure and the profile it was measured against from
// ONE snapshot, so a compaction layer's decision and that layer's before/after
// diagnostics describe one model even if SetProfile lands in between.
func (cm *Manager) pressureWithProfile(history *[]schema.Turn, sysPromptChars int) (float64, *provider.Profile) {
	prof, lastTokens, measuredLen, anchor, _ := cm.profileSnapshot()
	return cm.pressureFromSnapshot(prof, lastTokens, measuredLen, anchor, *history, sysPromptChars), prof
}

// pressureFromSnapshot is estimatePressure's core for callers that already hold a
// (profile, measurement) snapshot. The compaction phases read pressure and their
// before/after diagnostics from one snapshot apiece, so a concurrent SetProfile
// cannot decide a layer by one model and describe it by another.
func (cm *Manager) pressureFromSnapshot(prof *provider.Profile, lastTokens, measuredLen int, anchor string, history []schema.Turn, sysPromptChars int) float64 {
	cw, _ := effectiveWindowOf(prof)
	if cw <= 0 {
		return 0
	}
	used := cm.estimateUsedTokensFor(prof, lastTokens, measuredLen, anchor, history, sysPromptChars)
	return pressureOf(used, cw)
}

// contextWindowOf returns the profile's context window, or 0 when the manager
// has no profile. A Manager built without one (NewManager(nil, ...), as the
// session-log strategy tests do) has no window to read, and the readers below
// report "unknown" for that rather than crashing.
func contextWindowOf(prof *provider.Profile) int {
	if prof == nil {
		return 0
	}
	return prof.ContextWindowSize()
}

// EffectiveWindow is the window the budget sites read: the profile's real
// window when it has one, and an assumed window when the model's window is
// unknown (expanding to at least ceil(CompactionThreshold / DefaultCompactAt)
// when the profile declares a compaction threshold). A nil profile — a manager
// without a model, as test harnesses build — has nothing to assume against and
// stays (0, false).
func EffectiveWindow(prof *provider.Profile) (window int, assumed bool) {
	if prof == nil {
		return 0, false
	}
	if cw := contextWindowOf(prof); cw > 0 {
		return cw, false
	}
	if ct := prof.CompactionThreshold(); ct > 0 {
		return max(AssumedContextWindow, int(math.Ceil(float64(ct)/DefaultCompactAt))), true
	}
	return AssumedContextWindow, true
}

func effectiveWindowOf(prof *provider.Profile) (window int, assumed bool) {
	return EffectiveWindow(prof)
}

type layerThresholds struct {
	warn       float64
	checkpoint float64
	summarize  float64
}

func (cm *Manager) thresholdsFor(prof *provider.Profile) layerThresholds {
	ct := prof.CompactionThreshold()
	if ct <= 0 {
		return layerThresholds{
			warn:       cm.WarnThreshold,
			checkpoint: cm.CheckpointThreshold,
			summarize:  cm.SummarizeThreshold,
		}
	}
	cw, _ := EffectiveWindow(prof)
	if cw <= 0 || ct >= cw {
		return layerThresholds{
			warn:       cm.WarnThreshold,
			checkpoint: cm.CheckpointThreshold,
			summarize:  cm.SummarizeThreshold,
		}
	}
	fraction, _ := cm.compactFraction(prof, cw)
	lead := min(nudgeLead, fraction*0.20)
	warn := min(selfCompactNudgeAt, max(0, fraction-lead))
	checkpoint := fraction
	summarize := max(fraction, min(fraction*(summarizeBackstopAt/DefaultCompactAt), summarizeBackstopAt))
	if cm.thresholdScale > 0 && cm.thresholdScale != 1.0 {
		warn = max(0.20, warn*cm.thresholdScale)
		checkpoint = max(0.20, checkpoint*cm.thresholdScale)
		summarize = max(0.20, summarize*cm.thresholdScale)
	}
	return layerThresholds{
		warn:       warn,
		checkpoint: checkpoint,
		summarize:  summarize,
	}
}

// The settings that can supply the effective compaction threshold (issue #9362).
const (
	// CompactionSourceSession is the session's compact_at_percent.
	CompactionSourceSession = "session"
	// CompactionSourceModelRow is the model row's compaction_threshold.
	CompactionSourceModelRow = "model row"
)

// compactFraction selects the checkpoint fraction before scaling when the
// model row declares compaction_threshold, and names the setting that
// supplied it. The row is the baseline; the session's explicit compact_at
// percent replaces it only when it is lower. thresholdsFor and the source
// reporters below share this one selection, so they can never disagree.
func (cm *Manager) compactFraction(prof *provider.Profile, cw int) (fraction float64, source string) {
	fraction = float64(prof.CompactionThreshold()) / float64(cw)
	source = CompactionSourceModelRow
	if cm.explicitCompactAt > 0 && cm.explicitCompactAt < fraction {
		fraction, source = cm.explicitCompactAt, CompactionSourceSession
	}
	return fraction, source
}

// rowFraction is the model row's compaction_threshold as a fraction of the
// window it is measured against, and ok=false when the row declares none that
// thresholdsFor would use: no threshold, or no window to measure it against.
func rowFraction(prof *provider.Profile) (fraction float64, cw int, ok bool) {
	ct := prof.CompactionThreshold()
	if ct <= 0 {
		return 0, 0, false
	}
	cw, _ = EffectiveWindow(prof)
	if cw <= 0 || ct >= cw {
		return 0, 0, false
	}
	return float64(ct) / float64(cw), cw, true
}

// CompactionThresholdSourceFor names the setting that produced the effective
// compaction threshold for prof: CompactionSourceSession or
// CompactionSourceModelRow when the row declares one (the only case in which
// a threshold is reported at all), and "" otherwise.
func (cm *Manager) CompactionThresholdSourceFor(prof *provider.Profile) string {
	_, cw, ok := rowFraction(prof)
	if !ok {
		return ""
	}
	_, source := cm.compactFraction(prof, cw)
	return source
}

// CompactionOverride describes a session whose compact_at_percent and model
// row compaction_threshold are both set and differ. Either way the lower one
// is the effective threshold (compactFraction); this reports which, so the
// loser is not silently discarded (issue #9362).
type CompactionOverride struct {
	Source     string  // CompactionSourceSession or CompactionSourceModelRow
	Effective  float64 // the winning setting, as a fraction of the window
	Overridden float64 // the losing setting, as a fraction of the window
	Window     int     // the window both fractions are measured against
}

// CompactionOverrideFor reports the override for prof. ok=false when the
// two settings do not both apply or agree, in which case nothing is hidden.
func (cm *Manager) CompactionOverrideFor(prof *provider.Profile) (CompactionOverride, bool) {
	row, cw, ok := rowFraction(prof)
	// The two settings agree when their token thresholds are within one
	// token of each other: the row is a token count on the real window, and
	// a percent that names the same threshold lands a fraction of a token
	// away whenever the window is not a multiple of 100 (70% of 1,048,576 is
	// 734,003.2). That is not an override.
	if !ok || cm.explicitCompactAt <= 0 || math.Abs(row-cm.explicitCompactAt) <= 1/float64(cw) {
		return CompactionOverride{}, false
	}
	fraction, source := cm.compactFraction(prof, cw)
	overridden := cm.explicitCompactAt
	if source == CompactionSourceSession {
		overridden = row
	}
	return CompactionOverride{Source: source, Effective: fraction, Overridden: overridden, Window: cw}, true
}

// Warning is the startup diagnostic naming the effective threshold, where it
// came from, and the setting it replaced.
func (o CompactionOverride) Warning() events.WarningData {
	name := func(source string) string {
		if source == CompactionSourceSession {
			return "the session's compact_at_percent"
		}
		return "the model row's compaction_threshold"
	}
	tokens := func(fraction float64) int { return int(math.Round(fraction * float64(o.Window))) }
	pct := func(fraction float64) float64 { return fraction * 100 }
	return events.WarningData{Message: fmt.Sprintf(
		"compaction threshold %d tokens (%.0f%% of the %d-token window) comes from %s and overrides %s (%d tokens, %.0f%%)",
		tokens(o.Effective), pct(o.Effective), o.Window, name(o.Source), name(otherSource(o.Source)), tokens(o.Overridden), pct(o.Overridden))}
}

func otherSource(source string) string {
	if source == CompactionSourceSession {
		return CompactionSourceModelRow
	}
	return CompactionSourceSession
}

// WarnThresholdFor returns the active self-compact nudge threshold fraction for prof.
func (cm *Manager) WarnThresholdFor(prof *provider.Profile) float64 {
	return cm.thresholdsFor(prof).warn
}

// HasExplicitCompactConfig reports whether the session or model row explicitly
// configures when compaction should happen. When true, the caller suppresses
// the early compact_context disclosure: the configured warn and checkpoint
// thresholds are already the operator's chosen prompts, and a second, earlier
// disclosure would override that choice. A model row that merely inherits a
// parent profile does not count (CompactionThreshold returns zero for those).
func (cm *Manager) HasExplicitCompactConfig(prof *provider.Profile) bool {
	return cm.explicitCompactAt > 0 || prof.CompactionThreshold() > 0
}

// CheckpointThresholdFor returns the active Layer 1 checkpoint threshold fraction for prof.
func (cm *Manager) CheckpointThresholdFor(prof *provider.Profile) float64 {
	return cm.thresholdsFor(prof).checkpoint
}

// AssumedContextWindow is the window the manager budgets against when the
// model's real one is unknown — no user row declares it, the catalog has no
// row, and no live listing supplied one (issue #4564). A zero window used to
// mean "no limit": compaction went dead, and every
// round resent the full accumulated history. Unknown instead assumes a
// window small enough that compaction errs toward folding too early. 128K is
// the floor of current frontier text models' advertised windows, so the
// assumption undershoots only sub-128K models, whose oversized requests fail
// at the API either way; the disclosure names the remedy — declare
// context_window on the provider's model row.
const AssumedContextWindow = 128_000

// UnknownWindowInputTripwire is the exact input-token measurement at which an
// unknown-window session folds regardless of the window math (issue #4564): a
// few hundred K. The tripwire is independent of the assumed window and of the
// configured thresholds, so growth stays bounded even if the assumption or
// the thresholds are wrong. A known window governs on its own, so the
// tripwire never fires for one.
const UnknownWindowInputTripwire = 200_000

// resolvedTargetOf returns the profile's resolved registry row, or the zero row
// when there is no profile: the estimator then falls back to the names the turns
// carry, exactly as the targetless estimator did before the profile-aware
// accounting.
func resolvedTargetOf(prof *provider.Profile) registry.Resolved {
	if prof == nil {
		return registry.Resolved{}
	}
	return prof.Resolved()
}

// profileSnapshot reads the active profile together with the API measurement
// that belongs to it, in one critical section. SetProfile swaps the profile and
// clears the measurement in one section of the same lock, so reading them in
// separate sections could pair one model's window with another model's cleared
// measurement.
func (cm *Manager) profileSnapshot() (*provider.Profile, int, int, string, uint64) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return cm.profile, cm.lastInputTokens, cm.historyLenAtMeasure, cm.measuredAnchor, cm.profileGen
}

// estimateUsedTokens is the pure token-accounting core shared by estimatePressure
// and EstimateUsage: it returns the estimated input tokens for a history given the
// last API-reported token count and the history length at which it was measured.
// When a measurement is available and still applies (lastTokens > 0 and the
// measured length is within the current history), it uses the measurement as a
// baseline and estimates only the turns appended since; otherwise it falls back to
// the char/4 heuristic over the whole history plus the system prompt. It takes a
// fresh profile snapshot for callers that hold none.
func (cm *Manager) estimateUsedTokens(lastTokens, measuredLen int, anchor string, history []schema.Turn, sysPromptChars int) int {
	return cm.estimateUsedTokensFor(cm.currentProfile(), lastTokens, measuredLen, anchor, history, sysPromptChars)
}

// estimateUsedTokensFor is the snapshot-taking core: the caller passes the same
// profile it read the window from, so a model switch mid-computation cannot
// combine one model's window with another model's accounting.
func (cm *Manager) estimateUsedTokensFor(prof *provider.Profile, lastTokens, measuredLen int, anchor string, history []schema.Turn, sysPromptChars int) int {
	if lastTokens > 0 && measuredLen <= len(history) && prefixAnchorHolds(anchor, history, measuredLen) {
		// Use the known token count as baseline, then estimate only new turns.
		return lastTokens + cm.estimateTokensFor(prof, history[measuredLen:])
	}
	// Fall back to char/4 for everything.
	return cm.estimateTokensFor(prof, history) + sysPromptChars/4
}

// EstimatePressure returns the estimated fraction of context window in use.
func (cm *Manager) EstimatePressure(history []schema.Turn, sysPromptChars int) float64 {
	return cm.estimatePressure(history, sysPromptChars)
}

// EstimateStatus returns the estimated context usage and pressure from one
// (profile, measurement) snapshot and one pass over history.
func (cm *Manager) EstimateStatus(history []schema.Turn, sysPromptChars int) (schema.ContextMetrics, float64) {
	metrics, pressure, _ := cm.EstimateStatusFor(history, sysPromptChars)
	return metrics, pressure
}

// pressureOf reports used as a fraction of window. A zero or negative window
// has no fraction to report. The result may exceed 1.0 when used exceeds
// window.
func pressureOf(used, window int) float64 {
	if window <= 0 {
		return 0
	}
	return float64(used) / float64(window)
}

// EstimateUsage returns the estimated used, total, and remaining context
// tokens, with Assumed marking a Window that is the unknown-window assumption
// rather than a size anything vouches for. It delegates to EstimateStatus, so
// the window, the measurement, and the estimate come from one snapshot.
func (cm *Manager) EstimateUsage(history []schema.Turn, sysPromptChars int) schema.ContextMetrics {
	metrics, _ := cm.EstimateStatus(history, sysPromptChars)
	return metrics
}

// ApplyThresholdScale scales all compaction thresholds on cm by the given
// factor. A factor of 0 or 1 leaves defaults unchanged.
//
// Thresholds are clamped to a minimum of 0.20 so that aggressive scaling
// doesn't collapse all layers into a narrow band.
func ApplyThresholdScale(cm *Manager, scale float64) {
	cm.thresholdScale = scale
	if scale > 0 && scale != 1.0 {
		clamp := func(v float64) float64 {
			if v < 0.20 {
				return 0.20
			}
			return v
		}
		cm.WarnThreshold = clamp(cm.WarnThreshold * scale)
		cm.CheckpointThreshold = clamp(cm.CheckpointThreshold * scale)
		cm.SummarizeThreshold = clamp(cm.SummarizeThreshold * scale)
	}
}

// estimateTokens estimates token count for turns using the char/4 heuristic.
// The manager's profile knows the target's protocol and reasoning capabilities,
// so thinking text is billed exactly for the adapters that replay it: history
// accounting that kept it at zero let compaction defer past the window an
// oversized request would cross. It takes a fresh profile snapshot for callers
// that hold none.
func (cm *Manager) estimateTokens(turns []schema.Turn) int {
	return cm.estimateTokensFor(cm.currentProfile(), turns)
}

// estimateTokensFor is the snapshot-taking estimator: the caller passes the
// same profile whose window its reading used. It projects each turn with the
// same thinking-replay policy request assembly applies, so a target that drops
// plain chat reasoning does not size compaction against bytes it never sends
// (#4563); a request-level estimate keeps billing what the builder serializes.
func (cm *Manager) estimateTokensFor(prof *provider.Profile, turns []schema.Turn) int {
	return estimateTokenPartsFor(resolvedTargetOf(prof), turns).Total()
}

// estimateTokenPartsFor is the estimator's additive decomposition over turns: it
// projects the turns the way the request builder does and returns the chars and
// fixed-price token counts the estimate is built from. Summing parts across
// slices and calling Total once gives exactly the whole-slice answer, which is
// what lets the memo keep a prefix's parts and walk only what was appended.
//
// The walk prices each turn in place against the resolved row its caller already
// took from the round's profile snapshot, and it must not allocate per turn or
// per reading: the request path reads this estimate several times per round. Its
// answer must equal what pricing the projected []llm.Message list gives, since
// that is the number the compaction thresholds were tuned against. The
// per-message arithmetic and the single divide-by-four are
// llm.TokenPartEstimator's.
func estimateTokenPartsFor(res registry.Resolved, turns []schema.Turn) llm.TokenParts {
	dropPlainThinking := !llm.ReplaysAssistantThinking(res)
	estimator := llm.TokenPartEstimatorFor(res)
	var parts llm.TokenParts
	for _, t := range turns {
		if t.Kind == schema.TurnAttentionResolution {
			continue
		}
		// A stubbed turn's stored parts are its price under every resolved row,
		// so the branch is a read rather than a projection. It stands before the
		// projection because the parts already account for it.
		if t.BodyStub != nil {
			parts = parts.Add(t.BodyStub.Parts)
			continue
		}
		message := llm.TrimThinkingForReplayMessage(t.Message, dropPlainThinking)
		if foreignReasoningTurn(res, t) {
			parts = parts.Add(estimator.PartsForeignReasoning(message))
		} else {
			parts = parts.Add(estimator.Parts(message))
		}
	}
	return parts
}

// EstimateTokenPartsFor is the estimator's additive decomposition over turns
// under res, for a caller that must store a turn's share before the walk that
// would price it. Summing Parts across slices and calling Total once gives
// exactly the whole-slice answer.
func EstimateTokenPartsFor(res registry.Resolved, turns []schema.Turn) llm.TokenParts {
	return estimateTokenPartsFor(res, turns)
}

// foreignReasoningTurn reports a turn whose reasoning another deployment issued:
// its blob never replays, so only ReplayableResponsesPlaintext bills.
func foreignReasoningTurn(res registry.Resolved, t schema.Turn) bool {
	return res.Protocol == registry.ProtocolOpenAIResponses &&
		t.ResponseProvider != "" && t.ResponseProvider != res.Instance
}

func attentionTransparentTurnCount(history []schema.Turn) int {
	count := 0
	for _, turn := range history {
		if turn.Kind != schema.TurnAttentionResolution {
			count++
		}
	}
	return count
}

func attentionTransparentHistory(history []schema.Turn) []schema.Turn {
	if attentionTransparentTurnCount(history) == len(history) {
		return history
	}
	visible := make([]schema.Turn, 0, len(history))
	for _, turn := range history {
		if turn.Kind != schema.TurnAttentionResolution {
			visible = append(visible, turn)
		}
	}
	return visible
}

func attentionTransparentRecentCutoff(history []schema.Turn, preserveRecent int) int {
	if preserveRecent <= 0 {
		return len(history)
	}
	seen := 0
	for i, turn := range slices.Backward(history) {
		if turn.Kind == schema.TurnAttentionResolution {
			continue
		}
		seen++
		if seen == preserveRecent {
			return i
		}
	}
	return 0
}
