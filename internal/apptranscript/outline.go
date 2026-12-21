package apptranscript

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/searchresult"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
)

// Outline stripping thresholds. They are the wire contract: appwire-client
// applies the same numbers to live items (OUTLINE_COMMAND_OUTPUT_LIMIT names
// outlineCommandOutputLimit), and transcriptindex stores the Go result once at
// build time.
const (
	outlineMessageInlineLimit    = 16 << 10
	outlinePreviewLimit          = 512
	outlineSystemInlineLimit     = 2 << 10
	outlineCommandArgsLimit      = 2 << 10
	outlineAskUserArgsLimit      = 16 << 10
	outlineCommandOutputLimit    = 512
	outlineCommandRawLimit       = 2 << 10
	outlineReasoningInlineLimit  = 512
	outlineFirstLineLimit        = 256
	outlineThoughtPreviewLimit   = 120
	outlineSummaryTargetClip     = 120
	outlineTaskSummaryClip       = 160
	outlineOutputImagePathLimit  = 8
	outlineEssentialRawByteLimit = outlineSystemInlineLimit
)

var (
	legacyExitFooter = regexp.MustCompile(`\[exit (-?\d+)(?:[^\]\n]*)\]\s*$`)
	// outputImageCandidate matches a quoted path with spaces or an unquoted
	// path. It is the parser shared with the hub's full-history scan.
	outputImageCandidate = regexp.MustCompile(`(?i)(?:"([^"]+\.(?:png|jpe?g|gif|webp))"|'([^']+\.(?:png|jpe?g|gif|webp))'|([^\s"']+\.(?:png|jpe?g|gif|webp)))`)
	notificationOpen     = regexp.MustCompile(`<(job|delegate|watch|watch-send)-notification\s+([^>]*)>`)
	notificationAttr     = regexp.MustCompile(`([A-Za-z0-9_:-]+)="([^"]*)"`)
	notificationBody     = regexp.MustCompile(`(?s)<(?:job|delegate|watch|watch-send)-notification\s+[^>]*>.*?</(?:job|delegate|watch|watch-send)-notification>`)
	patchFileHeader      = regexp.MustCompile(`^\*\*\* (?:Add|Update|Delete) File: (.+)$`)
	numberedRow          = regexp.MustCompile(`^(\d+)\t`)
	jobStopFooter        = regexp.MustCompile(`^\[([^\]\n]*)\]`)
	outlineFooterBracket = regexp.MustCompile(`\[([^\[\]]*)\]`)
	outlineFooterStart   = regexp.MustCompile(`^(?:exit -?\d+|timed out|the foreground wait ended|stopped by evener's runtime limit|no output before the limit|output windowed|output accumulates durably|completion arrives by notification|\d+ bytes dropped|still running as|running in background as)`)
	outlineReceiptJob    = regexp.MustCompile(`(?:still running as|running in background as) (job_[A-Za-z0-9_]+)`)
)

// ExtractOutlineMeta pre-extracts the collapsed-row display metadata of a
// full projected item. It never mutates or truncates the item.
func ExtractOutlineMeta(item appwire.ThreadItem) *appwire.ThreadItemOutlineMeta {
	meta := &appwire.ThreadItemOutlineMeta{}
	switch item.Type {
	case "agentMessage":
		meta.FirstSubstantiveLine = firstSubstantiveLine(item.Text)
	case "reasoning":
		meta.ThoughtCharCount = utf8.RuneCountInString(item.Text)
		meta.ThoughtPreview = lastMeaningfulThoughtLine(item.Text)
	case "systemMessage":
		meta.HasQuietYieldCommentary = item.EventKind == appwire.ThreadItemEventKindQuietYield && hasQuietYieldCommentary(item.Raw)
		meta.EchoesTurnError = item.EventKind == appwire.ThreadItemEventKindError
	case "steering":
		headers, routine := notificationHeaders(item.Text)
		if len(headers) > 0 {
			meta.NotificationHeaders = headers
			meta.RoutineNotification = new(routine)
		}
	case "commandExecution":
		extractCommandOutlineMeta(meta, item)
	}
	if outlineMetaEmpty(meta) {
		return nil
	}
	return meta
}

func outlineMetaEmpty(meta *appwire.ThreadItemOutlineMeta) bool {
	return meta.SummaryTarget == "" &&
		meta.SummaryDetail == "" &&
		meta.TaskMutation == nil &&
		meta.TaskSummary == "" &&
		meta.Delegate == nil &&
		meta.FirstSubstantiveLine == "" &&
		meta.JobSummary == "" &&
		meta.WatchSummary == "" &&
		meta.WatchHasBody == nil &&
		len(meta.WatchRecords) == 0 &&
		meta.AskUser == nil &&
		meta.BinaryPayloadKind == "" &&
		len(meta.OutputImagePaths) == 0 &&
		meta.ThoughtCharCount == 0 &&
		meta.ThoughtPreview == "" &&
		meta.RoutineNotification == nil &&
		len(meta.NotificationHeaders) == 0 &&
		!meta.HasQuietYieldCommentary &&
		!meta.EchoesTurnError
}

func extractCommandOutlineMeta(meta *appwire.ThreadItemOutlineMeta, item appwire.ThreadItem) {
	args := parseArguments(item.ArgumentsJSON)
	// namesFile tools carry a workspace path in SummaryTarget, so a call whose
	// arguments named no file leaves it empty rather than falling back to the
	// tool name, which a client would read as a path to open.
	namesFile := false
	// A missing command or code phase stays empty; the tool name is neither.
	targetMayBeEmpty := false
	switch item.ToolName {
	case "read_file", "write_file", "edit_file":
		namesFile = true
		meta.SummaryTarget = filePathArg(args)
		if meta.SummaryTarget == "" {
			meta.SummaryTarget = patchTargets(args) // edit_file's patch form
		}
		if strings.HasPrefix(item.Output, "[image:") {
			meta.BinaryPayloadKind = "image"
		} else if strings.HasPrefix(item.Output, "[document:") {
			meta.BinaryPayloadKind = "document"
		}
		switch item.ToolName {
		case "read_file":
			if meta.BinaryPayloadKind == "" {
				meta.SummaryDetail = readLineRange(args, item.Output)
			}
		case "write_file":
			content := stringArg(args, "content")
			if _, hasContent := args["content"]; !hasContent {
				content = stringArg(args, "contents")
			}
			meta.SummaryDetail = formatByteCount(len(content))
		case "edit_file":
			// The edits[] replacement form carries no patch prefixes, so its
			// counts come from the replacement fields; a legacy patch-form
			// edit_file still counts its patch lines.
			if stats := editFileStats(args); stats != "" {
				meta.SummaryDetail = stats
			} else {
				meta.SummaryDetail = diffStats(args)
			}
		}
	case "apply_patch":
		meta.SummaryTarget = patchTargets(args)
		meta.SummaryDetail = diffStats(args)
	case "grep":
		if pattern := stringArg(args, "pattern"); pattern != "" {
			meta.SummaryTarget = `"` + clipBytes(pattern, outlineSummaryTargetClip) + `"`
			meta.SummaryDetail = searchResultCount(item.Output, "hits")
		}
	case "glob":
		if pattern := envvars.FirstNonEmpty(stringArg(args, "pattern"), stringArg(args, "glob")); pattern != "" {
			meta.SummaryTarget = pattern
			meta.SummaryDetail = searchResultCount(item.Output, "matches")
		}
	case "list_dir":
		if path := envvars.FirstNonEmpty(stringArg(args, "path"), stringArg(args, "pattern")); path != "" {
			meta.SummaryTarget = path
			meta.SummaryDetail = listDirSummary(item.Output)
		}
	case "shell", "exec_command", "run_shell_command":
		targetMayBeEmpty = true
		meta.SummaryTarget = clipBytes(firstLine(envvars.FirstNonEmpty(stringArg(args, "command"), stringArg(args, "cmd"))), outlineSummaryTargetClip)
	case "web_fetch":
		meta.SummaryTarget = stringArg(args, "url")
		if item.Output != "" {
			meta.SummaryDetail = formatByteCount(webFetchByteCount(item.Output))
		}
	case "web_search":
		if query := envvars.FirstNonEmpty(stringArg(args, "query"), stringArg(args, "q")); query != "" {
			meta.SummaryTarget = `"` + clipBytes(query, outlineSummaryTargetClip) + `"`
			meta.SummaryDetail = searchResultCount(item.Output, "results")
		}
	case "use_skill":
		meta.SummaryTarget = envvars.FirstNonEmpty(stringArg(args, "skill_name"), stringArg(args, "name"))
		meta.SummaryDetail = strings.TrimSpace(stringArg(args, "doc"))
	case "memory_read":
		meta.SummaryTarget = memoryFileTarget(args)
	case "run_code":
		targetMayBeEmpty = true
		var envelope struct {
			CodeCall *schema.CodeCallEvidence `json:"code_call"`
		}
		if err := json.Unmarshal(item.Raw, &envelope); err == nil && envelope.CodeCall != nil {
			if phases := envelope.CodeCall.Phases; len(phases) > 0 {
				meta.SummaryTarget = clipBytes(phases[len(phases)-1].Phase, outlineSummaryTargetClip)
			}
			meta.SummaryDetail = outlineCodeCallCounts(envelope.CodeCall)
		}
	case "ask_user":
		if ask := outlineAskUser(args); ask != nil {
			meta.AskUser = ask
			meta.SummaryTarget = ask.Questions[0].Header
			meta.SummaryDetail = pluralCount(len(ask.Questions), "question", "questions")
		}
	case "task_list":
		visible, summary := taskOutlineCard(item, args)
		meta.TaskMutation = new(visible)
		meta.TaskSummary = taskSummary(item, args)
		if visible {
			meta.SummaryDetail = summary
		}
	case "delegate", "delegate_send":
		meta.Delegate = outlineDelegate(item, args)
	case "job_status", "job_stop":
		target := envvars.FirstNonEmpty(stringArg(args, "target"), stringArg(args, "job_id"))
		status := jobStatus(item.ToolName, item.Output)
		meta.SummaryTarget = target
		meta.JobSummary = joinDetail(target, status)
	case "job_list":
		meta.JobSummary = "jobs"
	case "job_watch":
		records, summary, hasBody := outlineWatchRecords(item.Raw, args)
		if len(records) > 0 {
			meta.WatchRecords = records
			meta.WatchSummary = summary
			meta.WatchHasBody = new(hasBody)
		}
	}
	if len(meta.OutputImagePaths) == 0 && ProducesOutputImages(item.ToolName) {
		meta.OutputImagePaths = ScanOutputImagePaths(item.Output, outlineOutputImagePathLimit)
	}
	if meta.SummaryTarget == "" && !namesFile && !targetMayBeEmpty {
		meta.SummaryTarget = item.ToolName
	}
}

