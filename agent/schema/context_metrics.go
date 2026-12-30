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
	// CompactionThreshold is the active compaction trigger in tokens when the
	// session's compact_at_percent or the model's compaction_threshold sets
	// one, or 0 when the window default applies.
	CompactionThreshold int
}
