package transcripttool

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/retainedoutput"
)

const artifactUnavailableReadError = "artifact_unavailable: retained artifact could not be read"

func ValidArtifactRef(ref string) bool {
	const prefix = "artifact:"
	const hexLength = 32
	if len(ref) != len(prefix)+hexLength || !strings.HasPrefix(ref, prefix) {
		return false
	}
	for _, c := range ref[len(prefix):] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func OpenArtifact(deps *Sources, ref string) (*os.File, int64, error) {
	if !ValidArtifactRef(ref) {
		return nil, 0, errors.New("invalid_request: artifact transcript_ref must be a valid artifact:<id>")
	}
	if deps == nil || deps.OpenArtifact == nil {
		return nil, 0, errors.New("artifact_expired: artifact is not available in this root session tree")
	}
	reader, err := deps.OpenArtifact(ref)
	if err != nil {
		switch {
		case errors.Is(err, artifactstore.ErrInvalidRef):
			return nil, 0, errors.New("invalid_request: artifact transcript_ref must be a valid artifact:<id>")
		case errors.Is(err, artifactstore.ErrExpired):
			return nil, 0, errors.New("artifact_expired: artifact is not available in this root session tree")
		default:
			return nil, 0, errors.New("artifact_unavailable: retained artifact could not be opened")
		}
	}
	total, err := reader.Seek(0, io.SeekEnd)
	if err != nil || total < 0 {
		_ = reader.Close()
		return nil, 0, errors.New("artifact_unavailable: retained artifact size could not be read")
	}
	return reader, total, nil
}

func pageArtifactTranscript(deps *Sources, args retainedReadArgs) (any, error) {
	reader, total, err := OpenArtifact(deps, args.Ref)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	offset := args.OffsetBytes
	page, err := retainedoutput.ReadPage(reader, 0, total, offset)
	if err != nil {
		if errors.Is(err, retainedoutput.ErrOffsetOutOfRange) {
			return nil, fmt.Errorf("invalid_request: offset_bytes %d is beyond EOF %d; valid byte interval is [0,%d]", offset, total, total)
		}
		return nil, errors.New(artifactUnavailableReadError)
	}
	return retainedPageResult(args.Ref, 0, "", page), nil
}

type ArtifactSearchSource struct {
	Reader io.ReaderAt
	Total  int64
}

func (s ArtifactSearchSource) ReadWindow(offset int64, maxBytes int) (jobstore.OutputWindowSnapshot, error) {
	snapshot := jobstore.OutputWindowSnapshot{Start: offset, End: offset, TotalBytes: s.Total}
	if offset < 0 || offset > s.Total {
		return snapshot, jobstore.ErrInvalidOffset
	}
	if maxBytes < 0 {
		return snapshot, jobstore.ErrInvalidLimit
	}
	end := min(s.Total, offset+int64(maxBytes))
	if end < offset {
		end = s.Total
	}
	snapshot.End = end
	snapshot.Content = make([]byte, int(end-offset))
	if len(snapshot.Content) > 0 {
		read, err := s.Reader.ReadAt(snapshot.Content, offset)
		if err != nil && (!errors.Is(err, io.EOF) || read != len(snapshot.Content)) {
			return jobstore.OutputWindowSnapshot{}, fmt.Errorf("read artifact search window: %w", err)
		}
		if read != len(snapshot.Content) {
			return jobstore.OutputWindowSnapshot{}, io.ErrUnexpectedEOF
		}
	}
	snapshot.Truncated = offset > 0 || end < s.Total
	return snapshot, nil
}

func searchArtifactTranscript(deps *Sources, args retainedReadArgs) (any, error) {
	compiled, err := compileOutputMatch(args.OutputMatch)
	if err != nil {
		return nil, err
	}
	reader, total, err := OpenArtifact(deps, args.Ref)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	if args.OffsetBytes > total {
		return nil, fmt.Errorf("invalid_request: offset_bytes %d is beyond EOF %d; valid byte interval is [0,%d]", args.OffsetBytes, total, total)
	}
	result, err := retainedoutput.Search(ArtifactSearchSource{Reader: reader, Total: total}, retainedoutput.SearchOptions{
		Regexp:       compiled,
		StartOffset:  args.OffsetBytes,
		ContextLines: args.ContextLines,
	})
	if err != nil {
		return nil, errors.New(artifactUnavailableReadError)
	}
	return boundedRetainedSearchResult(args, "", result)
}