// outlineCodeCallCounts formats a code cell's nested work exactly as the
// TypeScript codeCallCounts does, so a stripped row's detail reads the same as
// the live one.
func outlineCodeCallCounts(ev *schema.CodeCallEvidence) string {
	toolFailures := 0
	for _, call := range ev.ToolCalls {
		if !call.OK {
			toolFailures++
		}
	}
	llmFailures := 0
	for _, call := range ev.LLMCalls {
		if outlineCodeCallStatusFailed(call.Status) {
			llmFailures++
		}
	}
	agentFailures := 0
	for _, call := range ev.AgentCalls {
		if outlineCodeCallStatusFailed(call.Status) {
			agentFailures++
		}
	}
	var parts []string
	add := func(count, failed int, singular, plural string) {
		if count == 0 {
			return
		}
		word := plural
		if count == 1 {
			word = singular
		}
		part := fmt.Sprintf("%d %s", count, word)
		if failed > 0 {
			part += fmt.Sprintf(" (%d failed)", failed)
		}
		parts = append(parts, part)
	}
	add(len(ev.ToolCalls), toolFailures, "tool", "tools")
	add(len(ev.LLMCalls), llmFailures, "sub-LM call", "sub-LM calls")
	add(len(ev.AgentCalls), agentFailures, "agent", "agents")
	if ev.OmittedCalls > 0 {
		noun := "records"
		if ev.OmittedCalls == 1 {
			noun = "record"
		}
		parts = append(parts, fmt.Sprintf("%d %s omitted", ev.OmittedCalls, noun))
	}
	return strings.Join(parts, ", ")
}

// An absent status is unknown, not failed.
func outlineCodeCallStatusFailed(status string) bool {
	return status != "" && status != "ok" && status != "completed"
}

// outlineStoreBodyLimit is the body size above which keeping a pre-stripped
// outline saves a collapsed row from re-projecting the source entry. Items
// below every threshold in their kind are left out of the outline file and
// built on demand, which produces the same row for a fraction of the rebuild
// cost.
const outlineStoreBodyLimit = 2 << 10

// StripToOutline reduces a full projected item to an outline row. It is the
// single source of truth for outline thresholds; clients normalize live items
// with the same numbers. Scalar identity and lifecycle fields stay intact.
func StripToOutline(item appwire.ThreadItem) appwire.ThreadItem {
	switch item.Type {
	case "userMessage", "agentMessage":
		return stripMessageToOutline(item)
	case "steering":
		return stripSteeringToOutline(item)
	case "systemMessage":
		return stripSystemMessageToOutline(item)
	case "commandExecution":
		return stripCommandToOutline(item)
	case "reasoning":
		return stripReasoningToOutline(item)
	}
	return item
}

// OutlineStorageNeeded reports whether an item is worth storing in the
// outlines file: either its kind's stripping thresholds would clear or
// truncate a body field, or a body field is large enough that re-projecting
// it for a collapsed row would cost real work. Items that answer false are
// stripped on demand.
func OutlineStorageNeeded(item appwire.ThreadItem) bool {
	switch item.Type {
	case "userMessage", "agentMessage", "steering":
		return len(item.Text) > outlineStoreBodyLimit
	case "systemMessage":
		return len(item.Text) > outlineSystemInlineLimit || len(item.Raw) > outlineSystemInlineLimit
	case "commandExecution":
		argsLimit := outlineCommandArgsLimit
		if item.ToolName == "ask_user" {
			argsLimit = outlineAskUserArgsLimit
		}
		return len(item.ArgumentsJSON) > argsLimit ||
			len(item.ArgumentsJSON) > outlineStoreBodyLimit ||
			len(item.Output) > outlineCommandOutputLimit ||
			(len(item.Raw) > outlineCommandRawLimit && !item.IsHTMLDisplay())
	case "reasoning":
		return len(item.Text) > outlineReasoningInlineLimit
	}
	return false
}

// PromoteLegacyExitCode promotes a legacy "[exit N]" footer in a shell
// command's output onto ExitCode without changing the body. Only a shell
// process has an exit status; a file tool whose output ends in that text is
// reading it, not reporting it.
func PromoteLegacyExitCode(item appwire.ThreadItem) appwire.ThreadItem {
	if item.ExitCode != nil || item.Type != "commandExecution" || item.ToolName != "shell" {
		return item
	}
	text := strings.TrimSpace(item.Output)
	line := lastLine(text)
	match := legacyExitFooter.FindStringSubmatch(line)
	if match == nil {
		return item
	}
	var code int64
	if _, err := fmt.Sscanf(match[1], "%d", &code); err != nil {
		return item
	}
	item.ExitCode = &code
	return item
}

func stripMessageToOutline(item appwire.ThreadItem) appwire.ThreadItem {
	if len(item.Text) <= outlineMessageInlineLimit {
		return item
	}
	original := item.Text
	item.Text = truncateUTF8(original, outlinePreviewLimit)
	item.BodyOmitted = true
	item.BodyBytes = len(original)
	if item.Type == "agentMessage" {
		if meta := ExtractOutlineMeta(appwire.ThreadItem{Type: item.Type, Text: original}); meta != nil {
			item.OutlineMeta = meta
		}
	}
	return item
}

func stripSteeringToOutline(item appwire.ThreadItem) appwire.ThreadItem {
	if len(item.Text) <= outlineMessageInlineLimit {
		return item
	}
	original := item.Text
	headers, routine := notificationHeaders(original)
	if len(headers) > 0 {
		item.OutlineMeta = &appwire.ThreadItemOutlineMeta{
			RoutineNotification: new(routine),
			NotificationHeaders: headers,
		}
		item.Text = ""
	} else {
		item.Text = truncateUTF8(strings.TrimSpace(notificationBody.ReplaceAllString(original, "")), outlinePreviewLimit)
	}
	item.BodyOmitted = true
	item.BodyBytes = len(original)
	return item
}

