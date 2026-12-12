package execenv

import (
	"bytes"
	"fmt"
	"testing"
)

// BenchmarkGrepFeed measures the native scan's per-file cost: feeding one
// in-memory file walks its lines, and what that walk allocates is the file's
// own bytes only when the implementation copies them.
func BenchmarkGrepFeed(b *testing.B) {
	body := &bytes.Buffer{}
	const lines = 40_000
	for i := range lines {
		if i%997 == 0 {
			fmt.Fprintf(body, "%d:needle hit %d\n", i, i)
			continue
		}
		fmt.Fprintf(body, "%d:plain line with no marker at all\n", i)
	}
	data := body.Bytes()
	for _, mode := range []string{"content", "count"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				acc, err := newGrepAccum("needle", false, 1<<30, mode, 0)
				if err != nil {
					b.Fatal(err)
				}
				acc.feed("corpus.txt", data)
			}
		})
	}
}
