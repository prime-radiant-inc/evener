// Package atif converts a evener session transcript into an Agent Trajectory
// Interchange Format (ATIF v1.7) document.
package atif

import (
	"encoding/json"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// ATIF v1.7 types — Agent Trajectory Interchange Format.

// Trajectory is the root object of an ATIF v1.7 document.
type Trajectory struct {
	SchemaVersion string         `json:"schema_version"`
	SessionID     string         `json:"session_id"`
	Agent         Agent          `json:"agent"`
	Steps         []Step         `json:"steps"`
	FinalMetrics  *FinalMetrics  `json:"final_metrics,omitempty"`
	Extra         map[string]any `json:"extra"`
}

// Agent identifies the agent that produced the trajectory.
type Agent struct {
	Name      string         `json:"name"`
	Version   string         `json:"version"`
	ModelName string         `json:"model_name"`
	Extra     map[string]any `json:"extra"`
}

// Step is a single step in the trajectory.
type Step struct {
	StepID           int            `json:"step_id"`
	Source           string         `json:"source"`
	Message          string         `json:"message,omitempty"`
	Timestamp        string         `json:"timestamp,omitempty"`
	ModelName        string         `json:"model_name,omitempty"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall     `json:"tool_calls,omitempty"`
	Observation      *Observation   `json:"observation,omitempty"`
	Metrics          *StepMetrics   `json:"metrics,omitempty"`
	Extra            map[string]any `json:"extra"`
}

// ToolCall records a single tool invocation.
type ToolCall struct {
	ToolCallID   string         `json:"tool_call_id"`
	FunctionName string         `json:"function_name"`
	Arguments    map[string]any `json:"arguments,omitempty"`
}

// Observation holds the tool results attached to a step.
type Observation struct {
	Results []ObservationResult `json:"results"`
}

// ObservationResult is a single tool result within an observation.
type ObservationResult struct {
	SourceCallID string `json:"source_call_id,omitempty"`
	Content      string `json:"content"`
}

// StepMetrics captures per-step token usage.
type StepMetrics struct {
	PromptTokens     int            `json:"prompt_tokens"`
	CompletionTokens int            `json:"completion_tokens"`
	CachedTokens     int            `json:"cached_tokens"`
	Extra            map[string]any `json:"extra,omitempty"`
}

// FinalMetrics summarizes totals across all steps.
type FinalMetrics struct {
	TotalPromptTokens     int            `json:"total_prompt_tokens"`
	TotalCompletionTokens int            `json:"total_completion_tokens"`
	TotalCachedTokens     int            `json:"total_cached_tokens"`
	TotalSteps            int            `json:"total_steps"`
	Extra                 map[string]any `json:"extra,omitempty"`
}

type ProviderHandleMode string

const (
	ProviderHandleModeRedacted ProviderHandleMode = "redacted"
	ProviderHandleModeRawLocal ProviderHandleMode = "raw-local"
)

type Options struct {
	ProviderHandles ProviderHandleMode
	// LaunchSystemPrompt is the prompt the session launched with, for a
	// transcript header that recorded none: a role- or plugin-changing fork
	// starts with an empty header and keeps the prompt it rendered in the
	// session meta.
	LaunchSystemPrompt string
}

func NormalizeProviderHandleMode(mode string) (ProviderHandleMode, error) {
	switch strings.TrimSpace(mode) {
	case "", string(ProviderHandleModeRedacted):
		return ProviderHandleModeRedacted, nil
	case string(ProviderHandleModeRawLocal):
		return ProviderHandleModeRawLocal, nil
	default:
		return "", fmt.Errorf("invalid provider handle export mode %q", mode)
	}
}

// Convert converts a evener transcript (header + entries) into an ATIF v1.7 trajectory.
func Convert(header transcript.Header, entries []transcript.Entry, opts Options) Trajectory {
	opts.ProviderHandles, _ = NormalizeProviderHandleMode(string(opts.ProviderHandles))
	version := header.BuildVersion
	if version == "" {
		version = "unknown"
	}

	traj := Trajectory{
		SchemaVersion: "ATIF-v1.7",
		SessionID:     header.SessionID,
		Agent: Agent{
			Name:      "evener",
			Version:   version,
			ModelName: header.Model,
			Extra:     map[string]any{"profile_id": header.ProfileID},
		},
		Extra: buildRootExtra(header, opts.LaunchSystemPrompt),
	}

	var steps []Step
	stepID := 1
	var totalPrompt, totalCompletion, totalCached, totalCacheMiss int

	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		turn := entry.Turn
		if turn.OriginalOrdinal != nil {
			// A compaction fold re-appends copies of the turns recorded during
			// the fold after its markers. turnRecorder.settlePair in
			// agent/turn_recorder.go retains the ordinal of the entry
			// it copies, and publishFoldTransaction in
			// agent/session_compaction.go writes the copies after the markers.
			// The original is already in this trajectory, and a duplicated
			// line is not a second step or a second spend —
			// internal/apptranscript reads the same marker the same way.
			continue
		}
		if turn.Kind.TranscriptOnly() {
			// Written for the history projection, never conversation: a
			// trajectory has no step for it.
			continue
		}

		switch turn.Kind {
		case schema.TurnUserInput:
			step := Step{
				StepID:    stepID,
				Source:    "user",
				Message:   turn.Message.Text(),
				Timestamp: formatTimestamp(turn),
				Extra:     map[string]any{},
			}
			steps = append(steps, step)
			stepID++

		case schema.TurnAssistant:
			step := convertAssistantTurn(turn, stepID, opts)

			// Resolution markers and transcript-only entries are transparent to
			// tool-round structure, so look through them for this assistant's
			// observation.
			resultIndex := i + 1
			for resultIndex < len(entries) && (entries[resultIndex].Turn.OriginalOrdinal != nil || entries[resultIndex].Turn.Kind == schema.TurnAttentionResolution || entries[resultIndex].Turn.Kind.TranscriptOnly()) {
				resultIndex++
			}
			stepCacheMiss := 0
			if step.Metrics != nil {
				stepCacheMiss = turn.Usage.InputTokens
			}
			if resultIndex < len(entries) && entries[resultIndex].Turn.Kind == schema.TurnToolResults {
				i = resultIndex
				trTurn := entries[resultIndex].Turn
				obs, errMap, durMap := convertToolResults(trTurn)
				step.Observation = obs
				if len(errMap) > 0 {
					step.Extra["tool_errors"] = errMap
				}
				if len(durMap) > 0 {
					step.Extra["tool_durations_ms"] = durMap
				}
				if calls := trTurn.CodeCalls.Slice(); len(calls) > 0 {
					step.Extra["code_calls"] = schema.CloneCodeCallEvidences(calls)
				}
				if addStepMetricsUsage(&step.Metrics, trTurn.Usage) {
					stepCacheMiss += trTurn.Usage.InputTokens
				}
			}

			if step.Metrics != nil {
				totalPrompt += step.Metrics.PromptTokens
				totalCompletion += step.Metrics.CompletionTokens
				totalCached += step.Metrics.CachedTokens
				totalCacheMiss += stepCacheMiss
			}

			steps = append(steps, step)
			stepID++

		case schema.TurnSteering, schema.TurnSystem:
			step := Step{
				StepID:    stepID,
				Source:    "system",
				Message:   turn.Message.Text(),
				Timestamp: formatTimestamp(turn),
				Extra:     map[string]any{},
			}
			steps = append(steps, step)
			stepID++

		case schema.TurnCheckpoint:
			step := Step{
				StepID:    stepID,
				Source:    "system",
				Message:   turn.Message.Text(),
				Timestamp: formatTimestamp(turn),
				Extra:     map[string]any{"evener_kind": "checkpoint"},
			}
			steps = append(steps, step)
			stepID++

		case schema.TurnSummary:
			step := Step{
				StepID:    stepID,
				Source:    "system",
				Message:   turn.Message.Text(),
				Timestamp: formatTimestamp(turn),
				Extra:     map[string]any{"evener_kind": "summary"},
			}
			steps = append(steps, step)
			stepID++

		case schema.TurnModelSwitch:
			step := Step{
				StepID:    stepID,
				Source:    "system",
				Message:   turn.Message.Text(),
				Timestamp: formatTimestamp(turn),
				Extra:     map[string]any{"evener_kind": "model_switch"},
			}
			steps = append(steps, step)
			stepID++

		case schema.TurnToolResults:
			// Orphaned TOOL_RESULTS (not preceded by ASSISTANT). ATIF forbids an
			// observation on a non-agent step and requires every observation
			// source_call_id to reference a tool_call in the same step. These
			// results have no originating tool_call in this trajectory, so emit
			// them on an agent step with the source_call_id nulled and preserve
			// the original ids in extra for traceability.
			obs, errMap, durMap := convertToolResults(turn)
			extra := map[string]any{"evener_kind": "orphaned_tool_results"}
			if obs != nil {
				var origIDs []string
				for i := range obs.Results {
					if obs.Results[i].SourceCallID != "" {
						origIDs = append(origIDs, obs.Results[i].SourceCallID)
						obs.Results[i].SourceCallID = ""
					}
				}
				if len(origIDs) > 0 {
					extra["orphaned_source_call_ids"] = origIDs
				}
			}
			if len(errMap) > 0 {
				extra["tool_errors"] = errMap
			}
			if len(durMap) > 0 {
				extra["tool_durations_ms"] = durMap
			}
			if calls := turn.CodeCalls.Slice(); len(calls) > 0 {
				extra["code_calls"] = schema.CloneCodeCallEvidences(calls)
			}
			step := Step{
				StepID:      stepID,
				Source:      "agent",
				Timestamp:   formatTimestamp(turn),
				Observation: obs,
				Extra:       extra,
			}
			if addStepMetricsUsage(&step.Metrics, turn.Usage) {
				totalPrompt += step.Metrics.PromptTokens
				totalCompletion += step.Metrics.CompletionTokens
				totalCached += step.Metrics.CachedTokens
				totalCacheMiss += turn.Usage.InputTokens
			}
			steps = append(steps, step)
			stepID++

		case schema.TurnAttentionResolution:
			// Durable private correlation record; public export omits it.

		default:
			// A turn kind this exporter has not been taught. TurnKind is a
			// growing enum and nothing notifies this switch when it grows, so
			// the unrecognized case has to carry the turn rather than discard
			// it: a switch that drops what it does not recognize exports a
			// trajectory that disagrees with the transcript it was built
			// from, and does it again for every kind added afterwards.
			//
			// That was not hypothetical. TURN_FAILURE and HOOK_COMPLETED both
			// landed in this position, and the first of them meant an
			// exported trajectory could not say the run failed — it read as a
			// run that simply stopped (kata 3d56).
			// agent/internal/transcriptview/render.go takes the same posture for the same
			// reason: unknown kinds are labeled, never silently dropped.
			//
			// The encoding is the one CHECKPOINT, SUMMARY and MODEL_SWITCH
			// already use: a system step tagged with extra.evener_kind. ATIF's
			// own vocabulary is not ours to extend — Step.Source is the
			// format's enum — whereas extra is the extension point the format
			// provides and this exporter's stated fidelity rule ("Lossless
			// Preservation via extra", docs/superpowers/plans/
			// 2026-03-02-native-atif-export-design.md) already spends on
			// every other evener-specific kind.
			step := Step{
				StepID:    stepID,
				Source:    "system",
				Message:   turn.Message.Text(),
				Timestamp: formatTimestamp(turn),
				Extra:     map[string]any{"evener_kind": strings.ToLower(string(turn.Kind))},
			}
			// Whatever structured payload the turn carries travels with it.
			// Exporting a TURN_FAILURE step while dropping the diagnostic on
			// Turn.Error would be the same silence one level down, and the
			// diagnostic is the part an eval needs to tell a break from a
			// hang.
			if turn.Error != nil {
				step.Extra["turn_error"] = turn.Error
			}
			if turn.Hook != nil {
				step.Extra["hook"] = turn.Hook
			}
			steps = append(steps, step)
			stepID++
		}
	}

	traj.Steps = steps
	traj.FinalMetrics = &FinalMetrics{
		TotalPromptTokens:     totalPrompt,
		TotalCompletionTokens: totalCompletion,
		TotalCachedTokens:     totalCached,
		TotalSteps:            len(steps),
		Extra: map[string]any{
			// The cache-miss component of the prompt total: the definition
			// total_prompt_tokens carried before it became inclusive.
			"cache_miss_tokens": totalCacheMiss,
			"cache_read_tokens": totalCached,
			// The prompt-side wire volume, now the standard field's value;
			// kept as the #4562 alias.
			"prompt_wire_tokens": totalPrompt,
		},
	}

	return traj
}

// optionalInt returns the pointed-to count, or zero when the provider did not
// report it.
func optionalInt(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

// convertAssistantTurn extracts text, tool calls, thinking, and metadata from an assistant turn.
func convertAssistantTurn(turn schema.Turn, stepID int, opts Options) Step {
	step := Step{
		StepID:    stepID,
		Source:    "agent",
		Timestamp: formatTimestamp(turn),
		Extra:     map[string]any{},
	}

	var textParts []byte
	var toolCalls []ToolCall
	var reasoningParts []byte
	var phases []string

	for _, part := range turn.Message.Content {
		switch part.Kind {
		case llm.ContentText:
			if len(textParts) > 0 {
				textParts = append(textParts, '\n')
			}
			textParts = append(textParts, part.Text...)
			if part.Phase != "" {
				phases = append(phases, part.Phase)
			}

		case llm.ContentToolCall:
			if part.ToolCall != nil {
				tc := ToolCall{
					ToolCallID:   part.ToolCall.ID,
					FunctionName: part.ToolCall.Name,
				}
				if len(part.ToolCall.Arguments) > 0 {
					var args map[string]any
					if json.Unmarshal(part.ToolCall.Arguments, &args) == nil {
						tc.Arguments = args
					}
				}
				toolCalls = append(toolCalls, tc)
			}

		case llm.ContentThinking:
			if part.Thinking != nil {
				if part.Thinking.Redacted {
					step.Extra["has_redacted_thinking"] = true
				} else {
					if len(reasoningParts) > 0 {
						reasoningParts = append(reasoningParts, '\n')
					}
					reasoningParts = append(reasoningParts, part.Thinking.Text...)
				}
				if part.Thinking.Signature != "" {
					step.Extra["thinking_signature"] = part.Thinking.Signature
				}
			}

		case llm.ContentRedThinking:
			step.Extra["has_redacted_thinking"] = true

		case llm.ContentWebSearch:
			ws := map[string]any{}
			if part.WebSearch != nil {
				if part.WebSearch.Query != "" {
					ws["query"] = part.WebSearch.Query
				}
				if len(part.WebSearch.Raw) > 0 {
					ws["raw"] = part.WebSearch.Raw
				}
			}
			existing, _ := step.Extra["web_searches"].([]any)
			step.Extra["web_searches"] = append(existing, ws)
		}
	}

	step.Message = string(textParts)
	step.ReasoningContent = string(reasoningParts)
	if len(toolCalls) > 0 {
		step.ToolCalls = toolCalls
	}
	if len(phases) > 0 {
		step.Extra["phases"] = phases
	}
	if turn.ResponseIDHash != "" {
		step.Extra["response_id_hash"] = turn.ResponseIDHash
	}
	if turn.ResponseProvider != "" {
		step.Extra["response_provider"] = turn.ResponseProvider
	}
	if turn.ResponseModel != "" {
		step.Extra["response_model"] = turn.ResponseModel
	}
	if turn.ResponseRequestModel != "" {
		step.Extra["response_request_model"] = turn.ResponseRequestModel
	}
	if turn.AttemptGroupID != "" {
		step.Extra["attempt_group_id"] = turn.AttemptGroupID
	}
	if turn.ResponseEndpointFamily != "" {
		step.Extra["response_endpoint_family"] = turn.ResponseEndpointFamily
	}
	if endpoint := llm.SanitizeEndpointURL(turn.ResponseEndpoint); endpoint != "" {
		step.Extra["response_endpoint"] = endpoint
	}
	if turn.ResponseStorageScopeFingerprint != "" {
		step.Extra["response_storage_scope_fingerprint"] = turn.ResponseStorageScopeFingerprint
	}
	if turn.ResponseRequestFingerprint != "" {
		step.Extra["response_request_fingerprint"] = turn.ResponseRequestFingerprint
	}
	if turn.ResponseContextMarker != "" {
		step.Extra["response_context_marker"] = turn.ResponseContextMarker
	}
	if opts.ProviderHandles == ProviderHandleModeRawLocal && turn.ResponseID != "" {
		step.Extra["response_id"] = turn.ResponseID
	}

	// Metrics from usage.
	addStepMetricsUsage(&step.Metrics, turn.Usage)

	return step
}

func hasMetricsUsage(u llm.Usage) bool {
	return u.InputTokens > 0 ||
		u.OutputTokens > 0 ||
		optionalInt(u.CacheReadTokens) > 0 ||
		optionalInt(u.CacheWriteTokens) > 0 ||
		optionalInt(u.CacheWrite1hTokens) > 0 ||
		optionalInt(u.ReasoningTokens) > 0
}

func addStepMetricsUsage(dst **StepMetrics, u llm.Usage) bool {
	if !hasMetricsUsage(u) {
		return false
	}
	cacheRead := optionalInt(u.CacheReadTokens)
	cacheWrite := optionalInt(u.CacheWriteTokens)
	cacheWrite1h := optionalInt(u.CacheWrite1hTokens)
	if *dst == nil {
		*dst = &StepMetrics{}
	}
	m := *dst
	// ATIF's prompt_tokens is every prompt token for the step, cached
	// ones included, and cached_tokens is its cache-read subset.
	// final_metrics.total_prompt_tokens sums this field; the old
	// cache-miss-only figure is final_metrics.extra.cache_miss_tokens.
	m.PromptTokens += u.InputTokens + cacheRead + cacheWrite + cacheWrite1h
	m.CompletionTokens += u.OutputTokens
	m.CachedTokens += cacheRead

	addExtraInt := func(key string, val *int) {
		if val == nil {
			return
		}
		if m.Extra == nil {
			m.Extra = map[string]any{}
		}
		if prev, ok := m.Extra[key].(int); ok {
			m.Extra[key] = prev + *val
		} else {
			m.Extra[key] = *val
		}
	}
	addExtraInt("reasoning_tokens", u.ReasoningTokens)
	addExtraInt("reasoning_tokens_estimated", u.ReasoningTokensEstimated)
	addExtraInt("cache_write_tokens", u.CacheWriteTokens)
	addExtraInt("cache_write_1h_tokens", u.CacheWrite1hTokens)
	if len(u.Raw) > 0 {
		if m.Extra == nil {
			m.Extra = map[string]any{}
		}
		if _, exists := m.Extra["raw_usage"]; !exists {
			m.Extra["raw_usage"] = u.Raw
		}
	}
	return true
}

// convertToolResults extracts observation results, error flags, and durations from a tool results turn.
func convertToolResults(turn schema.Turn) (*Observation, map[string]bool, map[string]int64) {
	var results []ObservationResult
	errMap := map[string]bool{}
	durMap := map[string]int64{}

	for _, part := range turn.Message.Content {
		if part.Kind != llm.ContentToolResult || part.ToolResult == nil {
			continue
		}
		tr := part.ToolResult
		results = append(results, ObservationResult{
			SourceCallID: tr.ToolCallID,
			Content:      fmt.Sprintf("%v", tr.Content),
		})
		if tr.IsError {
			errMap[tr.ToolCallID] = true
		}
		if tr.DurationMS > 0 {
			durMap[tr.ToolCallID] = tr.DurationMS
		}
	}

	if len(results) == 0 {
		return nil, nil, nil
	}
	return &Observation{Results: results}, errMap, durMap
}

// formatTimestamp formats a turn's timestamp as ISO 8601 UTC.
func formatTimestamp(turn schema.Turn) string {
	if turn.Timestamp.IsZero() {
		return ""
	}
	return turn.Timestamp.UTC().Format("2006-01-02T15:04:05Z")
}

// buildRootExtra populates the trajectory-level extra map from the header.
// launchPrompt answers for a header that recorded none (see Options).
func buildRootExtra(header transcript.Header, launchPrompt string) map[string]any {
	extra := map[string]any{}
	if header.WorkingDir != "" {
		extra["working_dir"] = header.WorkingDir
	}
	if header.ParentSessionID != "" {
		extra["parent_session_id"] = header.ParentSessionID
	}
	if header.ParentToolCallID != "" {
		extra["parent_tool_call_id"] = header.ParentToolCallID
	}
	if header.Depth > 0 {
		extra["depth"] = header.Depth
	}
	if header.Task != "" {
		extra["task"] = header.Task
	}
	systemPrompt := header.SystemPrompt
	if systemPrompt == "" {
		systemPrompt = launchPrompt
	}
	if systemPrompt != "" {
		extra["system_prompt"] = systemPrompt
	}
	return extra
}
