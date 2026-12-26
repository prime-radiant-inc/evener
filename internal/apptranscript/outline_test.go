package apptranscript

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
)

func bigText(prefix string, n int) string {
	return prefix + strings.Repeat("x", n)
}

func assertUTF8Within(t *testing.T, label, value string, limit int) {
	t.Helper()
	if len(value) > limit {
		t.Fatalf("%s = %d bytes, want <= %d", label, len(value), limit)
	}
	if !utf8.ValidString(value) {
		t.Fatalf("%s is not valid UTF-8: %q", label, value)
	}
}

func TestStripToOutlineKeepsSmallItemsInline(t *testing.T) {
	cases := []appwire.ThreadItem{
		{Type: "userMessage", ID: "u", Text: "hello"},
		{Type: "agentMessage", ID: "a", Text: "hi"},
		{Type: "reasoning", ID: "r", Text: "think"},
		{Type: "commandExecution", ID: "c", ToolName: "shell", ArgumentsJSON: `{"cmd":"ls"}`, Output: "ok", Raw: json.RawMessage(`{"exit_code":0}`)},
	}
	for _, item := range cases {
		got := StripToOutline(item)
		if got.BodyOmitted {
			t.Fatalf("%s: BodyOmitted = true, want false for a small body", item.Type)
		}
		if got.BodyBytes != 0 {
			t.Fatalf("%s: BodyBytes = %d, want 0 for a small body", item.Type, got.BodyBytes)
		}
		if got.Text != item.Text || got.Output != item.Output || got.ArgumentsJSON != item.ArgumentsJSON {
			t.Fatalf("%s: small body fields changed:\n got %+v\nwant %+v", item.Type, got, item)
		}
	}
}

func TestStripToOutlineAgentMessagePreviewAndFirstLine(t *testing.T) {
	line := "## Heading skipped"
	body := line + "\n\n   \n**First substantive line** with `code`\n" + bigText("tail ", 17<<10)
	item := appwire.ThreadItem{Type: "agentMessage", ID: "a", Text: body}
	got := StripToOutline(item)
	if !got.BodyOmitted || got.BodyBytes != len(body) {
		t.Fatalf("BodyOmitted/BodyBytes = %v/%d, want true/%d", got.BodyOmitted, got.BodyBytes, len(body))
	}
	assertUTF8Within(t, "preview", got.Text, 512)
	if !strings.HasPrefix(got.Text, "## Heading skipped") {
		t.Fatalf("preview does not retain the body prefix: %q", got.Text)
	}
	if got.OutlineMeta == nil {
		t.Fatal("OutlineMeta = nil, want FirstSubstantiveLine")
	}
	if got.OutlineMeta.FirstSubstantiveLine != "First substantive line with code" {
		t.Fatalf("FirstSubstantiveLine = %q", got.OutlineMeta.FirstSubstantiveLine)
	}
	if item.Text != body {
		t.Fatal("StripToOutline mutated its input")
	}
}

func TestStripToOutlineUTF8SafePreviews(t *testing.T) {
	// Pad so the 512-byte boundary falls inside a multibyte rune.
	body := strings.Repeat("x", 511) + strings.Repeat("é", 20) + bigText("tail ", 17<<10)
	agent := StripToOutline(appwire.ThreadItem{Type: "agentMessage", Text: body})
	assertUTF8Within(t, "agent preview", agent.Text, 512)

	reasoning := StripToOutline(appwire.ThreadItem{Type: "reasoning", Text: strings.Repeat("é", 400)})
	assertUTF8Within(t, "thought preview", reasoning.OutlineMeta.ThoughtPreview, 120*4)
	if !utf8.ValidString(reasoning.OutlineMeta.ThoughtPreview) {
		t.Fatal("ThoughtPreview is not valid UTF-8")
	}
}

func TestStripToOutlineReasoning(t *testing.T) {
	text := "first thought\n\nsecond paragraph\n" + bigText("filler ", 600) + "\n**last meaningful line** here\n"
	item := appwire.ThreadItem{Type: "reasoning", ID: "r", Text: text}
	got := StripToOutline(item)
	if got.Text != "" {
		t.Fatalf("Text = %q, want cleared", got.Text)
	}
	if !got.BodyOmitted || got.BodyBytes != len(text) {
		t.Fatalf("BodyOmitted/BodyBytes = %v/%d, want true/%d", got.BodyOmitted, got.BodyBytes, len(text))
	}
	if got.OutlineMeta == nil {
		t.Fatal("OutlineMeta = nil")
	}
	if got.OutlineMeta.ThoughtCharCount != utf8.RuneCountInString(text) {
		t.Fatalf("ThoughtCharCount = %d, want %d", got.OutlineMeta.ThoughtCharCount, utf8.RuneCountInString(text))
	}
	if got.OutlineMeta.ThoughtPreview != "last meaningful line here" {
		t.Fatalf("ThoughtPreview = %q", got.OutlineMeta.ThoughtPreview)
	}
}

func TestStripToOutlineInlineReasoningCarriesPreviewAndCount(t *testing.T) {
	text := "first thought\nsecond **meaningful** line\n"
	item := appwire.ThreadItem{Type: "reasoning", ID: "r", Text: text}
	got := StripToOutline(item)
	if got.BodyOmitted {
		t.Fatal("BodyOmitted = true, want false for an inline thought")
	}
	if got.Text != text {
		t.Fatalf("Text = %q, want %q", got.Text, text)
	}
	if got.OutlineMeta == nil {
		t.Fatal("OutlineMeta = nil")
	}
	if got.OutlineMeta.ThoughtCharCount != utf8.RuneCountInString(text) {
		t.Fatalf("ThoughtCharCount = %d, want %d", got.OutlineMeta.ThoughtCharCount, utf8.RuneCountInString(text))
	}
	if got.OutlineMeta.ThoughtPreview != "second meaningful line" {
		t.Fatalf("ThoughtPreview = %q", got.OutlineMeta.ThoughtPreview)
	}
}

