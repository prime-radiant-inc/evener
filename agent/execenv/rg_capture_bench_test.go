package execenv

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// BenchmarkRgCaptureOversizedStream measures the capture's per-byte cost
// floor: an oversized stream fills the head and then scrolls the rolling
// window, and both paths run the framing tracker over every byte they see.
// The tracker, not the copying, is the per-byte work this benchmark watches.
func BenchmarkRgCaptureOversizedStream(b *testing.B) {
	b.Run("content", func(b *testing.B) { benchmarkRgCaptureStream(b, false) })
	b.Run("files-only", func(b *testing.B) { benchmarkRgCaptureStream(b, true) })
}

func benchmarkRgCaptureStream(b *testing.B, filesOnly bool) {
	b.Helper()
	const dir = "/base"
	var stream bytes.Buffer
	for i := 0; stream.Len() < 4<<20; i++ {
		path := fmt.Sprintf("%s/src/pkg%03d/f%06d.txt", dir, i%8, i)
		if filesOnly {
			fmt.Fprintf(&stream, "%s\x00", path)
			continue
		}
		fmt.Fprintf(&stream, "%s\x00%d:%s\n", path, i%997, strings.Repeat("n", 80))
	}
	raw := stream.Bytes()
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	for b.Loop() {
		c := newRgCapture(dir, filesOnly, 1<<20)
		for i := 0; i < len(raw); i += 64 << 10 {
			_, _ = c.Write(raw[i:min(i+64<<10, len(raw))])
		}
		_ = c.view(filesOnly)
	}
}

// BenchmarkGrepRipgrepLargeMatchStream measures a real ripgrep directory
// search whose total match stream is past grepRetainedBytes while every file
// stays below grepMaxFileBytes, so it takes the rg/rgCapture arm and stops rg
// once the retained cap and tail window have arrived. Run with:
//
//	go test ./agent/execenv -run '^$' -bench '^BenchmarkGrepRipgrepLargeMatchStream$' -benchtime=3x
func BenchmarkGrepRipgrepLargeMatchStream(b *testing.B) {
	rg, err := exec.LookPath("rg")
	if err != nil {
		b.Skip("ripgrep unavailable")
	}
	dir := b.TempDir()
	line := "needle " + strings.Repeat("x", 40) + "\n"
	block := bytes.Repeat([]byte(line), 100_000)
	if len(block) >= grepMaxFileBytes {
		b.Fatalf("benchmark file is %d bytes, want below the %d-byte cap", len(block), grepMaxFileBytes)
	}
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("matches%d.txt", i)), block, 0o644); err != nil {
			b.Fatal(err)
		}
	}
	env := NewLocalExecutionEnvironment(dir)
	b.Cleanup(env.Cleanup)
	env.EnvPolicy = EnvPolicyNone
	env.lookPath = func(string) (string, error) { return rg, nil }

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := env.Grep(context.Background(), "needle", dir, "", false, 100, "content"); err != nil {
			b.Fatal(err)
		}
	}
}
