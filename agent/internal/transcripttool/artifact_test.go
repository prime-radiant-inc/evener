package transcripttool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp/syntax"
	"strings"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/retainedoutput"
)

func TestArtifactSearchSourceReadWindow(t *testing.T) {
	t.Parallel()
	t.Run("valid window", func(t *testing.T) {
		data := []byte("hello world data")
		src := ArtifactSearchSource{Reader: bytes.NewReader(data), Total: int64(len(data))}
		snap, err := src.ReadWindow(0, 5)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(snap.Content) != "hello" {
			t.Fatalf("content = %q", string(snap.Content))
		}
		if !snap.Truncated {
			t.Fatalf("expected truncated=true for partial read")
		}
	})
	t.Run("offset negative", func(t *testing.T) {
		src := ArtifactSearchSource{Reader: bytes.NewReader([]byte("x")), Total: 1}
		_, err := src.ReadWindow(-1, 1)
		if err == nil || !errors.Is(err, jobstore.ErrInvalidOffset) {
			t.Fatalf("expected ErrInvalidOffset, got %v", err)
		}
	})
	t.Run("offset beyond total", func(t *testing.T) {
		src := ArtifactSearchSource{Reader: bytes.NewReader([]byte("x")), Total: 1}
		_, err := src.ReadWindow(10, 1)
		if err == nil || !errors.Is(err, jobstore.ErrInvalidOffset) {
			t.Fatalf("expected ErrInvalidOffset, got %v", err)
		}
	})
	t.Run("maxBytes negative", func(t *testing.T) {
		src := ArtifactSearchSource{Reader: bytes.NewReader([]byte("x")), Total: 1}
		_, err := src.ReadWindow(0, -1)
		if err == nil || !errors.Is(err, jobstore.ErrInvalidLimit) {
			t.Fatalf("expected ErrInvalidLimit, got %v", err)
		}
	})
	t.Run("full read not truncated", func(t *testing.T) {
		data := []byte("hello")
		src := ArtifactSearchSource{Reader: bytes.NewReader(data), Total: int64(len(data))}
		snap, err := src.ReadWindow(0, 10)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if snap.Truncated {
			t.Fatalf("expected not truncated for full read from offset 0")
		}
	})
	t.Run("empty content", func(t *testing.T) {
		src := ArtifactSearchSource{Reader: bytes.NewReader(nil), Total: 0}
		snap, err := src.ReadWindow(0, 10)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(snap.Content) != 0 {
			t.Fatalf("expected empty content")
		}
		if snap.Truncated {
			t.Fatalf("expected not truncated for empty source")
		}
	})
}

func TestOpenArtifactTranscriptInvalidRef(t *testing.T) {
	t.Parallel()
	_, _, err := OpenArtifact(&Sources{}, "not-a-valid-ref")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("expected invalid ref error, got %v", err)
	}
}

func TestOpenArtifactTranscriptNilDeps(t *testing.T) {
	t.Parallel()
	ref := "artifact:" + strings.Repeat("a", 32)
	_, _, err := OpenArtifact(nil, ref)
	if err == nil || !strings.Contains(err.Error(), "artifact_expired") {
		t.Fatalf("expected artifact_expired error, got %v", err)
	}
}

func TestOpenArtifactTranscriptNilOpenArtifact(t *testing.T) {
	t.Parallel()
	ref := "artifact:" + strings.Repeat("a", 32)
	deps := &Sources{}
	_, _, err := OpenArtifact(deps, ref)
	if err == nil || !strings.Contains(err.Error(), "artifact_expired") {
		t.Fatalf("expected artifact_expired error, got %v", err)
	}
}

func TestOpenArtifactTranscriptExpired(t *testing.T) {
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	deps := &Sources{OpenArtifact: store.Open}
	ref := "artifact:" + strings.Repeat("a", 32)
	_, _, err = OpenArtifact(deps, ref)
	if err == nil {
		t.Fatalf("expected error for non-existent artifact")
	}
	if !strings.Contains(err.Error(), "artifact_unavailable") && !strings.Contains(err.Error(), "artifact_expired") {
		t.Fatalf("expected artifact error, got %v", err)
	}
}