func TestLastMeaningfulThoughtLineMatchesWebPlainMarkdown(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{"preserves identifiers", "Use ordinary_path_name here.", "Use ordinary_path_name here."},
		{"strips list emphasis and code", "## plan\n- **ship** `it`", "ship it"},
		{"strips emphasis", "__bold__ _em_", "bold em"},
		{"reads image alt", "![diagram](https://x/image_(1).png)", "diagram"},
		{"reads link label", "[docs](https://x/path_(1)/docs)", "docs"},
		{"strips blockquote list and checkbox", "> > - [ ] **task**", "task"},
		{"strips blockquote heading", "> ## heading", "heading"},
		{"keeps code and identifiers under heading", "## heading `code` ordinary_path_name", "heading code ordinary_path_name"},
		{"keeps code underscores and stars", "`ordinary_path_name *`", "ordinary_path_name *"},
		{"flattens markdown in image alt", "![**diagram**](https://x)", "diagram"},
		{"skips a closing fence", "intro\n```", "intro"},
		{"skips a language fence", "intro\n```go", "intro"},
		{"skips a tilde fence", "intro\n~~~", "intro"},
		{"skips a thematic break", "intro\n---", "intro"},
		{"skips a star thematic break", "intro\n***", "intro"},
		{"skips an underscore thematic break", "intro\n___", "intro"},
		{"skips a spaced thematic break", "intro\n- - -", "intro"},
		{"strips triple emphasis", "***Ship the fix***", "Ship the fix"},
		{"flattens nested emphasis", "**bold *italic***", "bold italic"},
		{"preserves escaped emphasis delimiter", `*a\*b*`, "a*b"},
		{"preserves unmatched emphasis markers", "a **** b", "a **** b"},
		{"strips triple underscore emphasis", "___lead___", "lead"},
		{"keeps indented code content", "    - item", "- item"},
		{"removes autolink brackets", "<https://x>", "https://x"},
		{"removes closing heading hashes", "## Plan ##", "Plan"},
		{"keeps heading list text", "# - item", "- item"},
		{"takes the last nonblank line", "first line\nsecond line\n  \nthird line", "third line"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := lastMeaningfulThoughtLine(tc.text); got != tc.want {
				t.Fatalf("lastMeaningfulThoughtLine(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

func TestLastMeaningfulThoughtLineClipsAt120WithEllipsis(t *testing.T) {
	exact := strings.Repeat("a", outlineThoughtPreviewLimit)
	if got := lastMeaningfulThoughtLine(exact); got != exact {
		t.Fatalf("exact-length preview was clipped: %q", got)
	}
	long := strings.Repeat("a", outlineThoughtPreviewLimit) + " extra"
	want := strings.Repeat("a", outlineThoughtPreviewLimit) + "…"
	if got := lastMeaningfulThoughtLine(long); got != want {
		t.Fatalf("clipped preview = %q, want %q", got, want)
	}
	withSpace := strings.Repeat("a", outlineThoughtPreviewLimit-1) + " extra"
	want = strings.Repeat("a", outlineThoughtPreviewLimit-1) + "…"
	if got := lastMeaningfulThoughtLine(withSpace); got != want {
		t.Fatalf("clipped preview = %q, want trailing space trimmed before %q", got, want)
	}
	unicodeText := strings.Repeat("🙂", outlineThoughtPreviewLimit) + " more"
	want = strings.Repeat("🙂", outlineThoughtPreviewLimit) + "…"
	if got := lastMeaningfulThoughtLine(unicodeText); got != want {
		t.Fatalf("clipped preview = %q, want %q", got, want)
	}
}

func TestStripToOutlineSystemMessageScaffolds(t *testing.T) {
	large := bigText("prompt ", 3<<10)
	for _, kind := range []appwire.ThreadItemEventKind{
		appwire.ThreadItemEventKindSystemPrompt,
		appwire.ThreadItemEventKindCompaction,
		appwire.ThreadItemEventKindContextCompaction,
		appwire.ThreadItemEventKindNotesContext,
	} {
		item := appwire.ThreadItem{Type: "systemMessage", EventKind: kind, Text: large}
		got := StripToOutline(item)
		if got.Text != "" {
			t.Fatalf("%s: Text not cleared", kind)
		}
		if !got.BodyOmitted || got.BodyBytes != len(large) {
			t.Fatalf("%s: BodyOmitted/BodyBytes = %v/%d", kind, got.BodyOmitted, got.BodyBytes)
		}
	}

	warning := StripToOutline(appwire.ThreadItem{Type: "systemMessage", EventKind: appwire.ThreadItemEventKindWarning, Text: large})
	assertUTF8Within(t, "warning preview", warning.Text, 512)
	if warning.Text == "" || !warning.BodyOmitted {
		t.Fatalf("warning preview = %q, BodyOmitted = %v", warning.Text, warning.BodyOmitted)
	}

	failure := StripToOutline(appwire.ThreadItem{Type: "systemMessage", EventKind: appwire.ThreadItemEventKindError, Text: large})
	if failure.OutlineMeta == nil || !failure.OutlineMeta.EchoesTurnError {
		t.Fatalf("failure EchoesTurnError = %+v", failure.OutlineMeta)
	}
}

func TestStripToOutlineSystemMessageRawClassifiers(t *testing.T) {
	raw := json.RawMessage(`{"memoryContext":{"scope":"personal","state":"current","truncated":true,"content":"` + strings.Repeat("y", 3<<10) + `"}}`)
	item := appwire.ThreadItem{Type: "systemMessage", EventKind: appwire.ThreadItemEventKindMemoryContext, Text: "memory", Raw: raw}
	got := StripToOutline(item)
	if !got.BodyOmitted {
		t.Fatal("BodyOmitted = false, want true after stripping oversized raw")
	}
	if len(got.Raw) > 2<<10 {
		t.Fatalf("Raw = %d bytes, want <= 2 KiB", len(got.Raw))
	}
	var decoded struct {
		MemoryContext struct {
			Scope     string `json:"scope"`
			State     string `json:"state"`
			Truncated bool   `json:"truncated"`
			Content   string `json:"content"`
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(got.Raw, &fields); err != nil {
		t.Fatalf("Raw does not decode: %v: %s", err, got.Raw)
	}
	if err := json.Unmarshal(fields["memoryContext"], &decoded.MemoryContext); err != nil {
		t.Fatalf("memoryContext does not decode: %v", err)
	}
	mc := decoded.MemoryContext
	if mc.Scope != "personal" || mc.State != "current" || !mc.Truncated || mc.Content != "" {
		t.Fatalf("memoryContext = %+v, want scope/state/truncated preserved and content cleared", mc)
	}

	warningRaw := json.RawMessage(`{"warning":{"code":"W1","title":"Careful","hint":"do not"}, "noise":"` + strings.Repeat("z", 3<<10) + `"}`)
	warning := StripToOutline(appwire.ThreadItem{Type: "systemMessage", EventKind: appwire.ThreadItemEventKindWarning, Text: "warn", Raw: warningRaw})
	var warn struct {
		Warning struct {
			Code  string `json:"code"`
			Title string `json:"title"`
			Hint  string `json:"hint"`
		} `json:"warning"`
	}
	if err := json.Unmarshal(warning.Raw, &warn); err != nil {
		t.Fatalf("warning Raw does not decode: %v: %s", err, warning.Raw)
	}
	if warn.Warning.Code != "W1" || warn.Warning.Title != "Careful" || warn.Warning.Hint != "do not" {
		t.Fatalf("warning raw = %+v", warn.Warning)
	}
}

func TestStripToOutlineQuietYieldCommentary(t *testing.T) {
	item := appwire.ThreadItem{
		Type:      "systemMessage",
		EventKind: appwire.ThreadItemEventKindQuietYield,
		Text:      "quiet",
		Raw:       json.RawMessage(`{"commentary":"a longer remark"}`),
	}
	got := ExtractOutlineMeta(item)
	if got == nil || !got.HasQuietYieldCommentary {
		t.Fatalf("HasQuietYieldCommentary = %+v", got)
	}
}

func TestStripToOutlineSteeringNotifications(t *testing.T) {
	text := "<job-notification job_id=\"job_1\" intent=\"Build finished\" status=\"completed\" exit_code=\"0\">done</job-notification>\n" +
		"<delegate-notification delegate_id=\"dlg_1\" name=\"scout\" status=\"failed\">bad</delegate-notification>\n" +
		bigText("prose ", 17<<10)
	item := appwire.ThreadItem{Type: "steering", Text: text}
	got := StripToOutline(item)
	if !got.BodyOmitted || got.BodyBytes != len(text) {
		t.Fatalf("BodyOmitted/BodyBytes = %v/%d", got.BodyOmitted, got.BodyBytes)
	}
	if got.OutlineMeta == nil || got.OutlineMeta.RoutineNotification == nil || *got.OutlineMeta.RoutineNotification {
		t.Fatalf("RoutineNotification = %+v, want false with a failed notification present", got.OutlineMeta)
	}
	headers := got.OutlineMeta.NotificationHeaders
	if len(headers) != 2 {
		t.Fatalf("len(NotificationHeaders) = %d, want 2: %+v", len(headers), headers)
	}
	if headers[0].Type != "job" || headers[0].Title != "Build finished" || headers[0].Tone != "success" {
		t.Fatalf("job header = %+v", headers[0])
	}
	if headers[1].Type != "delegate" || headers[1].Tone != "error" {
		t.Fatalf("delegate header = %+v", headers[1])
	}
	if strings.Contains(got.Text, "<job-notification") {
		t.Fatalf("preview retained XML notification markup: %q", got.Text)
	}
	assertUTF8Within(t, "steering preview", got.Text, 512)

	routineOnly := "<job-notification job_id=\"job_2\" intent=\"Build finished\" status=\"completed\" exit_code=\"0\">done</job-notification>\n" +
		bigText("prose ", 17<<10)
	routineGot := StripToOutline(appwire.ThreadItem{Type: "steering", Text: routineOnly})
	if routineGot.OutlineMeta == nil || routineGot.OutlineMeta.RoutineNotification == nil || !*routineGot.OutlineMeta.RoutineNotification {
		t.Fatalf("success-only RoutineNotification = %+v, want true", routineGot.OutlineMeta)
	}

	plain := bigText("plain steering prose ", 17<<10)
	plainGot := StripToOutline(appwire.ThreadItem{Type: "steering", Text: plain})
	if plainGot.OutlineMeta != nil && plainGot.OutlineMeta.RoutineNotification != nil {
		t.Fatalf("plain prose RoutineNotification = %v, want nil", *plainGot.OutlineMeta.RoutineNotification)
	}
	if len(plainGot.Text) == 0 || strings.HasPrefix(plainGot.Text, "<") {
		t.Fatalf("plain steering preview = %q", plainGot.Text)
	}
}

// TestExtractOutlineMetaRecordedWatchDeliveries pins the outline classifier
// against the daemon's own recorded notification frames: a watch-send delivery
// and a job-targeted watch that reports the watched job's nonzero exit are
// watch notifications, while an unwatched failed job and a failed or exhausted
// delegate report keep their error tone.
func TestExtractOutlineMetaRecordedWatchDeliveries(t *testing.T) {
	raw, err := os.ReadFile("../../agent/testdata/notificationwire/steering.json")
	if err != nil {
		t.Fatalf("read notification wire fixture: %v", err)
	}
	var records []struct {
		Case string             `json:"case"`
		Item appwire.ThreadItem `json:"item"`
	}
	if err := json.Unmarshal(raw, &records); err != nil {
		t.Fatalf("decode notification wire fixture: %v", err)
	}
	byCase := make(map[string]appwire.ThreadItem, len(records))
	for _, rec := range records {
		byCase[rec.Case] = rec.Item
	}
	for _, tc := range []struct {
		name        string
		wantType    string
		wantTone    string
		wantRoutine bool
	}{
		{name: "job-watch-send", wantType: "watch", wantTone: "neutral", wantRoutine: true},
		{name: "job-watch-exit-nonzero", wantType: "watch", wantTone: "neutral", wantRoutine: true},
		// A failed delivery is a warning on the notification card, and the
		// outline header must classify it the same way without clearing the
		// routine flag: only an error tone marks a notification as failed.
		{name: "job-watch-send-failed", wantType: "watch", wantTone: "warning", wantRoutine: true},
		{name: "job-watch-output-dropped", wantType: "watch", wantTone: "warning", wantRoutine: true},
		{name: "job-watch-attach-scan-skipped", wantType: "watch", wantTone: "warning", wantRoutine: true},
		{name: "job-watch-child-unreachable", wantType: "watch", wantTone: "warning", wantRoutine: true},
		{name: "job-watch-runaway-dropped", wantType: "watch", wantTone: "warning", wantRoutine: true},
		// The drain's fallback for an unreachable failed child is a job frame:
		// its own failed status keeps the error tone and the routine flag
		// clear, matching the clients' failed outcome.
		{name: "job-record-child-unreachable-failed", wantType: "job", wantTone: "error", wantRoutine: false},
		{name: "job-shell-completed", wantType: "job", wantTone: "success", wantRoutine: true},
		{name: "job-shell-failed", wantType: "job", wantTone: "error", wantRoutine: false},
		{name: "delegate-failed-unnamed", wantType: "delegate", wantTone: "error", wantRoutine: false},
		{name: "delegate-exhausted", wantType: "delegate", wantTone: "error", wantRoutine: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item, ok := byCase[tc.name]
			if !ok {
				t.Fatalf("fixture %q missing", tc.name)
			}
			meta := ExtractOutlineMeta(item)
			if meta == nil || len(meta.NotificationHeaders) != 1 || meta.RoutineNotification == nil {
				t.Fatalf("NotificationHeaders/RoutineNotification = %+v", meta)
			}
			header := meta.NotificationHeaders[0]
			if header.Type != tc.wantType || header.Tone != tc.wantTone {
				t.Fatalf("header = %+v, want type %q tone %q", header, tc.wantType, tc.wantTone)
			}
			if *meta.RoutineNotification != tc.wantRoutine {
				t.Fatalf("RoutineNotification = %v, want %v", *meta.RoutineNotification, tc.wantRoutine)
			}
		})
	}
}

func TestStripToOutlineCommandArgumentsAndOutput(t *testing.T) {
	longPath := "/workspace/" + strings.Repeat("deep/", 120) + "file.go"
	args := `{"file_path":"` + longPath + `","offset":1,"limit":40}`
	args += strings.Repeat(" ", 3<<10) // force > 2 KiB without changing the path value
	item := appwire.ThreadItem{
		Type:          "commandExecution",
		ID:            "c1",
		ToolName:      "read_file",
		CallID:        "call_1",
		Description:   "Read a file",
		ArgumentsJSON: args,
		Output:        bigText("line\n", 2<<10),
		Raw:           json.RawMessage(`{"noise":"` + strings.Repeat("r", 3<<10) + `"}`),
		Status:        appwire.TurnStatusCompleted,
	}
	got := StripToOutline(item)
	if got.Description != item.Description {
		t.Fatalf("Description = %q, want preserved", got.Description)
	}
	if got.ArgumentsJSON != "" {
		t.Fatalf("ArgumentsJSON = %d bytes, want cleared", len(got.ArgumentsJSON))
	}
	if got.Output != "" {
		t.Fatalf("Output = %d bytes, want cleared", len(got.Output))
	}
	if len(got.Raw) != 0 {
		t.Fatalf("Raw = %d bytes, want cleared", len(got.Raw))
	}
	if !got.BodyOmitted {
		t.Fatal("BodyOmitted = false")
	}
	if got.BodyBytes != len(args) {
		t.Fatalf("BodyBytes = %d, want %d (largest original body)", got.BodyBytes, len(args))
	}
	if got.OutlineMeta == nil {
		t.Fatal("OutlineMeta = nil")
	}
	if got.OutlineMeta.SummaryTarget != longPath {
		t.Fatalf("SummaryTarget = %d bytes, want the exact %d-byte path", len(got.OutlineMeta.SummaryTarget), len(longPath))
	}
	if got.OutlineMeta.SummaryDetail == "" {
		t.Fatal("SummaryDetail is empty for read_file")
	}
	if got.CallID != "call_1" {
		t.Fatal("scalar fields were not preserved")
	}
}

func TestStripToOutlineShellPreservesBoundedBackgroundReceipt(t *testing.T) {
	body := bigText("working\n", 2<<10)
	cases := []struct {
		name   string
		tool   string
		output string
		want   string
	}{
		{
			name:   "direct background receipt",
			tool:   "shell",
			output: body + "[running in background as job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5]\n13132 bytes",
			want:   "[running in background as job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5]",
		},
		{
			name:   "promoted foreground wait receipt",
			tool:   "exec_command",
			output: body + `[the foreground wait ended after 2s · read_transcript(transcript_ref="job:job_prom_wait") · completion arrives by notification — do not relaunch or poll · still running as job_prom_wait]`,
			want:   "[still running as job_prom_wait]",
		},
		{
			name:   "run_shell_command background receipt",
			tool:   "run_shell_command",
			output: body + "[running in background as job_run_shell_1]",
			want:   "[running in background as job_run_shell_1]",
		},
		{
			name:   "foreground footer after decoy receipt states no job",
			tool:   "shell",
			output: body + "[running in background as job_decoy]\nmore output\n[exit 0]",
			want:   "",
		},
		{
			name:   "non-shell tool never keeps a receipt",
			tool:   "read_file",
			output: body + "[running in background as job_not_shell]",
			want:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := appwire.ThreadItem{
				Type:          "commandExecution",
				ID:            "c1",
				ToolName:      tc.tool,
				ArgumentsJSON: `{"command":"sleep 100"}`,
				Output:        tc.output,
				Status:        appwire.TurnStatusCompleted,
			}
			got := StripToOutline(item)
			if got.Output != tc.want {
				t.Fatalf("Output = %q, want %q", got.Output, tc.want)
			}
			if !got.BodyOmitted {
				t.Fatal("BodyOmitted = false, want true for stripped output")
			}
			if got.BodyBytes != len(tc.output) {
				t.Fatalf("BodyBytes = %d, want original output size %d", got.BodyBytes, len(tc.output))
			}
			if item.Output != tc.output {
				t.Fatal("StripToOutline mutated its input")
			}
		})
	}
}

func TestStripToOutlineShortSkillAndMemoryTargets(t *testing.T) {
	request := func(fields map[string]any) string {
		fields["intent"] = strings.Repeat("i", 2200)
		encoded, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	for _, tc := range []struct {
		name       string
		tool       string
		args       string
		wantTarget string
		wantDetail string
	}{
		{"read file control", "read_file", request(map[string]any{"file_path": "note.md"}), "note.md", ""},
		{"skill activation", "use_skill", request(map[string]any{"skill_name": "test-skill", "doc": "checks.md"}), "test-skill", "checks.md"},
		{"memory read", "memory_read", request(map[string]any{"scope": "project", "file_path": "note.md"}), "project/note.md", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := StripToOutline(appwire.ThreadItem{
				Type:          "commandExecution",
				ToolName:      tc.tool,
				ArgumentsJSON: tc.args,
				Status:        appwire.TurnStatusCompleted,
			})
			if !got.BodyOmitted || got.ArgumentsJSON != "" {
				t.Fatalf("outline stripped=%t args=%d, want body omitted and arguments cleared", got.BodyOmitted, len(got.ArgumentsJSON))
			}
			if got.OutlineMeta == nil {
				t.Fatal("OutlineMeta = nil")
			}
			if got.OutlineMeta.SummaryTarget != tc.wantTarget || got.OutlineMeta.SummaryDetail != tc.wantDetail {
				t.Fatalf("outline target/detail = %q/%q, want %q/%q", got.OutlineMeta.SummaryTarget, got.OutlineMeta.SummaryDetail, tc.wantTarget, tc.wantDetail)
			}
		})
	}
}

// TestStripToOutlineAskUser covers the ask_user outline: the question list and
// shorthand preserve multi-select, option details and reasoning, inline
// arguments stay attached within the larger ask_user limit, and option text
// falls back to the historical detail key only when description is absent.
func TestStripToOutlineAskUser(t *testing.T) {
	for _, tc := range []struct {
		name            string
		args            map[string]any
		wantBodyOmitted bool
		wantArgsKept    bool
		want            []appwire.OutlineAskUserQuestion
	}{
		{
			name: "keeps_larger_arguments",
			args: map[string]any{
				"questions": []map[string]any{
					{
						"header":   "Deploy",
						"question": "Ship it?",
						"options":  []map[string]string{{"label": "Yes"}, {"label": "No"}},
					},
					map[string]any{"header": "Notify", "question": "Tell the team?"},
				},
				"padding": strings.Repeat("p", 3<<10),
			},
			wantArgsKept: true,
			want: []appwire.OutlineAskUserQuestion{
				{
					Header:        "Deploy",
					Question:      "Ship it?",
					OptionLabels:  []string{"Yes", "No"},
					OptionDetails: []string{"", ""},
				},
				{Header: "Notify", Question: "Tell the team?"},
			},
		},
		{
			name: "keeps_multi_select",
			args: map[string]any{
				"questions": []map[string]any{
					{
						"header":       "Pick",
						"question":     "Which ones?",
						"multi_select": true,
						"options":      []map[string]string{{"label": "A"}, {"label": "B"}},
					},
				},
				"padding": strings.Repeat("p", 17<<10),
			},
			wantBodyOmitted: true,
			want: []appwire.OutlineAskUserQuestion{
				{
					Header:        "Pick",
					Question:      "Which ones?",
					OptionLabels:  []string{"A", "B"},
					OptionDetails: []string{"", ""},
					MultiSelect:   true,
				},
			},
		},
		{
			name: "normalizes_shorthand",
			args: map[string]any{
				"header":       "Pick",
				"question":     "Which ones?",
				"multi_select": true,
				"options":      []map[string]string{{"label": "A"}, {"label": "B"}},
				"padding":      strings.Repeat("p", 17<<10),
			},
			wantBodyOmitted: true,
			want: []appwire.OutlineAskUserQuestion{
				{
					Header:        "Pick",
					Question:      "Which ones?",
					OptionLabels:  []string{"A", "B"},
					OptionDetails: []string{"", ""},
					MultiSelect:   true,
				},
			},
		},
		{
			name: "keeps_option_details_and_reasoning",
			args: map[string]any{
				"questions": []map[string]any{
					{
						"header":        "Pick",
						"question":      "Which ones?",
						"multi_select":  true,
						"why":           "It changes the plan.",
						"if_unanswered": "Assume A.",
						"options": []map[string]string{
							{"label": "A", "description": "The first option."},
							{"label": "B", "description": "The second option."},
						},
					},
				},
				"padding": strings.Repeat("p", 17<<10),
			},
			wantBodyOmitted: true,
			want: []appwire.OutlineAskUserQuestion{
				{
					Header:        "Pick",
					Question:      "Which ones?",
					OptionLabels:  []string{"A", "B"},
					OptionDetails: []string{"The first option.", "The second option."},
					MultiSelect:   true,
					Why:           "It changes the plan.",
					IfUnanswered:  "Assume A.",
				},
			},
		},
		{
			name: "reads_legacy_detail_key",
			args: map[string]any{
				"questions": []map[string]any{
					{
						"question": "Which ones?",
						"options": []map[string]string{
							{"label": "A", "detail": "The first option."},
							{"label": "B", "detail": "The second option."},
						},
					},
				},
			},
			want: []appwire.OutlineAskUserQuestion{
				{
					Question:      "Which ones?",
					OptionLabels:  []string{"A", "B"},
					OptionDetails: []string{"The first option.", "The second option."},
				},
			},
		},
		{
			name: "blank_description_wins_over_legacy_detail",
			args: map[string]any{
				"questions": []map[string]any{
					{
						"question": "Which ones?",
						"options": []map[string]string{
							{"label": "A", "description": "", "detail": "legacy"},
							{"label": "B", "detail": "legacy only"},
						},
					},
				},
			},
			want: []appwire.OutlineAskUserQuestion{
				{
					Question:      "Which ones?",
					OptionLabels:  []string{"A", "B"},
					OptionDetails: []string{"", "legacy only"},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			got := StripToOutline(appwire.ThreadItem{
				Type:          "commandExecution",
				ToolName:      "ask_user",
				ArgumentsJSON: string(encoded),
			})
			if got.BodyOmitted != tc.wantBodyOmitted {
				t.Fatalf("BodyOmitted = %v, want %v", got.BodyOmitted, tc.wantBodyOmitted)
			}
			if tc.wantArgsKept && got.ArgumentsJSON != string(encoded) {
				t.Fatalf("ask_user arguments were stripped at %d bytes", len(encoded))
			}
			if got.OutlineMeta == nil || got.OutlineMeta.AskUser == nil {
				t.Fatalf("AskUser meta = %+v", got.OutlineMeta)
			}
			if !reflect.DeepEqual(got.OutlineMeta.AskUser.Questions, tc.want) {
				t.Fatalf("AskUser questions = %+v, want %+v", got.OutlineMeta.AskUser.Questions, tc.want)
			}
		})
	}
}

func TestStripToOutlinePromotesLegacyExitCode(t *testing.T) {
	for _, output := range []string{"some output\n[exit 3]", "some output\n[exit 0 · output windowed to 40 lines]"} {
		item := appwire.ThreadItem{Type: "commandExecution", ToolName: "shell", Output: output}
		got := StripToOutline(item)
		if got.ExitCode == nil {
			t.Fatalf("output %q: ExitCode = nil", output)
		}
		want := int64(3)
		if strings.Contains(output, "[exit 0") {
			want = 0
		}
		if *got.ExitCode != want {
			t.Fatalf("output %q: ExitCode = %d, want %d", output, *got.ExitCode, want)
		}
	}
}

func TestStripToOutlineBinaryAndImages(t *testing.T) {
	item := appwire.ThreadItem{
		Type:          "commandExecution",
		ToolName:      "read_file",
		ArgumentsJSON: `{"file_path":"shot.png"}`,
		Output:        "[image: image/png, base64 data follows]\n",
	}
	got := StripToOutline(item)
	if got.OutlineMeta == nil || got.OutlineMeta.BinaryPayloadKind != "image" {
		t.Fatalf("BinaryPayloadKind = %+v", got.OutlineMeta)
	}

	shell := appwire.ThreadItem{
		Type:     "commandExecution",
		ToolName: "shell",
		Output:   "wrote /tmp/a.png and /tmp/b.JPEG\n",
	}
	got = StripToOutline(shell)
	if got.OutlineMeta == nil || len(got.OutlineMeta.OutputImagePaths) != 2 {
		t.Fatalf("OutputImagePaths = %+v", got.OutlineMeta)
	}
	if got.OutlineMeta.OutputImagePaths[0] != "/tmp/a.png" || got.OutlineMeta.OutputImagePaths[1] != "/tmp/b.JPEG" {
		t.Fatalf("OutputImagePaths = %v", got.OutlineMeta.OutputImagePaths)
	}

	quoted := appwire.ThreadItem{
		Type:     "commandExecution",
		ToolName: "shell",
		Output:   "wrote \"reports/build chart.png\"\n",
	}
	got = StripToOutline(quoted)
	if got.OutlineMeta == nil || len(got.OutlineMeta.OutputImagePaths) != 1 ||
		got.OutlineMeta.OutputImagePaths[0] != "reports/build chart.png" {
		t.Fatalf("quoted OutputImagePaths = %+v", got.OutlineMeta)
	}

	// Only shell, exec, and patch results name images the call produced. A
	// file or search tool that merely mentions an image path in its result
	// keeps the file-argument preview it already had and advertises no output
	// image of its own.
	cases := []struct {
		tool string
		args string
		out  string
		tgt  string
		want []string
	}{
		{"read_file", `{"file_path":"docs/guide.md"}`, "See ![shot](docs/screenshot.png) for the result.\n", "docs/guide.md", nil},
		{"write_file", `{"file_path":"docs/guide.md","content":"x"}`, "wrote 1 byte to docs/guide.md (docs/screenshot.png)\n", "docs/guide.md", nil},
		{"edit_file", `{"file_path":"docs/guide.md","old_string":"a","new_string":"b"}`, "edited docs/guide.md -> docs/screenshot.png\n", "docs/guide.md", nil},
		{"grep", `{"pattern":"screenshot"}`, "docs/guide.md:3: docs/screenshot.png\n", `"screenshot"`, nil},
		{"web_fetch", `{"url":"https://example.test/guide"}`, "<img src=\"/img/hero.png\">\n", "https://example.test/guide", nil},
		{"exec_command", `{"command":"cp fixture.png plot.png"}`, "created plot.png\n", "cp fixture.png plot.png", []string{"plot.png"}},
		{"run_shell_command", `{"cmd":"cp fixture.png plot.png\nls"}`, "created plot.png\n", "cp fixture.png plot.png", []string{"plot.png"}},
		{"shell", `{}`, "created plot.png\n", "", []string{"plot.png"}},
		{"apply_patch", `{"patch":"*** Begin Patch\n*** Add File: plot.txt\n+x\n*** End Patch"}`, "wrote docs/chart.png\n", "plot.txt", []string{"docs/chart.png"}},
	}
	for _, m := range cases {
		row := StripToOutline(appwire.ThreadItem{
			Type:          "commandExecution",
			ToolName:      m.tool,
			ArgumentsJSON: m.args,
			Output:        m.out,
		})
		if row.OutlineMeta == nil {
			t.Fatalf("%s OutlineMeta = nil", m.tool)
		}
		if !slices.Equal(row.OutlineMeta.OutputImagePaths, m.want) {
			t.Fatalf("%s OutputImagePaths = %v, want %v", m.tool, row.OutlineMeta.OutputImagePaths, m.want)
		}
		if row.OutlineMeta.SummaryTarget != m.tgt {
			t.Fatalf("%s SummaryTarget = %q, want %q", m.tool, row.OutlineMeta.SummaryTarget, m.tgt)
		}
	}
}

// TestExtractOutlineMetaTaskList covers the task_list outline: the mutation
// bit, the summary named by the last operation, and the auto-started and
// unchanged-active cases that both recorded markers and legacy snapshots
// expose.
func TestExtractOutlineMetaTaskList(t *testing.T) {
	for _, tc := range []struct {
		name          string
		args          string
		raw           json.RawMessage
		checkMutation bool
		wantMutation  bool
		wantSummary   string
	}{
		{
			name:          "add names new task",
			args:          `{"add":[{"description":"Write tests","status":"in_progress"}]}`,
			checkMutation: true,
			wantMutation:  true,
			wantSummary:   "Write tests",
		},
		{
			name:        "update names recorded task",
			args:        `{"update":[{"id":1,"notes":"Reproduced in 3 of 20 runs.","status":"in_progress"}]}`,
			raw:         json.RawMessage(`[{"id":1,"description":"Reproduce the settle race","status":"in_progress"},{"id":2,"description":"Order the drain before settle","status":"open"}]`),
			wantSummary: "Reproduce the settle race · in_progress",
		},
		{
			name:        "update folds to auto-started task",
			args:        `{"update":[{"id":1,"notes":"Reproduced in 3 of 20 runs.","status":"done"}]}`,
			raw:         json.RawMessage(`[{"id":1,"description":"Reproduce the settle race","status":"done"},{"id":2,"description":"Order the drain before settle","status":"in_progress"},{"id":3,"description":"Run the race detector again","status":"open"}]`),
			wantSummary: "Order the drain before settle · in_progress",
		},
		{
			name:        "last addition wins",
			args:        `{"add":[{"description":"Reproduce the settle race"},{"description":"Order the drain before settle"},{"description":"Run the race detector again"}]}`,
			wantSummary: "Run the race detector again",
		},
		{
			name:        "update follows add",
			args:        `{"add":[{"description":"First add"}],"update":[{"id":1,"status":"done"}]}`,
			raw:         json.RawMessage(`[{"id":1,"description":"Existing task","status":"in_progress"},{"id":2,"description":"Next task","status":"open"}]`),
			wantSummary: "Existing task · done",
		},
		{
			name:        "add-only ignores unchanged active task",
			args:        `{"add":[{"description":"First follow-up"},{"description":"Second follow-up"}]}`,
			raw:         json.RawMessage(`[{"id":1,"description":"Active task","status":"in_progress","started":false}]`),
			wantSummary: "Second follow-up",
		},
		{
			name:        "recorded auto-start wins",
			args:        `{"update":[{"id":1,"status":"done"}]}`,
			raw:         json.RawMessage(`[{"id":1,"description":"Active task","status":"done","settled":true},{"id":2,"description":"Next task","status":"in_progress","started":true}]`),
			wantSummary: "Next task · in_progress",
		},
		{
			name:        "legacy snapshot falls back to auto-start",
			args:        `{"update":[{"id":1,"status":"done"}]}`,
			raw:         json.RawMessage(`[{"id":1,"description":"Active task","status":"done"},{"id":2,"description":"Next task","status":"in_progress"}]`),
			wantSummary: "Next task · in_progress",
		},
		{
			name:        "reasserted active task leaves update summary",
			args:        `{"update":[{"id":1,"status":"done"}]}`,
			raw:         json.RawMessage(`[{"id":1,"description":"Active task","status":"done","settled":true},{"id":2,"description":"Already active","status":"in_progress","started":false}]`),
			wantSummary: "Active task · done",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := ExtractOutlineMeta(appwire.ThreadItem{
				Type:          "commandExecution",
				ToolName:      "task_list",
				ArgumentsJSON: tc.args,
				Raw:           tc.raw,
			})
			if meta == nil {
				t.Fatal("OutlineMeta = nil")
			}
			if tc.checkMutation {
				if meta.TaskMutation == nil || *meta.TaskMutation != tc.wantMutation {
					t.Fatalf("TaskMutation = %v, want %v", meta.TaskMutation, tc.wantMutation)
				}
			}
			if meta.TaskSummary != tc.wantSummary {
				t.Fatalf("TaskSummary = %q, want %q", meta.TaskSummary, tc.wantSummary)
			}
		})
	}
}

// TestExtractOutlineMetaJobWatch covers the job_watch outline: list counts,
// single-watch summaries, the summary-only clear result, and pending/missing
// inspect records.
func TestExtractOutlineMetaJobWatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        string
		raw         json.RawMessage
		wantRecords []appwire.OutlineWatchRecord
		wantSummary string
		wantHasBody bool
	}{
		{
			name: "list and recent records",
			raw:  json.RawMessage(`{"watches":[{"watch_id":"w1","watching":true,"source":"shell","condition":"output_match: done","deliveries":2}],"recent_watches":[{"watch_id":"w0","source":"shell","end_reason":"fired"}]}`),
			wantRecords: []appwire.OutlineWatchRecord{
				{ID: "w1", State: "watching", Source: "shell", Condition: "output_match: done", Deliveries: 2},
				{ID: "w0", State: "ended", Source: "shell", EndReason: "fired"},
			},
			wantSummary: "1 active · 1 ended",
			wantHasBody: true,
		},
		{
			name: "create result record",
			args: `{"source":"job_1","output_match":"done"}`,
			raw:  json.RawMessage(`{"watch_id":"w2","source":"job_1","watching":true,"output_match":"done"}`),
			wantRecords: []appwire.OutlineWatchRecord{
				{ID: "w2", State: "watching", Source: "job_1", Condition: "output_match: done"},
			},
			wantSummary: "w2 · watching",
			wantHasBody: true,
		},
		{
			name: "list counts two active",
			args: `{"operation":"list"}`,
			raw:  json.RawMessage(`{"watches":[{"watch_id":"w1","source":"self","watching":true},{"watch_id":"w2","source":"self","watching":true}],"count":2}`),
			wantRecords: []appwire.OutlineWatchRecord{
				{ID: "w1", State: "watching", Source: "self"},
				{ID: "w2", State: "watching", Source: "self"},
			},
			wantSummary: "2 active",
			wantHasBody: true,
		},
		{
			name: "list counts ended",
			args: `{"operation":"list"}`,
			raw:  json.RawMessage(`{"watches":[],"recent_watches":[{"watch_id":"w0","source":"self","end_reason":"fired"}]}`),
			wantRecords: []appwire.OutlineWatchRecord{
				{ID: "w0", State: "ended", Source: "self", EndReason: "fired"},
			},
			wantSummary: "0 active · 1 ended",
			wantHasBody: true,
		},
		{
			name: "inspect names watch state",
			args: `{"operation":"inspect","watch_id":"w1"}`,
			raw:  json.RawMessage(`{"watch_id":"w1","source":"self","watching":true,"deliveries":1}`),
			wantRecords: []appwire.OutlineWatchRecord{
				{ID: "w1", State: "watching", Source: "self", Deliveries: 1},
			},
			wantSummary: "w1 · watching",
			wantHasBody: true,
		},
		{
			name: "clear names watch state",
			args: `{"operation":"clear","watch_id":"w1"}`,
			raw:  json.RawMessage(`{"watch_id":"w1","source":"self","watching":false,"replaced_existing":false,"fired":false}`),
			wantRecords: []appwire.OutlineWatchRecord{
				{ID: "w1", State: "cleared", Source: "self"},
			},
			wantSummary: "w1 · cleared",
			wantHasBody: false,
		},
		{
			name: "clear keeps summary only",
			args: `{"operation":"clear","watch_id":"watch_1"}`,
			raw:  json.RawMessage(`{"watch_id":"watch_1","source":"self","watching":false,"replaced_existing":false,"fired":false}`),
			wantRecords: []appwire.OutlineWatchRecord{
				{ID: "watch_1", State: "cleared", Source: "self"},
			},
			wantSummary: "watch_1 · cleared",
			wantHasBody: false,
		},
		{
			name: "list keeps body",
			args: `{"operation":"list"}`,
			raw:  json.RawMessage(`{"watches":[{"watch_id":"watch_1","watching":true,"source":"self"}]}`),
			wantRecords: []appwire.OutlineWatchRecord{
				{ID: "watch_1", State: "watching", Source: "self"},
			},
			wantSummary: "1 active",
			wantHasBody: true,
		},
		{
			name: "inspect keeps body",
			args: `{"operation":"inspect","watch_id":"watch_1"}`,
			raw:  json.RawMessage(`{"watch_id":"watch_1","source":"self","watching":true,"deliveries":1}`),
			wantRecords: []appwire.OutlineWatchRecord{
				{ID: "watch_1", State: "watching", Source: "self", Deliveries: 1},
			},
			wantSummary: "watch_1 · watching",
			wantHasBody: true,
		},
		{
			name: "inspect miss is missing",
			raw:  json.RawMessage(`{"watch_id":"w9","watching":false}`),
			wantRecords: []appwire.OutlineWatchRecord{
				{ID: "w9", State: "missing"},
			},
			wantSummary: "w9 · missing",
			wantHasBody: true,
		},
		{
			name: "inspect pending",
			raw:  json.RawMessage(`{"watch_id":"w10","watching":false,"source":"job_1"}`),
			wantRecords: []appwire.OutlineWatchRecord{
				{ID: "w10", State: "pending", Source: "job_1"},
			},
			wantSummary: "w10 · pending",
			wantHasBody: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := ExtractOutlineMeta(appwire.ThreadItem{
				Type:          "commandExecution",
				ToolName:      "job_watch",
				ArgumentsJSON: tc.args,
				Raw:           tc.raw,
			})
			if meta == nil {
				t.Fatal("OutlineMeta = nil")
			}
			if !reflect.DeepEqual(meta.WatchRecords, tc.wantRecords) {
				t.Fatalf("WatchRecords = %+v, want %+v", meta.WatchRecords, tc.wantRecords)
			}
			if meta.WatchSummary != tc.wantSummary {
				t.Fatalf("WatchSummary = %q, want %q", meta.WatchSummary, tc.wantSummary)
			}
			if meta.WatchHasBody == nil || *meta.WatchHasBody != tc.wantHasBody {
				t.Fatalf("WatchHasBody = %v, want %v", meta.WatchHasBody, tc.wantHasBody)
			}
		})
	}
}

// TestExtractOutlineMetaCommandSummaries covers the outline summary target
// and detail of edit_file, read_file, list_dir, web_fetch, grep and glob,
// including the strip paths that retain the extracted metadata.
func TestExtractOutlineMetaCommandSummaries(t *testing.T) {
	pagedOutput := strings.Repeat("entry.go\t1\n", 80) +
		"\n\n2 entries (offset 0) \u2014 more with list_dir(offset=2)\nWalk stopped at 3 entries (total unenumerated)."
	webOutput := `{"answer":"` + strings.Repeat("The release notes list three fixes. ", 40) +
		`","content_type":"text/html","raw_file":"/tmp/evener/web/release-notes.html","size_bytes":48213,"url":"https://example.com/release-notes"}`
	for _, tc := range []struct {
		name              string
		tool              string
		args              string
		output            string
		status            string
		wantTarget        string
		wantDetail        string
		checkDetail       bool
		strip             bool
		wantArgsCleared   bool
		wantOutputCleared bool
	}{
		{
			name:            "edit_file edits replacement",
			tool:            "edit_file",
			args:            `{"file_path":"/repo/a.go","edits":[{"old_string":"a\nb","new_string":"a\nc\nd"}],"padding":"` + strings.Repeat("p", 3<<10) + `"}`,
			wantTarget:      "/repo/a.go",
			wantDetail:      "+3 -2",
			checkDetail:     true,
			strip:           true,
			wantArgsCleared: true,
		},
		{
			name:        "edit_file top-level replacement",
			tool:        "edit_file",
			args:        `{"file_path":"/repo/a.go","old_string":"one","new_string":"one\ntwo"}`,
			wantTarget:  "/repo/a.go",
			wantDetail:  "+2 -1",
			checkDetail: true,
		},
		{
			name:        "read_file numbered rows",
			tool:        "read_file",
			args:        `{"file_path":"agent/tree.go","limit":2,"offset":2}`,
			output:      "2\t\n3\tfunc settle() {}\n\n[lines 2-3/3 (EOF)]",
			wantTarget:  "agent/tree.go",
			wantDetail:  "lines 2-3",
			checkDetail: true,
		},
		{
			name:        "list_dir simple",
			tool:        "list_dir",
			args:        `{"path":"agent"}`,
			output:      "drain_test.go\t14\ntree.go\t32\ntree_test.go\t39\n\n3 entries",
			wantTarget:  "agent",
			wantDetail:  "3 entries",
			checkDetail: true,
		},
		{
			name:              "list_dir paged",
			tool:              "list_dir",
			args:              `{"path":"agent"}`,
			output:            pagedOutput,
			wantTarget:        "agent",
			wantDetail:        "2 entries",
			checkDetail:       true,
			strip:             true,
			wantOutputCleared: true,
		},
		{
			name:        "list_dir empty",
			tool:        "list_dir",
			args:        `{"path":"agent"}`,
			output:      "0 entries",
			wantTarget:  "agent",
			wantDetail:  "0 entries",
			checkDetail: true,
		},
		{
			name:        "list_dir unfooted",
			tool:        "list_dir",
			args:        `{"path":"agent"}`,
			output:      "a.go\nb.go\nc.go",
			wantTarget:  "agent",
			wantDetail:  "3 entries",
			checkDetail: true,
		},
		{
			name:              "web_fetch recorded size",
			tool:              "web_fetch",
			args:              `{"url":"https://example.com/release-notes"}`,
			output:            webOutput,
			wantTarget:        "https://example.com/release-notes",
			wantDetail:        "48213 bytes",
			checkDetail:       true,
			strip:             true,
			wantOutputCleared: true,
		},
		{
			name:        "web_fetch fallback size",
			tool:        "web_fetch",
			args:        `{"url":"https://example.com/a"}`,
			output:      "short page",
			wantTarget:  "https://example.com/a",
			wantDetail:  "10 bytes",
			checkDetail: true,
		},
		{
			name:        "grep excludes truncation note",
			tool:        "grep",
			args:        `{"pattern":"package agent"}`,
			output:      "1:package agent\n\n[results truncated at 1; raise head_limit for more]",
			wantTarget:  "\"package agent\"",
			wantDetail:  "1 hit",
			checkDetail: true,
		},
		{
			name:        "glob excludes exclusion note",
			tool:        "glob",
			args:        `{"pattern":"*.go"}`,
			output:      "\n\n0 matches after excluding gitignored paths",
			wantTarget:  "*.go",
			wantDetail:  "",
			checkDetail: true,
		},
		{
			name:       "write_file with truncated arguments",
			tool:       "write_file",
			args:       `{"file_path":"agent/tr`,
			status:     appwire.TurnStatusFailed,
			wantTarget: "",
		},
		{
			name:       "read_file with no arguments",
			tool:       "read_file",
			args:       "",
			status:     appwire.TurnStatusFailed,
			wantTarget: "",
		},
		{
			name:       "edit_file with unreadable patch",
			tool:       "edit_file",
			args:       `{"patch":"*** Begin Patch\n*** Add File: `,
			status:     appwire.TurnStatusFailed,
			wantTarget: "",
		},
		{
			name:       "write_file whose path is the tool name",
			tool:       "write_file",
			args:       `{"file_path":"write_file"}`,
			status:     appwire.TurnStatusFailed,
			wantTarget: "write_file",
		},
		{
			name:       "read_file names its file",
			tool:       "read_file",
			args:       `{"file_path":"agent/tree.go"}`,
			status:     appwire.TurnStatusFailed,
			wantTarget: "agent/tree.go",
		},
		{
			name:            "stripped file tool keeps no tool name target",
			tool:            "write_file",
			args:            `{"contents":"` + strings.Repeat("c", 3<<10),
			output:          "unexpected end of JSON input",
			status:          appwire.TurnStatusFailed,
			wantTarget:      "",
			strip:           true,
			wantArgsCleared: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := appwire.ThreadItem{
				Type:          "commandExecution",
				ToolName:      tc.tool,
				ArgumentsJSON: tc.args,
				Output:        tc.output,
				Status:        tc.status,
			}
			meta := ExtractOutlineMeta(item)
			target, detail := "", ""
			if meta != nil {
				target, detail = meta.SummaryTarget, meta.SummaryDetail
			}
			if target != tc.wantTarget {
				t.Fatalf("SummaryTarget = %q, want %q", target, tc.wantTarget)
			}
			if tc.checkDetail && detail != tc.wantDetail {
				t.Fatalf("SummaryDetail = %q, want %q", detail, tc.wantDetail)
			}
			if !tc.strip {
				return
			}
			stripped := StripToOutline(item)
			if tc.wantArgsCleared && stripped.ArgumentsJSON != "" {
				t.Fatalf("stripped ArgumentsJSON = %d bytes, want cleared", len(stripped.ArgumentsJSON))
			}
			if tc.wantOutputCleared && stripped.Output != "" {
				t.Fatalf("stripped Output = %d bytes, want cleared", len(stripped.Output))
			}
			strippedTarget, strippedDetail := "", ""
			if stripped.OutlineMeta != nil {
				strippedTarget, strippedDetail = stripped.OutlineMeta.SummaryTarget, stripped.OutlineMeta.SummaryDetail
			}
			if strippedTarget != tc.wantTarget {
				t.Fatalf("stripped SummaryTarget = %q, want %q", strippedTarget, tc.wantTarget)
			}
			if tc.checkDetail && strippedDetail != tc.wantDetail {
				t.Fatalf("stripped SummaryDetail = %q, want %q", strippedDetail, tc.wantDetail)
			}
		})
	}
}

