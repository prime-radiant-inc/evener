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
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// missingOuterBraceWrite is an ordinary write_file call missing one outer brace.
const missingOuterBraceWrite = `{"file_path":"notes.txt","content":"hello"`

func writeFileFixture(raw string, settlement *llm.ContentPart) fixture {
	input := opens("turn_w", schema.TurnSpanExecution, user("write notes"))
	invocation := inTurn("turn_w", assistant(callRaw("write_1", "write_file", raw)))
	lines := []fixtureLine{entryLine(input), entryLine(invocation)}
	if settlement != nil {
		lines = append(lines, entryLine(inTurn("turn_w", results(*settlement))))
	}
	return fixture{header: transcript.Header{SessionID: "write"}, lines: lines}
}

func writeItem(t testing.TB, candidates []appitempaging.TranscriptItemCandidate) appwire.ThreadItem {
	t.Helper()
	for _, candidate := range candidates {
		if candidate.Item.CallID == "write_1" {
			return candidate.Item
		}
	}
	t.Fatal("no item for write_1")
	return appwire.ThreadItem{}
}

// watchDeliveryNotification is an oversized steering frame whose watch
// delivery failed. The outline row carries a warning header, and a build under
// the pre-fix projection stored the same frame's header as neutral.
func watchDeliveryNotification() string {
	frame := `<job-notification job_id="job_w" event="watch" job_type="watch" status="watch" reason="watch send failed: delivery_id=wd_w: child unreachable" output_bytes="0" watch_id="watch_w">
Job job_w watch.
</job-notification>
`
	return frame + strings.Repeat("w", 17<<10)
}

// notificationOutlineItem returns the outline row that carries notification
// headers, which only an oversized steering body with notification markup has.
func notificationOutlineItem(t testing.TB, candidates []appitempaging.TranscriptItemCandidate) appwire.ThreadItem {
	t.Helper()
	for _, candidate := range candidates {
		if meta := candidate.Item.OutlineMeta; meta != nil && len(meta.NotificationHeaders) > 0 {
			return candidate.Item
		}
	}
	t.Fatal("no notification outline item")
	return appwire.ThreadItem{}
}

// writtenSourceOf is the parse writtenSource (bodies.tsx) performs on
// argumentsJson: a content string is a source, anything else a receipt.
func writtenSourceOf(t testing.TB, item appwire.ThreadItem) (path, content string, ok bool) {
	t.Helper()
	var args struct {
		FilePath string  `json:"file_path"`
		Content  *string `json:"content"`
	}
	if err := json.Unmarshal([]byte(item.ArgumentsJSON), &args); err != nil || args.Content == nil {
		return "", "", false
	}
	return args.FilePath, *args.Content, true
}

func TestWriteFileSourceAppearsWhenTheResultIsAppended(t *testing.T) {
	fx := writeFileFixture(missingOuterBraceWrite, new(result("write_1", "write_file", "wrote 5 bytes to notes.txt")))
	path, lines := writeHeaderOnly(t, fx)
	appendBytes(t, path, lines[0])
	appendBytes(t, path, lines[1])
	x := openIndex(t, path, t.TempDir())
	catchUp(t, x)
	window, err := x.Latest(10)
	if err != nil {
		t.Fatal(err)
	}
	if running := writeItem(t, window.Candidates); running.Status != appwire.TurnStatusInProgress || running.ArgumentsJSON != missingOuterBraceWrite {
		t.Fatalf("in-progress write = %s", dump(running))
	}
	appendBytes(t, path, lines[2])
	catchUp(t, x)
	window, err = x.Latest(10)
	if err != nil {
		t.Fatal(err)
	}
	assertAllCandidates(t, x, path)
	settled := writeItem(t, window.Candidates)
	if path, content, ok := writtenSourceOf(t, settled); settled.Status != appwire.TurnStatusCompleted || !ok || path != "notes.txt" || content != "hello" {
		t.Fatalf("appended settled write = %s", dump(settled))
	}
	onDisk, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(onDisk, lines[1]) {
		t.Fatalf("recorded invocation line changed on disk: %v", err)
	}
}

