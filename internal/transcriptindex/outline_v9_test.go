package transcriptindex

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func outlineHeader() transcript.Header {
	return transcript.Header{SessionID: "th_outline", CreatedAt: fixtureClock, ProfileID: "openai", Model: "gpt-test"}
}

const outlineReadPath = "/repo/deep/outline_file.go"

func outlineCommandArguments() string {
	return `{"file_path":"` + outlineReadPath + `","padding":"` + strings.Repeat("p", 3<<10) + `"}`
}

func outlineLines() []fixtureLine {
	return []fixtureLine{
		entryLine(at(user("outline me"), 1)),
		entryLine(at(assistant(text("working"), call("c1", "read_file", outlineCommandArguments())), 2)),
		entryLine(at(results(result("c1", "read_file", bigOutput())), 3)),
		entryLine(at(assistant(text(strings.Repeat("m", 17<<10))), 4)),
	}
}

func bigOutput() string {
	return strings.Repeat("line of output\n", 2<<10)
}

func writeOutlineFixture(t *testing.T, header transcript.Header, lines []fixtureLine) string {
	t.Helper()
	return writeFixture(t, fixture{name: "outline", header: header, lines: lines})
}

func findOutlineCandidate(t *testing.T, window Window, predicate func(appwire.ThreadItem) bool) appitempaging.TranscriptItemCandidate {
	t.Helper()
	for _, candidate := range window.Candidates {
		if predicate(candidate.Item) {
			return candidate
		}
	}
	t.Fatalf("no candidate matched; window has %d candidates", len(window.Candidates))
	return appitempaging.TranscriptItemCandidate{}
}

// changedItemCurrentForm adds the display metadata ChangedSince attaches to
// every item it returns, so a reference projection's full item can be
// compared with the changed form without ignoring those fields.
func changedItemCurrentForm(item appwire.ThreadItem) appwire.ThreadItem {
	item.ExitCode = apptranscript.PromoteLegacyExitCode(item).ExitCode
	if meta := apptranscript.ExtractOutlineMeta(item); meta != nil {
		item.OutlineMeta = meta
	}
	return item
}

func TestOutlineV9IsolationAndUnbufferedHandles(t *testing.T) {
	if formatVersion != 9 {
		t.Fatalf("formatVersion = %d, want 9", formatVersion)
	}
	path := writeOutlineFixture(t, outlineHeader(), []fixtureLine{entryLine(user(strings.Repeat("h", 3<<10)))})
	dir := DirFor(path)
	if !strings.Contains(dir, sidecarSuffix+"-") {
		t.Fatalf("DirFor = %q, want a .index- sidecar name so SidecarDirs discovers it", dir)
	}
	x := openIndex(t, path, dir)
	if _, err := x.Outline(10, 1<<20); err != nil {
		t.Fatal(err)
	}
	if x.outlines.file == nil {
		t.Fatal("outlines file is not open")
	}
	if x.outlines.buf != nil {
		t.Fatal("outlines handle is buffered after Open, want unbuffered OS-page-cache reads")
	}
	if x.meta.OutlineBytes == 0 {
		t.Fatal("meta.OutlineBytes = 0 after a build that stored outlines")
	}
	dirs, err := SidecarDirs(path)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, candidate := range dirs {
		if candidate == dir {
			found = true
		}
	}
	if !found {
		t.Fatalf("SidecarDirs(%q) = %v, missing %q", path, dirs, dir)
	}
}

func TestOutlineReturnsStrippedStoredItems(t *testing.T) {
	path := writeOutlineFixture(t, outlineHeader(), outlineLines())
	x := openIndex(t, path, DirFor(path))
	window, err := x.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	tool := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.ToolName == "read_file" })
	if tool.Item.Output != "" {
		t.Fatalf("outline Output = %d bytes, want cleared", len(tool.Item.Output))
	}
	if tool.Item.ArgumentsJSON != "" {
		t.Fatalf("outline ArgumentsJSON = %d bytes, want cleared", len(tool.Item.ArgumentsJSON))
	}
	if !tool.Item.BodyOmitted || tool.Item.BodyBytes != len(bigOutput()) {
		t.Fatalf("BodyOmitted/BodyBytes = %v/%d, want true/%d", tool.Item.BodyOmitted, tool.Item.BodyBytes, len(bigOutput()))
	}
	if tool.Item.OutlineMeta == nil || tool.Item.OutlineMeta.SummaryTarget != outlineReadPath {
		t.Fatalf("SummaryTarget = %+v, want the exact unclipped path", tool.Item.OutlineMeta)
	}
	if tool.Position.Entry == 0 {
		t.Fatal("outline candidate carries no position")
	}

	message := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool {
		return item.Type == "agentMessage" && item.BodyBytes == 17<<10
	})
	if len(message.Item.Text) > 512 || !message.Item.BodyOmitted {
		t.Fatalf("agentMessage outline Text = %d bytes, BodyOmitted = %v", len(message.Item.Text), message.Item.BodyOmitted)
	}
	if message.Item.BodyBytes != 17<<10 {
		t.Fatalf("agentMessage BodyBytes = %d, want %d", message.Item.BodyBytes, 17<<10)
	}

	full, err := x.Latest(10)
	if err != nil {
		t.Fatal(err)
	}
	fullTool := findOutlineCandidate(t, full, func(item appwire.ThreadItem) bool { return item.ToolName == "read_file" })
	if len(fullTool.Item.Output) != len(bigOutput()) {
		t.Fatalf("full read Output = %d bytes, want %d: outline storage leaked into full reads", len(fullTool.Item.Output), len(bigOutput()))
	}
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openIndex(t, path, DirFor(path))
	if reopened.outlines.buf != nil {
		t.Fatal("reopened outlines handle is buffered, want unbuffered after adopt")
	}
	again, err := reopened.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	reopenedTool := findOutlineCandidate(t, again, func(item appwire.ThreadItem) bool { return item.ToolName == "read_file" })
	if reopenedTool.Item.Output != "" || !reopenedTool.Item.BodyOmitted {
		t.Fatalf("reopened outline Output = %d bytes, BodyOmitted = %v", len(reopenedTool.Item.Output), reopenedTool.Item.BodyOmitted)
	}
}

