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
