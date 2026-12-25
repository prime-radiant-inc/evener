package transcriptindex

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A crash can end a transcript at any byte. Wherever it ends, one repair
// leaves an index that serves every later read of it, and so it does again
// once the session goes on.
func TestOneRepairServesATranscriptCutAnywhere(t *testing.T) {
	t.Parallel()
	for _, fx := range fixtures() {
		if len(fx.lines) > 30 {
			continue // the fixtures joined, whose shapes are here one by one
		}
		t.Run(fx.name, func(t *testing.T) {
			t.Parallel()
			header, lines := fx.encode(t)
			unfinished := func(n int) []byte {
				line := lines[min(n, len(lines)-1)]
				return line[:len(line)/2]
			}
			for n := range len(lines) + 1 {
				for _, cut := range []struct {
					name string
					tail []byte
				}{{"between entries", nil}, {"inside an entry", unfinished(n)}} {
					path := filepath.Join(t.TempDir(), "session.transcript.jsonl")
					whole := append(append([]byte(nil), header...), joinLines(lines[:n])...)
					if err := os.WriteFile(path, append(whole, cut.tail...), 0o600); err != nil {
						t.Fatal(err)
					}
					dir := t.TempDir()
					x := openRefusing(t, path, dir)
					reads := func(when string) {
						t.Helper()
						for read := range 3 {
							err := x.CatchUp()
							if read == 0 && errors.Is(err, ErrRebuildRequired) {
								// The repair: a handle that may rebuild.
								_ = openIndex(t, path, dir).Close()
								continue
							}
							if err != nil {
								t.Fatalf("cut %s after %d entries, %s: read %d after one repair: %v", cut.name, n, when, read, err)
							}
						}
						assertAllCandidates(t, x, path)
					}
					reads("before it goes on")
					if err := os.Truncate(path, int64(len(whole))); err != nil {
						t.Fatal(err)
					}
					appendBytes(t, path, append(encodeEntry(t, n+1, user("goes on")), unfinished(0)...))
					reads("after it went on")
					_ = x.Close()
				}
			}
		})
	}
}