func TestExtractOutlineMetaWatchConditionFromCreateResult(t *testing.T) {
	item := appwire.ThreadItem{
		Type:          "commandExecution",
		ToolName:      "job_watch",
		ArgumentsJSON: `{"source":"session","events":["assistant.tool"],"every":3,"event_filter":{"tool_name":"shell","status":"error"}}`,
		Raw:           json.RawMessage(`{"watch_id":"w1","source":"session","watching":true,"events":["assistant.tool"],"every":3,"event_filter":{"tool_name":"shell","status":"error"}}`),
	}
	meta := ExtractOutlineMeta(item)
	if meta == nil || len(meta.WatchRecords) != 1 {
		t.Fatalf("WatchRecords = %+v", meta)
	}
	condition := meta.WatchRecords[0].Condition
	for _, want := range []string{"events: [assistant.tool]", "every 3", "tool_name=shell", "status=error"} {
		if !strings.Contains(condition, want) {
			t.Fatalf("Condition = %q, want it to contain %q", condition, want)
		}
	}

	progress := appwire.ThreadItem{
		Type:          "commandExecution",
		ToolName:      "job_watch",
		ArgumentsJSON: `{"source":"job_1","progress_interval_ms":5000}`,
		Raw:           json.RawMessage(`{"watch_id":"w2","source":"job_1","watching":true,"progress_interval_ms":5000}`),
	}
	meta = ExtractOutlineMeta(progress)
	if meta == nil || len(meta.WatchRecords) != 1 || meta.WatchRecords[0].Condition != "progress_interval_ms: 5000" {
		t.Fatalf("progress watch record = %+v", meta)
	}
}