func TestOutlineMatchesStripToOutline(t *testing.T) {
	path := writeOutlineFixture(t, outlineHeader(), outlineLines())
	x := openIndex(t, path, DirFor(path))
	window, err := x.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	outlined := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.ToolName == "read_file" })
	full, err := x.CandidateAt(*outlined.Item.Position)
	if err != nil {
		t.Fatal(err)
	}
	if full.Item.Type == "" {
		t.Fatal("CandidateAt(full) returned no item")
	}
	want := apptranscript.StripToOutline(full.Item)
	if outlined.Item.Output != want.Output || outlined.Item.ArgumentsJSON != want.ArgumentsJSON ||
		outlined.Item.BodyOmitted != want.BodyOmitted || outlined.Item.BodyBytes != want.BodyBytes {
		t.Fatalf("stored outline does not equal StripToOutline(full):\n got %+v\nwant %+v", outlined.Item, want)
	}
	if outlined.Item.OutlineMeta == nil || want.OutlineMeta == nil ||
		outlined.Item.OutlineMeta.SummaryTarget != want.OutlineMeta.SummaryTarget {
		t.Fatalf("OutlineMeta mismatch: got %+v want %+v", outlined.Item.OutlineMeta, want.OutlineMeta)
	}
}

// TestOutlineMatchesStripToOutlineForExecutionTurn covers the completion path
// of a new-format execution turn: its result entry completes the call through
// applyResults, not through the legacy call fold.
func TestOutlineMatchesStripToOutlineForExecutionTurn(t *testing.T) {
	lines := []fixtureLine{
		entryLine(opens("turn_exec_outline", schema.TurnSpanExecution, user("outline me"))),
		entryLine(inTurn("turn_exec_outline", at(assistant(text("working"), call("c1", "read_file", outlineCommandArguments())), 1))),
		entryLine(inTurn("turn_exec_outline", at(results(result("c1", "read_file", bigOutput())), 2))),
	}
	path := writeOutlineFixture(t, outlineHeader(), lines)
	x := openIndex(t, path, DirFor(path))
	window, err := x.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	outlined := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.ToolName == "read_file" })
	full, err := x.CandidateAt(*outlined.Item.Position)
	if err != nil {
		t.Fatal(err)
	}
	want := apptranscript.StripToOutline(full.Item)
	if outlined.Item.Output != want.Output || outlined.Item.ArgumentsJSON != want.ArgumentsJSON ||
		outlined.Item.BodyOmitted != want.BodyOmitted || outlined.Item.BodyBytes != want.BodyBytes {
		t.Fatalf("stored outline does not equal StripToOutline(full):\n got %+v\nwant %+v", outlined.Item, want)
	}
	if outlined.Item.OutlineMeta == nil || want.OutlineMeta == nil ||
		outlined.Item.OutlineMeta.SummaryTarget != want.OutlineMeta.SummaryTarget {
		t.Fatalf("OutlineMeta mismatch: got %+v want %+v", outlined.Item.OutlineMeta, want.OutlineMeta)
	}
}

func TestOutlineMatchesStripToOutlineAcrossTurnFormats(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []fixtureLine
	}{
		{name: "legacy turn", lines: outlineLines()},
		{name: "execution turn", lines: []fixtureLine{
			entryLine(opens("turn_exec_outline", schema.TurnSpanExecution, user("outline me"))),
			entryLine(inTurn("turn_exec_outline", at(assistant(text("working"), call("c1", "read_file", outlineCommandArguments())), 1))),
			entryLine(inTurn("turn_exec_outline", at(results(result("c1", "read_file", bigOutput())), 2))),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeOutlineFixture(t, outlineHeader(), tc.lines)
			x := openIndex(t, path, DirFor(path))
			window, err := x.Outline(10, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			outlined := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.ToolName == "read_file" })
			full, err := x.CandidateAt(*outlined.Item.Position)
			if err != nil {
				t.Fatal(err)
			}
			if full.Item.Type == "" {
				t.Fatal("CandidateAt(full) returned no item")
			}
			want := apptranscript.StripToOutline(full.Item)
			if outlined.Item.Output != want.Output || outlined.Item.ArgumentsJSON != want.ArgumentsJSON ||
				outlined.Item.BodyOmitted != want.BodyOmitted || outlined.Item.BodyBytes != want.BodyBytes {
				t.Fatalf("stored outline does not equal StripToOutline(full):\n got %+v\nwant %+v", outlined.Item, want)
			}
			if outlined.Item.OutlineMeta == nil || want.OutlineMeta == nil ||
				outlined.Item.OutlineMeta.SummaryTarget != want.OutlineMeta.SummaryTarget {
				t.Fatalf("OutlineMeta mismatch: got %+v want %+v", outlined.Item.OutlineMeta, want.OutlineMeta)
			}
		})
	}
}