func TestWriteFileArgumentsStayFaithfulOutsideRecoverableSuccess(t *testing.T) {
	failed := result("write_1", "write_file", "permission denied")
	failed.ToolResult.IsError = true
	success := result("write_1", "write_file", "wrote 0 bytes to notes.txt")
	for _, tc := range []struct {
		name       string
		raw        string
		settlement *llm.ContentPart
		interrupt  bool
		wantStatus string
		wantSource bool
	}{
		{"failed", missingOuterBraceWrite, &failed, false, appwire.TurnStatusFailed, false},
		{"in progress", missingOuterBraceWrite, nil, false, appwire.TurnStatusInProgress, false},
		{"interrupted", missingOuterBraceWrite, nil, true, appwire.TurnStatusInterrupted, false},
		{"missing content", `{"file_path":"notes.txt"`, &success, false, appwire.TurnStatusCompleted, false},
		{"valid empty", `{"file_path":"notes.txt","content":""}`, &success, false, appwire.TurnStatusCompleted, true},
		{"failed alias", `{"filename":"notes.txt","contents":"hello"}`, &failed, false, appwire.TurnStatusFailed, false},
		{"sourceless alias", `{"filename":"notes.txt"}`, &success, false, appwire.TurnStatusCompleted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := writeFileFixture(tc.raw, tc.settlement)
			if tc.interrupt {
				fx.lines = append(fx.lines, entryLine(completion("turn_w", schema.TurnInterrupted, 4, 10)))
			}
			item := writeItem(t, indexedCandidates(t, fx, -1))
			_, content, ok := writtenSourceOf(t, item)
			if item.Status != tc.wantStatus || item.ArgumentsJSON != tc.raw || ok != tc.wantSource || content == "hello" {
				t.Fatalf("status %s, argumentsJson %q show source %q ok %v; want %s, %q, source %v",
					item.Status, item.ArgumentsJSON, content, ok, tc.wantStatus, tc.raw, tc.wantSource)
			}
		})
	}
}

func TestWriteFileSourceAppearsForAcceptedAliases(t *testing.T) {
	settlement := new(result("write_1", "write_file", "wrote 5 bytes to notes.txt"))
	for _, tc := range []struct {
		name        string
		raw         string
		wantPath    string
		wantContent string
		wantIntent  string
	}{
		{"contents and filename", `{"filename":"notes.txt","contents":"hello"}`, "notes.txt", "hello", ""},
		{"contents and filepath", `{"filepath":"notes.txt","contents":"hello"}`, "notes.txt", "hello", ""},
		{"contents and path", `{"path":"notes.txt","contents":"hello"}`, "notes.txt", "hello", ""},
		{"empty contents", `{"filename":"notes.txt","contents":""}`, "notes.txt", "", ""},
		{"canonical wins over alias", `{"file_path":"notes.txt","content":"canonical","contents":"alias"}`, "notes.txt", "canonical", ""},
		{"literal and intent survive", `{"filename":"notes.txt","contents":"a<b>&c","intent":"write the note"}`, "notes.txt", "a<b>&c", "write the note"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := writeFileFixture(tc.raw, settlement)
			path, lines := writeHeaderOnly(t, fx)
			invocation := lines[1]
			for _, line := range lines {
				appendBytes(t, path, line)
			}
			x := openIndex(t, path, t.TempDir())
			catchUp(t, x)
			window, err := x.Latest(10)
			if err != nil {
				t.Fatal(err)
			}
			item := writeItem(t, window.Candidates)
			gotPath, gotContent, ok := writtenSourceOf(t, item)
			if item.Status != appwire.TurnStatusCompleted || !ok || gotPath != tc.wantPath || gotContent != tc.wantContent {
				t.Fatalf("settled alias write = %s", dump(item))
			}
			var extra struct {
				Intent string `json:"intent"`
			}
			if err := json.Unmarshal([]byte(item.ArgumentsJSON), &extra); err != nil || extra.Intent != tc.wantIntent {
				t.Fatalf("argumentsJson %q lost unrelated intent %q", item.ArgumentsJSON, tc.wantIntent)
			}
			onDisk, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(onDisk, invocation) {
				t.Fatalf("recorded invocation line changed on disk: %v", err)
			}
		})
	}
}