func stripSystemMessageToOutline(item appwire.ThreadItem) appwire.ThreadItem {
	text := item.Text
	raw := item.Raw
	stripped := false
	if len(text) > outlineSystemInlineLimit {
		if scaffoldEventKind(item.EventKind) {
			item.Text = ""
		} else {
			item.Text = truncateUTF8(text, outlinePreviewLimit)
		}
		stripped = true
	}
	if len(raw) > outlineSystemInlineLimit {
		item.Raw = essentialRaw(raw)
		stripped = true
	}
	if !stripped {
		return item
	}
	item.BodyOmitted = true
	item.BodyBytes = len(text)
	item.BodyBytes = max(item.BodyBytes, len(raw))
	if meta := ExtractOutlineMeta(appwire.ThreadItem{
		Type:      item.Type,
		EventKind: item.EventKind,
		Text:      text,
		Raw:       raw,
	}); meta != nil {
		item.OutlineMeta = meta
	}
	return item
}

func stripCommandToOutline(item appwire.ThreadItem) appwire.ThreadItem {
	item = PromoteLegacyExitCode(item)
	meta := ExtractOutlineMeta(item)
	argsLimit := outlineCommandArgsLimit
	if item.ToolName == "ask_user" {
		argsLimit = outlineAskUserArgsLimit
	}
	originalArgs, originalOutput, originalRaw := len(item.ArgumentsJSON), len(item.Output), len(item.Raw)
	stripped := false
	if originalArgs > argsLimit {
		item.ArgumentsJSON = ""
		stripped = true
	}
	if originalOutput > outlineCommandOutputLimit {
		if slices.Contains(transcript.ShellToolNames, item.ToolName) {
			item.Output = outlineBackgroundReceipt(item.Output)
		} else {
			item.Output = ""
		}
		stripped = true
	}
	if originalRaw > outlineCommandRawLimit && !item.IsHTMLDisplay() {
		item.Raw = nil
		stripped = true
	}
	if stripped {
		item.BodyOmitted = true
		item.BodyBytes = originalArgs
		item.BodyBytes = max(item.BodyBytes, originalOutput, originalRaw)
	}
	if meta != nil {
		item.OutlineMeta = meta
	}
	return item
}

// outlineBackgroundReceipt returns the bounded background-job receipt from a
// shell output's last footer-shaped bracket, matching the clients'
// backgroundReceiptOf. A collapsed outline row keeps just this receipt so it
// can resolve the job while the full output still hydrates on expansion.
func outlineBackgroundReceipt(output string) string {
	text := strings.ReplaceAll(output, "\r\n", "\n")
	floor := max(0, len(text)-outlineOutputTailWindow)
	tail := text[floor:]
	footer := ""
	for _, match := range outlineFooterBracket.FindAllStringSubmatch(tail, -1) {
		content := match[1]
		first, _, _ := strings.Cut(content, " · ")
		if outlineFooterStart.MatchString(first) {
			footer = content
		}
	}
	if footer == "" {
		return ""
	}
	receipt := outlineReceiptJob.FindString(footer)
	if receipt == "" || len(receipt)+2 > outlineCommandOutputLimit {
		return ""
	}
	return "[" + receipt + "]"
}

func stripReasoningToOutline(item appwire.ThreadItem) appwire.ThreadItem {
	meta := ExtractOutlineMeta(item)
	if meta != nil {
		item.OutlineMeta = meta
	}
	if len(item.Text) <= outlineReasoningInlineLimit {
		return item
	}
	original := item.Text
	item.Text = ""
	item.BodyOmitted = true
	item.BodyBytes = len(original)
	return item
}

func scaffoldEventKind(kind appwire.ThreadItemEventKind) bool {
	switch kind {
	case appwire.ThreadItemEventKindSystemPrompt,
		appwire.ThreadItemEventKindCompaction,
		appwire.ThreadItemEventKindContextCompaction,
		appwire.ThreadItemEventKindNotesContext,
		appwire.ThreadItemEventKindMemoryContext:
		return true
	}
	return false
}

// essentialRaw keeps the classifier subfields clients still need after an
// oversized systemMessage raw is cleared.
func essentialRaw(raw json.RawMessage) json.RawMessage {
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil
	}
	if memoryContext, ok := decoded["memoryContext"]; ok && string(memoryContext) != "null" {
		var mc MemoryContextDisplay
		if err := json.Unmarshal(memoryContext, &mc); err != nil {
			return nil
		}
		mc.Content = ""
		encoded, err := json.Marshal(map[string]MemoryContextDisplay{"memoryContext": mc})
		if err == nil && len(encoded) <= outlineEssentialRawByteLimit {
			return encoded
		}
	}
	for _, key := range []string{"warning", "compaction", "pluginLoaded", "approvalDecision", "roundTimings"} {
		value, ok := decoded[key]
		if !ok || len(value) == 0 || string(value) == "null" {
			continue
		}
		encoded, err := json.Marshal(map[string]json.RawMessage{key: value})
		if err != nil || len(encoded) > outlineEssentialRawByteLimit {
			continue
		}
		return encoded
	}
	return nil
}

func hasQuietYieldCommentary(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var decoded struct {
		Commentary string `json:"commentary"`
	}
	return json.Unmarshal(raw, &decoded) == nil && strings.TrimSpace(decoded.Commentary) != ""
}

func notificationHeaders(text string) ([]appwire.OutlineNotificationHeader, bool) {
	matches := notificationOpen.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil, false
	}
	headers := make([]appwire.OutlineNotificationHeader, 0, len(matches))
	// A failed notification is an attention row, matching the clients'
	// hasFailedNotification rule; every other outcome can fold quietly.
	routine := true
	for _, match := range matches {
		elementKind := text[match[2]:match[3]]
		kind := elementKind
		attrs := parseQuotedAttrs(text[match[4]:match[5]])
		status := strings.ToLower(strings.TrimSpace(envvars.FirstNonEmpty(attrs["status"], attrs["event"])))
		// A watch delivery is a watch whether it names itself by element, by the
		// watch event, or only by the watch_id the producer stamps on a
		// job-targeted fire that carries the watched job's own identity.
		watchDelivery := status == "watch" || status == "watch_send" || status == "watch-send" ||
			kind == "watch" || kind == "watch-send" ||
			strings.TrimSpace(attrs["watch_id"]) != ""
		if watchDelivery {
			kind = "watch"
		}
		switch delegateTerminalOutcome(elementKind, attrs, notificationPayload(text, elementKind, match[1])) {
		case "failed", "exhausted":
			status = "error"
		}
		header := appwire.OutlineNotificationHeader{
			Type: kind,
			Title: envvars.FirstNonEmpty(
				attrs["intent"],
				attrs["description"],
				attrs["name"],
				attrs["job_id"],
				attrs["delegate_id"],
				attrs["watch_id"],
				kind,
			),
			Tone: notificationTone(kind, attrs, status),
		}
		if header.Tone == "error" {
			routine = false
		}
		headers = append(headers, header)
	}
	return headers, routine
}

// notificationPayload returns the body between an opening notification tag
// and its matching close, or "" when the close is missing.
func notificationPayload(text, elementKind string, start int) string {
	end := strings.Index(text[start:], "</"+elementKind+"-notification>")
	if end < 0 {
		return ""
	}
	return text[start : start+end]
}

