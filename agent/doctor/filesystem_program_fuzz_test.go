//go:build evenerfuzz

package doctor

import (
	"context"
	"encoding/base64"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/apilog"
)

const doctorFilesystemAbsentSID = "02wLIRxqmq3AUo6vl2OW3A"

// FuzzDoctorFilesystemProgram drives the doctor package through its real
// on-disk data plane. Each case creates a temp XDG-state home with transcripts,
// metadata, and jobs.jsonl records written through the production writers; it
// then resolves, loads, summarizes, and renders every public doctor report.
//
// SAFETY: the fixture is entirely below t.TempDir. It does not create a client,
// invoke a provider, shell, Git, network, or ambient-state command.
func FuzzDoctorFilesystemProgram(f *testing.F) {
	for _, seed := range [][]byte{
		nil,
		{0},
		{1, 2, 3},
		{0xff, 0x00, 0x4a, 0x91},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 48 {
			raw = raw[:48]
		}
		fixture := newDoctorFilesystemProgramFixture(t, raw)
		first := runDoctorFilesystemProgram(t, fixture, raw)
		second := runDoctorFilesystemProgram(t, fixture, raw)
		if !reflect.DeepEqual(first, second) {
			t.Fatalf("doctor filesystem program is not deterministic:\nfirst=%#v\nsecond=%#v", first, second)
		}
	})
}

type doctorFilesystemProgramFixture struct {
	base         string
	rootSID      string
	childSID     string
	grandSID     string
	observerSID  string
	noJobsSID    string
	duplicateID  string
	rootBucket   string
	childBucket  string
	overrideBase string
	overrideSID  string
	directBase   string
	directHash   string
}

type doctorFilesystemProgramTrace struct {
	Paths              []Paths
	Counts             []CountResult
	CountRenders       []string
	Transcripts        []TranscriptResult
	TranscriptRenders  []string
	APILogs            []APILogResult
	APILogRenders      []string
	Watches            []WatchReport
	WatchRenders       []string
	Trees              []TreeNode
	TreeRenders        []string
	ResolvedStateBases []string
}

