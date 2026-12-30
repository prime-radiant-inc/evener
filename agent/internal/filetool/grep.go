package filetool

import (
	"context"
	"encoding/json"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/tool"
)

const maxGrepStructuredEncodedBytes = 2 << 20

// JSONEncodedBytes is the encoded size of v, or 0 when it cannot be encoded.
func JSONEncodedBytes(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(b)
}

// boundGrepStructuredMatches keeps the structured matches within the tool
// output frame budget, trimming the first row's text and then dropping whole
// trailing rows, and reports whether it cut anything.
func boundGrepStructuredMatches(all []tool.GrepMatch) ([]tool.GrepMatch, bool) {
	const envelopeBytes = len(`{"matches":[],"truncated":true,"artifactRef":"artifact:01234567890123456789012345"}`) + 64
	if len(all) == 0 {
		return []tool.GrepMatch{}, false
	}
	// Fast upper bound: each JSON byte escapes to at most 6 bytes (\uXXXX), plus
	// fixed field overhead (~80 bytes per row). Skip json.Marshal entirely when
	// the conservative sum fits comfortably within the 2 MiB budget.
	upper := envelopeBytes
	for _, m := range all {
		upper += len(m.Path)*6 + len(m.Text)*6 + 80
		if upper > maxGrepStructuredEncodedBytes {
			break
		}
	}
	if upper <= maxGrepStructuredEncodedBytes {
		return all, false
	}

	usedBytes := envelopeBytes
	truncated := false
	for i := range all {
		mBytes := JSONEncodedBytes(all[i]) + 1
		if i == 0 && usedBytes+mBytes > maxGrepStructuredEncodedBytes {
			for len(all[0].Text) > 0 && usedBytes+mBytes > maxGrepStructuredEncodedBytes {
				all[0].Text = runetrim.Cut(all[0].Text, len(all[0].Text)/2)
				mBytes = JSONEncodedBytes(all[0]) + 1
			}
			if usedBytes+mBytes > maxGrepStructuredEncodedBytes {
				return []tool.GrepMatch{}, true
			}
			usedBytes += mBytes
			truncated = true
			continue
		}
		if usedBytes+mBytes > maxGrepStructuredEncodedBytes {
			return all[:i], true
		}
		usedBytes += mBytes
	}
	return all, truncated
}

// Grep runs a grep over the environment: the structured executor's rows are
// returned as structured matches bounded to the output frame, and any other
// environment returns its plain text.
func Grep(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
	g := ParseFileGrepArgs(args)
	if se, ok := env.(execenv.StructuredGrepExecutor); ok {
		res, err := se.GrepStructured(ctx, g.Pattern, g.Path, g.Glob, g.CaseInsensitive, g.MaxResults, g.OutputMode, g.ContextLines)
		if err != nil {
			return res.Text, err
		}
		matches, sizeTruncated := boundGrepStructuredMatches(res.Rows)
		return tool.StructuredResult{
			Output: res.Text,
			Value: map[string]any{
				"matches":   matches,
				"truncated": res.Truncated || sizeTruncated,
				"timed_out": tool.HasTrailingGrepTimeoutNote(res.Text),
			},
		}, nil
	}
	return env.Grep(ctx, g.Pattern, g.Path, g.Glob, g.CaseInsensitive, g.MaxResults, g.OutputMode, g.ContextLines)
}

// FileGrepArgs are a grep tool call's arguments with their defaults applied.
type FileGrepArgs struct {
	Pattern, Path, Glob, OutputMode string
	CaseInsensitive                 bool
	MaxResults, ContextLines        int
}

// ParseFileGrepArgs decodes a grep tool call's arguments with their defaults.
func ParseFileGrepArgs(args map[string]any) FileGrepArgs {
	g := FileGrepArgs{
		Pattern:    tool.StringArg(args, "pattern"),
		Path:       tool.StringArg(args, "path"),
		Glob:       tool.StringArg(args, "glob_filter"),
		MaxResults: execenv.DefaultGrepMaxResults,
	}
	if v, ok := args["case_insensitive"].(bool); ok {
		g.CaseInsensitive = v
	}
	if v, ok := args["max_results"].(float64); ok && int(v) > 0 {
		g.MaxResults = int(v)
	}
	if v, ok := args["output_mode"].(string); ok {
		g.OutputMode = v
	}
	if v, ok := args["context_lines"].(float64); ok && int(v) > 0 {
		g.ContextLines = min(int(v), 10)
	}
	return g
}
