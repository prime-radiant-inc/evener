package schema

// ContextMetrics describes the estimated current context size, all in tokens.
type ContextMetrics struct {
	Used      int // estimated tokens currently consumed by the conversation
	Window    int // the model's total context-window size
	Remaining int // Window minus Used, floored at zero
	// Assumed reports whether Window is the manager's conservative assumption
	// for an unknown window (contextmgr.AssumedContextWindow) rather than a
	// declared, cataloged, or listed size, so a renderer can present the
	// figure as an estimate instead of fact.
	Assumed bool
	// WindowSource says where Window came from: the registry layer that
	// supplied it ("live", "overlay", "config", or "snapshot", which also
	// covers the refreshed catalog cache) or "assumed".
	WindowSource string
	// CompactionThreshold is the effective compaction trigger in tokens: the
	// model row's compaction_threshold, or the session's compact_at_percent
	// when that is lower (contextmgr.CompactionSourceSession). It is 0 when
	// the row declares no threshold, even if compact_at_percent is set.
	CompactionThreshold int
	// CompactionThresholdSource says which setting CompactionThreshold came
	// from: "session" or "model row" (contextmgr.CompactionSourceSession and
	// CompactionSourceModelRow), or "" when no threshold is reported.
	CompactionThresholdSource string
}
