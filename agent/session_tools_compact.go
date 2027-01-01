package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

func defCompact() llm.ToolDefinition {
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

func registerCompactTool(reg *tool.Registry, deps *toolDeps) error {
	if err := deps.register(reg, tool.RegisteredTool{
		Definition: defCompact(),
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
			selection := skillstate.ParseReloadSelection(selRaw, deps.skillInventory())

			if deps.externalCompaction != nil {
				clearOnly := note == "" && instructions == "" && selection.State == "absent"
				out, err := deps.externalCompaction(ctx, ExternalCompactionRequest{
					NoteToSelf:             note,
					CompactionInstructions: instructions,
					ReloadSkills:           slices.Clone(selection.Names),
					ReloadSkillsState:      selection.State,
					ReloadSkillsError:      selection.ErrorCode,
					ClearOnly:              clearOnly,
				})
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
			if _, err := deps.requestSkillCompaction(ctx, note, instructions, selection); err != nil {
				return nil, fmt.Errorf("compact: %w", err)
			}
			if note == "" && instructions == "" && selection.State == "absent" {
				return tool.StateResult{Output: "Note cleared. No compaction requested."}, nil
			}
			// Compaction runs at the round tail, AFTER this returns — the message is a
			// prediction from current pressure, never past-tense.
			hasFoldable := deps.hasFoldableHistory != nil && deps.hasFoldableHistory()
			out := predictionMessage(note == "", deps.pressure(), hasFoldable)
			if selection.State == "invalid" {
				out += " The reload_skills selection was invalid (" + selection.ErrorCode + ") and authorizes no reload."
			}
			return tool.StateResult{Output: out}, nil
		},
	}); err != nil {
		return err
	}
	return nil
}

// predictionMessage describes what the compact tool just scheduled. The compaction
// runs later at the round tail, so the wording is a prediction, never past-tense.
// pressure < lowPressurePredict means the history is light enough that the
// checkpoint/summary may condense little — but a compaction is still scheduled.
const lowPressurePredict = 0.30 // below this, accumulated history is small; condensation is likely minor

func predictionMessage(noteCleared bool, pressure float64, hasFoldableTurns bool) string {
	lead := "Note pinned."
	if noteCleared {
		lead = "Note cleared."
	}
	if pressure < lowPressurePredict && !hasFoldableTurns {
		return lead + " Context is light, so the compaction will run but may condense little; your note will be handed back to you right after."
	}
	return lead + " A compaction will run at the seam, honoring your instructions; your note will be handed back to you right after."
}
