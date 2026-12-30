package filetool

import (
	"context"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/searchresult"
)

// Glob lists the paths matching a pattern. StructuredValue["paths"] keeps raw
// pre-OneLinePath paths for programmatic callers, while Output uses sanitized
// lines. A result where every match was excluded by the default
// dotfile/gitignore filter, or where the walk hit its candidate cap, carries a
// note after the paths so it is never mistaken for a genuine empty match.
func Glob(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
	pat := tool.StringArg(args, "pattern")
	path := tool.StringArg(args, "path")
	includeIgnored := false
	if v, ok := args["include_ignored"].(bool); ok {
		includeIgnored = v
	}
	var matches []string
	var excluded int
	var truncatedAt int
	var err error
	switch g := env.(type) {
	case execenv.GlobBudgeter:
		budget := execenv.NewGlobBudget()
		matches, excluded, err = g.GlobWithBudget(ctx, pat, path, includeIgnored, budget)
		truncatedAt = budget.TruncatedAt()
	default:
		matches, err = env.Glob(ctx, pat, path, includeIgnored)
	}
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	for i, match := range matches {
		if i > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(execenv.OneLinePath(match))
	}
	result := sb.String()
	// Notes about the result follow its paths after a blank line
	// (searchresult.WithNotes), so a reader never counts one as a path.
	var notes []string
	// Silent-empty is the enemy: a bare "" here is indistinguishable
	// from "genuinely no matches" when it's actually "every match was
	// filtered out by the default dotfile/gitignore exclusion" (D2).
	if len(matches) == 0 && excluded > 0 {
		notes = append(notes, fmt.Sprintf("0 matches after excluding %d dotfile/gitignored path(s); set include_ignored to include them", excluded))
	}
	if truncatedAt > 0 {
		notes = append(notes, fmt.Sprintf("Glob cap (%d candidate matches) reached before exclusions; narrow pattern or path to see more.", truncatedAt))
	}
	output := result
	if len(notes) > 0 {
		output = searchresult.WithNotes(result, notes...)
	}
	structuredPaths := matches
	if structuredPaths == nil {
		structuredPaths = []string{}
	}
	return tool.StructuredResult{
		Output: output,
		Value: map[string]any{
			"paths":     structuredPaths,
			"truncated": truncatedAt > 0,
		},
	}, nil
}