// TestOldWriteSummaryTargetOutlineIsNeverServed pins the projectionID bump: a
// sidecar built while a settled write_file's accepted aliases were not folded
// into its summary target still holds that old target in its stored outline,
// and a sidecar built before a failed watch delivery toned warning still holds
// a neutral header for it. The schema and record layout are unchanged, so only
// the projection name tells the builds apart; a handle must rebuild rather
// than serve the stale outline.
func TestOldWriteSummaryTargetOutlineIsNeverServed(t *testing.T) {
	contents := strings.Repeat("s", 3<<10)
	aliases := `{"filename":"notes.txt","contents":"` + contents + `"}`
	fx := writeFileFixture(aliases, new(result("write_1", "write_file", "wrote 3072 bytes to notes.txt")))
	fx.lines = append(fx.lines, entryLine(steering(watchDeliveryNotification())))
	path := writeFixture(t, fx)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	x := openIndex(t, path, dir)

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

	// A build under the current projection, then relabel it as the previous
	// projection and plant the outline that projection stored: the recorded
	// alias arguments, whose summary target was the tool name because that
	// build extracted no path from them.
	oldItem := full.Item
	oldItem.ArgumentsJSON = aliases
	old := apptranscript.StripToOutline(oldItem)
	// The alias arguments carry neither a file path nor a "content" byte
	// count, so that build's outline held only the tool-name target.
	old.OutlineMeta = &appwire.ThreadItemOutlineMeta{SummaryTarget: "write_file"}
	planted, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	// The old build kept the pre-fix neutral header for the failed delivery.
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
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	rewriteMetaField(t, dir, "projection",
		strconv.Quote("transcript-read-model-v19:"+schemaID+":format"+strconv.Itoa(formatVersion)))

	reopened := openIndex(t, path, dir)
	window, err := reopened.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	rebuiltNotification := notificationOutlineItem(t, window.Candidates)
	assertWatchDeliveryWarning(t, "rebuilt", rebuiltNotification.OutlineMeta)
	outlined = writeItem(t, window.Candidates)
	if outlined.OutlineMeta == nil || outlined.OutlineMeta.SummaryTarget != "notes.txt" {
		t.Fatalf("rebuilt outline target = %+v, want notes.txt", outlined.OutlineMeta)
	}
	if reopened.rebuilds != 1 {
		t.Fatalf("builds = %d, want the old-projection sidecar rebuilt, not served", reopened.rebuilds)
	}
	expanded, err := reopened.CandidateAt(*outlined.Position)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath, gotContent, ok := writtenSourceOf(t, expanded.Item); !ok || gotPath != "notes.txt" || gotContent != contents {
		t.Fatalf("expanded write = %s", dump(expanded.Item))
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, original) {
		t.Fatal("rebuild rewrote the authoritative transcript")
	}
}

func TestV22ProjectionSidecarRebuildsSkillOutlineTarget(t *testing.T) {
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
	path := writeFixture(t, fx)
	dir := t.TempDir()
	x := openIndex(t, path, dir)
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	rewriteMetaField(t, dir, "projection",
		strconv.Quote("transcript-read-model-v22:"+schemaID+":format"+strconv.Itoa(formatVersion)))

	reopened := openIndex(t, path, dir)
	if reopened.rebuilds != 1 {
		t.Fatalf("builds = %d, want the v22 sidecar rebuilt, not served", reopened.rebuilds)
	}
	window, err := reopened.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var item appwire.ThreadItem
	for _, candidate := range window.Candidates {
		if candidate.Item.CallID == "skill_1" {
			item = candidate.Item
			break
		}
	}
	if item.OutlineMeta == nil || item.OutlineMeta.SummaryTarget != "test-skill" || item.OutlineMeta.SummaryDetail != "checks.md" {
		t.Fatalf("rebuilt skill outline = %+v, want test-skill/checks.md", item.OutlineMeta)
	}
}