// A single-file tool's summary target is a workspace path only when the
// call's arguments named one. A call whose arguments the daemon could not
// read leaves the target absent instead of naming the tool, which a client
// would otherwise offer to open.
// An outlined row of a failed file call whose stripped arguments named no
// file carries no summary target either.
func TestExtractOutlineMetaTaskCardVisibilityAndSummary(t *testing.T) {
	largeNote := strings.Repeat("n", 4096)
	inProgress := json.RawMessage(`[{"id":1,"description":"Ship it","status":"in_progress","started":true}]`)
	reasserted := json.RawMessage(`[{"id":1,"description":"Ship it","status":"in_progress","started":false}]`)
	settledReasserted := json.RawMessage(`[{"id":1,"description":"Ship it","status":"done","settled":false}]`)
	open := json.RawMessage(`[{"id":1,"description":"Ship it","status":"open"}]`)
	autoAdvance := json.RawMessage(`[{"id":1,"description":"Ship it","status":"done","settled":true},{"id":2,"description":"Next task","status":"in_progress","started":true}]`)
	cases := []struct {
		name        string
		args        string
		raw         json.RawMessage
		wantVisible bool
		wantDetail  string
	}{
		{
			name:        "real status change",
			args:        `{"update":[{"id":1,"status":"in_progress","notes":"` + largeNote + `"}]}`,
			raw:         inProgress,
			wantVisible: true,
			wantDetail:  "→ Ship it",
		},
		{
			name:        "status reassertion with large note",
			args:        `{"update":[{"id":1,"status":"in_progress","notes":"` + largeNote + `"}]}`,
			raw:         reasserted,
			wantVisible: false,
		},
		{
			name:        "settled reassertion with large note",
			args:        `{"update":[{"id":1,"status":"done","notes":"` + largeNote + `"}]}`,
			raw:         settledReasserted,
			wantVisible: false,
		},
		{
			name:        "statusless note",
			args:        `{"update":[{"id":1,"notes":"` + largeNote + `"}]}`,
			raw:         open,
			wantVisible: true,
			wantDetail:  "✎ Ship it",
		},
		{
			name:        "note paired with suppressed status",
			args:        `{"update":[{"id":1,"notes":"` + largeNote + `"},{"id":1,"status":"in_progress"}]}`,
			raw:         reasserted,
			wantVisible: false,
		},
		{
			name:        "completion with auto-start",
			args:        `{"update":[{"id":1,"status":"done"}]}`,
			raw:         autoAdvance,
			wantVisible: true,
			wantDetail:  "→ Next task",
		},
		{
			name:        "append",
			args:        `{"action":"append","tasks":[{"description":"Added task"}]}`,
			wantVisible: true,
			wantDetail:  "☐ Added task",
		},
		{
			name:        "read",
			args:        `{"action":"view"}`,
			wantVisible: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta := ExtractOutlineMeta(appwire.ThreadItem{
				Type:          "commandExecution",
				ToolName:      "task_list",
				ArgumentsJSON: tc.args,
				Raw:           tc.raw,
			})
			if meta == nil || meta.TaskMutation == nil {
				t.Fatalf("outline meta = %+v, want task mutation visibility", meta)
			}
			if got := *meta.TaskMutation; got != tc.wantVisible {
				t.Fatalf("TaskMutation = %v, want %v", got, tc.wantVisible)
			}
			if meta.SummaryDetail != tc.wantDetail {
				t.Fatalf("SummaryDetail = %q, want %q", meta.SummaryDetail, tc.wantDetail)
			}
		})
	}
}

