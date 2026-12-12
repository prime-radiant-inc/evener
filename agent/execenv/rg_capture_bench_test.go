package execenv

import (
	"bytes"
	"fmt"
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
