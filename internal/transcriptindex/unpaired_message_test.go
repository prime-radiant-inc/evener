package transcriptindex

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/appitempaging"
)

// A message whose result a crash took stays where it was shown, ahead of the
// input that goes on, whatever wrote that input and however the index came to
// cover it.
func TestAnUnpairedMessageKeepsItsPlaceWhenTheSessionGoesOn(t *testing.T) {
	keys := func(window Window) []string {
		var out []string
		for _, c := range window.Candidates {
			out = append(out, c.Item.TranscriptKey)
		}
		return out
	}
	for name, next := range map[string][]schema.Turn{
		"legacy input": {user("next")},
		"new-format input": {
			opens("turn_g1", schema.TurnSpanGap, standalone(schema.TurnEnvironment, "env")),
			opens("turn_m2", schema.TurnSpanExecution, user("next")),
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeFixture(t, fixture{header: commTestHeader(), lines: []fixtureLine{
				entryLine(user("question")),
				entryLine(assistant(call("c1", "shell", `{"command":"true"}`))),
				entryLine(results(result("c1", "shell", "ok"))),
				entryLine(assistant(call("k1", "communicate", `{"message":"the answer"}`))),
			}})
			x := openIndex(t, path, t.TempDir())
			held, err := x.Latest(40)
			if err != nil {
				t.Fatal(err)
			}
			answer := held.Candidates[len(held.Candidates)-1]
			if answer.Item.Text != "the answer" {
				t.Fatalf("the transcript shows %s last, want the unpaired message", dump(answer))
			}
			for i, turn := range next {
				appendBytes(t, path, encodeEntry(t, 5+i, turn))
			}
			catchUp(t, x)
			for name, x := range map[string]*Index{"extended": x, "built anew": openIndex(t, path, t.TempDir())} {
				now, err := x.Latest(40)
				if err != nil {
					t.Fatal(err)
				}
				if got := keys(now); len(got) <= len(held.Candidates) || !slices.Equal(got[:len(held.Candidates)], keys(held)) {
					t.Fatalf("%s: items %v, want what was shown first: %v", name, got, keys(held))
				}
				at := now.Candidates[len(held.Candidates)-1]
				if at.Item.Text != answer.Item.Text || at.TurnID != answer.TurnID || at.HasLaterItems {
					t.Fatalf("%s: the message reads %s, was %s", name, dump(at), dump(answer))
				}
			}
			changes, err := x.ChangedSince(held.Length)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(changes.Items, func(c appitempaging.TranscriptItemCandidate) bool {
				return c.Item.TranscriptKey == answer.Item.TranscriptKey
			}) {
				t.Fatalf("a reader that held the message is not told it is recorded now: %s", dump(changes))
			}
		})
	}
}