// TestExtractOutlineMetaDelegate covers the delegate outline: recorded send
// state, pending calls, launch receipts, legacy sends that keep their agent
// after stripping, and raw state winning over a receipt.
func TestExtractOutlineMetaDelegate(t *testing.T) {
	legacyRaw, err := json.Marshal(map[string]any{
		"delegate_id":    "dlg_7",
		"transcript_ref": "local:child",
		"status":         "completed",
		"response":       strings.Repeat("x", 4096),
	})
	if err != nil {
		t.Fatal(err)
	}
	launchReceipt := `{"delegate_id":"dlg_42","child_session_id":"child_1","type":"delegate","status":"running","name":"scout","transcript_ref":"local:child_1","note":"` +
		strings.Repeat("x", 600) + `"}`
	for _, tc := range []struct {
		name            string
		tool            string
		args            string
		output          string
		raw             json.RawMessage
		strip           bool
		wantBodyOmitted bool
		wantRawCleared  bool
		want            appwire.OutlineDelegateMeta
	}{
		{
			name: "completed send",
			tool: "delegate_send",
			args: `{"to":"dlg_7","message":"audit the parser"}`,
			raw:  json.RawMessage(`{"delegate_id":"dlg_7","transcript_ref":"<host>:child","status":"completed","action":"send","running_in_background":false,"exhaustion_budget":"turns","exhaustion_limit":12,"reason":"done"}`),
			want: appwire.OutlineDelegateMeta{
				DelegateID:       "dlg_7",
				TranscriptRef:    "<host>:child",
				Status:           "completed",
				Reason:           "done",
				ExhaustionBudget: "turns",
				ExhaustionLimit:  12,
				PromptPreview:    "audit the parser",
				Action:           "send",
			},
		},
		{
			name: "pending send",
			tool: "delegate_send",
			args: `{"to":"dlg_8","content":"wait for me","run_in_background":true}`,
			want: appwire.OutlineDelegateMeta{
				DelegateID:          "dlg_8",
				PromptPreview:       "wait for me",
				Action:              "delegate_send",
				RunningInBackground: true,
			},
		},
		{
			name: "create delegate",
			tool: "delegate",
			args: `{"prompt":"map the package","run_in_background":true}`,
			raw:  json.RawMessage(`{"delegate_id":"dlg_9","transcript_ref":"child_ref","status":"running"}`),
			want: appwire.OutlineDelegateMeta{
				DelegateID:          "dlg_9",
				TranscriptRef:       "child_ref",
				Status:              "running",
				PromptPreview:       "map the package",
				Action:              "delegate",
				RunningInBackground: true,
			},
		},
		{
			name:            "legacy send keeps agent after strip",
			tool:            "job_send_message",
			args:            `{"target":"job_3","message":"audit the parser"}`,
			raw:             legacyRaw,
			strip:           true,
			wantBodyOmitted: true,
			wantRawCleared:  true,
			want: appwire.OutlineDelegateMeta{
				DelegateID:    "dlg_7",
				TranscriptRef: "local:child",
				Status:        "completed",
				PromptPreview: "audit the parser",
				Action:        "job_send_message",
			},
		},
		{
			name:            "launch receipt output",
			tool:            "delegate",
			output:          launchReceipt,
			strip:           true,
			wantBodyOmitted: true,
			want: appwire.OutlineDelegateMeta{
				DelegateID:    "dlg_42",
				TranscriptRef: "local:child_1",
				Status:        "running",
				Action:        "delegate",
			},
		},
		{
			name:   "raw wins over receipt",
			tool:   "delegate_send",
			output: launchReceipt,
			raw:    json.RawMessage(`{"delegate_id":"dlg_raw","transcript_ref":"local:raw","status":"completed"}`),
			want: appwire.OutlineDelegateMeta{
				DelegateID:    "dlg_raw",
				TranscriptRef: "local:raw",
				Status:        "completed",
				Action:        "delegate_send",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := appwire.ThreadItem{
				Type:          "commandExecution",
				ToolName:      tc.tool,
				ArgumentsJSON: tc.args,
				Output:        tc.output,
				Raw:           tc.raw,
			}
			meta := ExtractOutlineMeta(item)
			if meta == nil || meta.Delegate == nil {
				t.Fatalf("Delegate = %+v", meta)
			}
			if *meta.Delegate != tc.want {
				t.Fatalf("delegate = %+v, want %+v", meta.Delegate, tc.want)
			}
			if !tc.strip {
				return
			}
			stripped := StripToOutline(item)
			if stripped.BodyOmitted != tc.wantBodyOmitted {
				t.Fatalf("BodyOmitted = %v, want %v", stripped.BodyOmitted, tc.wantBodyOmitted)
			}
			if tc.wantRawCleared && len(stripped.Raw) != 0 {
				t.Fatalf("Raw = %d bytes, want cleared", len(stripped.Raw))
			}
			if stripped.OutlineMeta == nil || stripped.OutlineMeta.Delegate == nil {
				t.Fatalf("stripped delegate = %+v", stripped.OutlineMeta)
			}
			if *stripped.OutlineMeta.Delegate != tc.want {
				t.Fatalf("stripped delegate = %+v, want %+v", stripped.OutlineMeta.Delegate, tc.want)
			}
		})
	}
}