func TestOutlineBeforeLimitAndBudget(t *testing.T) {
	lines := []fixtureLine{
		entryLine(user("one")),
		entryLine(assistant(text("two"))),
		entryLine(user("three")),
		entryLine(assistant(text("four"))),
	}
	path := writeOutlineFixture(t, outlineHeader(), lines)
	x := openIndex(t, path, DirFor(path))
	latest, err := x.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(latest.Candidates) != 4 {
		t.Fatalf("Outline candidates = %d, want 4", len(latest.Candidates))
	}
	last := latest.Candidates[len(latest.Candidates)-1]
	before, err := x.OutlineBefore(last.Position, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range before.Candidates {
		if candidate.Position.Entry >= last.Position.Entry {
			t.Fatalf("OutlineBefore returned position %+v at/after %+v", candidate.Position, last.Position)
		}
	}
	if len(before.Candidates) == 0 {
		t.Fatal("OutlineBefore returned no candidates")
	}

	limited, err := x.Outline(2, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited.Candidates) != 2 || !limited.HasOlder {
		t.Fatalf("limit 2: candidates = %d, HasOlder = %v", len(limited.Candidates), limited.HasOlder)
	}

	budgeted, err := x.Outline(1000, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(budgeted.Candidates) != 1 {
		t.Fatalf("byte budget 1: candidates = %d, want the always-served first item", len(budgeted.Candidates))
	}
}

func TestOutlineIncludesPreludeAndPendingFlush(t *testing.T) {
	header := outlineHeader()
	header.SystemPrompt = "You are Evener."
	lines := []fixtureLine{
		entryLine(user("talk")),
		entryLine(assistant(callRaw("k1", "communicate", `{message: "still pending"}`))),
	}
	path := writeOutlineFixture(t, header, lines)
	x := openIndex(t, path, DirFor(path))
	if !x.PendingCommunicate() {
		t.Fatal("PendingCommunicate = false, want true for an unpaired trailing communicate call")
	}
	window, err := x.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(window.Candidates) == 0 || window.Candidates[0].Item.Type != "systemMessage" {
		t.Fatalf("first outline candidate = %+v, want the stripped prelude systemMessage", window.Candidates)
	}
	last := window.Candidates[len(window.Candidates)-1]
	if !last.Item.EphemeralFlush {
		t.Fatalf("last outline candidate EphemeralFlush = false, want true: %+v", last.Item)
	}
	if last.Item.Type != "agentMessage" {
		t.Fatalf("flushed candidate type = %q, want agentMessage", last.Item.Type)
	}
}

func TestOutlineSinceDeltas(t *testing.T) {
	header := outlineHeader()
	initial := []fixtureLine{entryLine(at(user("first"), 1))}
	path := writeOutlineFixture(t, header, initial)
	x := openIndex(t, path, DirFor(path))
	held := x.meta.Length

	empty, fits, err := x.OutlineSince(held, 100, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !fits {
		t.Fatal("empty delta: fits = false")
	}
	if len(empty.Items) != 0 {
		t.Fatalf("empty delta items = %d", len(empty.Items))
	}

	next := at(assistant(text(strings.Repeat("n", 17<<10))), 2)
	appendBytes(t, path, encodeEntry(t, 2, next))
	catchUp(t, x)

	changes, fits, err := x.OutlineSince(held, 100, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !fits {
		t.Fatal("non-empty delta: fits = false")
	}
	if len(changes.Items) != 1 {
		t.Fatalf("non-empty delta items = %d, want 1", len(changes.Items))
	}
	item := changes.Items[0].Item
	if !item.BodyOmitted || len(item.Text) > 512 || item.BodyBytes != 17<<10 {
		t.Fatalf("delta item not stripped: Text = %d bytes, BodyOmitted = %v, BodyBytes = %d", len(item.Text), item.BodyOmitted, item.BodyBytes)
	}

	_, fits, err = x.OutlineSince(held, 100, 1)
	if err != nil {
		t.Fatal(err)
	}
	if fits {
		t.Fatal("byte-budget overflow: fits = true")
	}

	rewriteMetaField(t, DirFor(path), "updates_from", strconv.FormatInt(x.meta.Length, 10))
	_, fits, err = x.OutlineSince(0, 100, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if fits {
		t.Fatal("truncated update log: fits = true")
	}
}

func TestOutlineSinceRefusesWhileCommunicatePending(t *testing.T) {
	lines := []fixtureLine{
		entryLine(user("talk")),
		entryLine(assistant(callRaw("k1", "communicate", `{message: "pending"}`))),
	}
	path := writeOutlineFixture(t, outlineHeader(), lines)
	x := openIndex(t, path, DirFor(path))
	changes, fits, err := x.OutlineSince(0, 100, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if fits || len(changes.Items) != 0 || len(changes.Turns) != 0 {
		t.Fatalf("PendingCommunicate delta: fits = %v, changes = %+v", fits, changes)
	}
}

func TestOutlineReadAtCurrentBoundaryUsesStoredOutlines(t *testing.T) {
	path := writeOutlineFixture(t, outlineHeader(), outlineLines())
	x := openIndex(t, path, DirFor(path))
	err := x.ReadAt(x.meta.Length, func(snapshot *Snapshot) error {
		window, err := snapshot.Outline(10, 1<<20)
		if err != nil {
			return err
		}
		tool := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.ToolName == "read_file" })
		if tool.Item.Output != "" || !tool.Item.BodyOmitted {
			t.Fatalf("current-boundary outline Output = %d bytes, BodyOmitted = %v", len(tool.Item.Output), tool.Item.BodyOmitted)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOutlineReadAtSurgicalCutZeroesPostCutBodies(t *testing.T) {
	_, lines := func() (transcript.Header, [][]byte) {
		fx := fixture{name: "cut", header: outlineHeader(), lines: outlineLines()}
		h, encoded := fx.encode(t)
		return fx.header, append([][]byte{h}, encoded...)
	}()
	path := filepath.Join(t.TempDir(), "cut.transcript.jsonl")
	if err := os.WriteFile(path, bytes.Join(lines, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	// Cut after the assistant call entry, before the result that carries the
	// big output: the stored outline for the call no longer describes the cut.
	cut := int64(len(lines[0]) + len(lines[1]) + len(lines[2]))
	x := openIndex(t, path, DirFor(path))
	err := x.ReadAt(cut, func(snapshot *Snapshot) error {
		window, err := snapshot.Outline(10, 1<<20)
		if err != nil {
			return err
		}
		tool := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.ToolName == "read_file" })
		if tool.Item.Output != "" {
			t.Fatalf("cut outline Output = %d bytes, want no post-cut output leak", len(tool.Item.Output))
		}
		if tool.Item.BodyBytes >= len(bigOutput()) {
			t.Fatalf("cut BodyBytes = %d, want pre-cut body only (< %d); record.BodyBytes was not zeroed", tool.Item.BodyBytes, len(bigOutput()))
		}
		if tool.Item.OutlineMeta == nil || tool.Item.OutlineMeta.SummaryTarget != outlineReadPath {
			t.Fatalf("cut SummaryTarget = %+v", tool.Item.OutlineMeta)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOutlineReadAtFallbackWritesNothingToTheSidecar(t *testing.T) {
	// The suffix result consumes a communicate call that is still pending at
	// the cut, which the committed records cannot reproduce: the read takes
	// the private replay fallback even though the shared index already covers
	// the result.
	bigMessage := strings.Repeat("m", 17<<10)
	fx := fixture{name: "fallback", header: outlineHeader(), lines: []fixtureLine{
		entryLine(at(user("talk"), 1)),
		entryLine(at(assistant(text("hello"), call("k1", "communicate", `{"content":"hi"}`)), 2)),
		entryLine(at(assistant(text(bigMessage)), 3)),
		entryLine(at(results(result("k1", "communicate", "delivered")), 4)),
	}}
	path := writeFixture(t, fx)
	x := openIndex(t, path, DirFor(path))
	headerBytes, encoded := fx.encode(t)
	cut := int64(len(headerBytes) + len(encoded[0]) + len(encoded[1]) + len(encoded[2]))
	outlinesPath := filepath.Join(liveBuild(t, DirFor(path)), outlinesFile)
	before, err := os.Stat(outlinesPath)
	if err != nil {
		t.Fatal(err)
	}
	err = x.ReadAt(cut, func(snapshot *Snapshot) error {
		if !snapshot.PendingCommunicate() {
			t.Fatal("PendingCommunicate at the cut = false, want the deferred call reported")
		}
		if _, fits, err := snapshot.OutlineSince(0, 10, 1<<20); err != nil {
			return err
		} else if fits {
			t.Fatal("OutlineSince fits = true with a pending communicate at the cut")
		}
		window, err := snapshot.Outline(10, 1<<20)
		if err != nil {
			return err
		}
		message := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool {
			return item.Type == "agentMessage" && item.BodyOmitted
		})
		if len(message.Item.Text) >= len(bigMessage) {
			t.Fatalf("cut outline Text = %d bytes, want the oversized prefix item stripped", len(message.Item.Text))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(outlinesPath)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() {
		t.Fatalf("outlines file grew from %d to %d during a fallback replay; outlinesEnabled was not disabled", before.Size(), after.Size())
	}
}

func TestPendingOpenersDropSettledAndInterruptedCommands(t *testing.T) {
	t.Run("rejected communicate", func(t *testing.T) {
		rejected := result("k3", "communicate", "")
		rejected.ToolResult.IsError = true
		rejected.ToolResult.PrevalOnly = true
		path := writeOutlineFixture(t, outlineHeader(), []fixtureLine{
			entryLine(user("reject")),
			entryLine(assistant(callRaw("k3", "communicate", `{message: "bad"}`))),
			entryLine(results(rejected)),
		})
		x := openIndex(t, path, DirFor(path))
		if got := len(x.builder.pendingOpeners); got != 0 {
			t.Fatalf("pendingOpeners = %d after a rejected communicate, want 0", got)
		}
	})
	t.Run("interrupted execution call", func(t *testing.T) {
		path := writeOutlineFixture(t, outlineHeader(), []fixtureLine{
			entryLine(opens("turn_1", schema.TurnSpanExecution, at(user("run"), 1))),
			entryLine(inTurn("turn_1", at(assistant(call("c2", "shell", `{"cmd":"sleep 10"}`)), 2))),
			entryLine(completion("turn_1", schema.TurnCompleted, 3, 10)),
		})
		x := openIndex(t, path, DirFor(path))
		if got := len(x.builder.pendingOpeners); got != 0 {
			t.Fatalf("pendingOpeners = %d after an interrupted call, want 0", got)
		}
	})
}

func TestOutlineCommandProvenanceNamesOpenerItem(t *testing.T) {
	origin := &schema.ConversationOutputProvenance{Version: 1, InstanceID: "instance", RunGeneration: 7, RequestID: "actual-request", FrontierID: "actual-frontier"}
	args := json.RawMessage(`{"question":"original","padding":"` + strings.Repeat("p", 3<<10) + `"}`)
	call := schema.Turn{Format: schema.TurnFormatIdentity, Kind: schema.TurnAssistant, TurnID: "execution", TurnKind: schema.TurnSpanExecution, RoundID: "round", ConversationProvenance: origin,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "exact-call", Name: "ask_user", Arguments: args}}}}}
	toolState := `{"version":1,"questions":[` +
		`{"question":"one?","options":[{"label":"a","detail":"` + strings.Repeat("d", 800) + `"}]},` +
		`{"question":"two?","options":[{"label":"b","detail":"` + strings.Repeat("d", 800) + `"}]},` +
		`{"question":"three?","options":[{"label":"c","detail":"` + strings.Repeat("d", 800) + `"}]},` +
		`{"question":"four?","options":[{"label":"d","detail":"` + strings.Repeat("d", 800) + `"}]}]}`
	result := schema.Turn{Format: schema.TurnFormatIdentity, Kind: schema.TurnToolResults, TurnID: "execution", TurnKind: schema.TurnSpanExecution, RoundID: "round",
		Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "ask_user", ToolCallID: "exact-call", Content: "ack", ToolState: json.RawMessage(toolState)}}}}}
	resultLine := entryLine(result)
	resultLine.seq = 2
	fx := fixture{name: "provenance", header: outlineHeader(), lines: []fixtureLine{entryLine(call), resultLine}}
	writeOpener := func(t *testing.T) (string, []byte) {
		t.Helper()
		headerBytes, encoded := fx.encode(t)
		path := filepath.Join(t.TempDir(), "history.jsonl")
		if err := os.WriteFile(path, append(headerBytes, encoded[0]...), 0o600); err != nil {
			t.Fatal(err)
		}
		return path, encoded[1]
	}
	check := func(t *testing.T, x *Index, build string) {
		t.Helper()
		window, err := x.Outline(10, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		item := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.ToolName == "ask_user" }).Item
		if !item.BodyOmitted {
			t.Fatalf("%s: outline BodyOmitted = false, want the stored stripped command", build)
		}
		provenance := item.ConversationProvenance
		if provenance == nil || provenance.SourceItemID != item.ID || provenance.RequestID != origin.RequestID ||
			provenance.FrontierID != origin.FrontierID || provenance.RunGeneration != origin.RunGeneration {
			t.Fatalf("%s: outline provenance = %+v, item ID = %q", build, provenance, item.ID)
		}
	}

	t.Run("same build", func(t *testing.T) {
		path, resultEncoded := writeOpener(t)
		x := openIndex(t, path, DirFor(path))
		appendBytes(t, path, resultEncoded)
		catchUp(t, x)
		check(t, x, "same build")
	})

	t.Run("fresh extension", func(t *testing.T) {
		path, resultEncoded := writeOpener(t)
		x := openIndex(t, path, DirFor(path))
		if err := x.Close(); err != nil {
			t.Fatal(err)
		}
		appendBytes(t, path, resultEncoded)
		x = openIndex(t, path, DirFor(path))
		check(t, x, "fresh extension")
	})
}

func TestCandidatesAtReturnsFullItemsAndMissingPositions(t *testing.T) {
	path := writeOutlineFixture(t, outlineHeader(), outlineLines())
	x := openIndex(t, path, DirFor(path))
	full, err := x.Latest(10)
	if err != nil {
		t.Fatal(err)
	}
	tool := findOutlineCandidate(t, full, func(item appwire.ThreadItem) bool { return item.ToolName == "read_file" })
	missing := appwire.ThreadItemPosition{Entry: 99, Item: 0}
	candidates, missingPositions, err := x.CandidatesAt([]appwire.ThreadItemPosition{*tool.Item.Position, missing})
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 {
		t.Fatalf("CandidatesAt candidates = %d, want 1", len(candidates))
	}
	if len(candidates[0].Item.Output) != len(bigOutput()) {
		t.Fatalf("CandidatesAt Output = %d bytes, want the full %d", len(candidates[0].Item.Output), len(bigOutput()))
	}
	if len(missingPositions) != 1 || missingPositions[0] != missing {
		t.Fatalf("missingPositions = %+v, want [%+v]", missingPositions, missing)
	}
}

func TestChangedSinceAttachesMetaWithoutTruncatingBodies(t *testing.T) {
	header := outlineHeader()
	footerResult := result("c1", "shell", "command output\n[exit 3]")
	footerResult.ToolResult.ToolState = nil
	lines := []fixtureLine{
		entryLine(user("run")),
		entryLine(assistant(call("c1", "shell", `{"cmd":"false && echo done"}`))),
		entryLine(results(footerResult)),
	}
	path := writeOutlineFixture(t, header, lines)
	x := openIndex(t, path, DirFor(path))
	changes, err := x.ChangedSince(0)
	if err != nil {
		t.Fatal(err)
	}
	tool := findOutlineCandidate(t, Window{Candidates: changes.Items}, func(item appwire.ThreadItem) bool { return item.ToolName == "shell" })
	if tool.Item.ExitCode == nil || *tool.Item.ExitCode != 3 {
		t.Fatalf("ChangedSince ExitCode = %v, want promoted 3", tool.Item.ExitCode)
	}
	if tool.Item.Output != "command output\n[exit 3]" {
		t.Fatalf("ChangedSince Output was truncated to %q", tool.Item.Output)
	}
	if tool.Item.ArgumentsJSON == "" {
		t.Fatal("ChangedSince ArgumentsJSON was cleared")
	}
	if tool.Item.OutlineMeta == nil || tool.Item.OutlineMeta.SummaryTarget == "" {
		t.Fatalf("ChangedSince OutlineMeta = %+v", tool.Item.OutlineMeta)
	}
}

func TestOutlineStoredJSONIsValid(t *testing.T) {
	path := writeOutlineFixture(t, outlineHeader(), outlineLines())
	x := openIndex(t, path, DirFor(path))
	data, err := os.ReadFile(filepath.Join(liveBuild(t, DirFor(path)), outlinesFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		t.Fatal("outlines file is empty")
	}
	var record itemRecord
	found := false
	for slot := uint64(0); slot < x.items.n && !found; slot++ {
		buf, err := x.items.read(slot, 1)
		if err != nil {
			t.Fatal(err)
		}
		record = decodeItem(buf)
		found = record.Outline.Len > 0
	}
	if !found {
		t.Fatal("no item record carries an Outline reference")
	}
	stored, err := x.outlines.get(record.Outline)
	if err != nil {
		t.Fatal(err)
	}
	var item appwire.ThreadItem
	if err := json.Unmarshal(stored, &item); err != nil {
		t.Fatalf("stored outline is not valid JSON: %v", err)
	}
	if item.Type == "" {
		t.Fatal("stored outline has no item type")
	}
}

// storedOutlineItems decodes every outline the build stored.
func storedOutlineItems(t *testing.T, x *Index) []appwire.ThreadItem {
	t.Helper()
	var items []appwire.ThreadItem
	for slot := uint64(0); slot < x.items.n; slot++ {
		buf, err := x.items.read(slot, 1)
		if err != nil {
			t.Fatal(err)
		}
		record := decodeItem(buf)
		if record.Outline.Len == 0 {
			continue
		}
		data, err := x.outlines.get(record.Outline)
		if err != nil {
			t.Fatal(err)
		}
		var item appwire.ThreadItem
		if err := json.Unmarshal(data, &item); err != nil {
			t.Fatal(err)
		}
		items = append(items, item)
	}
	return items
}

func TestOutlineStoredRowsPassCandidateValidation(t *testing.T) {
	path := writeOutlineFixture(t, outlineHeader(), outlineLines())
	x := openIndex(t, path, DirFor(path))
	window, err := x.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := appitempaging.ValidateCandidates(window.Candidates); err != nil {
		t.Fatalf("outline window fails candidate validation: %v", err)
	}
	stored := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool {
		return item.Type == "agentMessage" && item.BodyOmitted
	})
	full, err := x.CandidateAt(*stored.Item.Position)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Item.TranscriptKey != full.Item.TranscriptKey {
		t.Fatalf("stored transcript key = %q, full counterpart = %q", stored.Item.TranscriptKey, full.Item.TranscriptKey)
	}
}

func TestOutlineByteBudgetKeepsNewestRows(t *testing.T) {
	lines := []fixtureLine{
		entryLine(user("one")),
		entryLine(assistant(text("two"))),
		entryLine(user("three")),
		entryLine(assistant(text("four"))),
	}
	path := writeOutlineFixture(t, outlineHeader(), lines)
	x := openIndex(t, path, DirFor(path))
	full, err := x.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Candidates) != 4 {
		t.Fatalf("full outline candidates = %d, want 4", len(full.Candidates))
	}
	budget := outlineJSONSize(full.Candidates[2].Item) + outlineJSONSize(full.Candidates[3].Item)
	window, err := x.Outline(10, budget)
	if err != nil {
		t.Fatal(err)
	}
	if len(window.Candidates) != 2 {
		t.Fatalf("budgeted outline candidates = %d, want the newest 2", len(window.Candidates))
	}
	for i := range window.Candidates {
		if window.Candidates[i].Position != full.Candidates[2+i].Position {
			t.Fatalf("budgeted candidate %d position = %+v, want %+v", i, window.Candidates[i].Position, full.Candidates[2+i].Position)
		}
	}
	if !window.HasOlder {
		t.Fatal("budgeted outline HasOlder = false, want true")
	}
	older, err := x.OutlineBefore(window.Candidates[0].Position, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(older.Candidates) != 2 || older.HasOlder {
		t.Fatalf("older page candidates = %d, HasOlder = %v, want 2/false", len(older.Candidates), older.HasOlder)
	}
}

func TestOutlineStoresCompletedCommandWithLargeOutput(t *testing.T) {
	lines := []fixtureLine{
		entryLine(at(user("read"), 1)),
		entryLine(at(assistant(call("c1", "read_file", `{"file_path":"/repo/a.go"}`)), 2)),
		entryLine(at(results(result("c1", "read_file", bigOutput())), 3)),
	}
	path := writeOutlineFixture(t, outlineHeader(), lines)
	x := openIndex(t, path, DirFor(path))
	found := false
	for _, item := range storedOutlineItems(t, x) {
		if item.ToolName != "read_file" {
			continue
		}
		found = true
		if item.Output != "" || !item.BodyOmitted || item.BodyBytes != len(bigOutput()) {
			t.Fatalf("stored read_file outline Output = %d, BodyOmitted = %v, BodyBytes = %d", len(item.Output), item.BodyOmitted, item.BodyBytes)
		}
	}
	if !found {
		t.Fatal("completed read_file with a large output has no stored outline")
	}
	window, err := x.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	outlined := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.ToolName == "read_file" })
	full, err := x.CandidateAt(*outlined.Item.Position)
	if err != nil {
		t.Fatal(err)
	}
	want := apptranscript.StripToOutline(full.Item)
	if outlined.Item.Output != want.Output || outlined.Item.BodyOmitted != want.BodyOmitted ||
		outlined.Item.BodyBytes != want.BodyBytes {
		t.Fatalf("stored outline does not equal StripToOutline(full):\n got %+v\nwant %+v", outlined.Item, want)
	}
}

func TestOutlineStoredCommandKeepsOpenerIdentity(t *testing.T) {
	lines := []fixtureLine{
		entryLine(opens("turn_1", schema.TurnSpanExecution, at(user("read"), 1))),
		entryLine(inTurn("turn_1", inRound(at(assistant(call("c1", "read_file", `{"file_path":"/repo/a.go"}`)), 2), "round_1"))),
		entryLine(inTurn("turn_1", at(results(result("c1", "read_file", bigOutput())), 3))),
	}
	path := writeOutlineFixture(t, outlineHeader(), lines)
	x := openIndex(t, path, DirFor(path))
	window, err := x.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	outlined := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool {
		return item.ToolName == "read_file"
	})
	full, err := x.CandidateAt(*outlined.Item.Position)
	if err != nil {
		t.Fatal(err)
	}
	if full.Item.CompletedAtEntry == 0 {
		t.Fatal("full command item carries no completion entry")
	}
	if outlined.Item.ID != full.Item.ID || outlined.Item.RoundID != full.Item.RoundID ||
		outlined.Item.CompletedAtEntry != full.Item.CompletedAtEntry {
		t.Fatalf("stored outline ID/RoundID/CompletedAtEntry = %q/%q/%d, full = %q/%q/%d",
			outlined.Item.ID, outlined.Item.RoundID, outlined.Item.CompletedAtEntry,
			full.Item.ID, full.Item.RoundID, full.Item.CompletedAtEntry)
	}
}

func TestOutlineLeavesSmallCommandsOnDemand(t *testing.T) {
	lines := []fixtureLine{
		entryLine(at(user("run"), 1)),
		entryLine(at(assistant(call("c1", "shell", `{"cmd":"ls"}`)), 2)),
		entryLine(at(results(result("c1", "shell", "ok")), 3)),
	}
	path := writeOutlineFixture(t, outlineHeader(), lines)
	x := openIndex(t, path, DirFor(path))
	for slot := uint64(0); slot < x.items.n; slot++ {
		buf, err := x.items.read(slot, 1)
		if err != nil {
			t.Fatal(err)
		}
		if record := decodeItem(buf); record.Outline.Len > 0 {
			t.Fatalf("small command record %d carries a stored outline", slot)
		}
	}
	window, err := x.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	tool := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.ToolName == "shell" })
	if tool.Item.Output != "ok" || tool.Item.BodyOmitted {
		t.Fatalf("inline command Output = %q, BodyOmitted = %v", tool.Item.Output, tool.Item.BodyOmitted)
	}
}

