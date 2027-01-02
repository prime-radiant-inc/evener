package delegatetree

import (
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
)

// SandboxReport summarizes the sandbox policy attached to a delegate create
// result on the wire.
type SandboxReport struct {
	Mode    string `json:"mode"`
	Network bool   `json:"network"`
}

// CreateResult is the wire result emitted by the delegate create tool.
type CreateResult struct {
	DelegateID     string          `json:"delegate_id"`
	ChildSessionID string          `json:"child_session_id"`
	Type           string          `json:"type"`
	Status         string          `json:"status"`
	Name           string          `json:"name,omitempty"`
	AgentType      string          `json:"agent_type,omitempty"`
	Tools          []string        `json:"tools,omitempty"`
	Reason         string          `json:"reason,omitempty"`
	Resumable      *bool           `json:"resumable,omitempty"`
	TranscriptRef  string          `json:"transcript_ref"`
	Model          string          `json:"model,omitempty"`
	Sandbox        *SandboxReport  `json:"sandbox,omitempty"`
	Worktree       *WorktreeReport `json:"worktree,omitempty"`
	Warnings       []string        `json:"warnings,omitempty"`
	StartError     string          `json:"error,omitempty"`
	// ArtifactsDir names the delegation's durable per-delegation artifacts
	// directory so the controller can reference it in briefs and hand it to
	// later seats. It dies with the delegate's own session state.
	ArtifactsDir string `json:"artifacts_dir,omitempty"`
}

// SandboxPrevalidator rejects explicit sandbox controls that the live session
// delegate schema no longer advertises, so inline and nested delegate calls get
// the same actionable capability error as prepared outer calls.
func SandboxPrevalidator(reg *tool.Registry) func(args map[string]any) error {
	return func(args map[string]any) error {
		if t := reg.Get("delegate"); t != nil {
			return delegatebox.RejectUnavailableControls("delegate", t.Definition.Parameters, args)
		}
		return nil
	}
}

// MarshalCreateResult serializes out within maxChars, dropping optional
// diagnostics from least to most useful before falling back to bounded JSON.
func MarshalCreateResult(out CreateResult, maxChars int) (string, error) {
	if fit, ok, err := toolexec.MarshalBoundedJSONWithFit(out, maxChars); err != nil || ok {
		return fit, err
	}
	// Preserve the durable identity and outcome by dropping optional diagnostics
	// from least to most useful before falling back to the bounded core.
	// ArtifactsDir is the delegation's routing contract, so it is dropped only
	// after the large supplementary diagnostics (StartError, Warnings, Worktree)
	// and only when the core plus the path still cannot fit. It is dropped before
	// Model and Sandbox because the minimum-bound contract
	// (TestDelegateResourceCreate_RegisteredPostCommitFailureRetainsStableIdentityWithinMinimumLimit)
	// pins the model diagnostic as retained at the floor.
	out.StartError = ""
	if fit, ok, err := toolexec.MarshalBoundedJSONWithFit(out, maxChars); err != nil || ok {
		return fit, err
	}
	out.Warnings = nil
	if fit, ok, err := toolexec.MarshalBoundedJSONWithFit(out, maxChars); err != nil || ok {
		return fit, err
	}
	out.Worktree = nil
	if fit, ok, err := toolexec.MarshalBoundedJSONWithFit(out, maxChars); err != nil || ok {
		return fit, err
	}
	out.ArtifactsDir = ""
	if fit, ok, err := toolexec.MarshalBoundedJSONWithFit(out, maxChars); err != nil || ok {
		return fit, err
	}
	out.Model = ""
	if fit, ok, err := toolexec.MarshalBoundedJSONWithFit(out, maxChars); err != nil || ok {
		return fit, err
	}
	out.Sandbox = nil
	return toolexec.MarshalBoundedJSON(out, maxChars)
}