// A saved conversation still holds sends made with job_send_message. Its
// target is a job id, so once the recorded state is stripped only the outline
// can say which agent the message went to.
func TestExtractOutlineMetaContentAlias(t *testing.T) {
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{"content wins", `{"to":"dlg_1","content":"explicit","contents":"alias","message":"legacy"}`, "explicit"},
		{"contents alias", `{"to":"dlg_1","contents":"alias","message":"legacy"}`, "alias"},
		{"legacy message", `{"to":"dlg_1","message":"legacy"}`, "legacy"},
	} {
		meta := ExtractOutlineMeta(appwire.ThreadItem{Type: "commandExecution", ToolName: "delegate_send", ArgumentsJSON: tc.args})
		if meta == nil || meta.Delegate == nil || meta.Delegate.PromptPreview != tc.want {
			t.Fatalf("%s: delegate outline = %+v, want prompt %q", tc.name, meta, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{"contents alias", `{"file_path":"a.txt","contents":"hello"}`, formatByteCount(5)},
		{"newline content", `{"file_path":"a.txt","content":"\n"}`, formatByteCount(1)},
		{"explicit empty content beats contents", `{"file_path":"a.txt","content":"","contents":"hello"}`, formatByteCount(0)},
	} {
		write := appwire.ThreadItem{Type: "commandExecution", ToolName: "write_file", ArgumentsJSON: tc.args}
		if meta := ExtractOutlineMeta(write); meta == nil || meta.SummaryDetail != tc.want {
			t.Fatalf("%s: write_file outline = %+v, want %s", tc.name, meta, tc.want)
		}
	}
}

func TestExtractOutlineMetaDelegateTerminalOutcome(t *testing.T) {
	for _, tc := range []struct {
		name        string
		outcome     string
		wantTone    string
		wantRoutine bool
	}{
		{name: "failed", outcome: "failed", wantTone: "error", wantRoutine: false},
		{name: "exhausted", outcome: "exhausted", wantTone: "error", wantRoutine: false},
		{name: "completed", outcome: "completed", wantTone: "neutral", wantRoutine: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"kind":"terminal_error","message":"boom","metadata":{"outcome":"` + tc.outcome + `"}}`
			text := `<delegate-notification delegate_id="dlg_2" kind="report" authority="subagent output">` +
				body + `</delegate-notification>`
			meta := ExtractOutlineMeta(appwire.ThreadItem{Type: "steering", Text: text})
			if meta == nil || len(meta.NotificationHeaders) != 1 || meta.RoutineNotification == nil {
				t.Fatalf("NotificationHeaders/RoutineNotification = %+v", meta)
			}
			if header := meta.NotificationHeaders[0]; header.Tone != tc.wantTone {
				t.Fatalf("Tone = %q, want %q", header.Tone, tc.wantTone)
			}
			if *meta.RoutineNotification != tc.wantRoutine {
				t.Fatalf("RoutineNotification = %v, want %v", *meta.RoutineNotification, tc.wantRoutine)
			}
		})
	}
}

func TestStripToOutlineDoesNotPromoteReadFileExitFooter(t *testing.T) {
	read := appwire.ThreadItem{Type: "commandExecution", ToolName: "read_file", Output: "log line\n[exit 3]"}
	if got := StripToOutline(read); got.ExitCode != nil {
		t.Fatalf("read_file ExitCode = %d, want nil", *got.ExitCode)
	}
	shell := appwire.ThreadItem{Type: "commandExecution", ToolName: "shell", Output: "log line\n[exit 3]"}
	got := StripToOutline(shell)
	if got.ExitCode == nil || *got.ExitCode != 3 {
		t.Fatalf("shell ExitCode = %v, want 3", got.ExitCode)
	}
}

func TestScanOutputImagePaths(t *testing.T) {
	output := strings.Join([]string{
		`wrote "reports/build chart.png"`,
		`and 'shots/one two.jpg'`,
		`plain ./out.webp`,
		`ignore https://example.com/nope.png`,
		`again "reports/build chart.png"`,
	}, "\n")
	got := ScanOutputImagePaths(output, 8)
	want := []string{"reports/build chart.png", "shots/one two.jpg", "./out.webp"}
	if len(got) != len(want) {
		t.Fatalf("paths=%v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("paths=%v, want %v", got, want)
		}
	}

	var many strings.Builder
	for i := range 10 {
		many.WriteString("img")
		many.WriteString(strconv.Itoa(i))
		many.WriteString(".png\n")
	}
	capped := ScanOutputImagePaths(many.String(), 8)
	if len(capped) != 8 {
		t.Fatalf("capped paths=%v, want 8", capped)
	}
}