// delegateTerminalOutcome reads a delegate terminal report's outcome from the
// JSON packet body. Update packets carry the delegate's own words, so they
// never classify.
func delegateTerminalOutcome(elementKind string, attrs map[string]string, body string) string {
	if elementKind != "delegate" || attrs["kind"] == "update" {
		return ""
	}
	var packet struct {
		Metadata struct {
			Outcome string `json:"outcome"`
		} `json:"metadata"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(body)), &packet) != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(packet.Metadata.Outcome))
}

func notificationTone(kind string, attrs map[string]string, status string) string {
	if kind == "watch" {
		// A failed watch delivery is an attention row: the watcher missed
		// something, so it warns rather than folding into a routine neutral
		// header. The notification card applies the same reason rule ahead of
		// its watch short-circuit.
		if watchDeliveryFailure(attrs["reason"]) {
			return "warning"
		}
		// A firing watch is the expected outcome even when its frame carries
		// the watched job's own nonzero exit: the watch delivered, and the
		// job's ending is what it observed.
		return "neutral"
	}
	switch {
	case status == "command_exited_nonzero",
		status == "command_killed",
		status == "error",
		status == "exhausted",
		strings.Contains(status, "fail"):
		return "error"
	case status == "cancelled", status == "stopped":
		return "warning"
	case status == "completed", status == "done":
		if exit := strings.TrimSpace(attrs["exit_code"]); exit != "" && exit != "0" {
			return "error"
		}
		return "success"
	}
	if exit := strings.TrimSpace(attrs["exit_code"]); exit != "" && exit != "0" {
		return "error"
	}
	return "neutral"
}

// watchDeliveryFailure reports whether a watch frame's reason names a failed
// delivery rather than a trigger. It mirrors the clients'
// isWatchDeliveryFailure, which the notification card checks before its watch
// short-circuit: the whole send-rail family ("watch send " — failed, dropped,
// pending, evicted, and any later send diagnostic), the runaway guard's
// dropped notification, the feed guard, the attach-scan skip, and the runtime
// fallback drop. A missed delivery may never present as a trigger on either
// surface.
func watchDeliveryFailure(reason string) bool {
	reason = strings.TrimSpace(reason)
	return strings.HasPrefix(reason, "watch send ") ||
		strings.HasPrefix(reason, "watch notification dropped:") ||
		strings.HasPrefix(reason, "output dropped:") ||
		strings.HasPrefix(reason, "output_match attach scan skipped:") ||
		strings.HasPrefix(reason, "child unreachable:")
}

func parseQuotedAttrs(src string) map[string]string {
	attrs := make(map[string]string)
	for _, match := range notificationAttr.FindAllStringSubmatch(src, -1) {
		attrs[match[1]] = match[2]
	}
	return attrs
}

func parseArguments(encoded string) map[string]any {
	if strings.TrimSpace(encoded) == "" {
		return nil
	}
	var args map[string]any
	if json.Unmarshal([]byte(encoded), &args) != nil {
		return nil
	}
	return args
}

func stringArg(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	value, _ := args[key].(string)
	return value
}

func numberArg(args map[string]any, key string) (float64, bool) {
	if args == nil {
		return 0, false
	}
	value, ok := args[key].(float64)
	return value, ok
}

func filePathArg(args map[string]any) string {
	return envvars.FirstNonEmpty(stringArg(args, "file_path"), stringArg(args, "path"))
}

// memoryFileTarget mirrors appwire-client's memoryFileTarget: carry the
// scope only when it is one of the tool's scopes, and keep historical bare
// paths readable when the request carried none.
func memoryFileTarget(args map[string]any) string {
	path := filePathArg(args)
	if path == "" {
		return ""
	}
	switch scope := stringArg(args, "scope"); scope {
	case "personal", "project", "session":
		return scope + "/" + path
	}
	return path
}

func patchTargets(args map[string]any) string {
	patch := stringArg(args, "patch")
	if patch == "" {
		return ""
	}
	seen := make(map[string]bool)
	var targets []string
	for line := range strings.SplitSeq(patch, "\n") {
		match := patchFileHeader.FindStringSubmatch(line)
		if len(match) < 2 || seen[match[1]] {
			continue
		}
		seen[match[1]] = true
		targets = append(targets, match[1])
	}
	return strings.Join(targets, ", ")
}

func diffStats(args map[string]any) string {
	var added, removed int
	var walk func(value any)
	walk = func(value any) {
		switch typed := value.(type) {
		case string:
			for line := range strings.SplitSeq(typed, "\n") {
				switch {
				case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
				case strings.HasPrefix(line, "+"):
					added++
				case strings.HasPrefix(line, "-"):
					removed++
				}
			}
		case map[string]any:
			for _, nested := range typed {
				walk(nested)
			}
		case []any:
			for _, nested := range typed {
				walk(nested)
			}
		}
	}
	walk(args)
	if added == 0 && removed == 0 {
		return ""
	}
	return fmt.Sprintf("+%d -%d", added, removed)
}

// editFileStats counts the lines an edit_file replacement removes and adds.
// The canonical edits[] form and the historical top-level old_string /
// new_string form both carry the replacement text without patch prefixes,
// which diffStats cannot count. Mirrors appwire-client editDiff.ts.
func editFileStats(args map[string]any) string {
	operations := editOperations(args)
	var added, removed int
	for _, operation := range operations {
		removed += strings.Count(operation.old, "\n") + 1
		added += strings.Count(operation.new, "\n") + 1
	}
	if added == 0 && removed == 0 {
		return ""
	}
	return fmt.Sprintf("+%d -%d", added, removed)
}

type editOperation struct {
	old string
	new string
}

func editOperations(args map[string]any) []editOperation {
	if raw, present := args["edits"]; present {
		edits, ok := raw.([]any)
		if !ok || len(edits) == 0 {
			return nil
		}
		operations := make([]editOperation, 0, len(edits))
		for _, rawEdit := range edits {
			edit, ok := rawEdit.(map[string]any)
			if !ok {
				return nil
			}
			oldString, oldOK := edit["old_string"].(string)
			newString, newOK := edit["new_string"].(string)
			if !oldOK || !newOK {
				return nil
			}
			operations = append(operations, editOperation{old: oldString, new: newString})
		}
		return operations
	}
	oldString, oldOK := args["old_string"].(string)
	newString, newOK := args["new_string"].(string)
	if !oldOK && !newOK {
		return nil
	}
	return []editOperation{{old: oldString, new: newString}}
}

func readLineRange(args map[string]any, output string) string {
	if strings.TrimSpace(output) == "" {
		return ""
	}
	first, last := 0, 0
	for line := range strings.SplitSeq(output, "\n") {
		match := numberedRow.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		number, err := strconv.Atoi(match[1])
		if err != nil {
			continue
		}
		if first == 0 || number < first {
			first = number
		}
		if number > last {
			last = number
		}
	}
	if first != 0 {
		if first == last {
			return fmt.Sprintf("line %d", first)
		}
		return fmt.Sprintf("lines %d-%d", first, last)
	}
	// Unnumbered output: fall back to the requested offset and row count.
	rows := 0
	for line := range strings.SplitSeq(strings.TrimSuffix(output, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			rows++
		}
	}
	if rows == 0 {
		return ""
	}
	start := 1
	if offset, ok := numberArg(args, "offset"); ok && offset > 0 {
		start = int(offset)
	}
	if rows == 1 {
		return fmt.Sprintf("line %d", start)
	}
	return fmt.Sprintf("lines %d-%d", start, start+rows-1)
}

func searchResultCount(output, noun string) string {
	count := searchresult.EntryCount(output)
	if count == 0 {
		return ""
	}
	singular := noun
	switch noun {
	case "hits":
		singular = "hit"
	case "matches":
		singular = "match"
	case "results":
		singular = "result"
	}
	return pluralCount(count, singular, noun)
}

func pluralCount(count int, singular, plural string) string {
	if count == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", count, plural)
}

func formatByteCount(n int) string {
	if n == 0 {
		return ""
	}
	if n == 1 {
		return "1 byte"
	}
	return fmt.Sprintf("%d bytes", n)
}

// listDirCountHeader is a listing footer's count line: "N entries", a page
// "N entries (offset M)" with an optional paging hint, or "N of M entries
// (offset K)". It mirrors the client's LIST_DIR_COUNT_RE, including the
// tool's own em dash in the paging hint.
var listDirCountHeader = regexp.MustCompile(`^(\d+)(?:(?: of \d+)? entries \(offset \d+\)(?: \x{2014} more with [A-Za-z][A-Za-z0-9_-]*\(offset=\d+\))?| entries)$`)

const (
	outlineOutputTailWindow = 8 << 10
	outlineMaxOutputTails   = 16
)

// listDirSummary reports how many entries the listing returned, read from the
// footer count (or the listing's own lines when it has no footer). It mirrors
// listDirCount in appwire-client/typescript/toolSummaries.ts.
func listDirSummary(output string) string {
	if output == "" {
		return ""
	}
	tails := outlineOutputTails(output)
	for _, tail := range tails {
		if match := listDirCountHeader.FindStringSubmatch(listDirFooterHeader(tail)); match != nil {
			return entryCountText(match[1])
		}
	}
	return entryCountText(strconv.Itoa(outlineLineCount(tails[len(tails)-1])))
}

// outlineOutputTails is where a tool's own output may end: the whole output,
// then the output cut at each blank line from the last back, within the last
// outlineOutputTailWindow bytes and at most outlineMaxOutputTails cuts. The
// registry appends an intervention after a blank line, so a reader takes the
// first tail that reads as the tool's own.
func outlineOutputTails(output string) []string {
	tails := []string{output}
	floor := max(0, len(output)-outlineOutputTailWindow)
	for cut := strings.LastIndex(output, "\n\n"); cut > 0 && cut >= floor && len(tails) <= outlineMaxOutputTails; cut = strings.LastIndex(output[:cut], "\n\n") {
		tails = append(tails, output[:cut])
	}
	return tails
}

// listDirFooterHeader is the first line of the footer block, or the output's
// last line when it has no blank-line separator, mirroring the client's
// footerCountHeader.
func listDirFooterHeader(tail string) string {
	trimmed := strings.TrimRight(tail, " \t\n")
	if _, block, found := strings.CutLast(trimmed, "\n\n"); found {
		header, _, _ := strings.Cut(block, "\n")
		return header
	}
	if newline := strings.Index(trimmed, "\n"); newline >= 0 && strings.HasPrefix(trimmed, "0 ") {
		note := trimmed[newline+1:]
		if strings.HasPrefix(note, "The walk stopped ") || strings.HasPrefix(note, "The listing stopped ") {
			return trimmed[:newline]
		}
	}
	return trimmed[strings.LastIndex(trimmed, "\n")+1:]
}

func outlineLineCount(text string) int {
	if text == "" {
		return 0
	}
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return len(lines)
}

func entryCountText(count string) string {
	if count == "1" {
		return "1 entry"
	}
	return count + " entries"
}

// webFetchByteCount is the fetched page's size: the result's size_bytes when
// the output is the tool's JSON result, else the serialized result's length.
// It mirrors webFetchByteCount in appwire-client/typescript/toolSummaries.ts.
func webFetchByteCount(output string) int {
	var result struct {
		SizeBytes *int `json:"size_bytes"`
	}
	if json.Unmarshal([]byte(output), &result) == nil && result.SizeBytes != nil {
		return *result.SizeBytes
	}
	return len(output)
}

func outlineAskUser(args map[string]any) *appwire.OutlineAskUserMeta {
	rawQuestions, ok := args["questions"].([]any)
	if !ok || len(rawQuestions) == 0 {
		// The tool also accepts a one-question shorthand with question and
		// options at the top level (NormalizeAskUserArgs); wrap it the same
		// way so an oversized shorthand call still reaches the dock.
		question, hasQuestion := args["question"].(string)
		options, hasOptions := args["options"].([]any)
		if !hasQuestion || !hasOptions {
			return nil
		}
		rawQuestions = []any{map[string]any{
			"header":        args["header"],
			"question":      question,
			"multi_select":  args["multi_select"],
			"why":           args["why"],
			"if_unanswered": args["if_unanswered"],
			"options":       options,
		}}
	}
	questions := make([]appwire.OutlineAskUserQuestion, 0, len(rawQuestions))
	for _, raw := range rawQuestions {
		question, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		entry := appwire.OutlineAskUserQuestion{
			Header:       stringArg(question, "header"),
			Question:     stringArg(question, "question"),
			Why:          stringArg(question, "why"),
			IfUnanswered: stringArg(question, "if_unanswered"),
		}
		if multiSelect, ok := question["multi_select"].(bool); ok {
			entry.MultiSelect = multiSelect
		}
		if options, ok := question["options"].([]any); ok {
			for _, rawOption := range options {
				if option, ok := rawOption.(map[string]any); ok {
					if label := stringArg(option, "label"); label != "" {
						entry.OptionLabels = append(entry.OptionLabels, label)
						// Options recorded before the 2026-12-04 rename carry the
						// old `detail` key; the canonical `description` wins
						// whenever it is a string, the same rule the other
						// fallback sites apply.
						description, hasDescription := option["description"].(string)
						if !hasDescription {
							description, _ = option["detail"].(string)
						}
						entry.OptionDetails = append(entry.OptionDetails, description)
					}
				}
			}
		}
		questions = append(questions, entry)
	}
	if len(questions) == 0 {
		return nil
	}
	return &appwire.OutlineAskUserMeta{Questions: questions}
}

func taskListMutates(args map[string]any) bool {
	nonEmpty := func(value any) bool {
		list, ok := value.([]any)
		return ok && len(list) > 0
	}
	switch stringArg(args, "action") {
	case "":
		return nonEmpty(args["add"]) || nonEmpty(args["update"])
	case "append":
		return nonEmpty(args["tasks"])
	case "update":
		return nonEmpty(args["updates"])
	}
	return false
}

var (
	taskTouchByStatus = map[string]string{
		"done":        "done",
		"cancelled":   "cancelled",
		"in_progress": "started",
	}
	taskTouchMark = map[string]string{
		"added":     "☐",
		"done":      "☑",
		"cancelled": "☒",
		"started":   "→",
	}
)

type taskTouchedRow struct {
	touch string
	label string
}

type taskUpdateEntry struct {
	index  int
	update map[string]any
}

type taskNoteEntry struct {
	index int
	note  string
}

// taskOutlineCard resolves the collapsed card's visibility and folded summary
// from the complete request and recorded task state before the body is
// stripped. A status reassertion earns neither, while a real status change or
// statusless note keeps its card and detail stable across hydration.
func taskOutlineCard(item appwire.ThreadItem, args map[string]any) (bool, string) {
	if !taskListMutates(args) {
		return false, ""
	}
	summary := ""
	if rows := taskTouchedRows(item, args); len(rows) > 0 {
		last := rows[len(rows)-1]
		summary = taskTouchMark[last.touch] + " " + last.label
	} else {
		summary = taskStatuslessNoteSummary(item, args)
	}
	if summary == "" {
		return false, ""
	}
	return true, clipBytes(summary, outlineTaskSummaryClip)
}

func taskTouchedRows(item appwire.ThreadItem, args map[string]any) []taskTouchedRow {
	switch action := stringArg(args, "action"); action {
	case "append":
		return taskAppendRows(taskObjectList(args["tasks"]), true)
	case "update":
		updates := finalTaskUpdates(taskObjectList(args["updates"]))
		if len(updates) == 0 {
			return nil
		}
		return taskUpdateRows(item, updates)
	case "":
		adds := taskObjectList(args["add"])
		updates := finalTaskUpdates(taskObjectList(args["update"]))
		if len(adds) == 0 && len(updates) == 0 {
			return nil
		}
		rows := taskAppendRows(adds, false)
		return append(rows, taskUpdateRows(item, updates)...)
	default:
		return nil
	}
}

func taskObjectList(value any) []map[string]any {
	list, ok := value.([]any)
	if !ok {
		return nil
	}
	objects := make([]map[string]any, 0, len(list))
	for _, raw := range list {
		if object, ok := raw.(map[string]any); ok {
			objects = append(objects, object)
		}
	}
	return objects
}

func taskAppendRows(tasks []map[string]any, legacy bool) []taskTouchedRow {
	rows := make([]taskTouchedRow, 0, len(tasks))
	for _, task := range tasks {
		label := "(untitled task)"
		if description, ok := task["description"].(string); ok {
			label = description
		} else if title, ok := task["title"].(string); ok {
			label = title
		} else if legacy {
			if prompt, ok := task["prompt"].(string); ok {
				label = prompt
			}
		}
		rows = append(rows, taskTouchedRow{touch: "added", label: label})
	}
	return rows
}

func finalTaskUpdates(updates []map[string]any) []taskUpdateEntry {
	latestStatus := make(map[float64]taskUpdateEntry)
	lastNotes := make(map[float64]taskNoteEntry)
	unmarked := make([]taskUpdateEntry, 0, len(updates))
	for index, update := range updates {
		id, hasID := numberArg(update, "id")
		if !hasID {
			unmarked = append(unmarked, taskUpdateEntry{index: index, update: update})
			continue
		}
		if stringArg(update, "status") != "" {
			latestStatus[id] = taskUpdateEntry{index: index, update: update}
		}
		if note := stringArg(update, "notes"); note != "" {
			lastNotes[id] = taskNoteEntry{index: index, note: note}
		}
	}
	entries := make([]taskUpdateEntry, 0, len(latestStatus)+len(unmarked))
	for id, entry := range latestStatus {
		merged := make(map[string]any, len(entry.update)+1)
		maps.Copy(merged, entry.update)
		index := entry.index
		if note, ok := lastNotes[id]; ok {
			merged["notes"] = note.note
			if note.index > index {
				index = note.index
			}
		}
		entries = append(entries, taskUpdateEntry{index: index, update: merged})
	}
	entries = append(entries, unmarked...)
	slices.SortFunc(entries, func(a, b taskUpdateEntry) int {
		return a.index - b.index
	})
	return entries
}

func taskUpdateRows(item appwire.ThreadItem, updates []taskUpdateEntry) []taskTouchedRow {
	states := recordedTaskStates(item.Raw)
	statesByID := make(map[float64]recordedTaskState, len(states))
	for _, state := range states {
		statesByID[state.ID] = state
	}
	rows := make([]taskTouchedRow, 0, len(updates))
	touched := make(map[float64]bool)
	completedAny := false
	for _, entry := range updates {
		update := entry.update
		touch := taskTouchByStatus[stringArg(update, "status")]
		if touch == "" {
			continue
		}
		id, hasID := numberArg(update, "id")
		var stateTask *recordedTaskState
		if hasID {
			touched[id] = true
			if state, ok := statesByID[id]; ok {
				task := state
				stateTask = &task
			}
		}
		if touch == "started" && stateTask != nil && stateTask.Started != nil && !*stateTask.Started {
			continue
		}
		if (touch == "done" || touch == "cancelled") &&
			stateTask != nil && stateTask.Settled != nil && !*stateTask.Settled {
			continue
		}
		if touch == "done" || touch == "cancelled" {
			completedAny = true
		}
		rows = append(rows, taskTouchedRow{touch: touch, label: taskLabelForID(statesByID, id, hasID)})
	}
	if started := autoStartedTask(states, touched, completedAny); started != nil {
		rows = append(rows, taskTouchedRow{
			touch: "started",
			label: taskLabelForID(statesByID, started.ID, true),
		})
	}
	return rows
}

func taskLabelForID(statesByID map[float64]recordedTaskState, id float64, hasID bool) string {
	if !hasID {
		return "(task)"
	}
	if state, ok := statesByID[id]; ok && state.Description != "" {
		return state.Description
	}
	return "#" + strconv.FormatFloat(id, 'f', -1, 64)
}

func taskStatuslessNoteSummary(item appwire.ThreadItem, args map[string]any) string {
	var updates []map[string]any
	switch action := stringArg(args, "action"); action {
	case "update":
		updates = taskObjectList(args["updates"])
	case "":
		updates = taskObjectList(args["update"])
	default:
		return ""
	}
	notes := make(map[float64]string)
	order := make([]float64, 0, len(updates))
	statused := make(map[float64]bool)
	for _, update := range updates {
		id, hasID := numberArg(update, "id")
		if !hasID {
			continue
		}
		if note := stringArg(update, "notes"); note != "" {
			if _, seen := notes[id]; !seen {
				order = append(order, id)
			}
			notes[id] = note
		}
		if stringArg(update, "status") != "" {
			statused[id] = true
		}
	}
	lastID := 0.0
	found := false
	for _, id := range order {
		if statused[id] {
			continue
		}
		lastID = id
		found = true
	}
	if !found {
		return ""
	}
	statesByID := make(map[float64]recordedTaskState)
	for _, state := range recordedTaskStates(item.Raw) {
		statesByID[state.ID] = state
	}
	return "✎ " + taskLabelForID(statesByID, lastID, true)
}

// taskSummary names the last task mutation the call made, in the order the
// full-history folded line reads it: additions first, then updates, then the
// task the daemon started on the call's behalf. Recorded state fills in a
// description or status an update left off.
func taskSummary(item appwire.ThreadItem, args map[string]any) string {
	states := recordedTaskStates(item.Raw)
	statesByID := make(map[float64]recordedTaskState, len(states))
	for _, state := range states {
		statesByID[state.ID] = state
	}
	last := ""
	note := func(detail string) {
		if detail != "" {
			last = detail
		}
	}
	for _, key := range []string{"add", "tasks"} {
		list, _ := args[key].([]any)
		for _, raw := range list {
			task, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			note(taskFieldSummary(task))
		}
	}
	named := make(map[float64]bool)
	completedAny := false
	for _, key := range []string{"update", "updates"} {
		list, _ := args[key].([]any)
		for _, raw := range list {
			task, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			summary := taskFieldSummary(task)
			status := stringArg(task, "status")
			if status == "done" || status == "cancelled" {
				completedAny = true
			}
			if id, ok := task["id"].(float64); ok {
				named[id] = true
				if state, found := statesByID[id]; found {
					if summary == "" {
						summary = state.Description
					}
					if status == "" {
						status = state.Status
					}
				}
			}
			note(joinDetail(summary, status))
		}
	}
	if state := autoStartedTask(states, named, completedAny); state != nil {
		note(joinDetail(state.Description, state.Status))
	}
	return clipBytes(last, outlineTaskSummaryClip)
}

// autoStartedTask names the task the daemon advanced into progress on the
// call's behalf. A snapshot that carries the recorded started marker answers
// directly; an older snapshot without it falls back to the first unnamed
// in_progress task once the call completed or cancelled one, which is only
// when the daemon advances.
func autoStartedTask(states []recordedTaskState, named map[float64]bool, completedAny bool) *recordedTaskState {
	if !completedAny {
		return nil
	}
	flagged := false
	for i := range states {
		if states[i].Status == "in_progress" && states[i].Started != nil {
			flagged = true
			break
		}
	}
	for i := range states {
		state := &states[i]
		if state.Status != "in_progress" || named[state.ID] {
			continue
		}
		if flagged && (state.Started == nil || !*state.Started) {
			continue
		}
		return state
	}
	return nil
}

func taskFieldSummary(task map[string]any) string {
	return envvars.FirstNonEmpty(
		stringArg(task, "description"),
		stringArg(task, "activeForm"),
		stringArg(task, "subject"),
		stringArg(task, "content"),
	)
}

type recordedTaskState struct {
	ID          float64 `json:"id"`
	Description string  `json:"description"`
	Status      string  `json:"status"`
	// Started is the recorded marker the task tool stamps on every
	// in_progress task of a mutation snapshot: true only when this call moved
	// the task into progress. Older snapshots lack it.
	Started *bool `json:"started"`
	// Settled is the terminal-status analogue: true only when this call
	// transitioned the task into done/cancelled. Older snapshots lack it.
	Settled *bool `json:"settled"`
}

func recordedTaskStates(raw json.RawMessage) []recordedTaskState {
	if len(raw) == 0 {
		return nil
	}
	var states []recordedTaskState
	if json.Unmarshal(raw, &states) != nil {
		return nil
	}
	return states
}

// outlineDelegate extracts a collapsed delegate row's stable fields. The call
// arguments describe a pending send; a settled result state, when present,
// carries the child identity and outcome.
func outlineDelegate(item appwire.ThreadItem, args map[string]any) *appwire.OutlineDelegateMeta {
	prompt := envvars.FirstNonEmpty(stringArg(args, "prompt"), stringArg(args, "content"), stringArg(args, "contents"), stringArg(args, "message"))
	meta := &appwire.OutlineDelegateMeta{
		DelegateID:    envvars.FirstNonEmpty(stringArg(args, "delegate_id"), stringArg(args, "target"), stringArg(args, "to")),
		PromptPreview: clipBytes(prompt, outlineSummaryTargetClip),
		Action:        envvars.FirstNonEmpty(stringArg(args, "action"), item.ToolName),
	}
	if background, ok := args["run_in_background"].(bool); ok {
		meta.RunningInBackground = background
	}
	if len(item.Raw) > 0 {
		var state struct {
			DelegateID          string `json:"delegate_id"`
			TranscriptRef       string `json:"transcript_ref"`
			Status              string `json:"status"`
			Reason              string `json:"reason"`
			Error               string `json:"error"`
			ExhaustionBudget    string `json:"exhaustion_budget"`
			ExhaustionLimit     int    `json:"exhaustion_limit"`
			Action              string `json:"action"`
			RunningInBackground *bool  `json:"running_in_background"`
		}
		if json.Unmarshal(item.Raw, &state) == nil {
			meta.DelegateID = envvars.FirstNonEmpty(state.DelegateID, meta.DelegateID)
			meta.TranscriptRef = state.TranscriptRef
			meta.Status = state.Status
			meta.Reason = state.Reason
			meta.Error = state.Error
			meta.ExhaustionBudget = state.ExhaustionBudget
			meta.ExhaustionLimit = state.ExhaustionLimit
			meta.Action = envvars.FirstNonEmpty(state.Action, meta.Action)
			if state.RunningInBackground != nil {
				meta.RunningInBackground = *state.RunningInBackground
			}
		}
	}
	// A delegate launch result can carry the receipt as JSON output with no
	// structured Raw state; the receipt names the child transcript so the
	// collapsed row keeps the link after stripping. Raw state still wins.
	if (meta.DelegateID == "" || meta.TranscriptRef == "" || meta.Status == "") && strings.TrimSpace(item.Output) != "" {
		var state struct {
			DelegateID    string `json:"delegate_id"`
			TranscriptRef string `json:"transcript_ref"`
			Status        string `json:"status"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(item.Output)), &state) == nil {
			meta.DelegateID = envvars.FirstNonEmpty(meta.DelegateID, state.DelegateID)
			meta.TranscriptRef = envvars.FirstNonEmpty(meta.TranscriptRef, state.TranscriptRef)
			meta.Status = envvars.FirstNonEmpty(meta.Status, state.Status)
		}
	}
	if *meta == (appwire.OutlineDelegateMeta{}) {
		return nil
	}
	return meta
}

