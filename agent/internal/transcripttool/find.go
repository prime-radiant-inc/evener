package transcripttool

import (
	"context"
	"fmt"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
)

// findSessionTranscriptsTool registers find_session_transcripts. The search
// over stored transcripts lives in internal/transcriptsearch; this layer only
// adapts the model's JSON arguments to it and renders the result.
func findSessionTranscriptsTool(deps *Sources) tool.RegisteredTool {
	return tool.RegisteredTool{
		Definition: tool.DefFindSessionTranscripts(), ReadOnly: true,
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			env, err := execFindSessionTranscripts(ctx, deps, args)
			if err != nil {
				return nil, err
			}
			return transcriptsearch.FormatFindings(env), nil
		},
	}
}

// execFindSessionTranscripts parses the model's arguments into one search
// request. children_of takes precedence over query per spec; the filters are
// parsed first so they compose with either mode.
func execFindSessionTranscripts(ctx context.Context, deps *Sources, args map[string]any) (transcriptsearch.Envelope, error) {
	filters, err := parseFindFilters(args)
	if err != nil {
		return transcriptsearch.Envelope{}, err
	}
	limit := 0
	if p := tool.OptionalIntArg(args, "limit"); p != nil {
		limit = *p
	}
	return transcriptsearch.Find(ctx, deps.StateDir, deps.SessionID, deps.CurrentMeta, transcriptsearch.Request{
		Query:      strings.TrimSpace(tool.StringArg(args, "query")),
		ChildrenOf: strings.TrimSpace(tool.StringArg(args, "children_of")),
		Scope:      strings.TrimSpace(tool.StringArg(args, "scope")),
		Limit:      limit,
		Filters:    filters,
	})
}

// parseFindFilters reads the typed metadata filters and validates them. An
// out-of-order range, an unknown kind, or an unparsable timestamp is an error
// rather than a silently ignored argument.
func parseFindFilters(args map[string]any) (transcriptsearch.Filters, error) {
	var f transcriptsearch.Filters
	kind, err := tool.OptionalStringArg(args, "kind")
	if err != nil {
		return transcriptsearch.Filters{}, err
	}
	kind = strings.TrimSpace(kind)
	switch kind {
	case "", "any":
	case transcriptsearch.KindRoot, transcriptsearch.KindSubagent, transcriptsearch.KindFork:
		f.Kind = kind
	default:
		return transcriptsearch.Filters{}, fmt.Errorf("invalid_request: unknown kind %q: use root, subagent, fork, or any", kind)
	}

	hasChildren, err := tool.OptionalBoolArg(args, "has_children")
	if err != nil {
		return transcriptsearch.Filters{}, err
	}
	f.HasChildren = hasChildren
	minTurns, err := tool.OptionalWholeIntArg(args, "min_turns")
	if err != nil {
		return transcriptsearch.Filters{}, err
	}
	maxTurns, err := tool.OptionalWholeIntArg(args, "max_turns")
	if err != nil {
		return transcriptsearch.Filters{}, err
	}
	f.MinTurns, f.MaxTurns = minTurns, maxTurns
	if f.MinTurns != nil && f.MaxTurns != nil && *f.MinTurns > *f.MaxTurns {
		return transcriptsearch.Filters{}, fmt.Errorf("invalid_request: min_turns %d is greater than max_turns %d", *f.MinTurns, *f.MaxTurns)
	}

	after, err := tool.OptionalTimeArg(args, "updated_after")
	if err != nil {
		return transcriptsearch.Filters{}, err
	}
	before, err := tool.OptionalTimeArg(args, "updated_before")
	if err != nil {
		return transcriptsearch.Filters{}, err
	}
	if after != nil && before != nil && after.After(*before) {
		return transcriptsearch.Filters{}, fmt.Errorf("invalid_request: updated_after %s is after updated_before %s",
			after.Format(time.RFC3339), before.Format(time.RFC3339))
	}
	f.UpdatedAfter, f.UpdatedBefore = after, before
	return f, nil
}