func TestExtractOutlineMetaRunCodeCountsAndPhase(t *testing.T) {
	raw := json.RawMessage(`{"code_call":{` +
		`"duration_ms":140,` +
		`"phases":[{"phase":"load","timestamp_ms":1},{"phase":"verify","timestamp_ms":2}],` +
		`"tool_calls":[{"tool":"read_file","ok":true},{"tool":"shell","ok":false},{"tool":"grep","ok":true}],` +
		`"llm_calls":[{"actual_route":"openai/gpt-mini","status":"ok"},{"intent":"Checking","status":"error"}],` +
		`"agent_calls":[{"delegate_id":"dlg_1","status":"completed"}],` +
		`"omitted_calls":2}}`)
	meta := ExtractOutlineMeta(appwire.ThreadItem{Type: "commandExecution", ToolName: "run_code", Raw: raw})
	if meta == nil {
		t.Fatal("run_code outline meta is nil")
	}
	if want := "3 tools (1 failed), 2 sub-LM calls (1 failed), 1 agent, 2 records omitted"; meta.SummaryDetail != want {
		t.Fatalf("SummaryDetail = %q, want %q", meta.SummaryDetail, want)
	}
	if want := "verify"; meta.SummaryTarget != want {
		t.Fatalf("SummaryTarget = %q, want %q", meta.SummaryTarget, want)
	}
	// Omissions are their own segment, and the singular form is a record too;
	// a cell with only omissions still has a count line.
	singular := ExtractOutlineMeta(appwire.ThreadItem{
		Type:     "commandExecution",
		ToolName: "run_code",
		Raw:      json.RawMessage(`{"code_call":{"omitted_calls":1}}`),
	})
	if singular == nil || singular.SummaryDetail != "1 record omitted" {
		t.Fatalf("omitted-only meta = %+v, want 1 record omitted", singular)
	}
	// A cell with neither a phase nor nested calls has no display target; the
	// tool name is never a phase.
	empty := ExtractOutlineMeta(appwire.ThreadItem{
		Type:     "commandExecution",
		ToolName: "run_code",
		Raw:      json.RawMessage(`{"code_call":{}}`),
	})
	if empty != nil {
		t.Fatalf("empty code_call meta = %+v, want nil", empty)
	}
	// Malformed or foreign raw state degrades like an item with no evidence.
	for _, bad := range []string{`{"code_call":`, `{"ok":true}`, ``} {
		if got := ExtractOutlineMeta(appwire.ThreadItem{
			Type:     "commandExecution",
			ToolName: "run_code",
			Raw:      json.RawMessage(bad),
		}); got != nil {
			t.Fatalf("malformed raw %q meta = %+v, want nil", bad, got)
		}
	}
}