func newDoctorFilesystemProgramFixture(t *testing.T, raw []byte) doctorFilesystemProgramFixture {
	t.Helper()
	base := t.TempDir()
	rootBucket := stateHomeBucket(base, hash1)
	childBucket := stateHomeBucket(base, hash2)
	token := doctorFilesystemProgramToken(raw)
	fixture := doctorFilesystemProgramFixture{
		base:        base,
		rootSID:     "02wMz5TxuyedWwYBSOAa00",
		childSID:    "02wMz5TxuyedWwYBSOAa01",
		grandSID:    "02wMz5TxuyedWwYBSOAa02",
		observerSID: "02wLIRxqmq3AUo6vl2OW37",
		noJobsSID:   "02wLIRxqmq3AUo6vl2OW38",
		duplicateID: "02wLIRxqmq3AUo6vl2OW39",
		rootBucket:  rootBucket,
		childBucket: childBucket,
	}

	resultTool := "submit_answer"
	longText := "assistant mentions read_file and delegate_send " + token + " " + strings.Repeat("x", DefaultTextMax+24)
	longArgs := `{"token":"` + token + `","payload":"` + strings.Repeat("a", argPreviewMax+24) + `"}`
	rootTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("read_file please " + token)}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			assistantText(longText),
			toolCall("read_file", `{"path":"notes.txt"}`),
			toolCall(resultTool, longArgs),
			{Kind: llm.ContentToolCall},
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResult("read_file", map[string]any{"token": token, "ok": true}, false),
			toolResult("shell", "failed\n"+token, true),
			{Kind: llm.ContentToolResult},
		}}),
	}
	attempts := []apilog.APIAttemptRecord{
		doctorAttempt("ag_program_normal", 1, apilog.AttemptSuccess, 100, 10000, 200, 9000, 20, 2),
		doctorAttempt("ag_program_empty", 1, apilog.AttemptSuccess, 50, 1000, 0, 0, 0, 0),
		doctorAttempt("ag_program_error", 1, apilog.AttemptProviderTimeout, 25, 0, 0, 0, 0, 0),
		doctorAttempt("ag_program_spike", 1, apilog.AttemptSuccess, 75, 60000, 500, 1000, 1, 0),
	}
	attempts[0].Request.HistoryMode = string(llm.HistoryModeResponsesDelta)
	attempts[1].Request.HistoryMode = string(llm.HistoryModeFullHistory)
	attempts[2].Request.HistoryMode = string(llm.HistoryModeFullHistoryFallback)
	apiRecords := make([]apilog.APILogRecord, 0, len(attempts)*2)
	for _, attempt := range attempts {
		apiRecords = append(apiRecords, attempt, doctorSettlement(attempt, 1))
	}
	writeRichSession(t, rootBucket, fixture.rootSID, rootTurns, apiRecords, schema.SessionMeta{
		Config:     schema.ConfigSnapshot{ResultToolName: resultTool},
		ObservedBy: []string{fixture.observerSID, doctorFilesystemAbsentSID},
	})
	writeRichSession(t, childBucket, fixture.childSID, []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{assistantText("child " + token)}}),
	}, nil, schema.SessionMeta{})
	writeRichSession(t, childBucket, fixture.grandSID, nil, nil, schema.SessionMeta{})
	writeRichSession(t, rootBucket, fixture.observerSID, nil, nil, schema.SessionMeta{})
	writeRichSession(t, rootBucket, fixture.noJobsSID, nil, nil, schema.SessionMeta{})
	writeRichSession(t, rootBucket, fixture.duplicateID, nil, nil, schema.SessionMeta{})
	writeRichSession(t, childBucket, fixture.duplicateID, nil, nil, schema.SessionMeta{})

	rootJobs := filepath.Join(rootBucket, "sessions", fixture.rootSID, "jobs.jsonl")
	childJobs := filepath.Join(childBucket, "sessions", fixture.childSID, "jobs.jsonl")
	grandJobs := filepath.Join(childBucket, "sessions", fixture.grandSID, "jobs.jsonl")
	for _, path := range []string{rootJobs, childJobs, grandJobs} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("create jobs fixture directory: %v", err)
		}
	}
	watchKey := jobstore.WatchSendKey{WatchID: "watch_a", VisibleSessionID: fixture.rootSID}
	watchDropKey := jobstore.WatchSendKey{WatchID: "watch_a", VisibleSessionID: fixture.rootSID, WatchTarget: "job:drop"}
	writeJobsEvents(t, rootJobs, []jobstore.Event{
		{Kind: jobstore.EventWatchRegistered, WatchID: "watch_a", Watch: &jobstore.WatchEvent{
			Generation: "wg1", OwnerSessionID: fixture.observerSID, VisibleSessionID: fixture.rootSID,
			Target: "job:root", SendTo: fixture.observerSID, Condition: "contains", ConfigHash: "fixture-config",
		}},
		{Kind: jobstore.EventWatchSendPending, WatchID: "watch_a", WatchSend: &jobstore.WatchSendState{Key: watchKey, DeliveryID: "delivery_a", UpdateSeq: 1}},
		{Kind: jobstore.EventWatchSendPending, WatchID: "watch_a", WatchSend: &jobstore.WatchSendState{Key: watchKey, DeliveryID: "delivery_a", UpdateSeq: 2}},
		{Kind: jobstore.EventWatchSendDelivered, WatchID: "watch_a", WatchSend: &jobstore.WatchSendState{
			Key: watchKey, DeliveryID: "delivery_a", UpdateSeq: 2, CoalescedCount: 2, TriggerIdentity: fixture.rootSID, TriggerReason: "contains",
		}},
		{Kind: jobstore.EventWatchSendDropped, WatchID: "watch_a", WatchSend: &jobstore.WatchSendState{
			Key: watchDropKey, DeliveryID: "delivery_drop", UpdateSeq: 1, DiagnosticReason: "runaway", SelfInfluenceDepth: 4,
		}},
		{Kind: jobstore.EventWatchSendEvicted, WatchID: "watch_orphan", WatchSend: &jobstore.WatchSendState{
			Key: jobstore.WatchSendKey{WatchID: "watch_orphan"}, DeliveryID: "delivery_evicted", UpdateSeq: 1,
		}},
	})
	writeDelegateEvents(t, filepath.Join(rootBucket, "sessions", fixture.rootSID, "delegates.jsonl"), []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "child", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:   fixture.childSID,
			TranscriptRef:    "proj:" + hash2 + ":" + fixture.childSID,
			OwnerSessionID:   fixture.rootSID,
			VisibleSessionID: fixture.rootSID,
			Task:             "research fixture",
			AgentType:        "researcher",
			ToolNameCeiling:  []string{"communicate"},
			Resumable:        true,
		}}},
		{Kind: delegatestore.EventDelegateRunStarted, DelegateID: "child", RunStarted: &delegatestore.RunStarted{
			Generation: 1,
			Trigger:    delegatestore.TriggerInitial,
			StartedAt:  time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC),
		}},
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "missing", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:   doctorFilesystemAbsentSID,
			TranscriptRef:    "proj:" + hash1 + ":" + doctorFilesystemAbsentSID,
			OwnerSessionID:   fixture.rootSID,
			VisibleSessionID: fixture.rootSID,
			Task:             "missing fixture",
			AgentType:        "missing",
			ToolNameCeiling:  []string{"communicate"},
			Resumable:        true,
		}}},
	})
	writeJobsEvents(t, childJobs, nil)
	writeDelegateEvents(t, filepath.Join(childBucket, "sessions", fixture.childSID, "delegates.jsonl"), []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "cycle", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:   fixture.rootSID,
			TranscriptRef:    "proj:" + hash1 + ":" + fixture.rootSID,
			OwnerSessionID:   fixture.childSID,
			VisibleSessionID: fixture.childSID,
			Task:             "cycle fixture",
			AgentType:        "cycle",
			ToolNameCeiling:  []string{"communicate"},
			Resumable:        true,
		}}},
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "grand", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:   fixture.grandSID,
			TranscriptRef:    "proj:" + hash2 + ":" + fixture.grandSID,
			OwnerSessionID:   fixture.childSID,
			VisibleSessionID: fixture.childSID,
			Task:             "leaf fixture",
			AgentType:        "leaf",
			ToolNameCeiling:  []string{"communicate"},
			Resumable:        true,
		}}},
	})
	writeJobsEvents(t, grandJobs, nil)
	if err := os.MkdirAll(filepath.Join(rootBucket, "sessions", fixture.noJobsSID, "jobs.jsonl"), 0o755); err != nil {
		t.Fatalf("create unreadable jobs fixture: %v", err)
	}
	fixture.overrideBase = t.TempDir()
	fixture.overrideSID = "02wMz5Txv47YP64RR3B9YJ"
	writeSession(t, fixture.overrideBase, fixture.overrideSID)
	fixture.directBase = t.TempDir()
	fixture.directHash = "Project-direct-0123456789"
	writeSession(t, filepath.Join(fixture.directBase, "evener", "projects", fixture.directHash), fixture.rootSID)
	return fixture
}