func jobStatus(toolName, output string) string {
	if toolName == "job_stop" {
		match := jobStopFooter.FindStringSubmatch(strings.TrimSpace(output))
		if match != nil {
			parts := strings.Split(match[1], " · ")
			if len(parts) > 1 {
				return strings.TrimSpace(parts[1])
			}
		}
		return ""
	}
	var decoded struct {
		Status string `json:"status"`
	}
	if json.Unmarshal([]byte(output), &decoded) == nil && decoded.Status != "" {
		return decoded.Status
	}
	return ""
}

func outlineWatchRecords(raw json.RawMessage, args map[string]any) ([]appwire.OutlineWatchRecord, string, bool) {
	if len(raw) == 0 {
		return nil, "", false
	}
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil {
		return nil, "", false
	}
	operation := stringArg(args, "operation")
	if operation == "" {
		operation = watchResultOperation(root)
	}
	hasBody := operation != "clear"
	entries := make([]any, 0)
	if watches, ok := root["watches"].([]any); ok {
		entries = append(entries, watches...)
	}
	if recent, ok := root["recent_watches"].([]any); ok {
		entries = append(entries, recent...)
	}
	if len(entries) == 0 {
		entries = append(entries, root)
	}
	records := make([]appwire.OutlineWatchRecord, 0, len(entries))
	for _, rawEntry := range entries {
		entry, ok := rawEntry.(map[string]any)
		if !ok {
			continue
		}
		record := appwire.OutlineWatchRecord{
			ID:        stringArg(entry, "watch_id"),
			State:     watchState(entry),
			Source:    stringArg(entry, "source"),
			Condition: envvars.FirstNonEmpty(stringArg(entry, "condition"), watchCondition(entry, args)),
			Note:      stringArg(entry, "note"),
			EndReason: stringArg(entry, "end_reason"),
		}
		if deliveries, ok := numberArg(entry, "deliveries"); ok {
			record.Deliveries = int(deliveries)
		}
		if record.ID == "" {
			continue
		}
		records = append(records, record)
	}
	if len(records) == 0 {
		return nil, "", false
	}
	summary := records[0].ID + " · " + records[0].State
	if operation == "list" {
		summary = watchListSummary(records)
	}
	return records, summary, hasBody
}

