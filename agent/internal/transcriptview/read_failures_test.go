package transcriptview

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

// failAfterPrefixReader yields prefix, then fails every read with err.
type failAfterPrefixReader struct {
	prefix []byte
	err    error
}

func (r *failAfterPrefixReader) Read(p []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	return 0, r.err
}

// Every transcript reader reports an I/O failure of the underlying file,
// whether it hits before the header is complete or after it. A reader that
// returned the partial data as if the file were whole would hand a caller a
// truncated history with no error.
func TestTranscriptReadersReportAnIOFailureOfTheFile(t *testing.T) {
	want := errors.New("injected transcript read failure")
	oldOpen := OpenTranscriptFile
	t.Cleanup(func() { OpenTranscriptFile = oldOpen })

	const header = `{"kind":"header","format_version":2}` + "\n"
	const childHeader = `{"kind":"header","format_version":2,"session_id":"child"}` + "\n"
	lenient := func(path string) error {
		_, _, _, err := ReadTranscript(context.Background(), path, "")
		return err
	}
	full := func(path string) error {
		_, err := ReadTranscriptFull(context.Background(), path, "")
		return err
	}
	strict := func(path string) error {
		_, err := ReadStrictChildTranscript(path, "", "child", 64)
		return err
	}
	for _, tc := range []struct {
		name string
		body string
		read func(string) error
	}{
		{name: "lenient before the header", read: lenient},
		{name: "lenient after the header", body: header, read: lenient},
		{name: "full before the header", read: full},
		{name: "full after the header", body: header, read: full},
		{name: "strict before the header", read: strict},
		{name: "strict after the header", body: childHeader, read: strict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			OpenTranscriptFile = func(string, string) (io.ReadCloser, error) {
				return io.NopCloser(&failAfterPrefixReader{prefix: []byte(tc.body), err: want}), nil
			}
			if err := tc.read("ignored"); !errors.Is(err, want) {
				t.Fatalf("error = %v, want the injected failure", err)
			}
		})
	}
}

// The raw read counts entries first and reads the lines second. A failure of
// the second pass is returned to the caller and not replaced by an empty page.
func TestReadRawReturnsTheSecondPassReadFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "raw.jsonl")
	body := `{"kind":"header","format_version":2,"session_id":"child"}` + "\n" +
		`{"kind":"entry","turn":{"kind":"USER_INPUT"}}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	want := errors.New("injected second-pass failure")
	old := readRawLinesForRange
	t.Cleanup(func() { readRawLinesForRange = old })
	readRawLinesForRange = func(context.Context, string, string, int, int) (string, int, int, bool, error) {
		return "", 0, 0, false, want
	}
	if _, err := readRaw(context.Background(), path, "", "local:child", ""); !errors.Is(err, want) {
		t.Fatalf("readRaw error = %v, want the injected failure", err)
	}
}

// A jsonl read cancelled after its first scan stops in the second pass that
// projects the requested range.
func TestReadTranscriptRawSecondPassHonorsCancellation(t *testing.T) {
	dir := newBucket(t)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID}, schema.NewTurn(schema.TurnUserInput, llm.User("semantic turn")))
	path := transcriptPath(dir, sessionID)

	ctx, cancel := context.WithCancel(t.Context())
	original := readRawLinesForRange
	readRawLinesForRange = func(ctx context.Context, path, root string, start, end int) (string, int, int, bool, error) {
		cancel()
		return original(ctx, path, root, start, end)
	}
	t.Cleanup(func() { readRawLinesForRange = original })

	if _, err := readRaw(ctx, path, dir, "local:"+sessionID, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("readRaw error = %v, want context.Canceled", err)
	}
}
