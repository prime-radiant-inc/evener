package codemode

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"

	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/runetrim"
)

const (
	maxArtifactLineBytes         = 512 << 10
	maxArtifactLinesEncodedBytes = 2 << 20
)

// CountNewlinesBefore counts '\n' bytes read from r through EOF, checking ctx
// before each read. A nil ctx is context.Background.
func CountNewlinesBefore(ctx context.Context, r io.Reader) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	br := bufio.NewReaderSize(r, 32<<10)
	count := 0
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 && chunk[len(chunk)-1] == '\n' {
			count++
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return count, nil
		}
		if err != nil {
			return 0, err
		}
	}
}

// CountReaderLines counts newline-delimited lines read from r through EOF,
// counting a non-empty unterminated trailing fragment as one line and an empty
// reader as zero. It checks ctx before each read; a nil ctx is
// context.Background.
func CountReaderLines(ctx context.Context, r io.Reader) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	br := bufio.NewReaderSize(r, 32<<10)
	lines := 0
	var lastByte byte
	sawAny := false
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			sawAny = true
			lastByte = chunk[len(chunk)-1]
			if lastByte == '\n' {
				lines++
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if sawAny && lastByte != '\n' {
				lines++
			}
			return lines, nil
		}
		if err != nil {
			return 0, err
		}
	}
}

// ReadArtifactLineWindow returns up to count lines starting at 1-based
// startLine, trimmed of trailing '\n' and '\r' and bounded to
// maxArtifactLineBytes and the serialized JSON line budget. totalLines counts
// every line in r, clippedLines lists 1-based indices of returned lines whose
// text was clipped, and eof reports whether the window reached the final line
// or r has no lines. It checks ctx before each read; a nil ctx is
// context.Background.
func ReadArtifactLineWindow(ctx context.Context, r io.Reader, startLine, count int) (lines []string, totalLines int, clippedLines []int, eof bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	br := bufio.NewReaderSize(r, 32<<10)
	lines = make([]string, 0, min(count, 64))
	endLine := startLine + count - 1
	usedBytes := len(`{"lines":[],"startLine":0,"totalLines":0,"eof":false,"truncated":true,"clippedLines":[],"hint":""}`) + 256
	budgetFull := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, nil, false, err
		}
		// Once past the requested window or out of frame budget, count the
		// remaining lines with zero per-line string allocations.
		if totalLines >= endLine || budgetFull {
			rem, countErr := CountReaderLines(ctx, br)
			if countErr != nil {
				return nil, 0, nil, false, countErr
			}
			totalLines += rem
			break
		}
		// Skip lines before startLine with ReadSlice to avoid allocating strings.
		if totalLines+1 < startLine {
			sawAny := false
			for {
				if err := ctx.Err(); err != nil {
					return nil, 0, nil, false, err
				}
				chunk, sliceErr := br.ReadSlice('\n')
				if len(chunk) > 0 {
					sawAny = true
				}
				if errors.Is(sliceErr, bufio.ErrBufferFull) {
					continue
				}
				if errors.Is(sliceErr, io.EOF) {
					if sawAny {
						totalLines++
					}
					eof = startLine+len(lines)-1 >= totalLines || totalLines == 0
					return lines, totalLines, clippedLines, eof, nil
				}
				if sliceErr != nil {
					return nil, 0, nil, false, sliceErr
				}
				if sawAny {
					totalLines++
				}
				break
			}
			continue
		}
		line, readErr := br.ReadString('\n')
		if len(line) > 0 {
			totalLines++
			trimmed := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
			clipped := false
			if len(trimmed) > maxArtifactLineBytes {
				trimmed = runetrim.Cut(trimmed, maxArtifactLineBytes)
				clipped = true
			}
			lineDelta := filetool.JSONEncodedBytes(trimmed) + 1
			if len(lines) == 0 && usedBytes+lineDelta > maxArtifactLinesEncodedBytes {
				for len(trimmed) > 0 && usedBytes+lineDelta > maxArtifactLinesEncodedBytes {
					trimmed = runetrim.Cut(trimmed, len(trimmed)/2)
					lineDelta = filetool.JSONEncodedBytes(trimmed) + 1
				}
				clipped = true
				budgetFull = true
			}
			if usedBytes+lineDelta > maxArtifactLinesEncodedBytes {
				budgetFull = true
			} else {
				lines = append(lines, trimmed)
				usedBytes += lineDelta
				if clipped {
					clippedLines = append(clippedLines, totalLines)
					usedBytes += 12
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, 0, nil, false, readErr
		}
	}
	eof = startLine+len(lines)-1 >= totalLines || totalLines == 0
	return lines, totalLines, clippedLines, eof, nil
}
