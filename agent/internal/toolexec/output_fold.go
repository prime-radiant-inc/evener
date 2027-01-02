package toolexec

import (
	"maps"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

const oneTurnPreviewBatchMaxBytes = 48 << 10

// HasExplicitToolOutputLimit reports whether limits declares any explicit output
// bound or truncation strategy for toolName.
func HasExplicitToolOutputLimit(limits map[string]schema.ToolOutputLimit, toolName string) bool {
	if len(limits) == 0 {
		return false
	}
	lim, ok := limits[toolName]
	return ok && (lim.MaxChars > 0 || lim.MaxLines > 0 || lim.Strategy != "")
}

// ArtifactTranscriptFooter formats the standard footer pointing at a retained
// artifact reference.
func ArtifactTranscriptFooter(ref string) string {
	return "Full output: " + ref + "\nRead with: read_transcript(transcript_ref=\"" + ref + "\")"
}

// StageToolOutputFold prepares a bounded one-turn uncached full-output preview
// on grep results exceeding minGrepFoldBytes without mutating res.Output (so
// saved transcripts and direct tool callers retain the exact registry output).
func StageToolOutputFold(
	call llm.ToolCallData,
	res *tool.ExecResult,
	outputRef string,
	limits map[string]schema.ToolOutputLimit,
	minGrepFoldBytes int,
	put func(string) (string, error),
) string {
	if res == nil || res.IsError || res.Rejected || len(res.ImageData) > 0 {
		return outputRef
	}
	if HasExplicitToolOutputLimit(limits, call.Name) {
		res.UncachedTurnOutput = ""
		return outputRef
	}
	if call.Name == "grep" {
		raw := res.RecoverableOutput
		if raw == "" {
			raw = res.Output
		}
		if len(raw) > minGrepFoldBytes {
			navRef := outputRef
			if navRef == "" && put != nil {
				if minted, err := put(raw); err == nil {
					navRef = minted
					outputRef = minted
				}
			}
			if navRef != "" {
				var interventionSuffix string
				if res.RecoverableOutput != "" && strings.HasPrefix(res.FullOutput, res.RecoverableOutput) && len(res.FullOutput) > len(res.RecoverableOutput) {
					interventionSuffix = res.FullOutput[len(res.RecoverableOutput):]
				}
				footer := ArtifactTranscriptFooter(navRef) + interventionSuffix
				res.EphemeralPostFold = jobview.InlineDigest(raw, int64(len(raw)), 0, 0, shelltool.DefaultMaxChars, navRef) + "\n" + footer
				res.UncachedTurnOutput = jobview.OneTurnPreview(raw, int64(len(raw)), 0, navRef, footer)
			}
		}
	}
	return outputRef
}

// StageLiveToolResultParts builds the live model-history ContentPart slice for
// a tool round (replacing folded outputs with their compact digest while leaving
// parts untouched) and collects up to 48 KiB of one-turn previews in natural
// call order.
func StageLiveToolResultParts(results []tool.ExecResult, parts []llm.ContentPart) (live []llm.ContentPart, staged map[string]string) {
	if len(parts) == 0 {
		return parts, nil
	}
	usedBytes := 0
	for i := range parts {
		p := parts[i]
		if p.Kind != llm.ContentToolResult || p.ToolResult == nil || i >= len(results) {
			continue
		}
		r := results[i]
		if r.IsError {
			continue
		}
		if r.EphemeralPostFold != "" {
			if live == nil {
				live = slices.Clone(parts)
			}
			tr := *p.ToolResult
			tr.Content = r.EphemeralPostFold
			live[i].ToolResult = &tr
			live[i].SchemaDisclosureKeys = nil
		}
		if r.UncachedTurnOutput != "" && p.ToolResult.ToolCallID != "" {
			if usedBytes+len(r.UncachedTurnOutput) <= oneTurnPreviewBatchMaxBytes || usedBytes == 0 {
				if staged == nil {
					staged = make(map[string]string)
				}
				staged[p.ToolResult.ToolCallID] = r.UncachedTurnOutput
				usedBytes += len(r.UncachedTurnOutput)
			}
		}
	}
	if live != nil {
		return live, staged
	}
	return parts, staged
}

// PrunePendingToolPreviews removes entries from pending whose tool call ID no
// longer appears in history.
func PrunePendingToolPreviews(pending map[string]string, history []schema.Turn) {
	if len(pending) == 0 {
		return
	}
	surviving := make(map[string]struct{}, len(pending))
	for i := range history {
		t := &history[i]
		if t.Kind != schema.TurnToolResults {
			continue
		}
		for _, p := range t.Message.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.ToolCallID != "" {
				if _, tracked := pending[p.ToolResult.ToolCallID]; tracked {
					surviving[p.ToolResult.ToolCallID] = struct{}{}
				}
			}
		}
	}
	maps.DeleteFunc(pending, func(id string, _ string) bool {
		_, ok := surviving[id]
		return !ok
	})
}