// TestV24ProjectionSidecarRebuildsShellBackgroundReceipt pins the v24 bump: a
// v23 sidecar stored a shell row's cleared output, losing the bounded receipt
// and job id a collapsed row resolves its job from, so opening it must rebuild
// rather than serve the stale outline.
func TestV24ProjectionSidecarRebuildsShellBackgroundReceipt(t *testing.T) {
	jobID := "job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5"
	output := strings.Repeat("working\n", 100) + "[running in background as " + jobID + "]\n13132 bytes"
	want := "[running in background as " + jobID + "]"
	fx := fixture{
		name:   "v23-shell-background-receipt",
		header: transcript.Header{SessionID: "v23-shell-background-receipt", CreatedAt: fixtureClock, ProfileID: "p", Model: "m"},
		lines: []fixtureLine{
			entryLine(opens("turn_bg", schema.TurnSpanExecution, user("start a job"))),
			entryLine(inTurn("turn_bg", assistant(callRaw("shell_bg", "shell", `{"command":"sleep 100"}`)))),
			entryLine(inTurn("turn_bg", results(result("shell_bg", "shell", output)))),
		},
	}
	path := writeFixture(t, fx)
	dir := t.TempDir()
	x := openIndex(t, path, dir)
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
	if stored.Output != want || !stored.BodyOmitted || stored.BodyBytes != len(output) {
		t.Fatalf("stored shell outline Output = %q, BodyOmitted = %v, BodyBytes = %d; want %q/%v/%d",
			stored.Output, stored.BodyOmitted, stored.BodyBytes, want, true, len(output))
	}
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	rewriteMetaField(t, dir, "projection",
		strconv.Quote("transcript-read-model-v23:"+schemaID+":format"+strconv.Itoa(formatVersion)))

	reopened := openIndex(t, path, dir)
	if reopened.rebuilds != 1 {
		t.Fatalf("builds = %d, want the v23 sidecar rebuilt, not served", reopened.rebuilds)
	}
	window, err := reopened.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	outlined := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool {
		return item.CallID == "shell_bg"
	}).Item
	if outlined.Output != want || !outlined.BodyOmitted || outlined.BodyBytes != len(output) {
		t.Fatalf("rebuilt shell outline Output = %q, BodyOmitted = %v, BodyBytes = %d; want %q/%v/%d",
			outlined.Output, outlined.BodyOmitted, outlined.BodyBytes, want, true, len(output))
	}
}

func TestV25ProjectionSidecarRebuildsReasoningThoughtPreview(t *testing.T) {
	lastLine := "Use ordinary_path_name here. " + strings.Repeat("x", 150)
	want := "Use ordinary_path_name here. " + strings.Repeat("x", 91) + "…"
	thought := strings.Repeat("earlier line\n", 50) + lastLine
	fx := fixture{
		name:   "v24-thought-preview",
		header: transcript.Header{SessionID: "v24-thought-preview", CreatedAt: fixtureClock, ProfileID: "p", Model: "m"},
		lines: []fixtureLine{
			entryLine(at(assistant(thinking(thought)), 1)),
		},
	}
	path := writeFixture(t, fx)
	dir := t.TempDir()
	x := openIndex(t, path, dir)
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
	if stored.OutlineMeta == nil || stored.OutlineMeta.ThoughtPreview != want ||
		stored.OutlineMeta.ThoughtCharCount != utf8.RuneCountInString(thought) {
		t.Fatalf("stored reasoning preview = %+v, want preview %q and count %d",
			stored.OutlineMeta, want, utf8.RuneCountInString(thought))
	}
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	rewriteMetaField(t, dir, "projection",
		strconv.Quote("transcript-read-model-v24:"+schemaID+":format"+strconv.Itoa(formatVersion)))

	reopened := openIndex(t, path, dir)
	if reopened.rebuilds != 1 {
		t.Fatalf("builds = %d, want the v24 sidecar rebuilt, not served", reopened.rebuilds)
	}
	window, err := reopened.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	outlined := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool {
		return item.Type == "reasoning"
	}).Item
	if outlined.OutlineMeta == nil || outlined.OutlineMeta.ThoughtPreview != want ||
		outlined.OutlineMeta.ThoughtCharCount != utf8.RuneCountInString(thought) {
		t.Fatalf("rebuilt reasoning preview = %+v, want preview %q and count %d",
			outlined.OutlineMeta, want, utf8.RuneCountInString(thought))
	}
}

