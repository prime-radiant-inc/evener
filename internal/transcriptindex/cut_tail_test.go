package transcriptindex

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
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

// A reader of a session whose daemon died while it recorded a compaction shows
// the history the restart resumes: the one from before the compaction.
func TestIndexLeavesOutACompactionCommitACrashCutShort(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.transcript.jsonl")
	w, err := transcript.NewWriterNoSync(path, transcript.Header{Kind: "header", FormatVersion: transcript.FormatVersion, SessionID: "cut-commit"})
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range []schema.Turn{user("question"), assistant()} {
		if _, err := w.Record(at(turn, 1), transcript.RecordOptions{Place: transcript.PlaceSession}); err != nil {
			t.Fatal(err)
		}
	}
	before := w.RecordedLength()
	kept, ordinal := at(user("question"), 1), uint64(0)
	kept.OriginalOrdinal = &ordinal
	if _, err := w.RecordCommit([]transcript.Placed{
		{Turn: at(standalone(schema.TurnCheckpoint, "checkpoint"), 2), Place: transcript.PlaceSession},
		{Turn: kept},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for n := before; n <= int64(len(whole)); n += 7 {
		n := min(n, int64(len(whole)))
		if n > before && n < int64(len(whole)) && whole[n-1] == '\n' {
			continue // looks the same as a commit that ends here
		}
		cut := filepath.Join(t.TempDir(), "session.transcript.jsonl")
		if err := os.WriteFile(cut, whole[:n], 0o600); err != nil {
			t.Fatal(err)
		}
		x, err := Open(cut, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if x.meta.Length != before || x.meta.Entries != 2 {
			t.Fatalf("cut %d bytes into the commit: the index covers %d entries in %d bytes, want 2 in %d", n-before, x.meta.Entries, x.meta.Length, before)
		}
		// The rest of a commit still being written completes it.
		if err := os.WriteFile(cut, whole, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := x.CatchUp(); err != nil {
			t.Fatal(err)
		}
		if x.meta.Length != int64(len(whole)) || x.meta.Entries != 4 || x.rebuilds != 1 {
			t.Fatalf("the complete commit: the index covers %d entries in %d bytes after %d builds", x.meta.Entries, x.meta.Length, x.rebuilds)
		}
		if err := x.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
