package codemode

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/codemodewire"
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
	if isAmbientNodeOrImportError(ctx.ErrorCode, ctx.ErrorMessage, ctx.Code, lineNum) {
		ambientHint = "Hint: this sandbox has no Node/FS/network globals or ES module imports; use plain ES2020 JavaScript and persistent workspace bindings (store/load) instead."
	} else if isTemplateLiteralEscapeError(ctx.ErrorMessage, ctx.Code, lineNum) {
		ambientHint = `Hint: JS template literals evaluate ${...}, unescape \n/\x00/\0, and break on unescaped backticks. When embedding source text, use String.raw` + "`...`" + ` (escaping only backticks and ${) or Array.join("\n") with plain strings.`
	} else if ctx.ErrorCode == "timeout" {
		ambientHint = "Hint: pass a larger timeout_ms on run_code (up to 1800000 ms), or split long computation across cells using persistent workspace bindings."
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