// watchListSummary counts a list result's rows the way the full-history list
// line does: active always, pending and ended only when nonzero.
func watchListSummary(records []appwire.OutlineWatchRecord) string {
	active, pending, ended := 0, 0, 0
	for _, record := range records {
		switch record.State {
		case "watching":
			active++
		case "pending":
			pending++
		default:
			ended++
		}
	}
	parts := []string{fmt.Sprintf("%d active", active)}
	if pending > 0 {
		parts = append(parts, fmt.Sprintf("%d pending", pending))
	}
	if ended > 0 {
		parts = append(parts, fmt.Sprintf("%d ended", ended))
	}
	return strings.Join(parts, " · ")
}

// watchResultOperation names a recorded watch result's operation when the
// call arguments do not carry one. Clear results are the summary-only shape;
// list and inspect results keep their body.
func watchResultOperation(root map[string]any) string {
	if _, ok := root["watches"].([]any); ok {
		return "list"
	}
	if _, ok := root["recent_watches"].([]any); ok {
		return "list"
	}
	if _, ok := root["deliveries"].(float64); ok {
		return "inspect"
	}
	if stringArg(root, "created_at") != "" || stringArg(root, "end_reason") != "" {
		return "inspect"
	}
	if watching, ok := root["watching"].(bool); ok && !watching && stringArg(root, "watch_id") != "" {
		if _, ok := root["replaced_existing"]; ok {
			return "clear"
		}
		if _, ok := root["fired"]; ok {
			return "clear"
		}
	}
	return ""
}

