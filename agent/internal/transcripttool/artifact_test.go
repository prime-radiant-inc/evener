package transcripttool

import (
	"bytes"
	"context"
	"errors"
	"os"
	"regexp/syntax"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/jobstore"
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
