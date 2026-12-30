package transcripttool

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
)

type readSessionTranscriptArgs struct {
	TranscriptRef string
	Format        string
	Range         string
	ExpandTurn    *int
	OffsetBytes   int
	MaxBytes      int
}

// execReadSessionTranscript validates the arguments before it resolves or opens
// the transcript.
func execReadSessionTranscript(ctx context.Context, deps *Sources, args map[string]any) (any, error) {
	parsed, err := parseReadSessionTranscriptArgs(args)
	if err != nil {
		return nil, err
	}
	path, ref, err := transcriptsearch.Resolve(parsed.TranscriptRef, deps.StateDir, deps.SessionID)
	if err != nil {
		return nil, err
	}
	bucketDir := filepath.Dir(filepath.Dir(path))
	meta := resolvedSessionMeta(deps, path, ref)
	switch parsed.Format {
	case transcriptview.FormatMarkdown:
		envelope, err := transcriptview.ReadMarkdownPage(ctx, path, bucketDir, ref, meta, transcriptview.MarkdownOptions{
			Range:       parsed.Range,
			ExpandTurn:  parsed.ExpandTurn,
			OffsetBytes: parsed.OffsetBytes,
			MaxBytes:    parsed.MaxBytes,
		})
		if err != nil {
			return nil, err
		}
		return envelope, nil
	case transcriptview.FormatOutline:
		envelope, err := transcriptview.ReadOutline(ctx, path, bucketDir, ref, transcriptview.OutlineOptions{Range: parsed.Range})
		if err != nil {
			return nil, err
		}
		return envelope, nil
	case transcriptview.FormatJSONL:
		envelope, err := transcriptview.ReadRaw(ctx, path, bucketDir, ref, transcriptview.RawOptions{Range: parsed.Range})
		if err != nil {
			return nil, err
		}
		return envelope, nil
	default:
		panic("validated transcript format")
	}
}

func parseReadSessionTranscriptArgs(args map[string]any) (readSessionTranscriptArgs, error) {
	parsed := readSessionTranscriptArgs{
		TranscriptRef: strings.TrimSpace(tool.StringArg(args, "transcript_ref")),
		Format:        strings.TrimSpace(tool.StringArg(args, "format")),
		Range:         strings.TrimSpace(tool.StringArg(args, "range")),
		ExpandTurn:    tool.OptionalIntArg(args, "expand_turn"),
	}
	if value := tool.OptionalIntArg(args, "offset_bytes"); value != nil {
		parsed.OffsetBytes = *value
	}
	if value := tool.OptionalIntArg(args, "max_bytes"); value != nil {
		parsed.MaxBytes = *value
	}

	if parsed.ExpandTurn != nil && *parsed.ExpandTurn < 0 {
		return readSessionTranscriptArgs{}, errors.New("invalid_request: expand_turn must be non-negative")
	}

	if parsed.Format == "" {
		parsed.Format = transcriptview.FormatMarkdown
	}
	switch parsed.Format {
	case transcriptview.FormatMarkdown, transcriptview.FormatOutline, transcriptview.FormatJSONL:
	default:
		return readSessionTranscriptArgs{}, fmt.Errorf("invalid_request: unknown format %q: use markdown, outline, or jsonl", parsed.Format)
	}
	if parsed.ExpandTurn != nil && parsed.Format != transcriptview.FormatMarkdown {
		return readSessionTranscriptArgs{}, errors.New("invalid_request: expand_turn applies only to transcript markdown")
	}

	expanding := parsed.ExpandTurn != nil
	if _, present := args["offset_bytes"]; present && !expanding {
		return readSessionTranscriptArgs{}, errors.New("invalid_request: offset_bytes requires expand_turn")
	}
	if parsed.OffsetBytes < 0 {
		return readSessionTranscriptArgs{}, errors.New("invalid_request: offset_bytes must be non-negative")
	}
	if _, present := args["max_bytes"]; present && !expanding {
		return readSessionTranscriptArgs{}, errors.New("invalid_request: max_bytes requires expand_turn")
	}
	if parsed.MaxBytes < 0 || parsed.MaxBytes > transcriptview.MaxExpansionBytes {
		return readSessionTranscriptArgs{}, fmt.Errorf("invalid_request: max_bytes must be between 1 and %d", transcriptview.MaxExpansionBytes)
	}
	if _, present := args["max_bytes"]; present && parsed.MaxBytes == 0 {
		return readSessionTranscriptArgs{}, fmt.Errorf("invalid_request: max_bytes must be between 1 and %d", transcriptview.MaxExpansionBytes)
	}
	return parsed, nil
}

// resolvedSessionMeta returns the render metadata for the resolved transcript.
// When the resolved ref is the current session, the live in-memory meta is used.
// Otherwise the meta.json sitting next to the transcript is loaded; a missing or
// unreadable meta degrades gracefully to a zero meta (the transcript still renders,
// with the session ID filled in from the path so it stays identifiable).
func resolvedSessionMeta(deps *Sources, path, ref string) schema.SessionMeta {
	if deps.CurrentMeta != nil && ref == bucketref.RefFor("", deps.SessionID) {
		return deps.CurrentMeta()
	}
	bucketDir, sessionID := bucketAndSessionFromPath(path)
	if meta, err := schema.LoadSessionMeta(bucketDir, sessionID); err == nil {
		return meta
	}
	return schema.SessionMeta{ID: sessionID}
}

// bucketAndSessionFromPath splits a resolved transcript path
// (<bucketDir>/sessions/<id>.transcript.jsonl) back into its bucket dir and
// session ID.
func bucketAndSessionFromPath(path string) (bucketDir, sessionID string) {
	bucketDir = filepath.Dir(filepath.Dir(path))
	sessionID = strings.TrimSuffix(filepath.Base(path), schema.SessionTranscriptSuffix)
	return bucketDir, sessionID
}