func TestOutlineInlineReasoningCarriesPreviewAndCount(t *testing.T) {
	thought := "first thought\nsecond **meaningful** line"
	lines := []fixtureLine{
		entryLine(at(user("think"), 1)),
		entryLine(at(assistant(thinking(thought)), 2)),
	}
	path := writeOutlineFixture(t, outlineHeader(), lines)
	x := openIndex(t, path, DirFor(path))
	window, err := x.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	item := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.Type == "reasoning" })
	if item.Item.BodyOmitted || item.Item.Text != thought {
		t.Fatalf("inline reasoning Text = %q, BodyOmitted = %v", item.Item.Text, item.Item.BodyOmitted)
	}
	if item.Item.OutlineMeta == nil {
		t.Fatal("OutlineMeta = nil, want thought preview and count")
	}
	if item.Item.OutlineMeta.ThoughtCharCount != utf8.RuneCountInString(thought) {
		t.Fatalf("ThoughtCharCount = %d, want %d", item.Item.OutlineMeta.ThoughtCharCount, utf8.RuneCountInString(thought))
	}
	if item.Item.OutlineMeta.ThoughtPreview != "second meaningful line" {
		t.Fatalf("ThoughtPreview = %q", item.Item.OutlineMeta.ThoughtPreview)
	}
}