func watchState(entry map[string]any) string {
	if terminal, ok := entry["terminal_catchup"].(bool); ok && terminal {
		return "terminal-catch-up"
	}
	if stringArg(entry, "end_reason") != "" {
		return "ended"
	}
	watching, watchingPresent := entry["watching"].(bool)
	if watching {
		return "watching"
	}
	if _, replaced := entry["replaced_existing"]; replaced {
		return "cleared"
	}
	if _, fired := entry["fired"]; fired {
		return "cleared"
	}
	if watchingPresent {
		if stringArg(entry, "source") == "" {
			return "missing"
		}
		return "pending"
	}
	return "missing"
}

// watchCondition renders a watch's trigger from its create result, falling
// back to the create arguments for fields the result does not repeat. It
// follows the job_list form in agent/watch_projection.go so the collapsed row
// and the full result describe the trigger the same way.
func watchCondition(entry, args map[string]any) string {
	lookup := func(name string) (any, bool) {
		if value, ok := entry[name]; ok && value != nil {
			return value, true
		}
		value, ok := args[name]
		return value, ok
	}
	var parts []string
	if match, ok := lookup("output_match"); ok {
		if text, ok := match.(string); ok && text != "" {
			parts = append(parts, "output_match: "+clipBytes(text, outlineSummaryTargetClip))
		}
	}
	if seconds, ok := watchNumber(lookup, "after_seconds"); ok {
		parts = append(parts, fmt.Sprintf("after_seconds: %d", int(seconds)))
	}
	if seconds, ok := watchNumber(lookup, "repeat_seconds"); ok {
		parts = append(parts, fmt.Sprintf("repeat_seconds: %d", int(seconds)))
	}
	if millis, ok := watchNumber(lookup, "progress_interval_ms"); ok && millis > 0 {
		parts = append(parts, fmt.Sprintf("progress_interval_ms: %d", int(millis)))
	}
	if events, ok := lookup("events"); ok {
		if names := watchEventNames(events); len(names) > 0 {
			summary := "events: [" + strings.Join(names, ", ") + "]"
			if every, ok := watchNumber(lookup, "every"); ok && every > 1 {
				summary += fmt.Sprintf(" every %d", int(every))
			}
			if filter, found := lookup("event_filter"); found {
				if where := watchFilterSummary(filter); where != "" {
					summary += " where " + where
				}
			}
			parts = append(parts, summary)
		}
	}
	return strings.Join(parts, "; ")
}

func watchNumber(lookup func(string) (any, bool), name string) (float64, bool) {
	value, ok := lookup(name)
	if !ok {
		return 0, false
	}
	number, ok := value.(float64)
	return number, ok
}

func watchEventNames(value any) []string {
	events, ok := value.([]any)
	if !ok {
		return nil
	}
	names := make([]string, 0, len(events))
	for _, event := range events {
		name, ok := event.(string)
		if !ok || name == "" {
			continue
		}
		names = append(names, name)
	}
	return names
}

func watchFilterSummary(value any) string {
	filter, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	var parts []string
	if tool, ok := filter["tool_name"].(string); ok && tool != "" {
		parts = append(parts, "tool_name="+tool)
	}
	if status, ok := filter["status"].(string); ok && status != "" {
		parts = append(parts, "status="+status)
	}
	return strings.Join(parts, ", ")
}

// firstSubstantiveLine mirrors the web's plainQuoteLine: the first non-empty
// line that is not a heading, with emphasis and code markers removed.
func firstSubstantiveLine(text string) string {
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = markdownPlain(line)
		if line == "" {
			continue
		}
		return truncateUTF8(line, outlineFirstLineLimit)
	}
	return ""
}

// lastMeaningfulThoughtLine mirrors lastMeaningfulThoughtLine in the client's
// reasoning formatter: the last non-empty paragraph line, in plain markdown,
// clipped at outlineThoughtPreviewLimit code points with an ellipsis.
func lastMeaningfulThoughtLine(text string) string {
	lines := strings.Split(text, "\n")
	for _, raw := range slices.Backward(lines) {
		line := markdownPlain(strings.TrimSpace(raw))
		if line == "" {
			continue
		}
		return clipThoughtPreview(line, outlineThoughtPreviewLimit)
	}
	return ""
}

