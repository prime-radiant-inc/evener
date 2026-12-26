package transcriptindex

import (
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

const damagedSpellingArguments = `{"path":"a.png","intent":"read a.png"}`

// reopenStaleProjection rewrites the live build's projection to oldProjection
// and reopens the sidecar, requiring it to rebuild exactly once.
func reopenStaleProjection(t *testing.T, path, dir, oldProjection string) *Index {
	t.Helper()
	rewriteMetaField(t, dir, "projection", oldProjection)
	reopened := openIndex(t, path, dir)
	if reopened.rebuilds != 1 {
		t.Fatalf("builds = %d, want the stale sidecar rebuilt once", reopened.rebuilds)
	}
	return reopened
}

type staleProjectionCase struct {
	name          string
	oldProjection string
	// build writes the transcript; nil uses the shared everything fixture.
	build func(t *testing.T) string
	// setup runs while the current-projection sidecar is open.
	setup func(t *testing.T, path, dir string, x *Index)
	// beforeReopen runs after the sidecar closes and before the relabel.
	beforeReopen func(t *testing.T, dir string)
	// check runs after the one rebuild; nil checks every window.
	check func(t *testing.T, path string, x *Index, original []byte)
}

// A sidecar whose persisted projection name is not the current one rebuilds
// once on open, and the rebuilt index serves the current projection's data.
func TestStaleProjectionSidecarsRebuild(t *testing.T) {
	writeAliasContents := strings.Repeat("s", 3<<10)
	writeAliases := `{"filename":"notes.txt","contents":"` + writeAliasContents + `"}`
	shellJobID := "job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5"
	shellOutput := strings.Repeat("working\n", 100) + "[running in background as " + shellJobID + "]\n13132 bytes"
	shellWant := "[running in background as " + shellJobID + "]"
	thoughtLine := "Use ordinary_path_name here. " + strings.Repeat("x", 150)
	thoughtPreview := "Use ordinary_path_name here. " + strings.Repeat("x", 91) + "…"
	thoughtText := strings.Repeat("earlier line\n", 50) + thoughtLine
	checkAll := func(t *testing.T, path string, x *Index, _ []byte) {
		t.Helper()
		assertAllWindows(t, x, path)
	}
	for _, tc := range []staleProjectionCase{
		{
			// A memory-context message recorded with removal lines projects
			// as one fallback item now, not one item per section, so a
			// sidecar built before that must rebuild.
			name:          "projection before memory removals were dropped",
			oldProjection: `"transcript-read-model-v6"`,
		},
		{
			// A settled tool result's nonzero exit stopped counting as a failure
			// (Jesse, 2026-10-16), so a v7 sidecar's per-turn FailedToolCalls
			// carries counts from the OLD rule. The JSON field shapes did not
			// change, so only the projection name can tell the two apart - a
			// v7 sidecar that were accepted as current would serve the stale
			// count. The suffix is the current schemaID (the shape really is
			// unchanged), so this pins exactly the name change, nothing else.
			name:          "projection before the nonzero-exit rule changed",
			oldProjection: strconv.Quote("transcript-read-model-v7" + ":" + schemaID),
		},
		{
			// A stripped run_code row's outline gained its nested counts and
			// latest phase; a v20 sidecar would keep serving outlines that
			// lose them. The suffix is the current schemaID (the stored shapes
			// did not change), so this pins exactly the projection name.
			name:          "projection before run_code outlines carried counts and phase",
			oldProjection: strconv.Quote("transcript-read-model-v20" + ":" + schemaID),
		},
		{
			// A stored task_list outline carries resolved card visibility and
			// folded summary now; a v21 sidecar would keep the old
			// request-shape bit and no detail, so it must rebuild. Keep the
			// current schema and layout suffixes so only the projection name
			// distinguishes this from the current build.
			name: "projection before task outlines resolved card visibility and summary",
			oldProjection: strconv.Quote(
				"transcript-read-model-v21:" + schemaID + ":format" + strconv.Itoa(formatVersion),
			),
		},
		{
			// A sidecar built by a binary whose schema.Turn/llm.Message shape
			// differs must not be adopted: window.go's readEntry re-decodes
			// raw transcript bytes with the lenient DecodeValidatedEntry,
			// which would silently drop a field this binary's schema doesn't
			// declare instead of failing loudly (see the "Known gap" spec
			// section, cross-version schema skew). currentProjection folds
			// schemaID into the same "projection" field this case rewrites.
			// The rewritten value is the bare projectionID with no schemaID
			// suffix at all — what a pre-schema-fold build would have
			// written and what the old bare "Projection != projectionID"
			// check alone would have accepted — so this pins that the
			// schema fold is actually load-bearing here, not merely that
			// some mismatched string rebuilds. Quoting the constant, not a
			// literal copy of today's value, so a future projectionID bump
			// keeps this pinned to "the bare projection, no schema suffix"
			// rather than silently going stale.
			name:          "other schema identity",
			oldProjection: strconv.Quote(projectionID),
		},
		{
			name:          "old failure rule count is never served",
			oldProjection: strconv.Quote("transcript-read-model-v7" + ":" + schemaID),
			build: func(t *testing.T) string {
				fx := fixture{
					name:   "old-rule-count",
					header: transcript.Header{SessionID: "old-rule", CreatedAt: fixtureClock, ProfileID: "p", Model: "m"},
					lines: []fixtureLine{
						entryLine(user("run it")),
						entryLine(assistant(call("c1", "shell", `{"cmd":"false"}`))),
						entryLine(results(llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
							ToolCallID: "c1", Name: "shell", Content: "boom", ToolState: json.RawMessage(`{"exit_code":1}`),
						}})),
					},
				}
				return writeFixture(t, fx)
			},
			setup: func(t *testing.T, _, _ string, x *Index) {
				for slot := uint64(0); slot < x.turns.n; slot++ {
					buf, err := x.turns.read(slot, 1)
					if err != nil {
						t.Fatal(err)
					}
					record := decodeTurn(buf)
					record.FailedToolCalls = 1
					if err := x.turns.write(slot, encodeTurnInto(make([]byte, turnRecordSize), record)); err != nil {
						t.Fatal(err)
					}
				}
			},
			check: func(t *testing.T, path string, x *Index, _ []byte) {
				_, failures, err := x.DerivedTotals(0)
				if err != nil {
					t.Fatalf("DerivedTotals: %v", err)
				}
				_, scanned, err := apptranscript.NewTurnCache().DerivedTotalsFromFile(path, transcript.DefaultMaxLineBytes, 0)
				if err != nil {
					t.Fatalf("DerivedTotalsFromFile: %v", err)
				}
				if failures != scanned {
					t.Fatalf("failures after rebuild = %d, want the scan's %d", failures, scanned)
				}
				if failures != 0 {
					t.Fatalf("failures = %d, want 0: a nonzero exit alone is not a failure", failures)
				}
			},
		},
		{
			name:          "inherited communicate stale projection",
			oldProjection: strconv.Quote("transcript-read-model-v8:" + schemaID),
			build:         func(t *testing.T) string { return writeFixture(t, inheritedCommunicateFixture("communicate")) },
			beforeReopen:  func(t *testing.T, dir string) { rewriteMetaField(t, dir, "items", "1") },
			check: func(t *testing.T, path string, x *Index, original []byte) {
				w, err := x.Latest(1)
				if err != nil {
					t.Fatal(err)
				}
				assertInheritedCommunicate(t, w, false, 3)
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(original, after) {
					t.Fatalf("sidecar repair changed original transcript: err=%v", err)
				}
			},
		},
		{
			name:          "inherited communicate duplicate projection",
			oldProjection: strconv.Quote("transcript-read-model-v9:" + schemaID),
			build: func(t *testing.T) string {
				fx := inheritedCommunicateFixture("")
				delivery := communicated("copied", "call_child", "copied child update")
				delivery.Authorship = fx.lines[1].turn.Authorship.Clone()
				fx.lines = append(fx.lines[:2:2], entryLine(delivery), fx.lines[2])
				return writeFixture(t, fx)
			},
			check: func(t *testing.T, path string, x *Index, original []byte) {
				w, err := x.Latest(10)
				if err != nil || len(w.Candidates) != 2 || w.Candidates[1].Item.ID != "item_assistant_3_0" {
					t.Fatalf("rebuilt delivery=%+v err=%v", w, err)
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(original, after) {
					t.Fatalf("sidecar repair changed original transcript: err=%v", err)
				}
			},
		},
		{
			name:          "damaged arguments spelling",
			oldProjection: strconv.Quote(projectionID),
			build: func(t *testing.T) string {
				const placeholder = "DAMAGED_SPELLING_PLACEHOLDER"
				const spelling = `{"sha256":17,"edits":[{"at":1.5,"bytes":"!!not-base64!!"}]}`
				turn := assistant(call("call_spelling", "read_file", damagedSpellingArguments))
				turn.Message.Content[0].ToolCall.ArgumentsSpelling = llm.Spelling(placeholder)
				path := writeFixture(t, fixture{
					name:   "damaged spelling",
					header: transcript.Header{SessionID: "damaged-spelling", CreatedAt: fixtureClock, ProfileID: "p", Model: "m"},
					lines:  []fixtureLine{entryLine(user("read it")), entryLine(turn)},
				})
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				token := []byte(`"arguments_spelling":"` + placeholder + `"`)
				if n := bytes.Count(data, token); n != 1 {
					t.Fatalf("fixture carries %d spelling placeholders, want 1", n)
				}
				data = bytes.Replace(data, token, []byte(`"arguments_spelling":`+spelling), 1)
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			},
			check: func(t *testing.T, path string, x *Index, _ []byte) {
				assertAllWindows(t, x, path)
				window, err := x.Latest(2)
				if err != nil {
					t.Fatal(err)
				}
				if len(window.Candidates) != 2 || window.Candidates[1].Item.CallID != "call_spelling" || window.Candidates[1].Item.ArgumentsJSON != damagedSpellingArguments {
					t.Fatalf("latest = %v, want the spelled call served with %s", window.Candidates, damagedSpellingArguments)
				}
			},
		},
		{
			name:          "old write summary target and watch warning",
			oldProjection: strconv.Quote("transcript-read-model-v19:" + schemaID + ":format" + strconv.Itoa(formatVersion)),
			build: func(t *testing.T) string {
				fx := writeFileFixture(writeAliases, new(result("write_1", "write_file", "wrote 3072 bytes to notes.txt")))
				fx.lines = append(fx.lines, entryLine(steering(watchDeliveryNotification())))
				return writeFixture(t, fx)
			},
			setup: func(t *testing.T, _, _ string, x *Index) {
				fresh, err := x.Outline(10, 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				outlined := writeItem(t, fresh.Candidates)
				if outlined.OutlineMeta == nil || outlined.OutlineMeta.SummaryTarget != "notes.txt" {
					t.Fatalf("fresh outline target = %+v, want notes.txt", outlined.OutlineMeta)
				}
				freshNotification := notificationOutlineItem(t, fresh.Candidates)
				assertWatchDeliveryWarning(t, "fresh", freshNotification.OutlineMeta)
				full, err := x.CandidateAt(*outlined.Position)
				if err != nil {
					t.Fatal(err)
				}
				fullNotification, err := x.CandidateAt(*freshNotification.Position)
				if err != nil {
					t.Fatal(err)
				}
				oldItem := full.Item
				oldItem.ArgumentsJSON = writeAliases
				old := apptranscript.StripToOutline(oldItem)
				old.OutlineMeta = &appwire.ThreadItemOutlineMeta{SummaryTarget: "write_file"}
				planted, err := json.Marshal(old)
				if err != nil {
					t.Fatal(err)
				}
				oldNotification := apptranscript.StripToOutline(fullNotification.Item)
				if oldNotification.OutlineMeta == nil || len(oldNotification.OutlineMeta.NotificationHeaders) != 1 {
					t.Fatalf("planted notification outline = %+v", oldNotification.OutlineMeta)
				}
				oldNotification.OutlineMeta.NotificationHeaders[0].Tone = "neutral"
				plantedNotification, err := json.Marshal(oldNotification)
				if err != nil {
					t.Fatal(err)
				}
				plant := func(position appwire.ThreadItemPosition, body []byte, bodyBytes int) {
					for slot := uint64(0); slot < x.items.n; slot++ {
						buf, err := x.items.read(slot, 1)
						if err != nil {
							t.Fatal(err)
						}
						record := decodeItem(buf)
						if record.Entry != position.Entry || record.Part != position.Item {
							continue
						}
						if record.Outline, err = x.outlines.put(body); err != nil {
							t.Fatal(err)
						}
						record.BodyBytes = uint32(bodyBytes)
						if err := x.items.write(slot, encodeItemInto(make([]byte, itemRecordSize), record)); err != nil {
							t.Fatal(err)
						}
						return
					}
					t.Fatalf("no item record at %+v", position)
				}
				plant(*outlined.Position, planted, old.BodyBytes)
				plant(*freshNotification.Position, plantedNotification, oldNotification.BodyBytes)
				x.meta.OutlineBytes = x.outlines.n
				if err := x.writeMeta(); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, path string, x *Index, original []byte) {
				window, err := x.Outline(10, 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				rebuiltNotification := notificationOutlineItem(t, window.Candidates)
				assertWatchDeliveryWarning(t, "rebuilt", rebuiltNotification.OutlineMeta)
				outlined := writeItem(t, window.Candidates)
				if outlined.OutlineMeta == nil || outlined.OutlineMeta.SummaryTarget != "notes.txt" {
					t.Fatalf("rebuilt outline target = %+v, want notes.txt", outlined.OutlineMeta)
				}
				expanded, err := x.CandidateAt(*outlined.Position)
				if err != nil {
					t.Fatal(err)
				}
				if gotPath, gotContent, ok := writtenSourceOf(t, expanded.Item); !ok || gotPath != "notes.txt" || gotContent != writeAliasContents {
					t.Fatalf("expanded write = %s", dump(expanded.Item))
				}
				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(after, original) {
					t.Fatal("rebuild rewrote the authoritative transcript")
				}
			},
		},
		{
			name:          "skill outline target",
			oldProjection: strconv.Quote("transcript-read-model-v22:" + schemaID + ":format" + strconv.Itoa(formatVersion)),
			build: func(t *testing.T) string {
				args := `{"skill_name":"test-skill","doc":"checks.md","intent":"` + strings.Repeat("i", 2200) + `"}`
				fx := fixture{
					name:   "v22-skill-target",
					header: transcript.Header{SessionID: "v22-skill-target", CreatedAt: fixtureClock, ProfileID: "p", Model: "m"},
					lines: []fixtureLine{
						entryLine(opens("turn_s", schema.TurnSpanExecution, user("activate skill"))),
						entryLine(inTurn("turn_s", assistant(callRaw("skill_1", "use_skill", args)))),
						entryLine(inTurn("turn_s", results(result("skill_1", "use_skill", "ok")))),
					},
				}
				return writeFixture(t, fx)
			},
			check: func(t *testing.T, _ string, x *Index, _ []byte) {
				window, err := x.Outline(10, 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				item := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.CallID == "skill_1" }).Item
				if item.OutlineMeta == nil || item.OutlineMeta.SummaryTarget != "test-skill" || item.OutlineMeta.SummaryDetail != "checks.md" {
					t.Fatalf("rebuilt skill outline = %+v, want test-skill/checks.md", item.OutlineMeta)
				}
			},
		},
		{
			name:          "shell background receipt",
			oldProjection: strconv.Quote("transcript-read-model-v23:" + schemaID + ":format" + strconv.Itoa(formatVersion)),
			build: func(t *testing.T) string {
				fx := fixture{
					name:   "v23-shell-background-receipt",
					header: transcript.Header{SessionID: "v23-shell-background-receipt", CreatedAt: fixtureClock, ProfileID: "p", Model: "m"},
					lines: []fixtureLine{
						entryLine(opens("turn_bg", schema.TurnSpanExecution, user("start a job"))),
						entryLine(inTurn("turn_bg", assistant(callRaw("shell_bg", "shell", `{"command":"sleep 100"}`)))),
						entryLine(inTurn("turn_bg", results(result("shell_bg", "shell", shellOutput)))),
					},
				}
				return writeFixture(t, fx)
			},
			setup: func(t *testing.T, _, _ string, x *Index) {
				var stored appwire.ThreadItem
				for _, item := range storedOutlineItems(t, x) {
					if item.CallID == "shell_bg" {
						stored = item
						break
					}
				}
				if stored.CallID == "" {
					t.Fatal("shell background row has no stored outline")
				}
				if stored.Output != shellWant || !stored.BodyOmitted || stored.BodyBytes != len(shellOutput) {
					t.Fatalf("stored shell outline Output = %q, BodyOmitted = %v, BodyBytes = %d; want %q/%v/%d",
						stored.Output, stored.BodyOmitted, stored.BodyBytes, shellWant, true, len(shellOutput))
				}
			},
			check: func(t *testing.T, _ string, x *Index, _ []byte) {
				window, err := x.Outline(10, 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				outlined := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool {
					return item.CallID == "shell_bg"
				}).Item
				if outlined.Output != shellWant || !outlined.BodyOmitted || outlined.BodyBytes != len(shellOutput) {
					t.Fatalf("rebuilt shell outline Output = %q, BodyOmitted = %v, BodyBytes = %d; want %q/%v/%d",
						outlined.Output, outlined.BodyOmitted, outlined.BodyBytes, shellWant, true, len(shellOutput))
				}
			},
		},
		{
			name:          "reasoning thought preview",
			oldProjection: strconv.Quote("transcript-read-model-v24:" + schemaID + ":format" + strconv.Itoa(formatVersion)),
			build: func(t *testing.T) string {
				fx := fixture{
					name:   "v24-thought-preview",
					header: transcript.Header{SessionID: "v24-thought-preview", CreatedAt: fixtureClock, ProfileID: "p", Model: "m"},
					lines: []fixtureLine{
						entryLine(at(assistant(thinking(thoughtText)), 1)),
					},
				}
				return writeFixture(t, fx)
			},
			setup: func(t *testing.T, _, _ string, x *Index) {
				var stored appwire.ThreadItem
				for _, item := range storedOutlineItems(t, x) {
					if item.Type == "reasoning" {
						stored = item
						break
					}
				}
				if stored.Type == "" {
					t.Fatal("reasoning row has no stored outline")
				}
				if stored.OutlineMeta == nil || stored.OutlineMeta.ThoughtPreview != thoughtPreview ||
					stored.OutlineMeta.ThoughtCharCount != utf8.RuneCountInString(thoughtText) {
					t.Fatalf("stored reasoning preview = %+v, want preview %q and count %d",
						stored.OutlineMeta, thoughtPreview, utf8.RuneCountInString(thoughtText))
				}
			},
			check: func(t *testing.T, _ string, x *Index, _ []byte) {
				window, err := x.Outline(10, 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				outlined := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool {
					return item.Type == "reasoning"
				}).Item
				if outlined.OutlineMeta == nil || outlined.OutlineMeta.ThoughtPreview != thoughtPreview ||
					outlined.OutlineMeta.ThoughtCharCount != utf8.RuneCountInString(thoughtText) {
					t.Fatalf("rebuilt reasoning preview = %+v, want preview %q and count %d",
						outlined.OutlineMeta, thoughtPreview, utf8.RuneCountInString(thoughtText))
				}
			},
		},
		{
			name:          "legacy send agent",
			oldProjection: strconv.Quote("transcript-read-model-v25:" + schemaID + ":format" + strconv.Itoa(formatVersion)),
			build: func(t *testing.T) string {
				sent := result("send_1", "job_send_message", "done")
				sent.ToolResult.ToolState = json.RawMessage(
					`{"delegate_id":"dlg_7","transcript_ref":"local:child","status":"completed","response":"` + strings.Repeat("x", 4096) + `"}`)
				fx := fixture{
					name:   "v25-legacy-send",
					header: transcript.Header{SessionID: "v25-legacy-send", CreatedAt: fixtureClock, ProfileID: "p", Model: "m"},
					lines: []fixtureLine{
						entryLine(opens("turn_send", schema.TurnSpanExecution, user("ask the agent"))),
						entryLine(inTurn("turn_send", assistant(call("send_1", "job_send_message", `{"target":"job_3","message":"audit the parser"}`)))),
						entryLine(inTurn("turn_send", results(sent))),
					},
				}
				return writeFixture(t, fx)
			},
			check: func(t *testing.T, _ string, x *Index, _ []byte) {
				window, err := x.Outline(10, 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				item := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.CallID == "send_1" }).Item
				if !item.BodyOmitted || item.OutlineMeta == nil || item.OutlineMeta.Delegate == nil ||
					item.OutlineMeta.Delegate.DelegateID != "dlg_7" || item.OutlineMeta.Delegate.TranscriptRef != "local:child" {
					t.Fatalf("rebuilt send outline = %+v (BodyOmitted %v), want its agent kept", item.OutlineMeta, item.BodyOmitted)
				}
			},
		},
		{
			name:          "calls cut off before a reopen",
			oldProjection: strconv.Quote("transcript-read-model-v26:" + schemaID + ":format" + strconv.Itoa(formatVersion)),
			build: func(t *testing.T) string {
				return writeFixture(t, newFormatFixture(t, "calls cut off before a reopen"))
			},
			check: func(_ *testing.T, _ string, _ *Index, _ []byte) {},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			build := tc.build
			if build == nil {
				build = func(t *testing.T) string { return writeFixture(t, everything()) }
			}
			path := build(t)
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			x := openIndex(t, path, dir)
			if tc.setup != nil {
				tc.setup(t, path, dir, x)
			}
			if err := x.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.beforeReopen != nil {
				tc.beforeReopen(t, dir)
			}
			reopened := reopenStaleProjection(t, path, dir, tc.oldProjection)
			check := tc.check
			if check == nil {
				check = checkAll
			}
			check(t, path, reopened, original)
		})
	}
}