func TestOutlineSinceChecksLimitBeforeProjecting(t *testing.T) {
	header := outlineHeader()
	initial := []fixtureLine{entryLine(at(user("first"), 1))}
	path := writeOutlineFixture(t, header, initial)
	x := openIndex(t, path, DirFor(path))
	held := x.meta.Length

	full := fixture{name: "growth", header: header, lines: []fixtureLine{
		entryLine(at(user("first"), 1)),
		entryLine(at(user("second"), 2)),
		entryLine(at(assistant(text("third")), 3)),
	}}
	headerBytes, encoded := full.encode(t)
	appendBytes(t, path, bytes.Join(encoded[1:], nil))
	catchUp(t, x)
	if err := os.Truncate(path, int64(len(headerBytes)+len(encoded[0]))); err != nil {
		t.Fatal(err)
	}

	changes, fits, err := x.OutlineSince(held, 1, 1<<20)
	if err != nil {
		t.Fatalf("OutlineSince projected bodies for a delta over the item limit: %v", err)
	}
	if fits || len(changes.Items) != 0 || len(changes.Turns) != 0 {
		t.Fatalf("over-limit delta: fits = %v, changes = %+v", fits, changes)
	}
}

func TestOutlineSinceUsesStoredSizesBeforeProjecting(t *testing.T) {
	header := outlineHeader()
	initial := []fixtureLine{entryLine(at(user("first"), 1))}
	path := writeOutlineFixture(t, header, initial)
	x := openIndex(t, path, DirFor(path))
	held := x.meta.Length

	full := fixture{name: "growth", header: header, lines: []fixtureLine{
		entryLine(at(user("first"), 1)),
		entryLine(at(assistant(text(strings.Repeat("n", 17<<10))), 2)),
	}}
	headerBytes, encoded := full.encode(t)
	appendBytes(t, path, encoded[1])
	catchUp(t, x)
	if err := os.Truncate(path, int64(len(headerBytes)+len(encoded[0]))); err != nil {
		t.Fatal(err)
	}

	changes, fits, err := x.OutlineSince(held, 100, 1)
	if err != nil {
		t.Fatalf("OutlineSince read a body before consulting its stored outline size: %v", err)
	}
	if fits || len(changes.Items) != 0 {
		t.Fatalf("over-budget delta: fits = %v, changes = %+v", fits, changes)
	}
}

