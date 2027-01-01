package codemode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/codemodewire"
)

func TestArtifactLineReadsAndCounts(t *testing.T) {
	t.Parallel()

	t.Run("counts newlines and lines across empty and partial trailing lines", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name         string
			input        string
			wantNewlines int
			wantLines    int
		}{
			{name: "empty", input: "", wantNewlines: 0, wantLines: 0},
			{name: "partial line", input: "alpha", wantNewlines: 0, wantLines: 1},
			{name: "terminated line", input: "alpha\n", wantNewlines: 1, wantLines: 1},
			{name: "partial trailing line", input: "alpha\nbeta", wantNewlines: 1, wantLines: 2},
			{name: "utf8 lines", input: "α\nβ", wantNewlines: 1, wantLines: 2},
			{name: "blank lines", input: "\n\n", wantNewlines: 2, wantLines: 2},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if got, err := CountNewlinesBefore(context.Background(), strings.NewReader(tc.input)); err != nil || got != tc.wantNewlines {
					t.Fatalf("CountNewlinesBefore(%q) = (%d, %v), want (%d, nil)", tc.input, got, err, tc.wantNewlines)
				}
				if got, err := CountReaderLines(context.Background(), strings.NewReader(tc.input)); err != nil || got != tc.wantLines {
					t.Fatalf("CountReaderLines(%q) = (%d, %v), want (%d, nil)", tc.input, got, err, tc.wantLines)
				}
			})
		}
	})

	t.Run("returns reader errors unchanged", func(t *testing.T) {
		t.Parallel()
		errBoom := errors.New("reader failed")
		reader := failingReader{err: errBoom}
		if _, err := CountNewlinesBefore(context.Background(), reader); !errors.Is(err, errBoom) {
			t.Fatalf("CountNewlinesBefore err = %v, want %v", err, errBoom)
		}
		if _, err := CountReaderLines(context.Background(), reader); !errors.Is(err, errBoom) {
			t.Fatalf("CountReaderLines err = %v, want %v", err, errBoom)
		}
		if _, _, _, _, err := ReadArtifactLineWindow(context.Background(), reader, 1, 1); !errors.Is(err, errBoom) {
			t.Fatalf("ReadArtifactLineWindow err = %v, want %v", err, errBoom)
		}
	})

	t.Run("readArtifactLineWindow preserves offsets, partial trailing lines, and UTF-8 clipping", func(t *testing.T) {
		t.Parallel()

		t.Run("empty input returns eof", func(t *testing.T) {
			t.Parallel()
			lines, total, clipped, eof, err := ReadArtifactLineWindow(context.Background(), strings.NewReader(""), 1, 5)
			if err != nil {
				t.Fatalf("ReadArtifactLineWindow(empty): %v", err)
			}
			if len(lines) != 0 || total != 0 || len(clipped) != 0 || !eof {
				t.Fatalf("ReadArtifactLineWindow(empty) = (%v, %d, %v, %v), want empty, 0, no clipped lines, eof", lines, total, clipped, eof)
			}
		})

		t.Run("offset window with partial trailing line", func(t *testing.T) {
			t.Parallel()
			input := "α\nβ\nγ"
			lines, total, clipped, eof, err := ReadArtifactLineWindow(context.Background(), strings.NewReader(input), 2, 1)
			if err != nil {
				t.Fatalf("ReadArtifactLineWindow(offset): %v", err)
			}
			if len(lines) != 1 || lines[0] != "β" || total != 3 || len(clipped) != 0 || eof {
				t.Fatalf("ReadArtifactLineWindow(offset) = (%v, %d, %v, %v), want [β], 3, no clipped lines, not eof", lines, total, clipped, eof)
			}

			lines, total, clipped, eof, err = ReadArtifactLineWindow(context.Background(), strings.NewReader(input), 2, 2)
			if err != nil {
				t.Fatalf("ReadArtifactLineWindow(tail): %v", err)
			}
			if len(lines) != 2 || lines[0] != "β" || lines[1] != "γ" || total != 3 || len(clipped) != 0 || !eof {
				t.Fatalf("ReadArtifactLineWindow(tail) = (%v, %d, %v, %v), want [β γ], 3, no clipped lines, eof", lines, total, clipped, eof)
			}
		})

		t.Run("clips a long UTF-8 line and reports its line index", func(t *testing.T) {
			t.Parallel()
			input := strings.Repeat("🚀", 200*1024) + "\nshort\n"
			lines, total, clipped, eof, err := ReadArtifactLineWindow(context.Background(), strings.NewReader(input), 1, 2)
			if err != nil {
				t.Fatalf("ReadArtifactLineWindow(clipped): %v", err)
			}
			if len(lines) != 2 || lines[1] != "short" || total != 2 || !eof {
				t.Fatalf("ReadArtifactLineWindow(clipped) = (%d lines, total=%d, eof=%v), want 2 lines, total 2, eof", len(lines), total, eof)
			}
			if len(clipped) != 1 || clipped[0] != 1 {
				t.Fatalf("clippedLines = %v, want [1]", clipped)
			}
			if len(lines[0]) > maxArtifactLineBytes || !utf8.ValidString(lines[0]) {
				t.Fatalf("clipped line length = %d validUTF8=%v, want <= %d valid UTF-8", len(lines[0]), utf8.ValidString(lines[0]), maxArtifactLineBytes)
			}
		})
	})

	t.Run("countReaderLines mid-scan cancellation aborts promptly without scanning to EOF", func(t *testing.T) {
		t.Parallel()
		cCtx, cCancel := context.WithCancel(context.Background())
		cCR := newCancelingChunkReader(cCancel)
		if _, err := CountReaderLines(cCtx, cCR); !errors.Is(err, context.Canceled) {
			t.Fatalf("countReaderLines mid-scan cancel err = %v (reads=%d), want context.Canceled", err, cCR.reads)
		}
	})

	t.Run("countNewlinesBefore mid-scan cancellation aborts promptly without scanning to EOF", func(t *testing.T) {
		t.Parallel()
		nCtx, nCancel := context.WithCancel(context.Background())
		nCR := newCancelingChunkReader(nCancel)
		if _, err := CountNewlinesBefore(nCtx, nCR); !errors.Is(err, context.Canceled) {
			t.Fatalf("countNewlinesBefore mid-scan cancel err = %v (reads=%d), want context.Canceled", err, nCR.reads)
		}
	})

	t.Run("readArtifactLineWindow mid-scan cancellation aborts promptly without scanning to EOF", func(t *testing.T) {
		t.Parallel()
		lCtx, lCancel := context.WithCancel(context.Background())
		lCR := newCancelingChunkReader(lCancel)
		if _, _, _, _, err := ReadArtifactLineWindow(lCtx, lCR, 1, 100000); !errors.Is(err, context.Canceled) {
			t.Fatalf("readArtifactLineWindow mid-scan cancel err = %v (reads=%d), want context.Canceled", err, lCR.reads)
		}
	})

	t.Run("readArtifactLineWindow bounds encoded JSON under MaxFrameBytes", func(t *testing.T) {
		t.Parallel()
		var buf strings.Builder
		quotedLine := strings.Repeat(`"`, 300*1024)
		for range 12 {
			buf.WriteString(quotedLine)
			buf.WriteByte('\n')
		}
		lines, total, _, eof, err := ReadArtifactLineWindow(context.Background(), strings.NewReader(buf.String()), 1, 12)
		if err != nil {
			t.Fatalf("readArtifactLineWindow: %v", err)
		}
		if total != 12 {
			t.Fatalf("totalLines = %d, want 12", total)
		}
		if eof {
			t.Fatalf("expected eof=false when lines are bounded by encoded size (got %d/%d lines)", len(lines), total)
		}
		if len(lines) == 0 {
			t.Fatal("expected at least one line to fit")
		}
		raw, err := json.Marshal(map[string]any{
			"lines":      lines,
			"startLine":  1,
			"totalLines": total,
			"eof":        eof,
		})
		if err != nil {
			t.Fatalf("marshal lines result: %v", err)
		}
		if len(raw) >= codemodewire.MaxFrameBytes {
			t.Fatalf("encoded lines result = %d bytes, want < %d", len(raw), codemodewire.MaxFrameBytes)
		}
	})
}

type cancelingChunkReader struct {
	reads  int
	cancel context.CancelFunc
	chunk  []byte
}

func (cr *cancelingChunkReader) Read(p []byte) (int, error) {
	cr.reads++
	if cr.reads == 3 {
		cr.cancel()
	}
	if cr.reads > 20 {
		return 0, errors.New("scan did not abort promptly on context cancellation")
	}
	return copy(p, cr.chunk), nil
}

func newCancelingChunkReader(cancel context.CancelFunc) *cancelingChunkReader {
	return &cancelingChunkReader{
		cancel: cancel,
		chunk:  bytes.Repeat([]byte("absent line payload\n"), 2048),
	}
}

type failingReader struct {
	err error
}

func (r failingReader) Read([]byte) (int, error) {
	return 0, r.err
}