func runDoctorFilesystemProgram(t *testing.T, fixture doctorFilesystemProgramFixture, raw []byte) doctorFilesystemProgramTrace {
	t.Helper()
	trace := doctorFilesystemProgramTrace{}

	for _, selector := range []string{
		fixture.rootSID,
		"local:" + fixture.rootSID,
		"proj:" + hash1 + ":" + fixture.rootSID,
		"proj:" + hash2 + ":" + fixture.childSID,
	} {
		paths, err := Locate(fixture.base, selector)
		if err != nil || paths.SessionID == "" || paths.TranscriptPath == "" || paths.JobsPath == "" {
			t.Fatalf("Locate(%q) = %#v, %v", selector, paths, err)
		}
		trace.Paths = append(trace.Paths, paths)
	}
	if _, err := Locate(fixture.base, fixture.duplicateID); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous Locate error = %v", err)
	}
	if _, err := Locate(fixture.base, "local:"+doctorFilesystemAbsentSID); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing Locate error = %v", err)
	}
	if _, err := Locate(fixture.base, "proj:Project-abs-0123456789:"+fixture.rootSID); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing bucket Locate error = %v", err)
	}
	for _, selector := range []string{"", "current", "../escape", "local:../escape", "proj:bad", "proj::sid"} {
		if _, err := Locate(fixture.base, selector); err == nil {
			t.Fatalf("invalid selector %q unexpectedly resolved", selector)
		}
	}

	overridePaths, err := Locate(fixture.overrideBase, "local:"+fixture.overrideSID)
	if err != nil || overridePaths.TranscriptRef != "local:"+fixture.overrideSID {
		t.Fatalf("override Locate = %#v, %v", overridePaths, err)
	}
	trace.Paths = append(trace.Paths, overridePaths)
	direct, err := Locate(fixture.directBase, "proj:"+fixture.directHash+":"+fixture.rootSID)
	if err != nil || direct.ProjectID != fixture.directHash {
		t.Fatalf("direct named-bucket locate = %#v, %v", direct, err)
	}
	trace.Paths = append(trace.Paths, direct)

	t.Setenv("EVENER_STATE_DIR", fixture.base)
	t.Setenv("XDG_STATE_HOME", filepath.Join(fixture.base, "xdg"))
	resolveBase := func(flag string) string {
		base, err := ResolveStateBase(flag)
		if err != nil {
			t.Fatal(err)
		}
		return base
	}
	trace.ResolvedStateBases = append(trace.ResolvedStateBases, resolveBase("flag-state"), resolveBase(""))
	t.Setenv("EVENER_STATE_DIR", "")
	trace.ResolvedStateBases = append(trace.ResolvedStateBases, resolveBase(""))
	if trace.ResolvedStateBases[0] != "flag-state" || trace.ResolvedStateBases[1] != fixture.base || trace.ResolvedStateBases[2] != filepath.Join(fixture.base, "xdg") {
		t.Fatalf("ResolveStateBase precedence = %#v", trace.ResolvedStateBases)
	}
	t.Setenv("XDG_STATE_HOME", "")
	_, _ = ResolveStateBase("")
	originalGlob := globProjectBuckets
	globProjectBuckets = func(string) ([]string, error) { return nil, errors.New("scripted glob failure") }
	t.Cleanup(func() { globProjectBuckets = originalGlob })
	if _, err := Locate(fixture.base, fixture.rootSID); err == nil {
		t.Fatal("malformed bucket glob unexpectedly succeeded")
	}
	globProjectBuckets = originalGlob
	originalHome := doctorUserHomeDir
	doctorUserHomeDir = func() (string, error) { return "", errors.New("scripted home failure") }
	_, _ = ResolveStateBase("")
	doctorUserHomeDir = originalHome
	missing := filepath.Join(fixture.base, "missing.transcript.jsonl")
	if _, err := loadTranscriptContext(t.Context(), missing); err == nil {
		t.Fatal("missing transcript unexpectedly loaded")
	}
	badInterior := filepath.Join(fixture.base, "bad-interior.jsonl")
	if err := os.WriteFile(badInterior, []byte("{bad}\n{\"kind\":\"header\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTranscriptContext(t.Context(), badInterior); err == nil {
		t.Fatal("malformed interior transcript unexpectedly loaded")
	}
	badEntry := filepath.Join(fixture.base, "bad-entry.jsonl")
	if err := os.WriteFile(badEntry, []byte("{\"kind\":\"entry\",\"turn\":\"bad\"}\n{\"kind\":\"header\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTranscriptContext(t.Context(), badEntry); err == nil {
		t.Fatal("malformed transcript entry unexpectedly loaded")
	}
	if _, err := Count(t.Context(), fixture.base, "missing", "tool"); err == nil {
		t.Fatal("Count missing selector unexpectedly succeeded")
	}
	if _, err := Transcript(t.Context(), fixture.base, "missing", TranscriptOpts{}); err == nil {
		t.Fatal("Transcript missing selector unexpectedly succeeded")
	}
	_ = toolResultContentText(make(chan int))
	_ = toolResultContentText(nil)
	if _, err := Locate(fixture.base, "proj:"+hash1+":missing"); err == nil {
		t.Fatal("missing session in existing bucket unexpectedly resolved")
	}
	originalOpen := openDoctorTranscriptFile
	openDoctorTranscriptFile = func(context.Context, string) (transcript.History, error) {
		return nil, errors.New("scripted transcript read failure")
	}
	if _, err := Count(t.Context(), fixture.base, fixture.rootSID, "tool"); err == nil {
		t.Fatal("Count unreadable transcript unexpectedly succeeded")
	}
	if _, err := Transcript(t.Context(), fixture.base, fixture.rootSID, TranscriptOpts{}); err == nil {
		t.Fatal("Transcript unreadable transcript unexpectedly succeeded")
	}
	openDoctorTranscriptFile = originalOpen
	blankLine := filepath.Join(fixture.base, "blank-line.jsonl")
	if err := os.WriteFile(blankLine, []byte("\n{\"kind\":\"header\",\"format_version\":2,\"session_id\":\""+fixture.rootSID+"\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTranscriptContext(t.Context(), blankLine); err != nil {
		t.Fatal(err)
	}
	if _, err := Watches(t.Context(), fixture.base, "missing", WatchOpts{}); err == nil {
		t.Fatal("Watches missing selector unexpectedly succeeded")
	}
	_ = RenderWatches(WatchReport{SessionID: "edge", Watches: []WatchView{{MaxSelfInfluenceDepth: 1}}})
	for _, tool := range []string{"read_file", "submit_answer", "delegate_send"} {
		result, err := Count(t.Context(), fixture.base, fixture.rootSID, tool)
		if err != nil || result.SessionID != fixture.rootSID || result.Tool != tool {
			t.Fatalf("Count(%q) = %#v, %v", tool, result, err)
		}
		trace.Counts = append(trace.Counts, result)
		rendered := RenderCount(result)
		if !strings.Contains(rendered, tool) {
			t.Fatalf("RenderCount(%q) = %q", tool, rendered)
		}
		trace.CountRenders = append(trace.CountRenders, rendered)
	}
	if trace.Counts[0].Calls != 1 || trace.Counts[1].Calls != 1 || trace.Counts[2].Calls != 0 || trace.Counts[2].MentionsAssistantText == 0 {
		t.Fatalf("Count results = %#v", trace.Counts)
	}
	if _, err := Count(t.Context(), fixture.base, "local:"+doctorFilesystemAbsentSID, "read_file"); err == nil {
		t.Fatal("Count missing selector unexpectedly succeeded")
	}

	ranges := []string{"", "last:1", "start:2", "2-3", "3-1", "last:not-a-number"}
	for _, rangeArg := range ranges {
		result, err := Transcript(t.Context(), fixture.base, fixture.rootSID, TranscriptOpts{Range: rangeArg})
		if err != nil || result.TurnsRendered+result.Elided != result.TurnsTotal || result.ResultTool != "submit_answer" {
			t.Fatalf("Transcript(%q) = %#v, %v", rangeArg, result, err)
		}
		trace.Transcripts = append(trace.Transcripts, result)
		outline := RenderTranscript(result, "outline")
		markdown := RenderTranscript(result, "markdown")
		if !strings.Contains(outline, "turns_total=") || !strings.Contains(markdown, "result_tool=submit_answer") {
			t.Fatalf("RenderTranscript(%q) = outline:%q markdown:%q", rangeArg, outline, markdown)
		}
		trace.TranscriptRenders = append(trace.TranscriptRenders, outline, markdown)
	}
	if len(trace.Transcripts[0].Turns) != 3 || !trace.Transcripts[0].Turns[1].ToolCalls[1].IsResult || len(trace.Transcripts[0].Turns[2].ToolResults) != 2 {
		t.Fatalf("Transcript summaries = %#v", trace.Transcripts[0])
	}
	if _, err := Transcript(t.Context(), fixture.base, "local:"+doctorFilesystemAbsentSID, TranscriptOpts{}); err == nil {
		t.Fatal("Transcript missing selector unexpectedly succeeded")
	}
	if got := toolResultContentText(math.Inf(1)); got != "+Inf" {
		t.Fatalf("toolResultContentText marshal fallback = %q", got)
	}
	if got := resolveResultTool(Paths{BucketDir: t.TempDir(), SessionID: "missing"}); got != "communicate" {
		t.Fatalf("resolveResultTool missing meta = %q", got)
	}
	if _, err := loadTranscriptContext(t.Context(), filepath.Join(t.TempDir(), "missing.transcript.jsonl")); err == nil {
		t.Fatal("loadTranscriptContext missing path unexpectedly succeeded")
	}

	apiOpts := []APILogOpts{
		{},
		{EmptyOnly: true},
		{ErrorsOnly: true},
		{CacheSpikes: true},
		{CacheSpikes: true, SpikeThreshold: 500},
		{SummaryOnly: true},
	}
	for _, opts := range apiOpts {
		result, err := APILog(context.Background(), fixture.base, fixture.rootSID, opts)
		if err != nil || result.SessionID != fixture.rootSID ||
			!hasIntValue(result.Totals.InputTokens, 71000) ||
			!hasIntValue(result.Totals.OutputTokens, 700) ||
			!hasIntValue(result.Totals.TotalTokens, 71700) {
			t.Fatalf("APILog(context.Background(), %#v) = %#v, %v", opts, result, err)
		}
		trace.APILogs = append(trace.APILogs, result)
		rendered := RenderAPILog(result, opts)
		if !strings.Contains(rendered, "session "+fixture.rootSID) {
			t.Fatalf("RenderAPILog(%#v) = %q", opts, rendered)
		}
		trace.APILogRenders = append(trace.APILogRenders, rendered)
	}
	if trace.APILogs[0].Totals.Calls != 4 || trace.APILogs[1].Totals.Empties != 1 || len(trace.APILogs[2].Calls) != 1 || len(trace.APILogs[3].Calls) != 1 {
		t.Fatalf("APILog reports = %#v", trace.APILogs)
	}
	if _, err := APILog(context.Background(), fixture.base, "local:"+doctorFilesystemAbsentSID, APILogOpts{}); err == nil {
		t.Fatal("APILog missing selector unexpectedly succeeded")
	}

	watchOpts := []WatchOpts{{}, {SelfLoopsOnly: true}, {WatchID: "watch_a"}, {WatchID: "doctor_absent", SelfLoopsOnly: true}}
	for _, opts := range watchOpts {
		result, err := Watches(t.Context(), fixture.base, fixture.rootSID, opts)
		if err != nil || result.SessionID != fixture.rootSID {
			t.Fatalf("Watches(%#v) = %#v, %v", opts, result, err)
		}
		trace.Watches = append(trace.Watches, result)
		rendered := RenderWatches(result)
		if !strings.Contains(rendered, "session "+fixture.rootSID) {
			t.Fatalf("RenderWatches(%#v) = %q", opts, rendered)
		}
		trace.WatchRenders = append(trace.WatchRenders, rendered)
	}
	if len(trace.Watches[0].Watches) < 2 || trace.Watches[0].Watches[0].Generation != "wg1" || len(trace.Watches[1].Watches) != 1 || trace.Watches[1].Watches[0].RunawayDrops == 0 || len(trace.Watches[3].Watches) != 0 {
		t.Fatalf("Watch reports = %#v", trace.Watches)
	}
	if _, err := Watches(t.Context(), fixture.base, fixture.noJobsSID, WatchOpts{}); err == nil {
		t.Fatal("Watches unreadable jobs unexpectedly succeeded")
	}
	if got := terminalKind(jobstore.EventKind("unknown")); got != "unknown" {
		t.Fatalf("terminalKind default = %q", got)
	}

	for _, opts := range []TreeOpts{{Depth: 1, Observers: true}, {Depth: 3, Observers: true}, {Depth: maxTreeDepth + 1}} {
		result, err := Tree(t.Context(), fixture.base, fixture.rootSID, opts)
		if err != nil || result.SessionID != fixture.rootSID {
			t.Fatalf("Tree(%#v) = %#v, %v", opts, result, err)
		}
		trace.Trees = append(trace.Trees, result)
		rendered := RenderTree(result)
		if !strings.Contains(rendered, fixture.rootSID) {
			t.Fatalf("RenderTree(%#v) = %q", opts, rendered)
		}
		trace.TreeRenders = append(trace.TreeRenders, rendered)
	}
	if !doctorFilesystemProgramTreeHasNote(trace.Trees[0], "depth limit") || !doctorFilesystemProgramTreeHasNote(trace.Trees[1], "already shown") || !doctorFilesystemProgramTreeHasNote(trace.Trees[1], "transcript not found") {
		t.Fatalf("Tree notes = %#v", trace.Trees)
	}
	noJobsTree, err := Tree(t.Context(), fixture.base, fixture.noJobsSID, TreeOpts{})
	if err != nil || !strings.Contains(noJobsTree.Note, "jobs unreadable") {
		t.Fatalf("Tree unreadable jobs = %#v, %v", noJobsTree, err)
	}
	if _, err := Tree(t.Context(), fixture.base, "local:"+doctorFilesystemAbsentSID, TreeOpts{}); err == nil {
		t.Fatal("Tree missing selector unexpectedly succeeded")
	}
	return trace
}

func doctorFilesystemProgramToken(raw []byte) string {
	if len(raw) == 0 {
		return "empty"
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func doctorFilesystemProgramTreeHasNote(node TreeNode, want string) bool {
	if strings.Contains(node.Note, want) {
		return true
	}
	for _, child := range node.Children {
		if doctorFilesystemProgramTreeHasNote(child, want) {
			return true
		}
	}
	return false
}