func TestOutlineSinceRefusesDeltasBeyondLimitOrBudget(t *testing.T) {
	header := outlineHeader()
	initial := []fixtureLine{entryLine(at(user("first"), 1))}
	for _, tc := range []struct {
		name   string
		growth []fixtureLine
		limit  int
		budget int
	}{
		{
			name: "item limit",
			growth: []fixtureLine{
				entryLine(at(user("second"), 2)),
				entryLine(at(assistant(text("third")), 3)),
			},
			limit:  1,
			budget: 1 << 20,
		},
		{
			name:   "stored outline size budget",
			growth: []fixtureLine{entryLine(at(assistant(text(strings.Repeat("n", 17<<10))), 2))},
			limit:  100,
			budget: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeOutlineFixture(t, header, initial)
			x := openIndex(t, path, DirFor(path))
			held := x.meta.Length

			full := fixture{name: "growth", header: header, lines: append(append([]fixtureLine(nil), initial...), tc.growth...)}
			headerBytes, encoded := full.encode(t)
			appendBytes(t, path, bytes.Join(encoded[1:], nil))
			catchUp(t, x)
			if err := os.Truncate(path, int64(len(headerBytes)+len(encoded[0]))); err != nil {
				t.Fatal(err)
			}

			changes, fits, err := x.OutlineSince(held, tc.limit, tc.budget)
			if err != nil {
				t.Fatalf("OutlineSince projected bodies for an over-limit or over-budget delta: %v", err)
			}
			if fits || len(changes.Items) != 0 || len(changes.Turns) != 0 {
				t.Fatalf("over-limit or over-budget delta: fits = %v, changes = %+v", fits, changes)
			}
		})
	}
}

