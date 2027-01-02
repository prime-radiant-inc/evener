package skillstate

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// ExternalCompactionRequest carries the parsed arguments of a compact_context
// call on a ToolsOnly root session.
type ExternalCompactionRequest struct {
	NoteToSelf             string
	CompactionInstructions string
	ReloadSkills           []string
	ReloadSkillsState      string
	ReloadSkillsError      string
	ClearOnly              bool
}

// CompactHost is the lock-free capability surface the compact_context tool
// handler needs from its owning session. Implementations own their own
// synchronization.
type CompactHost interface {
	SkillInventory() map[string]schema.SkillInventoryEntry
	RequestCompaction(ctx context.Context, note, instructions string, selection schema.SkillReloadSelection) (uint64, error)
	ExternalCompaction(ctx context.Context, req ExternalCompactionRequest) (output string, handled bool, err error)
	Pressure() float64
	HasFoldableHistory() bool
}

// DefCompact returns the compact_context tool definition.
func DefCompact() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "compact_context",
		Description: "Compact older history into a summary checkpoint (preserves style and files). Call between tasks or before big inputs. `note_to_self` returns verbatim once; unpersisted dropped detail is unrecoverable.",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"note_to_self": map[string]any{
					"type":        []string{"string", "null"},
					"description": "Verbatim note returned after compaction (IDs, paths, numbers, decisions, next steps). Omitted or null is the empty note: \"\" clears a pending note and skips compaction only when `compaction_instructions` is empty and `reload_skills` is omitted or null (`[]` still compacts; an earlier request still runs).",
				},
				"compaction_instructions": map[string]any{
					"type":        []string{"string", "null"},
					"description": "Optional steering on what to keep vs. drop (omit or null for none).",
				},
				"reload_skills": map[string]any{
					"type":        []string{"array", "null"},
					"items":       map[string]any{"type": "string"},
					"description": "Loaded skill names to reload in order (`[]` reloads none; omit or null skips).",
				},
			},
		},
	}
}

// RegisterCompact installs the compact_context tool in reg using register.
func RegisterCompact(reg *tool.Registry, register func(*tool.Registry, tool.RegisteredTool) error, host CompactHost) error {
	if register == nil {
		register = func(r *tool.Registry, t tool.RegisteredTool) error { return r.Register(t) }
	}
	return register(reg, tool.RegisteredTool{
		Definition: DefCompact(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			note, _ := args["note_to_self"].(string)
			instructions, _ := args["compaction_instructions"].(string)

			// Presence matters: re-encode the raw value so an absent key, an
			// explicit null, and an explicit empty array stay distinct.
			var selRaw json.RawMessage
			if v, ok := args["reload_skills"]; ok {
				raw, err := json.Marshal(v)
				if err != nil {
					return nil, fmt.Errorf("compact: reload_skills: %w", err)
				}
				selRaw = raw
			}
			selection := ParseReloadSelection(selRaw, host.SkillInventory())

			clearOnly := note == "" && instructions == "" && selection.State == "absent"
			out, handled, err := host.ExternalCompaction(ctx, ExternalCompactionRequest{
				NoteToSelf:             note,
				CompactionInstructions: instructions,
				ReloadSkills:           slices.Clone(selection.Names),
				ReloadSkillsState:      selection.State,
				ReloadSkillsError:      selection.ErrorCode,
				ClearOnly:              clearOnly,
			})
			if handled {
				if err != nil {
					return nil, fmt.Errorf("compact: %w", err)
				}
				return tool.StateResult{Output: out}, nil
			}

			// The request is atomic and generation-owned: an empty note with
			// no instructions and an absent selection clears without
			// compaction; a present selection — even an explicit empty array —
			// requests one. A rejected double-call mutates nothing, and a
			// failed save reports a typed error instead of success.
			if _, err := host.RequestCompaction(ctx, note, instructions, selection); err != nil {
				return nil, fmt.Errorf("compact: %w", err)
			}
			if clearOnly {
				return tool.StateResult{Output: "Note cleared. No compaction requested."}, nil
			}
			// Compaction runs at the round tail, AFTER this returns — the message is a
			// prediction from current pressure, never past-tense.
			msg := PredictionMessage(note == "", host.Pressure(), host.HasFoldableHistory())
			if selection.State == "invalid" {
				msg += " The reload_skills selection was invalid (" + selection.ErrorCode + ") and authorizes no reload."
			}
			return tool.StateResult{Output: msg}, nil
		},
	})
}

// LowPressurePredict is the pressure threshold below which accumulated history
// is small enough that condensation may be minor.
const LowPressurePredict = 0.30

// PredictionMessage describes what the compact tool just scheduled. The
// compaction runs later at the round tail, so the wording is a prediction,
// never past-tense.
func PredictionMessage(noteCleared bool, pressure float64, hasFoldableTurns bool) string {
	lead := "Note pinned."
	if noteCleared {
		lead = "Note cleared."
	}
	if pressure < LowPressurePredict && !hasFoldableTurns {
		return lead + " Context is light, so the compaction will run but may condense little; your note will be handed back to you right after."
	}
	return lead + " A compaction will run at the seam, honoring your instructions; your note will be handed back to you right after."
}