func TestOpenArtifactTranscriptValid(t *testing.T) {
	deps, ref := artifactTranscriptFixture(t, "hello world")
	reader, total, err := OpenArtifact(deps, ref)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer func() { _ = reader.Close() }()
	if total != int64(len("hello world")) {
		t.Fatalf("total = %d, want %d", total, len("hello world"))
	}
}

func TestPageArtifactTranscriptValid(t *testing.T) {
	deps, ref := artifactTranscriptFixture(t, "hello world")
	result, err := pageArtifactTranscript(deps, retainedReadArgs{Ref: ref})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	env, ok := result.(retainedPageEnvelope)
	if !ok {
		t.Fatalf("expected retainedPageEnvelope, got %T", result)
	}
	if env.Page.Data != "hello world" {
		t.Fatalf("data = %q", env.Page.Data)
	}
}

func TestPageArtifactTranscriptOffsetOutOfRange(t *testing.T) {
	deps, ref := artifactTranscriptFixture(t, "hi")
	_, err := pageArtifactTranscript(deps, retainedReadArgs{Ref: ref, OffsetSet: true, OffsetBytes: 100})
	if err == nil || !strings.Contains(err.Error(), "[0,2]") {
		t.Fatalf("expected beyond EOF error, got %v", err)
	}
}

