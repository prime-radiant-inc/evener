package transcriptindex

import (
	"testing"

	"primeradiant.com/evener/agent/schema/schematest"
)

// Alternating reads by two handles over a covered tail — a pending communicate
// call or transcript-only entries — match the reference and do not rebuild on
// every read.
func TestAlternatingHandlesDoNotRebuildOverCoveredTail(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lines  []fixtureLine
		rounds int
	}{
		{
			name: "pending communicate tail",
			lines: []fixtureLine{
				entryLine(user("talk")),
				entryLine(call1("p1")),
			},
			rounds: 5,
		},
		{
			name: "transcript-only prefix",
			lines: []fixtureLine{
				entryLine(schematest.TranscriptOnlySamples()[0]),
			},
			rounds: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := fixture{header: commTestHeader(), lines: tc.lines}
			path, lines := writeHeaderOnly(t, fx)
			dir := t.TempDir()
			a := openIndex(t, path, dir)
			appendBytes(t, path, joinLines(lines))
			catchUp(t, a)

			b := openIndex(t, path, dir)
			baseA, baseB := a.rebuilds, b.rebuilds
			want := referenceCandidates(t, path)

			for i := range tc.rounds {
				wa, err := a.Latest(40)
				if err != nil {
					t.Fatal(err)
				}
				assertWindow(t, "a's read", wa, want, len(want), 40)
				wb, err := b.Latest(40)
				if err != nil {
					t.Fatal(err)
				}
				assertWindow(t, "b's read", wb, want, len(want), 40)
				if a.rebuilds != baseA || b.rebuilds != baseB {
					t.Fatalf("round %d: alternating reads rebuilt: a %d->%d, b %d->%d", i, baseA, a.rebuilds, baseB, b.rebuilds)
				}
			}
		})
	}
}
