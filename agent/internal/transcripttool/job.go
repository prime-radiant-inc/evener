package transcripttool

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/transcriptview"
)

func pageJobTranscript(deps *Sources, args retainedReadArgs) (any, error) {
	if deps == nil {
		// Without a job reader, offset_bytes can only refer to a session expansion.
		return nil, errors.New("invalid_request: offset_bytes applies only to session transcript refs when the job transcript reader is unavailable")
	}
	jobID, err := deps.prepareJobRead(args.Ref)
	if err != nil {
		return nil, err
	}
	target, err := jobview.LocateRetainedTarget(deps.StateDir, jobID)
	if err != nil {
		return nil, err
	}
	snapshot, err := target.ReadWindow(args.OffsetBytes, retainedoutput.PageBytes)
	if err != nil {
		return nil, err
	}
	page, err := retainedoutput.ReadPage(bytes.NewReader(snapshot.Content), snapshot.Start, snapshot.TotalBytes, args.OffsetBytes)
	if err != nil {
		return nil, err
	}
	return retainedPageResult(args.Ref, snapshot.RetainedStart, jobview.EnvelopeStatus(target.Record), page), nil
}

func searchJobTranscript(deps *Sources, args retainedReadArgs) (any, error) {
	if deps == nil {
		return nil, errors.New("job transcript unavailable: job manager is not available")
	}
	jobID, err := deps.prepareJobRead(args.Ref)
	if err != nil {
		return nil, err
	}
	compiled, err := compileOutputMatch(args.OutputMatch)
	if err != nil {
		return nil, err
	}
	target, err := jobview.LocateRetainedTarget(deps.StateDir, jobID)
	if err != nil {
		return nil, err
	}
	metadata, err := target.ReadMetadata()
	if err != nil {
		return nil, err
	}
	offset := args.OffsetBytes
	if !args.OffsetSet {
		offset = metadata.RetainedStart
	}
	if offset < metadata.RetainedStart {
		return nil, fmt.Errorf("output_unavailable: job %q offset %d is no longer retained; first available offset is %d", jobID, offset, metadata.RetainedStart)
	}
	if offset > metadata.TotalBytes {
		return nil, fmt.Errorf(
			"invalid_request: offset_bytes %d is beyond EOF %d; valid byte interval is [%d,%d]; job_status=%s",
			offset, metadata.TotalBytes, metadata.RetainedStart, metadata.TotalBytes, jobview.EnvelopeStatus(target.Record),
		)
	}
	result, err := retainedoutput.Search(target, retainedoutput.SearchOptions{
		Regexp:            compiled,
		StartOffset:       offset,
		ContextLines:      args.ContextLines,
		SkipPartialPrefix: metadata.RetainedStartPartial && offset == metadata.RetainedStart,
		DeferEOFFragment:  target.Record != nil && !target.Record.Status.IsTerminal(),
	})
	if err != nil {
		return nil, err
	}
	args.OffsetBytes = offset
	return boundedRetainedSearchResult(args, jobview.EnvelopeStatus(target.Record), result)
}

func ParseJobID(ref string) (string, error) {
	jobID := strings.TrimSpace(strings.TrimPrefix(ref, "job:"))
	if jobID == "" {
		return "", errors.New("invalid_request: job transcript_ref must be job:<job_id>")
	}
	return jobID, nil
}

// FlushJob publishes pending bytes before a path-based read resolves a log.
// Closed or out-of-process jobs have no live owner and need no barrier.
func (deps *Sources) FlushJob(jobID string) error {
	if deps.FlushJobOutput == nil {
		return nil
	}
	return deps.FlushJobOutput(jobID)
}

func (deps *Sources) prepareJobRead(ref string) (string, error) {
	jobID, err := ParseJobID(ref)
	if err != nil {
		return "", err
	}
	return jobID, deps.FlushJob(jobID)
}

func readJobTranscript(deps *Sources, ref, format string) (any, error) {
	if deps == nil {
		return nil, errors.New("job transcript unavailable: job manager is not available")
	}
	if format == "" {
		format = transcriptview.FormatMarkdown
	}
	if format != transcriptview.FormatMarkdown {
		return nil, fmt.Errorf("job transcript format %q is not supported: use markdown", format)
	}
	jobID, err := deps.prepareJobRead(ref)
	if err != nil {
		return nil, err
	}
	snap, err := jobview.ReadLocalSnapshot(deps.StateDir, jobID, deps.JobOutputBytes)
	if err != nil {
		return nil, err
	}
	envelope, err := transcriptview.JobMarkdownEnvelope(ref, snap.Record, snap.Content, snap.TotalBytes, snap.DroppedBytes, snap.Truncated)
	if err != nil {
		return nil, err
	}
	return envelope, nil
}