func TestSearchArtifactTranscriptValid(t *testing.T) {
	deps, ref := artifactTranscriptFixture(t, "line one\nERROR here\nline three")
	result, err := searchArtifactTranscript(deps, retainedReadArgs{Ref: ref, OutputMatch: "ERROR"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	env, ok := result.(retainedSearchResult)
	if !ok {
		t.Fatalf("expected retainedSearchResult, got %T", result)
	}
	if len(env.Matches) != 1 {
		t.Fatalf("expected 1 match, got %d", len(env.Matches))
	}
	if !strings.Contains(env.Matches[0].Line, "ERROR") {
		t.Fatalf("match line = %q", env.Matches[0].Line)
	}
}

func TestSearchArtifactTranscriptInvalidRegex(t *testing.T) {
	t.Parallel()
	ref := "artifact:" + strings.Repeat("a", 32)
	deps := &Sources{}
	_, err := searchArtifactTranscript(deps, retainedReadArgs{Ref: ref, OutputMatch: "["})
	if !errors.As(err, new(*syntax.Error)) {
		t.Fatalf("expected regex error, got %v", err)
	}
}

func TestSearchArtifactTranscriptOffsetBeyondEOF(t *testing.T) {
	deps, ref := artifactTranscriptFixture(t, "hi")
	_, err := searchArtifactTranscript(deps, retainedReadArgs{Ref: ref, OutputMatch: "x", OffsetBytes: 100})
	if err == nil || !strings.Contains(err.Error(), "[0,2]") {
		t.Fatalf("expected beyond EOF error, got %v", err)
	}
}

func TestExecReadTranscriptArtifactSearch(t *testing.T) {
	deps, ref := artifactTranscriptFixture(t, "found it\nnot here")
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref, "output_match": "found"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestExecReadTranscriptArtifactPage(t *testing.T) {
	deps, ref := artifactTranscriptFixture(t, "paged content")
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref, "offset_bytes": float64(0)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestArtifactUnavailableReadError(t *testing.T) {
	t.Parallel()
	deps, _ := writeOnlyArtifact(t, "a")
	_, err := pageArtifactTranscript(deps, retainedReadArgs{Ref: "artifact:" + strings.Repeat("a", 32)})
	if err == nil || !strings.HasPrefix(err.Error(), "artifact_unavailable:") {
		t.Fatalf("read failed with %v", err)
	}
}

func TestArtifactReadSeekCloserInterface(t *testing.T) {
	t.Parallel()
	deps, ref := artifactTranscriptFixture(t, "word")
	reader, size, err := OpenArtifact(deps, ref)
	if err != nil {
		t.Fatal(err)
	}
	var data [2]byte
	n, err := reader.ReadAt(data[:], 1)
	if closeErr := reader.Close(); closeErr != nil || size != 4 || n != 2 || err != nil || string(data[:]) != "or" {
		t.Fatalf("size=%d read=%d data=%q err=%v close=%v", size, n, data, err, closeErr)
	}
}

func TestPageArtifactTranscriptOffsetExactEOF(t *testing.T) {
	data := []byte("hello")
	deps, ref := artifactTranscriptFixture(t, string(data))
	// offset == total should be valid (reads zero bytes at EOF)
	result, err := pageArtifactTranscript(deps, retainedReadArgs{Ref: ref, OffsetSet: true, OffsetBytes: int64(len(data))})
	if err != nil {
		t.Fatalf("unexpected error at EOF: %v", err)
	}
	env := result.(retainedPageEnvelope)
	if env.Page.BytesReturned != 0 {
		t.Fatalf("expected 0 bytes at EOF, got %d", env.Page.BytesReturned)
	}
}

func TestPageArtifactTranscriptInvalidRef(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := pageArtifactTranscript(deps, retainedReadArgs{Ref: "not-valid"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestSearchArtifactTranscriptInvalidRef(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := searchArtifactTranscript(deps, retainedReadArgs{Ref: "not-valid", OutputMatch: "x"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestOpenArtifactTranscriptErrInvalidRef(t *testing.T) {
	t.Parallel()
	deps := &Sources{OpenArtifact: func(ref string) (*os.File, error) {
		return nil, artifactstore.ErrInvalidRef
	}}
	ref := "artifact:" + strings.Repeat("a", 32)
	_, _, err := OpenArtifact(deps, ref)
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("expected invalid_request error, got %v", err)
	}
}

func TestOpenArtifactTranscriptErrExpired(t *testing.T) {
	t.Parallel()
	deps := &Sources{OpenArtifact: func(ref string) (*os.File, error) {
		return nil, artifactstore.ErrExpired
	}}
	ref := "artifact:" + strings.Repeat("a", 32)
	_, _, err := OpenArtifact(deps, ref)
	if err == nil || !strings.Contains(err.Error(), "artifact_expired") {
		t.Fatalf("expected artifact_expired error, got %v", err)
	}
}

func TestOpenArtifactTranscriptGenericError(t *testing.T) {
	t.Parallel()
	deps := &Sources{OpenArtifact: func(ref string) (*os.File, error) {
		return nil, errors.New("disk failure")
	}}
	ref := "artifact:" + strings.Repeat("a", 32)
	_, _, err := OpenArtifact(deps, ref)
	if err == nil || !strings.Contains(err.Error(), "artifact_unavailable") {
		t.Fatalf("expected artifact_unavailable error, got %v", err)
	}
}

func TestPageArtifactTranscriptEmptyArtifact(t *testing.T) {
	t.Parallel()
	deps, _ := writeOnlyArtifact(t, "")
	ref := "artifact:" + strings.Repeat("a", 32)
	// The reader reports a zero size and fails every read, so success shows an
	// empty artifact is answered without reading it.
	result, err := pageArtifactTranscript(deps, retainedReadArgs{Ref: ref})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	env := result.(retainedPageEnvelope)
	if env.Page.BytesReturned != 0 {
		t.Fatalf("expected 0 bytes for empty artifact, got %d", env.Page.BytesReturned)
	}
}

func TestArtifactSearchSourceReadWindowReadError(t *testing.T) {
	t.Parallel()
	deps, _ := writeOnlyArtifact(t, "data")
	reader, size, err := OpenArtifact(deps, "artifact:"+strings.Repeat("a", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	src := ArtifactSearchSource{Reader: reader, Total: size}
	_, err = src.ReadWindow(0, 10)
	if err == nil {
		t.Fatalf("expected read error")
	}
}

func TestOpenArtifactTranscriptSeekError(t *testing.T) {
	t.Parallel()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	deps := &Sources{OpenArtifact: func(string) (*os.File, error) { return reader, nil }}
	ref := "artifact:" + strings.Repeat("a", 32)
	_, _, err = OpenArtifact(deps, ref)
	if err == nil || !strings.Contains(err.Error(), "artifact_unavailable") {
		t.Fatalf("expected artifact_unavailable error, got %v", err)
	}
}

func TestArtifactSearchSourceReadWindowShortRead(t *testing.T) {
	t.Parallel()
	src := ArtifactSearchSource{
		Reader: strings.NewReader("hello"),
		Total:  10, // intentionally larger than actual data
	}
	_, err := src.ReadWindow(0, 10)
	if err == nil {
		t.Fatalf("expected error for short read with mismatched total")
	}
}

func artifactTranscriptFixture(t *testing.T, output string) (*Sources, string) {
	t.Helper()
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("new artifact store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ref, err := store.Put([]byte(output))
	if err != nil {
		t.Fatalf("put artifact: %v", err)
	}
	return &Sources{OpenArtifact: store.Open}, ref
}

func execRead(t *testing.T, deps *Sources, args map[string]any) map[string]any {
	t.Helper()
	value, err := execReadTranscript(context.Background(), deps, args)
	if err != nil {
		t.Fatalf("execReadTranscript(%v): %v", args, err)
	}
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal read result: %v", err)
	}
	return decodeReadEnvelope(t, b)
}

func requireExactKeys(t *testing.T, value map[string]any, want ...string) {
	t.Helper()
	got := make(map[string]bool, len(value))
	for key := range value {
		got[key] = true
	}
	wantSet := make(map[string]bool, len(want))
	for _, key := range want {
		wantSet[key] = true
	}
	if !reflect.DeepEqual(got, wantSet) {
		t.Fatalf("keys = %v, want exactly %v", got, wantSet)
	}
}

func requirePage(t *testing.T, envelope map[string]any, offset int64, data string) {
	t.Helper()
	if envelope["representation"] != "raw_bytes" || envelope["content_type"] != "text/plain" {
		t.Fatalf("page representation = %#v", envelope)
	}
	page, ok := envelope["page"].(map[string]any)
	if !ok {
		t.Fatalf("page = %T, want object", envelope["page"])
	}
	requireExactKeys(t, page, "offset_bytes", "bytes_returned", "total_bytes", "encoding", "data")
	if page["offset_bytes"] != float64(offset) || page["bytes_returned"] != float64(len(data)) || page["data"] != data || page["encoding"] != "utf8" {
		t.Fatalf("page = %#v, want offset=%d data=%q", page, offset, data)
	}
}

func requireMatch(t *testing.T, envelope map[string]any, offset int64, before []string, line string, after []string) {
	t.Helper()
	matches, ok := envelope["matches"].([]any)
	if !ok || len(matches) != 1 {
		t.Fatalf("matches = %#v, want one", envelope["matches"])
	}
	match := matches[0].(map[string]any)
	requireExactKeys(t, match, "line_start_byte", "before", "line", "after")
	if match["line_start_byte"] != float64(offset) || match["line"] != line || fmt.Sprint(match["before"]) != fmt.Sprint(stringsToAny(before)) || fmt.Sprint(match["after"]) != fmt.Sprint(stringsToAny(after)) {
		t.Fatalf("match = %#v, want offset=%d before=%v line=%q after=%v", match, offset, before, line, after)
	}
}

func stringsToAny(values []string) []any {
	out := make([]any, len(values))
	for i := range values {
		out[i] = values[i]
	}
	return out
}

func TestReadTranscriptArtifactPageAndSearch(t *testing.T) {
	deps, ref := artifactTranscriptFixture(t, "zero\nneedle\nend\n")
	page := execRead(t, deps, map[string]any{"transcript_ref": ref})
	requireExactKeys(t, page, "transcript_ref", "representation", "content_type", "page", "retained_start_bytes")
	requirePage(t, page, 0, "zero\nneedle\nend\n")
	if page["transcript_ref"] != ref || page["retained_start_bytes"] != float64(0) {
		t.Fatalf("artifact page = %#v", page)
	}
	if _, ok := page["job_status"]; ok {
		t.Fatalf("artifact page carries job_status: %#v", page)
	}

	search := execRead(t, deps, map[string]any{
		"transcript_ref": ref, "output_match": "needle", "context_lines": float64(1),
	})
	requireExactKeys(t, search,
		"transcript_ref", "output_match", "context_lines", "offset_bytes",
		"retained_start_bytes", "total_bytes", "search_complete",
		"skipped_partial_prefix", "matches",
	)
	if search["transcript_ref"] != ref || search["output_match"] != "needle" || search["context_lines"] != float64(1) || search["search_complete"] != true || search["total_bytes"] != float64(len("zero\nneedle\nend\n")) {
		t.Fatalf("artifact search = %#v", search)
	}
	requireMatch(t, search, 5, []string{"zero"}, "needle", []string{"end"})
	if _, ok := search["job_status"]; ok {
		t.Fatalf("artifact search carries job_status: %#v", search)
	}
}

func TestReadTranscriptArtifactPageContinuationAndFixedEncoding(t *testing.T) {
	output := strings.Repeat("a", retainedoutput.PageBytes) + "tail"
	deps, ref := artifactTranscriptFixture(t, output)
	first := execRead(t, deps, map[string]any{"transcript_ref": ref})
	requireExactKeys(t, first, "transcript_ref", "representation", "content_type", "page", "retained_start_bytes", "continuation")
	requirePage(t, first, 0, output[:retainedoutput.PageBytes])
	continuation := first["continuation"].(map[string]any)
	requireExactKeys(t, continuation, "offset_bytes")
	if continuation["offset_bytes"] != float64(retainedoutput.PageBytes) {
		t.Fatalf("continuation = %#v", continuation)
	}
	second := execRead(t, deps, map[string]any{"transcript_ref": ref, "offset_bytes": continuation["offset_bytes"]})
	requirePage(t, second, retainedoutput.PageBytes, "tail")
}

func TestReadTranscriptRetainedValidation(t *testing.T) {
	deps, ref := artifactTranscriptFixture(t, "line\n")
	unknownRef := "artifact:" + strings.Repeat("0", 32)
	tests := []struct {
		name string
		args map[string]any
		want string
	}{
		{name: "context without match", args: map[string]any{"transcript_ref": ref, "context_lines": float64(1)}, want: "invalid_request: context_lines"},
		{name: "negative context", args: map[string]any{"transcript_ref": ref, "output_match": "line", "context_lines": float64(-1)}, want: "invalid_request: context_lines"},
		{name: "too much context", args: map[string]any{"transcript_ref": ref, "output_match": "line", "context_lines": float64(11)}, want: "invalid_request: context_lines"},
		{name: "invalid re2", args: map[string]any{"transcript_ref": ref, "output_match": "["}, want: "invalid_request: output_match"},
		{name: "session search", args: map[string]any{"transcript_ref": "current", "output_match": "line"}, want: "invalid_request: output_match"},
		{name: "artifact format", args: map[string]any{"transcript_ref": ref, "format": "markdown"}, want: "invalid_request: format"},
		{name: "artifact range", args: map[string]any{"transcript_ref": ref, "range": "1-2"}, want: "invalid_request: range"},
		{name: "artifact expansion", args: map[string]any{"transcript_ref": ref, "expand_turn": float64(1)}, want: "invalid_request: expand_turn"},
		{name: "artifact beyond eof", args: map[string]any{"transcript_ref": ref, "offset_bytes": float64(6)}, want: "[0,5]"},
		{name: "malformed artifact", args: map[string]any{"transcript_ref": "artifact:not-valid"}, want: "artifact:<id>"},
		{name: "expired artifact", args: map[string]any{"transcript_ref": unknownRef}, want: "artifact_expired:"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := execReadTranscript(context.Background(), deps, tc.args)
			if err == nil || (tc.args["transcript_ref"] != unknownRef && !strings.HasPrefix(err.Error(), "invalid_request:")) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestReadTranscriptArtifactExpiredWhenNoStoreIsAvailable(t *testing.T) {
	t.Parallel()
	ref := "artifact:" + strings.Repeat("a", 32)
	_, err := execReadTranscript(context.Background(), nil, map[string]any{"transcript_ref": ref})
	if err == nil || !strings.Contains(err.Error(), "artifact_expired:") {
		t.Fatalf("nil dependency error = %v, want artifact_expired", err)
	}
}

func writeOnlyArtifact(t *testing.T, data string) (*Sources, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private-output")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	// A write-only descriptor supports sizing but fails every ReadAt.
	return &Sources{OpenArtifact: func(string) (*os.File, error) {
		return os.OpenFile(path, os.O_WRONLY, 0)
	}}, path
}

func TestReadTranscriptArtifactPostOpenReadErrorsArePathFree(t *testing.T) {
	t.Parallel()
	ref := "artifact:" + strings.Repeat("a", 32)
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "page", args: map[string]any{"transcript_ref": ref}},
		{name: "search", args: map[string]any{"transcript_ref": ref, "output_match": "needle"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps, path := writeOnlyArtifact(t, "retained bytes\n")
			_, err := execReadTranscript(context.Background(), deps, tc.args)
			if err == nil || !strings.HasPrefix(err.Error(), "artifact_unavailable:") || errors.As(err, new(*os.PathError)) {
				t.Fatalf("error = %v, want stable artifact_unavailable read error", err)
			}
			for _, forbidden := range []string{path, filepath.Base(path), syscall.EBADF.Error()} {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("error leaked %q: %v", forbidden, err)
				}
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			_, openErr := execReadTranscript(t.Context(), deps, tc.args)
			if openErr == nil || openErr.Error() == err.Error() {
				t.Fatalf("open and read failures must be distinguishable: open=%v read=%v", openErr, err)
			}
		})
	}
}

func TestReadTranscriptRejectsOutputMatchOverEnvelopeBound(t *testing.T) {
	deps, ref := artifactTranscriptFixture(t, "line\n")
	_, err := execReadTranscript(context.Background(), deps, map[string]any{
		"transcript_ref": ref,
		"output_match":   strings.Repeat("a", 65_537),
	})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") || !strings.Contains(err.Error(), "65536") {
		t.Fatalf("error = %v, want exact output_match bound", err)
	}
}

func TestRetainedPageResult(t *testing.T) {
	t.Parallel()
	page := retainedoutput.Page{
		OffsetBytes:   10,
		BytesReturned: 5,
		TotalBytes:    100,
		Encoding:      "utf8",
		Data:          "hello",
		Continuation:  &retainedoutput.Continuation{OffsetBytes: 15},
	}
	env := retainedPageResult("job:abc", 5, "completed", page)
	if env.TranscriptRef != "job:abc" {
		t.Fatalf("ref = %q", env.TranscriptRef)
	}
	if env.Representation != "raw_bytes" {
		t.Fatalf("representation = %q", env.Representation)
	}
	if env.ContentType != "text/plain" {
		t.Fatalf("content_type = %q", env.ContentType)
	}
	if env.Page.Data != "hello" {
		t.Fatalf("data = %q", env.Page.Data)
	}
	if env.RetainedStartByte != 5 {
		t.Fatalf("retainedStart = %d", env.RetainedStartByte)
	}
	if env.JobStatus != "completed" {
		t.Fatalf("jobStatus = %q", env.JobStatus)
	}
	if env.Continuation == nil || env.Continuation.OffsetBytes != 15 {
		t.Fatalf("continuation = %v", env.Continuation)
	}
}

func TestRetainedPageResultNoContinuation(t *testing.T) {
	t.Parallel()
	page := retainedoutput.Page{
		OffsetBytes:   0,
		BytesReturned: 5,
		TotalBytes:    5,
		Encoding:      "utf8",
		Data:          "hello",
	}
	env := retainedPageResult("job:xyz", 0, "", page)
	if env.Continuation != nil {
		t.Fatalf("expected nil continuation")
	}
}

func TestRetainedSearchResultFor(t *testing.T) {
	t.Parallel()
	t.Run("nil before/after get initialized", func(t *testing.T) {
		result := retainedoutput.SearchEnvelope{
			Matches: []retainedoutput.Match{
				{Line: "match1", Before: nil, After: nil},
			},
		}
		args := retainedReadArgs{Ref: "job:abc", OutputMatch: "match", ContextLines: 2}
		out := retainedSearchResultFor(args, "running", result)
		if out.TranscriptRef != "job:abc" {
			t.Fatalf("ref = %q", out.TranscriptRef)
		}
		if out.JobStatus != "running" {
			t.Fatalf("status = %q", out.JobStatus)
		}
		if len(out.Matches) != 1 {
			t.Fatalf("expected 1 match")
		}
		if out.Matches[0].Before == nil {
			t.Fatalf("expected Before to be initialized to empty slice")
		}
		if out.Matches[0].After == nil {
			t.Fatalf("expected After to be initialized to empty slice")
		}
	})
	t.Run("with before/after preserved", func(t *testing.T) {
		result := retainedoutput.SearchEnvelope{
			Matches: []retainedoutput.Match{
				{Line: "match1", Before: []string{"ctx1"}, After: []string{"ctx2"}},
			},
		}
		args := retainedReadArgs{Ref: "job:abc", OutputMatch: "match"}
		out := retainedSearchResultFor(args, "", result)
		if len(out.Matches[0].Before) != 1 || out.Matches[0].Before[0] != "ctx1" {
			t.Fatalf("Before not preserved: %v", out.Matches[0].Before)
		}
		if len(out.Matches[0].After) != 1 || out.Matches[0].After[0] != "ctx2" {
			t.Fatalf("After not preserved: %v", out.Matches[0].After)
		}
	})
}

func TestBoundedRetainedSearchResult(t *testing.T) {
	t.Parallel()
	t.Run("within limit", func(t *testing.T) {
		result := retainedoutput.SearchEnvelope{
			Matches: []retainedoutput.Match{
				{Line: "small match", Before: []string{}, After: []string{}},
			},
		}
		args := retainedReadArgs{Ref: "job:abc", OutputMatch: "small"}
		out, err := boundedRetainedSearchResult(args, "completed", result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.TranscriptRef != "job:abc" {
			t.Fatalf("ref = %q", out.TranscriptRef)
		}
	})
	t.Run("over limit", func(t *testing.T) {
		huge := strings.Repeat("x", MaxChars+1)
		result := retainedoutput.SearchEnvelope{
			Matches: []retainedoutput.Match{
				{Line: huge, Before: []string{}, After: []string{}},
			},
		}
		args := retainedReadArgs{Ref: "job:abc", OutputMatch: huge}
		_, err := boundedRetainedSearchResult(args, "", result)
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: output_match") {
			t.Fatalf("expected too-large error, got %v", err)
		}
	})
}

func TestRetainedReadOperationValues(t *testing.T) {
	t.Parallel()
	if retainedReadDefault != 0 {
		t.Fatalf("retainedReadDefault = %d, want 0", retainedReadDefault)
	}
	if retainedReadPage == retainedReadDefault {
		t.Fatalf("retainedReadPage should differ from default")
	}
	if retainedReadSearch == retainedReadDefault || retainedReadSearch == retainedReadPage {
		t.Fatalf("retainedReadSearch should differ from default and page")
	}
}

func TestRetainedReadArgs(t *testing.T) {
	t.Parallel()
	args := retainedReadArgs{
		Ref:          "job:abc",
		OffsetSet:    true,
		OffsetBytes:  100,
		OutputMatch:  "ERROR",
		ContextLines: 3,
	}
	if args.Ref != "job:abc" {
		t.Fatalf("ref = %q", args.Ref)
	}
}

func TestRetainedPageBodyJSON(t *testing.T) {
	t.Parallel()
	body := retainedPageBody{
		OffsetBytes:   10,
		BytesReturned: 50,
		TotalBytes:    100,
		Encoding:      "utf8",
		Data:          "page data",
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), "offset_bytes") {
		t.Fatalf("expected offset_bytes in json")
	}
}

func TestRetainedPageEnvelopeJSON(t *testing.T) {
	t.Parallel()
	env := retainedPageEnvelope{
		TranscriptRef:     "job:abc",
		Representation:    "raw_bytes",
		ContentType:       "text/plain",
		Page:              retainedPageBody{Data: "x"},
		RetainedStartByte: 5,
		JobStatus:         "completed",
		Continuation:      &retainedoutput.Continuation{OffsetBytes: 10},
	}
	data, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	for _, want := range []string{"transcript_ref", "representation", "content_type", "page", "retained_start_bytes", "job_status", "continuation"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in json: %s", want, s)
		}
	}
}

func TestRetainedSearchResultJSON(t *testing.T) {
	t.Parallel()
	result := retainedSearchResult{
		TranscriptRef:      "job:abc",
		OutputMatch:        "ERR",
		ContextLines:       2,
		OffsetBytes:        10,
		RetainedStartBytes: 0,
		TotalBytes:         100,
		JobStatus:          "running",
		SearchComplete:     true,
		Matches:            []retainedoutput.Match{{Line: "ERR here", Before: []string{}, After: []string{}}},
		Continuation:       &retainedoutput.Continuation{OffsetBytes: 50},
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	for _, want := range []string{"transcript_ref", "output_match", "context_lines", "offset_bytes", "retained_start_bytes", "total_bytes", "job_status", "search_complete", "matches", "continuation"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in json: %s", want, s)
		}
	}
}