func markdownPlain(line string) string {
	line = stripMarkdownBlockPrefixes(strings.TrimSpace(line))
	return strings.Join(strings.Fields(plainMarkdownInline([]rune(line))), " ")
}

func stripMarkdownBlockPrefixes(line string) string {
	for {
		line = strings.TrimSpace(line)
		if prefix := markdownHeadingPrefix(line); prefix > 0 {
			line = line[prefix:]
			continue
		}
		switch {
		case strings.HasPrefix(line, ">"):
			line = line[1:]
		default:
			rest, ok := cutMarkdownListMarker(line)
			if !ok {
				return line
			}
			line = strings.TrimSpace(rest)
			if len(line) >= 3 && line[0] == '[' && line[2] == ']' &&
				(line[1] == ' ' || line[1] == 'x' || line[1] == 'X') {
				line = line[3:]
			}
		}
	}
}

func markdownHeadingPrefix(line string) int {
	length := 0
	for length < len(line) && length < 6 && line[length] == '#' {
		length++
	}
	if length == 0 || (length < len(line) && line[length] != ' ' && line[length] != '\t') {
		return 0
	}
	return length
}

func cutMarkdownListMarker(line string) (string, bool) {
	if len(line) >= 2 && (line[0] == '-' || line[0] == '+' || line[0] == '*') &&
		(line[1] == ' ' || line[1] == '\t') {
		return line[2:], true
	}
	digits := 0
	for digits < len(line) && digits < 9 && line[digits] >= '0' && line[digits] <= '9' {
		digits++
	}
	if digits > 0 && digits+1 < len(line) && (line[digits] == '.' || line[digits] == ')') &&
		(line[digits+1] == ' ' || line[digits+1] == '\t') {
		return line[digits+2:], true
	}
	return "", false
}

func plainMarkdownInline(runes []rune) string {
	var out strings.Builder
	for index := 0; index < len(runes); {
		switch rune := runes[index]; {
		case rune == '\\' && index+1 < len(runes) && isMarkdownPunctuation(runes[index+1]):
			out.WriteRune(runes[index+1])
			index += 2
		case rune == '`':
			if content, next, ok := markdownCodeSpan(runes, index); ok {
				out.WriteString(content)
				index = next
			} else {
				count := markdownDelimiterRun(runes, index, '`')
				out.WriteString(string(runes[index : index+count]))
				index += count
			}
		case rune == '!' && index+1 < len(runes) && runes[index+1] == '[':
			if label, next, ok := markdownLinkLabel(runes, index+1); ok {
				out.WriteString(plainMarkdownInline(label))
				index = next
			} else {
				out.WriteRune(rune)
				index++
			}
		case rune == '[':
			if label, next, ok := markdownLinkLabel(runes, index); ok {
				out.WriteString(plainMarkdownInline(label))
				index = next
			} else {
				out.WriteRune(rune)
				index++
			}
		case rune == '*' || rune == '_' || rune == '~':
			if content, next, ok := markdownEmphasis(runes, index, rune); ok {
				out.WriteString(plainMarkdownInline(content))
				index = next
			} else {
				out.WriteRune(rune)
				index++
			}
		default:
			out.WriteRune(rune)
			index++
		}
	}
	return out.String()
}

func markdownCodeSpan(runes []rune, start int) (string, int, bool) {
	count := markdownDelimiterRun(runes, start, '`')
	for index := start + count; index < len(runes); index++ {
		if runes[index] != '`' {
			continue
		}
		closing := markdownDelimiterRun(runes, index, '`')
		if closing != count {
			index += closing - 1
			continue
		}
		content := runes[start+count : index]
		if len(content) >= 2 && content[0] == ' ' && content[len(content)-1] == ' ' &&
			strings.TrimSpace(string(content)) != "" {
			content = content[1 : len(content)-1]
		}
		return string(content), index + closing, true
	}
	return "", start, false
}

func markdownLinkLabel(runes []rune, bracket int) ([]rune, int, bool) {
	depth := 1
	for close := bracket + 1; close < len(runes); close++ {
		switch runes[close] {
		case '\\':
			close++
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				if close+1 >= len(runes) || runes[close+1] != '(' {
					return nil, bracket, false
				}
				if end, ok := markdownLinkDestination(runes, close+1); ok {
					return runes[bracket+1 : close], end, true
				}
				return nil, bracket, false
			}
		}
	}
	return nil, bracket, false
}

func markdownLinkDestination(runes []rune, paren int) (int, bool) {
	depth := 1
	inAngle := false
	for index := paren + 1; index < len(runes); index++ {
		switch runes[index] {
		case '\\':
			index++
		case '<':
			inAngle = true
		case '>':
			inAngle = false
		case '(':
			if !inAngle {
				depth++
			}
		case ')':
			if !inAngle {
				depth--
				if depth == 0 {
					return index + 1, true
				}
			}
		}
	}
	return paren, false
}

func markdownEmphasis(runes []rune, start int, delimiter rune) ([]rune, int, bool) {
	count := markdownDelimiterRun(runes, start, delimiter)
	if delimiter == '~' {
		if count != 2 {
			return nil, start, false
		}
	} else if count > 2 {
		count = 2
	}
	if start+count >= len(runes) || unicode.IsSpace(runes[start+count]) {
		return nil, start, false
	}
	if delimiter == '_' && start > 0 && isAlphaNumeric(runes[start-1]) {
		return nil, start, false
	}
	for close := start + count; close+count <= len(runes); close++ {
		if !runesEqual(runes[close:close+count], delimiter) ||
			unicode.IsSpace(runes[close-1]) {
			continue
		}
		if delimiter == '_' && close+count < len(runes) && isAlphaNumeric(runes[close+count]) {
			continue
		}
		return runes[start+count : close], close + count, true
	}
	return nil, start, false
}

func markdownDelimiterRun(runes []rune, start int, delimiter rune) int {
	count := 0
	for start+count < len(runes) && runes[start+count] == delimiter {
		count++
	}
	return count
}

func runesEqual(runes []rune, delimiter rune) bool {
	for _, rune := range runes {
		if rune != delimiter {
			return false
		}
	}
	return true
}

func isAlphaNumeric(rune rune) bool {
	return unicode.IsLetter(rune) || unicode.IsDigit(rune)
}

func isMarkdownPunctuation(r rune) bool {
	return strings.ContainsRune("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", r)
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	return line
}

func lastLine(text string) string {
	_, line, _ := strings.CutLast(text, "\n")
	return line
}

func joinDetail(target, detail string) string {
	if target == "" {
		return detail
	}
	if detail == "" {
		return target
	}
	return target + " · " + detail
}

// ProducesOutputImages reports whether a tool's result can name files the call
// produced. Full history (outputImagesForToolCall) and outline extraction both
// scope their ScanOutputImagePaths call to this, so a file tool's preview comes
// from its own file argument rather than paths its result happens to mention.
// ShellToolNames carries the shell-family names, run_shell_command included.
func ProducesOutputImages(toolName string) bool {
	return toolName == "apply_patch" || slices.Contains(transcript.ShellToolNames, toolName)
}

// ScanOutputImagePaths returns up to limit unique image paths named in tool
// output, in order of first appearance. It is the parser shared by full
// history and outline extraction.
func ScanOutputImagePaths(output string, limit int) []string {
	matches := outputImageCandidate.FindAllStringSubmatch(output, -1)
	if len(matches) == 0 || limit <= 0 {
		return nil
	}
	seen := make(map[string]bool, len(matches))
	paths := make([]string, 0, min(len(matches), limit))
	for _, match := range matches {
		candidate := ""
		for i := 1; i < len(match); i++ {
			if match[i] != "" {
				candidate = strings.TrimSpace(match[i])
				break
			}
		}
		if candidate == "" || strings.Contains(candidate, "://") || seen[candidate] {
			continue
		}
		seen[candidate] = true
		paths = append(paths, candidate)
		if len(paths) >= limit {
			break
		}
	}
	return paths
}

func truncateUTF8(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

func clipThoughtPreview(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return strings.TrimRightFunc(string(runes[:limit]), unicode.IsSpace) + "…"
}

func clipBytes(text string, limit int) string {
	return truncateUTF8(strings.TrimSpace(text), limit)
}
