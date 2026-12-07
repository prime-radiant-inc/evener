package codemode

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/internal/singlecall"
)

const (
	// MaxSchemaReplyPreviewChars bounds the raw model reply preview embedded
	// in SchemaValidationError diagnostics.
	MaxSchemaReplyPreviewChars = 200

	// MaxValidationDTSChars bounds inline .d.ts signatures appended to tool
	// validation errors so error messages stay compact and self-correcting.
	MaxValidationDTSChars = 2048
)

// CellErrorContext supplies cell metadata for FormatCellError self-correcting
// diagnostics.
type CellErrorContext struct {
	Code              string
	ErrorCode         string
	ErrorMessage      string
	TimeoutMS         int
	Budget            *RootCodeBudget
	CancelledInFlight []string
}

var (
	cellLinePattern        = regexp.MustCompile(`(?:\(cell:|<eval>:|<input>:|\bline\s+)(\d+)`)
	ambientNodeGlobalRegex = regexp.MustCompile(`ReferenceError:[^\n]*\b(fs|require|process|fetch|Buffer|__dirname|__filename)\b`)
	importSyntaxErrorRegex = regexp.MustCompile(`(?:SyntaxError:[^\n]*\b(?:import|export)\b|cannot use import statement|module import)`)
)

// FormatCellError enriches a failed cell's error message with an original-code
// 3-line source excerpt, actionable hints for ambient Node/FS mistakes, and
// limit/budget/in-flight diagnostics for timeout, OOM, stack overflow, and
// LimitError failures.
func FormatCellError(ctx CellErrorContext) string {
	base := strings.TrimRight(ctx.ErrorMessage, "\r\n")
	lineNum := extractCellErrorLine(ctx.ErrorMessage)
	ambientHint := ""
	if isAmbientNodeOrImportError(ctx.ErrorCode, ctx.ErrorMessage, ctx.Code, lineNum) {
		ambientHint = "Hint: this sandbox has no Node/FS/network globals or ES module imports; use tools.* (e.g. tools.write_file({file_path, content}) directly without Buffer/base64, or tools.list()/tools.search()), artifacts.*, llm.*, and agents.* instead."
	} else if isTemplateLiteralEscapeError(ctx.ErrorCode, ctx.ErrorMessage, ctx.Code, lineNum) {
		ambientHint = "Hint: JS template literals evaluate ${...}, unescape \\n/\\x00/\\0, and break on unescaped backticks. When embedding Python/Scala/Bash/Markdown source, use String.raw`...` (escaping only backticks and ${), Array.join(\"\\n\") with plain strings, or tools.edit_file on smaller hunks."
	} else if ctx.ErrorCode == "timeout" {
		ambientHint = "Hint: pass a larger timeout_ms on run_code (up to 1800000 ms), or launch long builds/tests with tools.shell({ command, mode: \"background\", intent }) and track the returned job_id."
	}

	var sections []string
	if base != "" {
		if ambientHint != "" {
			header, rest, hasNL := strings.Cut(base, "\n")
			sections = append(sections, header, ambientHint)
			if hasNL && rest != "" {
				sections = append(sections, rest)
			}
		} else {
			sections = append(sections, base)
		}
	} else if ambientHint != "" {
		sections = append(sections, ambientHint)
	}

	// 1. Original cell 3-line source excerpt with line-number gutter.
	if excerpt := renderSourceExcerpt(ctx.Code, lineNum); excerpt != "" {
		sections = append(sections, excerpt)
	}

	// 3. Limit / timeout / OOM / stack_overflow / rss_exceeded diagnostics.
	if diag := formatLimitDiagnostics(ctx); diag != "" {
		sections = append(sections, diag)
	}

	return strings.Join(sections, "\n")
}

