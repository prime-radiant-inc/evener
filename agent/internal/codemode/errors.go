package codemode

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/codemodewire"
)

const (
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
	CancelledInFlight []string
}

var (
	cellLinePattern        = regexp.MustCompile(`(?:\(cell:|<eval>:|<input>:|\bline\s+)(\d+)`)
	ambientNodeGlobalRegex = regexp.MustCompile(`ReferenceError:[^\n]*\b(fs|require|process|fetch|Buffer|__dirname|__filename)\b`)
	importSyntaxErrorRegex = regexp.MustCompile(`(?:SyntaxError:[^\n]*\b(?:import|export)\b|cannot use import statement|module import)`)
)

// FormatCellError enriches a failed cell's error message with an original-code
// 3-line source excerpt, actionable hints for ambient Node/FS and template
// literal mistakes, and limit/in-flight diagnostics for timeout, OOM, stack
// overflow, and LimitError failures.
func FormatCellError(ctx CellErrorContext) string {
	base := strings.TrimRight(ctx.ErrorMessage, "\r\n")
	lineNum := extractCellErrorLine(ctx.ErrorMessage)
	ambientHint := ""
	if isAmbientNodeOrImportError(ctx.ErrorCode, ctx.ErrorMessage, ctx.Code) {
		ambientHint = "Hint: this sandbox has no Node/FS/network globals or ES module imports; use tools.* (e.g. tools.write_file({file_path, content}) directly without Buffer/base64, or tools.list()/tools.search()) and artifacts.* instead."
	} else if isTemplateLiteralEscapeError(ctx.ErrorMessage, ctx.Code, lineNum) {
		ambientHint = `Hint: JS template literals evaluate ${...}, unescape \n/\x00/\0, and break on unescaped backticks. When embedding source text, use String.raw` + "`...`" + ` (escaping only backticks and ${), Array.join("\n") with plain strings, or tools.edit_file on smaller hunks.`
	} else if ctx.ErrorCode == "timeout" {
		ambientHint = `Hint: pass a larger timeout_ms on run_code (up to 1800000 ms), or launch long builds/tests with tools.shell({ command, mode: "background", intent }) and track the returned job_id.`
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

	if excerpt := renderSourceExcerpt(ctx.Code, lineNum); excerpt != "" {
		sections = append(sections, excerpt)
	}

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

func isAmbientNodeOrImportError(errCode, errMsg, code string) bool {
	if ambientNodeGlobalRegex.MatchString(errMsg) {
		return true
	}
	if importSyntaxErrorRegex.MatchString(errMsg) {
		return true
	}
	if errCode == codemodewire.ErrCodeSyntax || strings.Contains(errMsg, "SyntaxError") {
		for line := range strings.SplitSeq(strings.ReplaceAll(code, "\r\n", "\n"), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "import ") {
				return true
			}
		}
	}
	return false
}

func isTemplateLiteralEscapeError(errMsg, code string, failLine int) bool {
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
