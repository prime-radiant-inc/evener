package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/identifier"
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
	oldOpen := openTranscriptFile
	t.Cleanup(func() { openTranscriptFile = oldOpen })

	const header = `{"kind":"header","format_version":2}` + "\n"
	const childHeader = `{"kind":"header","format_version":2,"session_id":"child"}` + "\n"
	lenient := func(path string) error {
		_, _, _, err := readTranscript(context.Background(), path, "")
		return err
	}
	full := func(path string) error {
		_, err := readTranscriptFull(context.Background(), path, "")
		return err
	}
	strict := func(path string) error {
		_, err := readStrictChildTranscript(path, "", "child", 64)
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
			openTranscriptFile = func(string, string) (io.ReadCloser, error) {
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

// Job transcript reads refuse each unreadable request, and each refusal is
// the only thing that stops the read: the same request succeeds once the one
// bad input is corrected.
func TestReadJobTranscriptRefusesAnUnservableRequest(t *testing.T) {
	stateDir := t.TempDir()
	ownerSessionID := identifier.MustNewSessionID()
	jm, err := newJobManagerNoSync(stateDir, ownerSessionID, nil)
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	t.Cleanup(func() { _ = jm.close() })
	deps := &toolDeps{stateDir: stateDir, sessionID: ownerSessionID}

	jobID := identifier.MustNewJobID(ownerSessionID)
	outputPath := filepath.Join(jm.dir, "jobs", jobID+".log")
	output, err := jobstore.OpenOutputNoSync(outputPath, maxJobOutputRetentionBytes)
	if err != nil {
		t.Fatalf("open output: %v", err)
	}
	if _, err := output.Append([]byte("job output\n")); err != nil {
		t.Fatalf("append output: %v", err)
	}
	if err := output.Close(); err != nil {
		t.Fatalf("close output: %v", err)
	}
	now := time.Unix(1, 0).UTC()
	if err := jm.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: now, JobID: jobID,
		Type: jobstore.JobShell, OwnerSessionID: ownerSessionID, VisibleToSession: ownerSessionID,
		StartedAt: &now, OutputPath: outputPath,
	}); err != nil {
		t.Fatalf("seed job: %v", err)
	}
	if _, err := readJobTranscript(deps, "job:"+jobID, "", ""); err != nil {
		t.Fatalf("a servable request failed: %v", err)
	}

	t.Run("no job manager", func(t *testing.T) {
		if _, err := readJobTranscript(nil, "job:"+jobID, "", ""); err == nil {
			t.Fatal("a read without dependencies succeeded")
		}
	})
	t.Run("a format other than markdown", func(t *testing.T) {
		if _, err := readJobTranscript(deps, "job:"+jobID, "", formatJSONL); err == nil {
			t.Fatal("a jsonl read of a job transcript succeeded")
		}
	})
	t.Run("a reference naming no job", func(t *testing.T) {
		_, err := readJobTranscript(deps, "job: ", "", formatMarkdown)
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
			t.Fatalf("error = %v, want an invalid_request error", err)
		}
	})
	t.Run("an identifier that encodes no owner", func(t *testing.T) {
		// A malformed identifier is refused before any lookup, so it is
		// not reported as a well-formed job that is merely absent.
		_, err := readJobTranscript(deps, "job:missing", "", "")
		if err == nil || errors.Is(err, errJobNotFoundSentinel) {
			t.Fatalf("error = %v, want a refusal that is not a missing job", err)
		}
	})
	t.Run("a job that left no output file", func(t *testing.T) {
		bare := identifier.MustNewJobID(ownerSessionID)
		if err := jm.appendEvent(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: now, JobID: bare,
			Type: jobstore.JobShell, OwnerSessionID: ownerSessionID, VisibleToSession: ownerSessionID,
			StartedAt: &now,
		}); err != nil {
			t.Fatalf("seed job: %v", err)
		}
		_, err := readJobTranscript(deps, "job:"+bare, "", formatMarkdown)
		if err == nil || !strings.HasPrefix(err.Error(), "output_unavailable:") {
			t.Fatalf("error = %v, want an output_unavailable error", err)
		}
	})
}