func extractCellErrorLine(errMsg string) int {
	m := cellLinePattern.FindStringSubmatch(errMsg)
	if len(m) < 2 {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func renderSourceExcerpt(code string, failLine int) string {
	if strings.TrimSpace(code) == "" || failLine <= 0 {
		return ""
	}
	normalized := strings.ReplaceAll(code, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if failLine > len(lines) {
		return ""
	}
	start := max(failLine-1, 1)
	end := min(failLine+1, len(lines))
	width := len(strconv.Itoa(end))

	var b strings.Builder
	for ln := start; ln <= end; ln++ {
		if ln > start {
			b.WriteByte('\n')
		}
		prefix := "  "
		if ln == failLine {
			prefix = "> "
		}
		fmt.Fprintf(&b, "%s%*d | %s", prefix, width, ln, lines[ln-1])
	}
	return b.String()
}

func isAmbientNodeOrImportError(errCode, errMsg, code string, failLine int) bool {
	if ambientNodeGlobalRegex.MatchString(errMsg) {
		return true
	}
	if importSyntaxErrorRegex.MatchString(errMsg) {
		return true
	}
	if errCode == codemodewire.ErrCodeSyntax || strings.Contains(errMsg, "SyntaxError") {
		if failLine > 0 {
			lines := strings.Split(strings.ReplaceAll(code, "\r\n", "\n"), "\n")
			if failLine <= len(lines) && strings.HasPrefix(strings.TrimSpace(lines[failLine-1]), "import ") {
				return true
			}
		}
		for line := range strings.SplitSeq(strings.ReplaceAll(code, "\r\n", "\n"), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "import ") {
				return true
			}
		}
	}
	return false
}

func isTemplateLiteralEscapeError(errCode, errMsg, code string, failLine int) bool {
	if strings.Contains(errMsg, "unterminated template literal") ||
		strings.Contains(errMsg, "unterminated string literal") {
		return true
	}
	if strings.Contains(errMsg, "SyntaxError: expecting '}'") && strings.Contains(code, "`") {
		return true
	}
	if !strings.Contains(code, "`") {
		return false
	}
	if strings.Contains(errMsg, "ReferenceError:") || strings.Contains(errMsg, "TypeError: not a function") {
		if failLine > 0 {
			lines := strings.Split(strings.ReplaceAll(code, "\r\n", "\n"), "\n")
			if failLine <= len(lines) {
				ln := lines[failLine-1]
				if strings.Contains(ln, "${") || strings.Contains(ln, "`") {
					return true
				}
			}
		}
	}
	return false
}

func formatLimitDiagnostics(ctx CellErrorContext) string {
	isLimitClass := false
	limitLabel := ctx.ErrorCode
	switch ctx.ErrorCode {
	case "timeout":
		isLimitClass = true
		if ctx.TimeoutMS > 0 {
			limitLabel = fmt.Sprintf("timeout_ms=%d", ctx.TimeoutMS)
		}
	case codemodewire.ErrCodeOOM, codemodewire.ErrCodeStackOverflow, "rss_exceeded", "limit_exceeded":
		isLimitClass = true
	default:
		if strings.Contains(ctx.ErrorMessage, "LimitError") {
			isLimitClass = true
			if limitLabel == "" {
				limitLabel = "LimitError"
			}
		}
	}
	if !isLimitClass {
		return ""
	}

	var parts []string
	parts = append(parts, "limit="+limitLabel)
	if ctx.Budget != nil {
		snap := ctx.Budget.Snapshot()
		budgetStr := fmt.Sprintf("budget(tokens_remaining=%d/%d llm_queries_remaining=%d/%d agent_runs_remaining=%d/%d",
			snap.TokensRemaining, snap.MaxTokens,
			snap.LLMQueriesRemaining, snap.MaxLLMQueries,
			snap.AgentRunsRemaining, snap.MaxAgentRuns,
		)
		if snap.RemainingMS != nil {
			budgetStr += fmt.Sprintf(" remaining_ms=%d", *snap.RemainingMS)
		}
		budgetStr += ")"
		parts = append(parts, budgetStr)
	}
	if len(ctx.CancelledInFlight) > 0 {
		sorted := slices.Clone(ctx.CancelledInFlight)
		slices.Sort(sorted)
		parts = append(parts, "cancelled_in_flight=["+strings.Join(sorted, ", ")+"]")
	}
	return "[limit_diagnostics] " + strings.Join(parts, " ")
}

// EnrichUnknownToolError appends up to 3 BM25 catalog matches and a
// tools.describe("<top>") hint for an unknown tools.<name> call.
func EnrichUnknownToolError(catalog *Catalog, requestedName, baseMsg string) (string, []string) {
	if catalog == nil || strings.TrimSpace(requestedName) == "" {
		return baseMsg, nil
	}
	matches := catalog.Search(requestedName, 3, "")
	if len(matches) == 0 {
		return baseMsg, nil
	}
	names := make([]string, len(matches))
	for i, m := range matches {
		names[i] = m.Name
	}
	enriched := fmt.Sprintf("%s\nClosest tools: %s. Inspect schema with tools.describe(%q).",
		strings.TrimSpace(baseMsg), strings.Join(names, ", "), names[0])
	return enriched, names
}

// EnrichValidationToolError appends the compact .d.ts signature for toolName
// inline onto a validation ToolError so the caller sees exact required fields.
func EnrichValidationToolError(catalog *Catalog, toolName, baseMsg string) (string, string) {
	if catalog == nil || strings.TrimSpace(toolName) == "" {
		return baseMsg, ""
	}
	dts, err := catalog.Describe(toolName)
	if err != nil || dts == "" {
		return baseMsg, ""
	}
	if len(dts) > MaxValidationDTSChars {
		dts = capDescribeUTF8(dts, MaxValidationDTSChars)
	}
	enriched := fmt.Sprintf("%s\nExpected signature:\n%s", strings.TrimSpace(baseMsg), dts)
	return enriched, dts
}

// EnrichSchemaValidationError formats a SchemaValidationError message and
// structured payload including a bounded <= 200-char preview of rawReply.
func EnrichSchemaValidationError(sv *singlecall.SchemaValidationError, rawReply string) (string, json.RawMessage) {
	preview := boundReplyPreview(rawReply, MaxSchemaReplyPreviewChars)
	msg := sv.Error()
	if preview != "" {
		msg = fmt.Sprintf("%s (raw_reply_preview=%q)", msg, preview)
	}
	meta := map[string]any{
		"stage": sv.Stage,
	}
	if preview != "" {
		meta["raw_preview"] = preview
	}
	raw, _ := json.Marshal(meta)
	return msg, raw
}

func boundReplyPreview(s string, maxChars int) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || maxChars <= 0 {
		return ""
	}
	trimmed = strings.ReplaceAll(trimmed, "\r\n", " ")
	trimmed = strings.ReplaceAll(trimmed, "\n", " ")
	if len(trimmed) <= maxChars {
		return trimmed
	}
	const ellipsis = "..."
	budget := max(maxChars-len(ellipsis), 0)
	cut := budget
	for cut > 0 && !utf8.RuneStart(trimmed[cut]) {
		cut--
	}
	return trimmed[:cut] + ellipsis
}
