package apptranscript

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/transcript"
)

func scanCount(t *testing.T, path string, maxLineBytes int) (int, error) {
	t.Helper()
	n := 0
	_, err := scanSemanticTranscript(path, maxLineBytes, func(json.RawMessage) error {
		n++
		return nil
	})
	return n, err
}

func appendToFile(t *testing.T, path string, tail []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(tail); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestScanSemanticTranscriptSkipsAnUnterminatedTail(t *testing.T) {
	path := writeEntries(t, userEntry(1, "a"), assistantTextEntry(2, "b"))
	appendToFile(t, path, []byte(`{"kind":"entry","seq":3`))
	n, err := scanCount(t, path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("visited %d entries, want the 2 complete ones", n)
	}
}

func TestScanSemanticTranscriptRefusesAnOverLimitLine(t *testing.T) {
	path := writeEntries(t, userEntry(1, "a"))
	appendToFile(t, path, marshalEntryLine(t, userEntry(2, string(make([]byte, 4096)))))
	_, err := scanCount(t, path, 1024)
	if !errors.Is(err, transcript.ErrLineTooLong) {
		t.Fatalf("err = %v, want ErrLineTooLong", err)
	}
}

func TestScanSemanticTranscriptRefusesACorruptCompleteLine(t *testing.T) {
	path := writeEntries(t, userEntry(1, "a"))
	appendToFile(t, path, []byte("{not json\n"))
	if _, err := scanCount(t, path, 0); err == nil {
		t.Fatal("corrupt complete line accepted")
	}
}

func TestScanSemanticTranscriptRefusesAMissingHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.transcript.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := scanCount(t, path, 0)
	if !errors.Is(err, transcript.ErrUnsupportedFormat) {
		t.Fatalf("err = %v, want ErrUnsupportedFormat", err)
	}
}

func TestScanSemanticTranscriptLimits(t *testing.T) {
	for _, tc := range []struct {
		name        string
		prepare     func(t *testing.T) (path string, maxLineBytes int)
		wantVisited int
		wantErr     error
		wantAnyErr  bool
	}{
		{
			name: "skips_unterminated_tail",
			prepare: func(t *testing.T) (string, int) {
				t.Helper()
				path := writeEntries(t, userEntry(1, "a"), assistantTextEntry(2, "b"))
				appendToFile(t, path, []byte(`{"kind":"entry","seq":3`))
				return path, 0
			},
			wantVisited: 2,
		},
		{
			name: "refuses_over_limit_line",
			prepare: func(t *testing.T) (string, int) {
				t.Helper()
				path := writeEntries(t, userEntry(1, "a"))
				appendToFile(t, path, marshalEntryLine(t, userEntry(2, string(make([]byte, 4096)))))
				return path, 1024
			},
			wantVisited: -1,
			wantErr:     transcript.ErrLineTooLong,
		},
		{
			name: "refuses_corrupt_complete_line",
			prepare: func(t *testing.T) (string, int) {
				t.Helper()
				path := writeEntries(t, userEntry(1, "a"))
				appendToFile(t, path, []byte("{not json\n"))
				return path, 0
			},
			wantVisited: -1,
			wantAnyErr:  true,
		},
		{
			name: "refuses_missing_header",
			prepare: func(t *testing.T) (string, int) {
				t.Helper()
				path := filepath.Join(t.TempDir(), "empty.transcript.jsonl")
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				return path, 0
			},
			wantVisited: -1,
			wantErr:     transcript.ErrUnsupportedFormat,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, maxLineBytes := tc.prepare(t)
			n, err := scanCount(t, path, maxLineBytes)
			if tc.wantAnyErr {
				if err == nil {
					t.Fatal("corrupt complete line accepted")
				}
				return
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantVisited >= 0 && n != tc.wantVisited {
				t.Fatalf("visited %d entries, want the %d complete ones", n, tc.wantVisited)
			}
		})
	}
}