// TestV26ProjectionSidecarRebuildsLegacySendAgent pins the v26 bump: a v25
// sidecar stored a job_send_message row without the agent its stripped state
// named, so opening it must rebuild rather than serve the stale outline.
func TestV26ProjectionSidecarRebuildsLegacySendAgent(t *testing.T) {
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
	path := writeFixture(t, fx)
	dir := t.TempDir()
	x := openIndex(t, path, dir)
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	rewriteMetaField(t, dir, "projection",
		strconv.Quote("transcript-read-model-v25:"+schemaID+":format"+strconv.Itoa(formatVersion)))

	reopened := openIndex(t, path, dir)
	if reopened.rebuilds != 1 {
		t.Fatalf("builds = %d, want the v25 sidecar rebuilt, not served", reopened.rebuilds)
	}
	window, err := reopened.Outline(10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	item := findOutlineCandidate(t, window, func(item appwire.ThreadItem) bool { return item.CallID == "send_1" }).Item
	if !item.BodyOmitted || item.OutlineMeta == nil || item.OutlineMeta.Delegate == nil ||
		item.OutlineMeta.Delegate.DelegateID != "dlg_7" || item.OutlineMeta.Delegate.TranscriptRef != "local:child" {
		t.Fatalf("rebuilt send outline = %+v (BodyOmitted %v), want its agent kept", item.OutlineMeta, item.BodyOmitted)
	}
}

// TestV27ProjectionSidecarRebuildsCallsCutOffBeforeAReopen pins the v27 bump:
// a v26 sidecar left the call its turn was awaiting at a reopen running for
// ever, so opening it must rebuild rather than serve that call.
func TestV27ProjectionSidecarRebuildsCallsCutOffBeforeAReopen(t *testing.T) {
	path := writeFixture(t, newFormatFixture(t, "calls cut off before a reopen"))
	dir := t.TempDir()
	if err := openIndex(t, path, dir).Close(); err != nil {
		t.Fatal(err)
	}
	rewriteMetaField(t, dir, "projection",
		strconv.Quote("transcript-read-model-v26:"+schemaID+":format"+strconv.Itoa(formatVersion)))

	if reopened := openIndex(t, path, dir); reopened.rebuilds != 1 {
		t.Fatalf("builds = %d, want the v26 sidecar rebuilt, not served", reopened.rebuilds)
	}
}

func assertWatchDeliveryWarning(t *testing.T, label string, meta *appwire.ThreadItemOutlineMeta) {
	t.Helper()
	if meta == nil || len(meta.NotificationHeaders) != 1 {
		t.Fatalf("%s notification outline = %+v", label, meta)
	}
	header := meta.NotificationHeaders[0]
	if header.Type != "watch" || header.Tone != "warning" {
		t.Fatalf("%s watch delivery header = %+v, want type watch tone warning", label, header)
	}
	if meta.RoutineNotification == nil || !*meta.RoutineNotification {
		t.Fatalf("%s routine flag = %v, want true", label, meta.RoutineNotification)
	}
}
