package transcriptindex

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/appitempaging"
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

// TestPagedReadFlushesTrailingZeroItemGroupCommunicate is ported from
// internal/apptranscript's turn_index_zero_item_group_test.go (deleted from
// that package on this branch; see git show origin/main:internal/apptranscript/
// for the original), which guarded the bounded turn-paged reader's own
// group-skipping: it skipped a zero-item legacy group without projecting it,
// so a deferred communicate call the group's only entry issued never seeded
// CommRawArgs, and the tail flush that should render it saw nothing. That
// bounded reader is gone (this package's Index replaces it), but the shape it
// guards against — a trailing legacy group with no items of its own, holding
// only an unpaired communicate call — is still real, so this test exercises
// it against the index's own paged reads (Latest/Before) instead.
func trailingZeroItemGroupCommunicateFixture() []fixtureLine {
	return []fixtureLine{
		// Leading standalone turn: SUMMARY with text produces a
		// systemMessage item, so its group has items and gets a slot,
		// closing before the next entry opens its own group.
		entryLine(standalone(schema.TurnSummary, "compaction summary")),
		// Trailing text-less assistant turn with only a communicate call.
		// The SUMMARY closed its group, so this ASSISTANT starts its own
		// group with no items of its own (the communicate is deferred, no
		// text). No result turn follows: the communicate is unpaired, so
		// the transcript ends on it.
		entryLine(assistant(call("call_trailing_zero", "communicate", `{"content":"delivered at the tail"}`))),
	}
}

func TestPagedReadFlushesTrailingZeroItemGroupCommunicate(t *testing.T) {
	fx := fixture{header: transcript.Header{SessionID: "th_trailing_zero_item_group"}, lines: trailingZeroItemGroupCommunicateFixture()}
	path := writeFixture(t, fx)
	x := openIndex(t, path, t.TempDir())

	want := referenceCandidates(t, path)
	flushed := false
	for _, c := range want {
		if c.Item.Type == "agentMessage" && c.Item.CallID == "call_trailing_zero" {
			flushed = true
			if c.Item.Text != "delivered at the tail" {
				t.Fatalf("reference flushed Text = %q, want %q", c.Item.Text, "delivered at the tail")
			}
		}
	}
	if !flushed {
		t.Fatalf("reference produced no flushed communicate item; candidates: %s", dump(want))
	}

	window, err := x.Latest(40)
	if err != nil {
		t.Fatal(err)
	}
	assertWindow(t, "latest flushes the trailing zero-item group's communicate", window, want, len(want), 40)

	// The same must hold on a bounded page that only reaches the tail via
	// Before: a paged (not full) read must see the identical flush.
	if len(want) < 2 {
		t.Fatalf("fixture too small to page: %d candidates", len(want))
	}
	before, err := x.Before(want[len(want)-1].Position, 1)
	if err != nil {
		t.Fatal(err)
	}
	assertWindow(t, "before the last candidate", before, want, len(want)-1, 1)
}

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
