package toolcatalog

import "strings"

// Mode decides which of a session's authorized tools it advertises directly.
type Mode string

// The mode strings a session is configured with. The agent package's public
// ToolMode constants are these values.
const (
	ModeHybrid       = "hybrid"
	ModeDirect       = "direct"
	ModeCodeModeOnly = "code_mode_only"
)

const (
	Hybrid       Mode = ModeHybrid
	Direct       Mode = ModeDirect
	CodeModeOnly Mode = ModeCodeModeOnly
)

// ParseMode normalizes a configured tool mode: trimmed and case-folded to one
// of the three modes. An empty or unknown value serves hybrid.
func ParseMode(raw string) Mode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ModeCodeModeOnly:
		return CodeModeOnly
	case ModeDirect:
		return Direct
	default:
		return Hybrid
	}
}