func TestOutlineSinceBudgetsChangedTurnSummaries(t *testing.T) {
	header := outlineHeader()
	initial := []fixtureLine{entryLine(at(user("first"), 1))}
	path := writeOutlineFixture(t, header, initial)
	x := openIndex(t, path, DirFor(path))
	held := x.meta.Length

	appendBytes(t, path, encodeEntry(t, 2, at(user("second"), 2)))
	catchUp(t, x)

	full, fits, err := x.OutlineSince(held, 100, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !fits || len(full.Items) == 0 || len(full.Turns) == 0 {
		t.Fatalf("full delta: fits = %v, items = %d, turns = %d", fits, len(full.Items), len(full.Turns))
	}
	itemData, err := json.Marshal(full.Items[0].Item)
	if err != nil {
		t.Fatal(err)
	}
	turnData, err := json.Marshal(full.Turns[0])
	if err != nil {
		t.Fatal(err)
	}
	budget := len(itemData) + len(turnData) - 1
	if budget <= len(itemData) {
		t.Fatalf("turn summary adds %d bytes, want a budget that separates items from items plus turns", len(turnData))
	}

	changes, fits, err := x.OutlineSince(held, 100, budget)
	if err != nil {
		t.Fatal(err)
	}
	if fits || len(changes.Items) != 0 || len(changes.Turns) != 0 {
		t.Fatalf("items plus turn summaries over budget: fits = %v, changes = %+v", fits, changes)
	}
}

// TestOutlineSinceBudgetsWirePayloadOnce covers a delta with many items in one
// turn: each positioned item and each changed turn summary rides the wire once,
// so the budget must not count the turn summary once per item.
func TestOutlineSinceBudgetsWirePayloadOnce(t *testing.T) {
	header := outlineHeader()
	initial := []fixtureLine{entryLine(at(user("first"), 1))}
	path := writeOutlineFixture(t, header, initial)
	x := openIndex(t, path, DirFor(path))
	held := x.meta.Length

	calls := make([]llm.ContentPart, 0, 12)
	for i := range 12 {
		calls = append(calls, call("c"+strconv.Itoa(i), "read_file", `{"file_path":"/repo/file`+strconv.Itoa(i)+`.go"}`))
	}
	appendBytes(t, path, encodeEntry(t, 2, at(user("second"), 2)))
	appendBytes(t, path, encodeEntry(t, 3, at(assistant(calls...), 3)))
	catchUp(t, x)

	full, fits, err := x.OutlineSince(held, 100, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !fits || len(full.Items) < 2 || len(full.Turns) == 0 {
		t.Fatalf("full delta: fits = %v, items = %d, turns = %d", fits, len(full.Items), len(full.Turns))
	}

	wireBytes := 0
	wrapperBytes := 0
	for _, candidate := range full.Items {
		data, err := json.Marshal(candidate.Item)
		if err != nil {
			t.Fatal(err)
		}
		wireBytes += len(data)
		data, err = json.Marshal(candidate)
		if err != nil {
			t.Fatal(err)
		}
		wrapperBytes += len(data)
	}
	for _, turn := range full.Turns {
		data, err := json.Marshal(turn)
		if err != nil {
			t.Fatal(err)
		}
		wireBytes += len(data)
		wrapperBytes += len(data)
	}
	if wrapperBytes <= wireBytes {
		t.Fatalf("wrapper bytes %d <= wire bytes %d, test needs a delta whose turn summaries ride more than once", wrapperBytes, wireBytes)
	}
	budget := wireBytes + (wrapperBytes-wireBytes)/2
	if budget <= wireBytes || budget >= wrapperBytes {
		t.Fatalf("budget %d does not separate wire bytes %d from wrapper bytes %d", budget, wireBytes, wrapperBytes)
	}

	changes, fits, err := x.OutlineSince(held, 100, budget)
	if err != nil {
		t.Fatal(err)
	}
	if !fits || len(changes.Items) != len(full.Items) || len(changes.Turns) != len(full.Turns) {
		t.Fatalf("wire-sized delta: fits = %v, items = %d, turns = %d, want %d/%d", fits, len(changes.Items), len(changes.Turns), len(full.Items), len(full.Turns))
	}
}
