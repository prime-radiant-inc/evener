package transcriptindex

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// communicateOnlyFixtures are sessions whose model says everything through
// communicate and never writes plain text.
func communicateOnlyFixtures() []fixture {
	fx := everything()
	recorded := fixture{name: "only communicate", header: fx.header}
	for i, turnID := range []string{"turn_m101", "turn_m102"} {
		callID := []string{"co1", "co2"}[i]
		recorded.lines = append(recorded.lines,
			entryLine(opens(turnID, schema.TurnSpanExecution, user("question"))),
			entryLine(inTurn(turnID, assistant(call(callID, "communicate", `{"message":"answer"}`)))),
			entryLine(communicated(turnID, callID, "answer")),
			entryLine(inTurn(turnID, results(result(callID, "communicate", "delivered")))),
			entryLine(completion(turnID, schema.TurnCompleted, 100+i, 10)),
		)
	}
	return []fixture{recorded, {name: "legacy, only communicate", header: fx.header, lines: []fixtureLine{
		entryLine(user("question")),
		entryLine(assistant(call("lc1", "communicate", `{"message":"answer"}`))),
		entryLine(results(result("lc1", "communicate", "delivered"))),
		entryLine(user("another")),
		entryLine(assistant(call("lc2", "communicate", `{"message":"another answer"}`))),
		entryLine(results(result("lc2", "communicate", "delivered"))),
	}}}
}

// repairIndex runs the full build a refused read asks for.
func repairIndex(t testing.TB, path, dir string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	x, err := OpenWithoutCatchUp(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close() //nolint:errcheck // the rebuild's error is checked
	if err := x.RebuildAtLeast(info.Size()); err != nil {
		t.Fatal(err)
	}
}

// A crash can end a transcript at any byte. Wherever it ends, one repair
// leaves an index that serves every later read of it, and so it does again
// once the session goes on.
func TestOneRepairServesATranscriptCutAnywhere(t *testing.T) {
	t.Parallel()
	for _, fx := range append(fixtures(), communicateOnlyFixtures()...) {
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
								repairIndex(t, path, dir)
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
