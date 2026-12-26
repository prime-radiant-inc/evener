package transcriptindex

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// commTestHeader is a plain header (no system prompt), for tests that build
// their own small transcripts rather than drawing from the shared fixture
// corpus.
func commTestHeader() transcript.Header {
	return transcript.Header{SessionID: "th_pendingflush", CreatedAt: fixtureClock, ProfileID: "openai", Model: "gpt-test"}
}

// A handle that never scanned a pending communicate call projects it after
// adopting another handle's records, whether it adopts through a window read or
// an explicit CatchUp, and drops it once the call is paired.
func TestAdoptedHandleReadsAndCatchesUpPendingCommunicate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		callID  string
		catchUp bool
	}{
		{name: "repairs on read", callID: "a1"},
		{name: "adopts on catch-up", callID: "m1", catchUp: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := fixture{header: commTestHeader(), lines: []fixtureLine{
				entryLine(user("talk")),
				entryLine(call1(tc.callID)),
			}}
			path, lines := writeHeaderOnly(t, fx)
			dir := t.TempDir()
			a := openIndex(t, path, dir)
			b := openIndex(t, path, dir)

			appendBytes(t, path, joinLines(lines))
			catchUp(t, a)

			read := func(label string) {
				if tc.catchUp {
					catchUp(t, b)
				}
				want := referenceCandidates(t, path)
				window, err := b.Latest(40)
				if err != nil {
					t.Fatal(err)
				}
				assertWindow(t, label, window, want, len(want), 40)
			}
			read("b's read adopts a's pending flush")

			appendBytes(t, path, encodeEntry(t, 3, results(result(tc.callID, "communicate", "delivered"))))
			catchUp(t, a)
			read("b's read adopts a's pairing")
		})
	}
}

// call1 is an assistant entry issuing a single deferred communicate call
// with a well-formed message, and no text of its own.
func call1(id string) schema.Turn {
	return assistant(call(id, "communicate", `{"content":"pending"}`))
}

// TestReopenThenTextlessCommunicateRecoversEarlierAssistantText: restoreBuilder
// (run on a reopen) restores lastAssistantText from meta.LastAssistant* (see
// restoreBuilder), the same fields it restores commCalls from. A communicate
// call that becomes pending right after a reopen, from an assistant entry
// with no text of its own, must still see the true earlier assistant text the
// whole-file projection carries, so the echo check suppresses a message that
// duplicates it (roborev finding on PR #2303, round 4, trigger (b)) — this
// test asserts that restored state produces the same echo suppression as the
// whole-file projection.
func TestReopenThenTextlessCommunicateRecoversEarlierAssistantText(t *testing.T) {
	fx := fixture{header: commTestHeader(), lines: []fixtureLine{
		entryLine(user("start")),
		entryLine(assistant(text("echo me"))),
	}}
	path, lines := writeHeaderOnly(t, fx)
	dir := t.TempDir()
	x := openIndex(t, path, dir)
	appendBytes(t, path, joinLines(lines))
	catchUp(t, x)

	// Reopen: a fresh Index instance loads the sidecar and restores the
	// builder from records, rather than scanning from scratch.
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	x = openIndex(t, path, dir)

	// A text-less communicate call, in the same turn as the earlier "echo
	// me" text, whose message echoes it. The whole-file projection
	// suppresses this as a duplicate of the assistant text already shown;
	// the index must too.
	appendBytes(t, path, encodeEntry(t, 3, assistant(call("k20", "communicate", `{"content":"echo me"}`))))
	catchUp(t, x)

	want := referenceCandidates(t, path)
	window, err := x.Latest(40)
	if err != nil {
		t.Fatal(err)
	}
	assertWindow(t, "suppressed echo after reopen", window, want, len(want), 40)
}

// TestRepeatedCatchUpWithNoGrowthDoesNotRebuildWhilePending: extend used to
// rebuild the whole index on every catch-up while meta.PendingCommunicate was
// set, even with nothing new to cover and this handle's own builder already
// authoritative (roborev finding on PR #2303, round 4). A caller that
// re-checks the same length repeatedly — the common shape for a transcript
// that ends on an unpaired communicate call — must not pay for a rebuild each
// time.
func TestRepeatedCatchUpWithNoGrowthDoesNotRebuildWhilePending(t *testing.T) {
	fx := fixture{header: commTestHeader(), lines: []fixtureLine{
		entryLine(user("talk")),
		entryLine(call1("k30")),
	}}
	path := writeFixture(t, fx)
	x := openIndex(t, path, t.TempDir())
	before := x.rebuilds
	for range 5 {
		if err := x.CatchUp(); err != nil {
			t.Fatal(err)
		}
	}
	if x.rebuilds != before {
		t.Fatalf("rebuilds = %d, want %d: repeated no-growth CatchUp rebuilt while pending", x.rebuilds, before)
	}
}
