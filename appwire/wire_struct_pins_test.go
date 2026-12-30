package appwire

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

type wireShapeCase struct {
	name      string
	value     any
	exact     string
	wantJSON  string
	keys      []string
	fields    map[string]string
	contain   []string
	absent    []string
	roundTrip bool
}

type wireShapeDecode struct {
	name string
	raw  string
	want any
}

type wireShapePin struct {
	name    string
	typ     reflect.Type
	fields  string
	cases   []wireShapeCase
	decodes []wireShapeDecode
	extra   func(t *testing.T)
}

type providerDescriptorV3 struct {
	VarsEnv []string `json:"varsEnv"`
}

// TestStructWirePins pins the JSON wire shape of each struct: the exact tag,
// omitempty/omitzero option and order of every field, plus the marshal, decode
// and round-trip expectations of the per-type tests it replaces.
func TestStructWirePins(t *testing.T) {
	for _, pin := range wireStructPins {
		t.Run(pin.name, func(t *testing.T) {
			if got := jsonFieldDescriptors(pin.typ); got != pin.fields {
				t.Fatalf("JSON fields = %q, want %q", got, pin.fields)
			}
			for _, c := range pin.cases {
				checkWireShapeCase(t, c)
			}
			for _, d := range pin.decodes {
				checkWireShapeDecode(t, pin.typ, d)
			}
			if pin.extra != nil {
				pin.extra(t)
			}
		})
	}
}

func jsonFieldDescriptors(typ reflect.Type) string {
	var parts []string
	var walk func(reflect.Type)
	walk = func(t reflect.Type) {
		for field := range t.Fields() {
			tag := strings.TrimSpace(field.Tag.Get("json"))
			if field.Anonymous && tag == "" && field.Type.Kind() == reflect.Struct {
				walk(field.Type)
				continue
			}
			if tag == "" {
				tag = field.Name
			}
			parts = append(parts, tag)
		}
	}
	walk(typ)
	return strings.Join(parts, " ")
}

func checkWireShapeCase(t *testing.T, c wireShapeCase) {
	t.Helper()
	raw, err := json.Marshal(c.value)
	if err != nil {
		t.Fatalf("%s: marshal: %v", c.name, err)
	}
	if c.exact != "" && string(raw) != c.exact {
		t.Fatalf("%s: got %s, want %s", c.name, raw, c.exact)
	}
	if c.wantJSON != "" {
		var got, want any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("%s: marshal produced invalid JSON %s: %v", c.name, raw, err)
		}
		if err := json.Unmarshal([]byte(c.wantJSON), &want); err != nil {
			t.Fatalf("%s: bad expectation: %v", c.name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: wire mismatch:\nwant %s\ngot  %s", c.name, c.wantJSON, raw)
		}
	}
	if c.keys != nil || len(c.fields) > 0 {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil {
			t.Fatalf("%s: marshal produced non-object %s: %v", c.name, raw, err)
		}
		if c.keys != nil {
			if len(object) != len(c.keys) {
				t.Fatalf("%s: keys of %s = %d, want exactly %v", c.name, raw, len(object), c.keys)
			}
			for _, key := range c.keys {
				if _, ok := object[key]; !ok {
					t.Fatalf("%s: %s has no key %q, want exactly %v", c.name, raw, key, c.keys)
				}
			}
		}
		for key, want := range c.fields {
			if got := string(object[key]); got != want {
				t.Fatalf("%s: field %q = %s, want %s in %s", c.name, key, got, want, raw)
			}
		}
	}
	for _, want := range c.contain {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("%s: marshal=%s missing %s", c.name, raw, want)
		}
	}
	for _, banned := range c.absent {
		if strings.Contains(string(raw), banned) {
			t.Fatalf("%s: marshal=%s should not contain %s", c.name, raw, banned)
		}
	}
	if c.roundTrip {
		target := reflect.New(reflect.TypeOf(c.value))
		if err := json.Unmarshal(raw, target.Interface()); err != nil {
			t.Fatalf("%s: unmarshal %s: %v", c.name, raw, err)
		}
		if got := target.Elem().Interface(); !reflect.DeepEqual(got, c.value) {
			t.Fatalf("%s: roundtrip=%+v, want %+v", c.name, got, c.value)
		}
	}
}

func checkWireShapeDecode(t *testing.T, rowType reflect.Type, d wireShapeDecode) {
	t.Helper()
	target := reflect.New(rowType).Interface()
	err := json.Unmarshal([]byte(d.raw), target)
	if err != nil {
		t.Fatalf("%s: Unmarshal(%s) = %v, want nil", d.name, d.raw, err)
	}
	got := reflect.ValueOf(target).Elem().Interface()
	if !reflect.DeepEqual(got, d.want) {
		t.Fatalf("%s: decoded = %+v, want %+v", d.name, got, d.want)
	}
}

var (
	wirePluginComponents = PluginComponents{
		Skills: []string{"one"}, Hooks: []PluginHookEvent{{Event: "PreToolUse", Count: 2}},
		MCPServers: []string{"lookup"}, Warnings: []string{"warning-sentinel"},
	}
	wirePreviewCandidate = PluginLaunchCandidate{
		Name: "alpha", Version: "1.2.3", Description: "desc", Source: "directory", Marketplace: "acme", Path: "/plugins/alpha",
		Selected: true, SkillCount: 1, AgentCount: 2, CommandCount: 3, HookCount: 4, MCPCount: 5,
	}
	wireInstanceEntry = InstanceEntry{
		Name: "work", Base: "openai", ProviderID: "openai", Protocol: "openai-responses", Surface: "generic", Auth: "bearer",
		BaseURL: "https://gw.example.test/v1", Vars: map[string]string{"AWS_REGION": "us-east-1"}, Implicit: false, Hidden: false,
		IsDefault: true, AuthModes: []string{"apiKey"}, ActiveSource: "env:WORK_KEY", HasStoredFile: true, HasStoredOAuth: false,
		EnvVar: "WORK_KEY", CredentialRequired: true, Warnings: []string{"no credential"},
	}
	wireProviderDescriptor = ProviderDescriptor{
		ID: "openai", Name: "OpenAI", Protocol: "openai-responses", Auth: "bearer",
		VarsEnv: []string{"OPENAI_BASE_URL"}, Vars: map[string]string{"BASE_URL": "OPENAI_BASE_URL"},
		APIKeyEnv: []string{"OPENAI_API_KEY"}, Implicit: true,
	}
	wireJobInfo = EvenerJobInfo{
		JobID: "job_1", JobType: "shell", Status: "failed", Reason: "exit", ExitCode: new(2), OutputBytes: 0,
		TranscriptRef: "local:child", FromWatch: true, ParentDelegateID: "dlg_parent",
	}
	wireDelegateInfo = EvenerDelegateInfo{
		DelegateID: "dlg_1", OwnerSessionID: "owner", RootSessionID: "root", ChildSessionID: "child", TranscriptRef: "local:child",
		ParentDelegateID: "dlg_parent", Type: "delegate", Lifecycle: "idle", Phase: "idle", Status: "idle", Resumable: true, NeedsAttention: true,
		ProjectionRevision: 9, Message: json.RawMessage("null"), StructuredResult: json.RawMessage("null"), StructuredValid: new(true),
		StructuredReason: "valid null", ExhaustionBudget: "max_tool_rounds_per_input", ExhaustionLimit: 4,
		ExhaustionResumable: new(false), RunningForMS: new(int64(1200)), Warnings: []string{"warning"}, Diagnostics: []string{"diagnostic"},
		Usage:    &EvenerUsage{InputTokens: 3, OutputTokens: 2, CacheReadTokens: 1, TotalTokens: 5},
		Worktree: &JobActivityWorktree{Path: "/tmp/lane", Branch: "delegate/lane", HeadSHA: "abc", Ahead: 2, Dirty: true},
	}
	wireEffectiveModel = InstanceModelEffective{
		ContextWindow: new(1_000_000), MaxInputTokens: new(900_000), CompactionThreshold: new(250_000), MaxOutputTokens: new(64_000),
		Reasoning: new(true), DefaultEffort: "high", EffortValues: []string{"low", "medium", "high"}, InputModalities: []string{"text", "image"},
		Tools: new(false), Protocol: "anthropic", Surface: "anthropic", ThinkingFormat: "anthropic", ThinkingShape: "budget+effort",
		WireID: "claude-opus-4-5-20251101", AliasOf: "claude-opus-4-5",
	}
	wireAuthoredModel = InstanceModelAuthored{CompactionThreshold: new(250_000), Tools: new(false)}
	wireNavigation    = NavigationMutation{GenerationID: "generation-a", Targets: []NavigationInvalidationTarget{}}
	wireSection       = PinSection{ID: "section-a", Name: "Research", MemberCount: 1}
)

var wireStructPins = []wireShapePin{
	{
		name:   "LaunchConfigLayer",
		typ:    reflect.TypeFor[LaunchConfigLayer](),
		fields: "schema,omitempty model,omitempty fastCheapModel,omitempty agent,omitempty reasoningEffort,omitempty contextStrategy,omitempty compactAtPercent,omitempty openAIResponsesContinuation,omitempty providerIdleTimeout,omitempty sandbox,omitempty commitProvenance,omitempty sessionSpawning,omitempty worktreeDir,omitempty sandboxNet,omitempty maxRounds,omitempty maxSubagentDepth,omitempty maxConcurrentDelegateTurns,omitempty maxRetainedTerminal,omitempty nonInteractive,omitempty memoryEnabled,omitempty appReplaySize,omitempty skillsDirs,omitempty pluginDirs,omitempty mcpConfigs,omitempty systemPromptMode,omitempty systemPromptFile,omitempty systemPromptText,omitempty systemPromptAppendMode,omitempty systemPromptAppendFile,omitempty systemPromptAppendText,omitempty systemPromptAppend,omitempty modelFallbacks,omitempty enabledPlugins,omitempty mcps,omitempty env,omitempty verbose,omitempty apiLog,omitempty traceFile,omitempty cpuProfile,omitempty exportATIFPath,omitempty exportATIFProviderHandles,omitempty",
		cases: []wireShapeCase{
			{name: "nil enabled plugins", value: LaunchConfigLayer{}, absent: []string{`"enabledPlugins"`}},
			{name: "empty enabled plugins", value: LaunchConfigLayer{EnabledPlugins: new([]string{})}, contain: []string{`"enabledPlugins":[]`}, roundTrip: true},
			{name: "named enabled plugins", value: LaunchConfigLayer{EnabledPlugins: new([]string{"alpha", "beta"})}, contain: []string{`"enabledPlugins":["alpha","beta"]`}, roundTrip: true},
			{name: "explicit session spawning off", value: LaunchConfigLayer{SessionSpawning: new(false)}, contain: []string{`"sessionSpawning":false`}, roundTrip: true},
		},
	},
	{
		name: "PluginPreviewParams", typ: reflect.TypeFor[PluginPreviewParams](), fields: "cwd launchOverrides,omitempty",
		cases: []wireShapeCase{{
			name: "preview params", value: PluginPreviewParams{CWD: "/work", LaunchOverrides: &LaunchConfigLayer{EnabledPlugins: new([]string{})}},
			keys: []string{"cwd", "launchOverrides"}, contain: []string{`"cwd":"/work"`, `"enabledPlugins":[]`}, roundTrip: true,
		}},
	},
	{
		name: "PluginPreviewResponse", typ: reflect.TypeFor[PluginPreviewResponse](), fields: "plugins diagnostics,omitempty selectionErrors,omitempty",
		cases: []wireShapeCase{
			{
				name: "full preview",
				value: PluginPreviewResponse{
					Plugins:         []PluginLaunchCandidate{wirePreviewCandidate},
					Diagnostics:     []PluginDiagnostic{{Name: "bad", Path: "/bad", Source: "directory", Message: "invalid"}},
					SelectionErrors: []PluginSelectionError{{Name: "missing", Reason: "no valid plugin candidate"}},
				},
				keys: []string{"plugins", "diagnostics", "selectionErrors"}, roundTrip: true,
			},
			{
				name: "preview with components",
				value: PluginPreviewResponse{Plugins: []PluginLaunchCandidate{{
					Name: "alpha", Source: "directory", Selected: true, Components: &wirePluginComponents,
				}}},
				keys: []string{"plugins"}, roundTrip: true,
			},
		},
	},
	{
		name: "PluginLaunchCandidate", typ: reflect.TypeFor[PluginLaunchCandidate](),
		fields: "name version,omitempty description,omitempty source marketplace,omitempty path,omitempty selected skillCount agentCount commandCount hookCount mcpCount components,omitempty",
		cases: []wireShapeCase{
			{
				name: "full candidate", value: wirePreviewCandidate,
				keys: []string{"name", "version", "description", "source", "marketplace", "path", "selected", "skillCount", "agentCount", "commandCount", "hookCount", "mcpCount"}, roundTrip: true,
			},
			{
				name: "bare candidate", value: PluginLaunchCandidate{Name: "alpha", Source: "directory"},
				keys: []string{"name", "source", "selected", "skillCount", "agentCount", "commandCount", "hookCount", "mcpCount"}, absent: []string{`"components"`}, roundTrip: true,
			},
			{
				name: "candidate with components", value: PluginLaunchCandidate{Name: "alpha", Source: "directory", Selected: true, Components: &wirePluginComponents},
				keys: []string{"name", "source", "selected", "skillCount", "agentCount", "commandCount", "hookCount", "mcpCount", "components"}, roundTrip: true,
			},
		},
	},
	{
		name: "PluginComponents", typ: reflect.TypeFor[PluginComponents](), fields: "skills,omitempty agents,omitempty commands,omitempty hooks,omitempty mcpServers,omitempty warnings,omitempty",
		cases: []wireShapeCase{{
			name: "populated components", value: wirePluginComponents, keys: []string{"skills", "hooks", "mcpServers", "warnings"}, roundTrip: true,
		}},
	},
	{
		name: "PluginHookEvent", typ: reflect.TypeFor[PluginHookEvent](), fields: "event count",
		cases: []wireShapeCase{{name: "hook event", value: PluginHookEvent{Event: "PreToolUse", Count: 2}, exact: `{"event":"PreToolUse","count":2}`, roundTrip: true}},
	},
	{
		name: "PluginDiagnostic", typ: reflect.TypeFor[PluginDiagnostic](), fields: "name,omitempty path,omitempty source,omitempty message",
		cases: []wireShapeCase{{name: "plugin diagnostic", value: PluginDiagnostic{Name: "bad", Path: "/bad", Source: "directory", Message: "invalid"}, exact: `{"name":"bad","path":"/bad","source":"directory","message":"invalid"}`, roundTrip: true}},
	},
	{
		name: "PluginSelectionError", typ: reflect.TypeFor[PluginSelectionError](), fields: "name reason",
		cases: []wireShapeCase{{name: "selection error", value: PluginSelectionError{Name: "missing", Reason: "no valid plugin candidate"}, exact: `{"name":"missing","reason":"no valid plugin candidate"}`, roundTrip: true}},
	},
	{
		name: "ThreadResumeParams", typ: reflect.TypeFor[ThreadResumeParams](), fields: "ref,omitempty sessionId,omitempty automatic,omitempty",
		cases: []wireShapeCase{{name: "resume params stay selection free", value: ThreadResumeParams{Ref: "local:session", Session: "session"}, absent: []string{"enabledPlugins", "launchOverrides"}}},
	},
	{
		name: "ArchiveResponse", typ: reflect.TypeFor[ArchiveResponse](), fields: "ok navigation navigationDeferred,omitempty",
		cases: []wireShapeCase{
			{name: "committed archive response omits deferred", value: ArchiveResponse{OK: true, Navigation: NavigationMutation{GenerationID: "gen"}}, keys: []string{"ok", "navigation"}, absent: []string{`"navigationDeferred"`}},
			{name: "deferred archive response carries flag", value: ArchiveResponse{OK: true, Navigation: NavigationMutation{GenerationID: "gen"}, NavigationDeferred: true}, keys: []string{"ok", "navigation", "navigationDeferred"}, contain: []string{`"navigationDeferred":true`, `"generation_id":"gen"`}},
		},
	},
	{
		name: "NavigationMutation", typ: reflect.TypeFor[NavigationMutation](), fields: "generation_id targets deferred,omitempty",
		cases: []wireShapeCase{
			{name: "pinning navigation mutation", value: wireNavigation, exact: `{"generation_id":"generation-a","targets":[]}`, roundTrip: true},
			{name: "archive navigation mutation", value: NavigationMutation{GenerationID: "gen"}, exact: `{"generation_id":"gen","targets":[]}`},
		},
	},
	{
		name: "ThreadItem", typ: reflect.TypeFor[ThreadItem](),
		fields: "conversationProvenance,omitempty actor,omitempty observation,omitempty authorship,omitempty type id transcriptKey,omitempty position,omitempty turnId,omitempty transcriptEntryIndex,omitempty text,omitempty delta,omitempty images,omitempty toolName,omitempty callId,omitempty argumentsJson,omitempty description,omitempty output,omitempty error,omitempty truncated,omitempty truncatedBytes,omitempty bodyOmitted,omitempty bodyBytes,omitempty ephemeralFlush,omitempty outlineMeta,omitempty inFlight,omitempty fetchCursor,omitempty outputImages,omitzero status,omitempty prevalOnly,omitempty startedAt,omitempty completedAt,omitempty durationMs,omitempty exitCode,omitempty raw,omitempty eventKind,omitempty source,omitempty steeringKind,omitempty clientMutationId,omitempty conversationInputIds,omitempty version,omitempty roundId,omitempty completedAtEntry,omitempty files,omitempty",
		cases: []wireShapeCase{{
			name: "output images roundtrip",
			value: ThreadItem{Type: "commandExecution", ID: "item_tool_1", ToolName: "shell", OutputImages: []OutputImage{{
				Source: "shell-path", Name: "out.png", MediaType: "image/png", Size: 67,
				URL: "/doc/image?session=01ABC&path=out.png", SHA: "abc123", Path: "out.png",
			}}},
			contain: []string{`"outputImages"`}, roundTrip: true,
		}},
	},
	{
		name: "OutputImage", typ: reflect.TypeFor[OutputImage](), fields: "source name,omitempty mediaType,omitempty size,omitempty url,omitempty sha,omitempty path,omitempty",
		cases: []wireShapeCase{{
			name: "output image roundtrip",
			value: OutputImage{Source: "shell-path", Name: "out.png", MediaType: "image/png", Size: 67,
				URL: "/doc/image?session=01ABC&path=out.png", SHA: "abc123", Path: "out.png"},
			exact:     `{"source":"shell-path","name":"out.png","mediaType":"image/png","size":67,"url":"/doc/image?session=01ABC\u0026path=out.png","sha":"abc123","path":"out.png"}`,
			roundTrip: true,
		}},
	},
	{
		name: "DiagnosticCause", typ: reflect.TypeFor[DiagnosticCause](), fields: "kind provider,omitempty model,omitempty status,omitempty",
		cases: []wireShapeCase{
			{name: "diagnostic cause roundtrip", value: DiagnosticCause{Kind: "provider", Provider: "anthropic", Model: "claude-opus-4-7", Status: 503}, exact: `{"kind":"provider","provider":"anthropic","model":"claude-opus-4-7","status":503}`, roundTrip: true},
			{name: "diagnostic cause omits empty optional fields", value: DiagnosticCause{Kind: "provider"}, exact: `{"kind":"provider"}`, absent: []string{`"provider":`, `"model":`, `"status":`}, contain: []string{`"kind":"provider"`}},
		},
	},
	{
		name: "EvenerDiagnostics", typ: reflect.TypeFor[EvenerDiagnostics](),
		fields: "commands,omitzero tools,omitempty mcp,omitempty skills,omitempty plugins,omitzero hookEvents,omitempty jobs,omitempty delegates,omitempty watches,omitempty turnSlots,omitempty agents,omitempty delegateDiagnostics,omitempty skillDiagnostics,omitempty",
		cases: []wireShapeCase{
			{
				name:  "diagnostics jobs",
				value: EvenerDiagnostics{Jobs: []EvenerJobInfo{wireJobInfo}},
				contain: []string{
					`"jobs"`, `"jobId":"job_1"`, `"jobType":"shell"`, `"status":"failed"`, `"reason":"exit"`, `"exitCode":2`,
					`"outputBytes":0`, `"transcriptRef":"local:child"`, `"fromWatch":true`, `"parentDelegateId":"dlg_parent"`,
				},
				absent: []string{`"subagents"`, `"turnsUsed"`, `"job_id"`, `"job_type"`}, roundTrip: true,
			},
			{
				name:  "diagnostics delegates",
				value: EvenerDiagnostics{Delegates: []EvenerDelegateInfo{wireDelegateInfo}, TurnSlots: &EvenerTurnSlots{InUse: 2, Cap: 50, Jobs: 1, Drives: 1}},
				contain: []string{
					`"delegates"`, `"delegateId":"dlg_1"`, `"message":null`, `"structuredResult":null`, `"needsAttention":true`,
					`"projectionRevision":9`, `"turnSlots"`,
				},
				absent: []string{"waitIgnoredReason", "jobId", "generation"}, roundTrip: true,
			},
			{name: "nil plugin inventory", value: EvenerDiagnostics{Tools: []EvenerToolInfo{{Name: "shell", Source: "builtin"}}}, absent: []string{`"plugins"`}},
			{name: "empty plugin inventory", value: EvenerDiagnostics{Plugins: []EvenerPluginInfo{}}, contain: []string{`"plugins":[]`}, roundTrip: true},
		},
	},
	{
		name: "EvenerJobInfo", typ: reflect.TypeFor[EvenerJobInfo](),
		fields: "jobId jobType status reason,omitempty exhaustionBudget,omitempty exhaustionLimit,omitempty resumable,omitempty exitCode,omitempty outputBytes transcriptRef,omitempty fromWatch,omitempty background,omitempty command,omitempty intent,omitempty parentDelegateId,omitempty delegateId,omitempty task,omitempty originTurnId,omitempty originToolCallId,omitempty originItemId,omitempty",
		cases: []wireShapeCase{
			{
				name: "job diagnostics", value: wireJobInfo,
				contain: []string{`"jobId":"job_1"`, `"jobType":"shell"`, `"status":"failed"`, `"reason":"exit"`, `"exitCode":2`, `"outputBytes":0`, `"transcriptRef":"local:child"`, `"fromWatch":true`, `"parentDelegateId":"dlg_parent"`},
				absent:  []string{`"job_id"`, `"job_type"`}, roundTrip: true,
			},
			{
				name:  "job exhaustion fields",
				value: EvenerJobInfo{JobID: "job_exhausted", JobType: "delegate", Status: "exhausted", Reason: "tool_round_budget_exhausted", ExhaustionBudget: "max_tool_rounds_per_input", ExhaustionLimit: 1, Resumable: new(true)},
				contain: []string{
					`"status":"exhausted"`, `"reason":"tool_round_budget_exhausted"`, `"exhaustionBudget":"max_tool_rounds_per_input"`, `"exhaustionLimit":1`, `"resumable":true`,
				},
				absent: []string{"exhaustion_budget", "exhaustion_limit"}, roundTrip: true,
			},
		},
	},
	{
		name: "EvenerDelegateInfo", typ: reflect.TypeFor[EvenerDelegateInfo](),
		fields: "runGeneration delegateId ownerSessionId logicalOwnerSessionId,omitempty rootSessionId childSessionId childRef,omitempty transcriptRef parentDelegateId,omitempty type lifecycle phase status outcome,omitempty reason,omitempty error,omitempty terminal,omitempty resumable needsAttention notResumableReason,omitempty projectionRevision reportPreview,omitempty reportPreviewTruncated,omitempty task,omitempty description,omitempty agentType,omitempty requestedModel,omitempty resolvedProfileId,omitempty resolvedModel,omitempty model,omitempty reasoningEffort,omitempty originTurnId,omitempty originToolCallId,omitempty originItemId,omitempty runStartedAt,omitempty runEndedAt,omitempty latestActivityAt,omitempty drainHeldByJobs,omitempty runningJobCount,omitempty oldestRunningJobStartedAt,omitempty drainHeldBySubagents,omitempty runningSubagentCount,omitempty holdSequence,omitempty latestIntent,omitempty runningForMs,omitempty quietForMs,omitempty durationMs,omitempty packetKind,omitempty message,omitempty structuredResult,omitempty structuredResultValid,omitempty structuredResultReason,omitempty warnings,omitempty diagnostics,omitempty exhaustionBudget,omitempty exhaustionLimit,omitempty exhaustionResumable,omitempty delegationAllowance,omitempty parentWatchGranted,omitempty usage,omitempty worktree,omitempty",
		cases: []wireShapeCase{{
			name: "delegate diagnostics", value: wireDelegateInfo,
			contain: []string{`"delegateId":"dlg_1"`, `"message":null`, `"structuredResult":null`, `"needsAttention":true`, `"projectionRevision":9`}, roundTrip: true,
		}},
	},
	{
		name: "EvenerUsage", typ: reflect.TypeFor[EvenerUsage](), fields: "inputTokens,omitempty outputTokens,omitempty cacheReadTokens,omitempty totalTokens,omitempty",
		cases: []wireShapeCase{
			{name: "input usage", value: EvenerUsage{InputTokens: 1}, exact: `{"inputTokens":1}`, roundTrip: true},
			{name: "full usage", value: EvenerUsage{InputTokens: 3, OutputTokens: 2, CacheReadTokens: 1, TotalTokens: 5}, exact: `{"inputTokens":3,"outputTokens":2,"cacheReadTokens":1,"totalTokens":5}`, roundTrip: true},
			{name: "zero usage omits fields", value: EvenerUsage{}, absent: []string{`"inputTokens"`, `"outputTokens"`, `"cacheReadTokens"`, `"totalTokens"`}},
		},
	},
	{
		name: "EvenerTurnSlots", typ: reflect.TypeFor[EvenerTurnSlots](), fields: "inUse cap jobs driveTurns",
		cases: []wireShapeCase{{name: "turn slots", value: EvenerTurnSlots{InUse: 2, Cap: 50, Jobs: 1, Drives: 1}, exact: `{"inUse":2,"cap":50,"jobs":1,"driveTurns":1}`, roundTrip: true}},
	},
	{
		name: "JobActivityWorktree", typ: reflect.TypeFor[JobActivityWorktree](), fields: "path branch headSha ahead dirty",
		cases: []wireShapeCase{{name: "worktree", value: JobActivityWorktree{Path: "/tmp/lane", Branch: "delegate/lane", HeadSHA: "abc", Ahead: 2, Dirty: true}, exact: `{"path":"/tmp/lane","branch":"delegate/lane","headSha":"abc","ahead":2,"dirty":true}`, roundTrip: true}},
	},
	{
		name: "NavigationReadParams", typ: reflect.TypeFor[NavigationReadParams](),
		fields: "representationVersion resource section,omitempty sectionId,omitempty catalog,omitempty projectKey,omitempty tier,omitempty ref,omitempty offset,omitempty limit,omitempty sortKey,omitempty base,omitempty",
		cases: []wireShapeCase{
			{
				name: "paging params preserve explicit zero",
				value: NavigationReadParams{
					Resource: "project_page", Section: "live", SectionID: "pin-a", Catalog: "projects", ProjectKey: "project-a", Tier: "recent",
					Ref: "local:session-a", Offset: new(uint32(0)), Limit: new(uint32(0)), RepresentationVersion: 3,
					Base: new(NavigationReadBase{GenerationID: "generation-a", Revision: 7, ETag: "etag-a"}),
				},
				fields: map[string]string{
					"resource": `"project_page"`, "section": `"live"`, "sectionId": `"pin-a"`, "catalog": `"projects"`, "projectKey": `"project-a"`,
					"tier": `"recent"`, "ref": `"local:session-a"`, "offset": "0", "limit": "0", "representationVersion": "3",
					"base": `{"generationId":"generation-a","revision":7,"etag":"etag-a"}`,
				},
			},
			{name: "unpaged params omission", value: NavigationReadParams{Resource: "manifest"}, exact: `{"representationVersion":0,"resource":"manifest"}`},
		},
		decodes: []wireShapeDecode{{
			name: "explicit zero offset and limit decode",
			raw:  `{"representationVersion":3,"resource":"project_page","section":"live","sectionId":"pin-a","catalog":"projects","projectKey":"project-a","tier":"recent","ref":"local:session-a","offset":0,"limit":0}`,
			want: NavigationReadParams{
				Resource: "project_page", Section: "live", SectionID: "pin-a", Catalog: "projects", ProjectKey: "project-a", Tier: "recent",
				Ref: "local:session-a", Offset: new(uint32(0)), Limit: new(uint32(0)), RepresentationVersion: 3,
			},
		}},
	},
	{
		name: "NavigationReadBase", typ: reflect.TypeFor[NavigationReadBase](), fields: "generationId revision etag",
		cases: []wireShapeCase{{name: "navigation base", value: NavigationReadBase{GenerationID: "generation-a", Revision: 7, ETag: "etag-a"}, exact: `{"generationId":"generation-a","revision":7,"etag":"etag-a"}`, roundTrip: true}},
	},
	{
		name: "NavigationReadResponse", typ: reflect.TypeFor[NavigationReadResponse](), fields: "status representation,omitempty generationId revision etag base,omitempty data,omitempty",
		cases: []wireShapeCase{
			{name: "response preserves raw data", value: NavigationReadResponse{Status: "ok", GenerationID: "generation-a", Revision: 7, ETag: "etag-a", Data: json.RawMessage(`{"generation_id":"generation-a","revision":7,"sessions":[]}`)}, roundTrip: true},
			{name: "not modified response envelope", value: NavigationReadResponse{Status: "not_modified", GenerationID: "generation-a", Revision: 7, ETag: "etag-a"}, exact: `{"status":"not_modified","generationId":"generation-a","revision":7,"etag":"etag-a"}`},
		},
	},
	{
		name: "InstanceListResponse", typ: reflect.TypeFor[InstanceListResponse](), fields: "instances availableProviders diagnostics,omitempty userLayer,omitempty writesRefused,omitempty",
		cases: []wireShapeCase{{
			name: "instance list",
			value: InstanceListResponse{
				Instances: []InstanceEntry{wireInstanceEntry}, AvailableProviders: []ProviderDescriptor{wireProviderDescriptor},
				Diagnostics: []string{"user layer: none (disabled)"}, UserLayer: "user layer: none (disabled)", WritesRefused: true,
			},
			contain: []string{
				`"instances"`, `"name":"work"`, `"base":"openai"`, `"providerId":"openai"`, `"protocol":"openai-responses"`,
				`"surface":"generic"`, `"auth":"bearer"`, `"baseUrl":"https://gw.example.test/v1"`,
				`"vars":{"AWS_REGION":"us-east-1"}`, `"implicit":false`, `"isDefault":true`, `"authModes":["apiKey"]`,
				`"activeSource":"env:WORK_KEY"`, `"hasStoredFile":true`, `"hasStoredOAuth":false`, `"envVar":"WORK_KEY"`,
				`"credentialRequired":true`, `"warnings":["no credential"]`,
				`"availableProviders"`, `"varsEnv":["OPENAI_BASE_URL"]`, `"vars":{"BASE_URL":"OPENAI_BASE_URL"}`,
				`"apiKeyEnv":["OPENAI_API_KEY"]`,
				`"diagnostics":["user layer: none (disabled)"]`, `"userLayer":"user layer: none (disabled)"`, `"writesRefused":true`,
			},
			absent: []string{"sk-"}, roundTrip: true,
		}},
	},
	{
		name: "InstanceEntry", typ: reflect.TypeFor[InstanceEntry](),
		fields: "name base,omitempty providerId protocol surface,omitempty auth baseUrl,omitempty endpointFingerprint,omitempty vars,omitempty apiKeyEnv,omitempty credentialHeader,omitempty codexClientVersion,omitempty implicit hidden,omitempty disabled,omitempty baseUrlIsDefault,omitempty isDefault authModes,omitempty activeSource hasStoredFile,omitempty hasStoredOAuth envVar,omitempty shadowedEnvVar,omitempty renameLeavesRow,omitempty storedEmail,omitempty configRevision,omitempty credentialRequired warnings,omitempty loadError,omitempty models,omitempty",
		cases: []wireShapeCase{
			{
				name: "instance entry fields", value: wireInstanceEntry,
				contain: []string{
					`"name":"work"`, `"base":"openai"`, `"providerId":"openai"`, `"protocol":"openai-responses"`, `"surface":"generic"`, `"auth":"bearer"`,
					`"baseUrl":"https://gw.example.test/v1"`, `"vars":{"AWS_REGION":"us-east-1"}`, `"implicit":false`, `"isDefault":true`, `"authModes":["apiKey"]`,
					`"activeSource":"env:WORK_KEY"`, `"hasStoredFile":true`, `"hasStoredOAuth":false`, `"envVar":"WORK_KEY"`, `"credentialRequired":true`, `"warnings":["no credential"]`,
				},
				roundTrip: true,
			},
			{
				name:    "instance entry omits unset optional fields",
				value:   InstanceEntry{Name: "groq", ProviderID: "groq", Protocol: "openai-chat", Auth: "bearer", Implicit: true, ActiveSource: "env:GROQ_API_KEY"},
				absent:  []string{`"base"`, `"surface"`, `"baseUrl"`, `"vars"`, `"hidden"`, `"authModes"`, `"hasStoredFile"`, `"envVar"`, `"shadowedEnvVar"`, `"storedEmail"`, `"warnings"`},
				contain: []string{`"implicit":true`, `"isDefault":false`, `"activeSource":"env:GROQ_API_KEY"`, `"hasStoredOAuth":false`, `"credentialRequired":false`},
			},
		},
	},
	{
		name: "ProviderDescriptor", typ: reflect.TypeFor[ProviderDescriptor](),
		fields: "id name,omitempty protocol auth varsEnv,omitempty vars,omitempty apiKeyEnv,omitempty implicit authModes,omitempty setup,omitempty",
		cases: []wireShapeCase{
			{name: "provider descriptor", value: wireProviderDescriptor, contain: []string{`"varsEnv":["OPENAI_BASE_URL"]`, `"vars":{"BASE_URL":"OPENAI_BASE_URL"}`, `"apiKeyEnv":["OPENAI_API_KEY"]`}, roundTrip: true},
			{name: "provider descriptor v3 peer reads varsEnv list", value: ProviderDescriptor{ID: "p", VarsEnv: []string{"A_ENV"}, Vars: map[string]string{"A": "A_ENV"}}, contain: []string{`"varsEnv":["A_ENV"]`, `"vars":{"A":"A_ENV"}`}, roundTrip: true},
		},
		extra: func(t *testing.T) {
			t.Helper()
			raw, err := json.Marshal(ProviderDescriptor{ID: "p", VarsEnv: []string{"A_ENV"}, Vars: map[string]string{"A": "A_ENV"}})
			if err != nil {
				t.Fatalf("v3 peer: marshal: %v", err)
			}
			var v3 providerDescriptorV3
			if err := json.Unmarshal(raw, &v3); err != nil {
				t.Fatalf("v3 peer: decode: %v", err)
			}
			if !reflect.DeepEqual(v3.VarsEnv, []string{"A_ENV"}) {
				t.Fatalf("v3 peer read varsEnv = %v, want [A_ENV]", v3.VarsEnv)
			}
		},
	},
	{
		name: "InstanceCreateParams", typ: reflect.TypeFor[InstanceCreateParams](),
		fields: "name base baseUrl,omitempty protocol,omitempty surface,omitempty vars,omitempty apiKeyEnv,omitempty credentialHeader,omitempty codexClientVersion,omitempty originClientId,omitempty",
		cases: []wireShapeCase{{
			name: "instance create params",
			value: InstanceCreateParams{Name: "work", Base: "openai", BaseURL: "https://gw.example.test/v1", Protocol: "openai-chat", Surface: "generic",
				Vars: map[string]string{"AWS_REGION": "us-east-1"}, APIKeyEnv: "WORK_KEY", CredentialHeader: "Authorization=Bearer $PORTKEY_KEY"},
			contain: []string{`"name":"work"`, `"base":"openai"`, `"baseUrl":"https://gw.example.test/v1"`, `"protocol":"openai-chat"`, `"surface":"generic"`,
				`"vars":{"AWS_REGION":"us-east-1"}`, `"apiKeyEnv":"WORK_KEY"`, `"credentialHeader":"Authorization=Bearer $PORTKEY_KEY"`},
			roundTrip: true,
		}},
	},
	{
		name: "InstanceEditParams", typ: reflect.TypeFor[InstanceEditParams](),
		fields: "name newName,omitempty base,omitempty clearBase,omitempty baseUrl,omitempty clearBaseUrl,omitempty protocol,omitempty clearProtocol,omitempty surface,omitempty clearSurface,omitempty vars,omitempty apiKeyEnv,omitempty clearApiKeyEnv,omitempty credentialHeader,omitempty clearCredentialHeader,omitempty codexClientVersion,omitempty clearCodexClientVersion,omitempty expectedEndpointFingerprint,omitempty originClientId,omitempty",
		cases: []wireShapeCase{
			{
				name: "instance edit params",
				value: InstanceEditParams{Name: "work", NewName: "work-eu", BaseURL: "https://gw.example.test/v2", Protocol: "openai-responses", Surface: "openai",
					Vars: map[string]string{"GOOGLE_VERTEX_LOCATION": "global"}, APIKeyEnv: "WORK_KEY", CredentialHeader: "Authorization=Bearer $PORTKEY_KEY"},
				contain: []string{`"name":"work"`, `"newName":"work-eu"`, `"baseUrl":"https://gw.example.test/v2"`, `"protocol":"openai-responses"`,
					`"surface":"openai"`, `"vars":{"GOOGLE_VERTEX_LOCATION":"global"}`, `"apiKeyEnv":"WORK_KEY"`, `"credentialHeader":"Authorization=Bearer $PORTKEY_KEY"`},
				absent: []string{"clearBaseUrl"}, roundTrip: true,
			},
			{name: "name-only edit", value: InstanceEditParams{Name: "work"}, exact: `{"name":"work"}`},
			{
				name:  "clearing edit",
				value: InstanceEditParams{Name: "work", ClearProtocol: true, ClearSurface: true, ClearAPIKeyEnv: true, ClearCredentialHeader: true},
				exact: `{"name":"work","clearProtocol":true,"clearSurface":true,"clearApiKeyEnv":true,"clearCredentialHeader":true}`, roundTrip: true,
			},
			{name: "clear base url", value: InstanceEditParams{Name: "work", ClearBaseURL: true}, exact: `{"name":"work","clearBaseUrl":true}`, roundTrip: true},
		},
		decodes: []wireShapeDecode{{name: "old client name-only edit", raw: `{"name":"work"}`, want: InstanceEditParams{Name: "work"}}},
		extra: func(t *testing.T) {
			t.Helper()
			cleared, err := json.Marshal(InstanceEditParams{Name: "work", ClearBaseURL: true})
			if err != nil {
				t.Fatalf("old decoder: marshal: %v", err)
			}
			var oldShape struct {
				Name     string `json:"name"`
				BaseURL  string `json:"baseUrl,omitempty"`
				Protocol string `json:"protocol,omitempty"`
			}
			if err := json.Unmarshal(cleared, &oldShape); err != nil {
				t.Fatalf("old decoder rejected clear request: %v", err)
			}
			if oldShape.BaseURL != "" {
				t.Fatalf("old decoder read baseUrl = %q, want empty", oldShape.BaseURL)
			}
		},
	},
	{
		name: "EvenerThread", typ: reflect.TypeFor[EvenerThread](),
		fields: "harness,omitempty conversationProvenance,omitempty pendingAsk,omitempty latestExecutionTurnId,omitempty manager,omitempty sessionSpawning,omitempty disableMemory,omitempty nonInteractive,omitempty resumeRequired,omitempty resumeOnlyFoldable,omitempty ref instanceId,omitempty parentRef,omitempty kind,omitempty forkLabel,omitempty profile,omitempty turnCount,omitempty acceptedInputTurns,omitempty activeTurnId,omitempty quietForMs,omitempty probeState,omitempty crashed,omitempty contextPressure,omitempty contextUsed,omitempty contextWindow,omitempty contextRemaining,omitempty contextAssumed,omitempty compactionThreshold,omitempty compactionThresholdSource,omitempty capabilities diagnostics,omitempty contextWindowSource,omitempty queue pendingMutations,omitempty waitingInputUnknown,omitempty mutationStateAuthoritative,omitempty tasks,omitempty goal,omitempty humanNote,omitempty agentNote,omitempty sessionUrls,omitempty artifactsDir,omitempty scratchDir,omitempty usage,omitempty workMillis,omitempty activeTurnStartedAt,omitempty cost,omitempty failedToolCalls,omitempty askPending,omitempty awaitingAnswer,omitempty awaitingAnswerTurnId,omitempty attentionLevel,omitempty attentionAsOf,omitempty pendingQuestion,omitempty failure,omitempty harnessFailure,omitempty harnessFailureText,omitempty pendingEscalations,omitempty pendingAcpPermissions,omitempty reasoningEffort,omitempty reasoningEffortLevels,omitempty supportsReasoning,omitempty defaultReasoningEffort,omitempty visionModel,omitempty activity,omitempty lastTurnEndedAt,omitempty lastMessage,omitempty subagents,omitempty access,omitempty",
		cases: []wireShapeCase{
			{
				name:    "thread metrics roundtrip",
				value:   EvenerThread{Usage: &EvenerUsage{InputTokens: 1}, WorkMillis: 2, ActiveTurnStartedAt: 3, ContextAssumed: true, CompactionThreshold: 250_000, ContextWindowSource: "live"},
				contain: []string{`"usage":{"inputTokens":1}`, `"workMillis":2`, `"activeTurnStartedAt":3`, `"contextAssumed":true`, `"compactionThreshold":250000`, `"contextWindowSource":"live"`}, roundTrip: true,
			},
			{name: "zero thread omits metrics and cost", value: EvenerThread{}, absent: []string{`"usage"`, `"workMillis"`, `"activeTurnStartedAt"`, `"cost"`, `"contextAssumed"`, `"compactionThreshold"`, `"contextWindowSource"`}},
			{name: "thread cost roundtrip", value: EvenerThread{Usage: &EvenerUsage{InputTokens: 1}, Cost: "~$0.42"}, contain: []string{`"cost":"~$0.42"`}, roundTrip: true},
			{name: "thread ask pending", value: EvenerThread{Ref: "local:01A", AskPending: true}, contain: []string{`"askPending":true`}},
			{name: "thread session settings", value: EvenerThread{SessionSpawning: true, DisableMemory: true, NonInteractive: true}, contain: []string{`"sessionSpawning":true`, `"disableMemory":true`, `"nonInteractive":true`}, roundTrip: true},
		},
	},
	{
		name: "ModelListResponse", typ: reflect.TypeFor[ModelListResponse](), fields: "data diagnostics,omitempty recent,omitempty",
		cases: []wireShapeCase{
			{name: "recent models roundtrip", value: ModelListResponse{Data: []ModelDescriptor{{Provider: "anthropic", Model: "claude-opus-4-6"}}, Recent: []ModelDescriptor{{Provider: "openai", Model: "gpt-5.2"}}}, keys: []string{"data", "recent"}, contain: []string{`"recent":[{"provider":"openai","model":"gpt-5.2"}]`}, roundTrip: true},
			{name: "no recent models omits field", value: ModelListResponse{Data: []ModelDescriptor{{Provider: "a", Model: "b"}}}, absent: []string{`"recent"`}},
		},
	},
	{
		name: "ModelDescriptor", typ: reflect.TypeFor[ModelDescriptor](),
		fields: "provider model displayName,omitempty contextWindow,omitempty maxInputTokens,omitempty compactionThreshold,omitempty supportsTools,omitempty supportsVision,omitempty maxOutputTokens,omitempty supportsWebSearch,omitempty supportsReasoning,omitempty inputCostPerMillion,omitempty outputCostPerMillion,omitempty reasoningEffortLevels,omitempty defaultReasoningEffort,omitempty warnings,omitempty instanceDefault,omitempty instanceDisabled,omitempty",
		cases: []wireShapeCase{
			{
				name: "rich metadata roundtrip",
				value: ModelDescriptor{Provider: "anthropic", Model: "claude-sonnet-4-5", DisplayName: "Claude Sonnet 4.5",
					ContextWindow: new(200_000), MaxInputTokens: new(180_000), CompactionThreshold: new(150_000), SupportsTools: new(true),
					SupportsVision: new(false), MaxOutputTokens: new(8_192), SupportsWebSearch: new(false), SupportsReasoning: new(true),
					InputCostPerMillion: new(3.0), OutputCostPerMillion: new(15.0), ReasoningEffortLevels: []string{"low", "medium", "high"}},
				contain: []string{`"displayName":"Claude Sonnet 4.5"`, `"contextWindow":200000`, `"maxInputTokens":180000`, `"compactionThreshold":150000`,
					`"supportsTools":true`, `"supportsVision":false`, `"supportsWebSearch":false`, `"inputCostPerMillion":3`}, roundTrip: true,
			},
			{name: "unknown descriptor omits metadata", value: ModelDescriptor{Provider: "custom", Model: "mystery"}, absent: []string{"contextWindow", "supportsTools"}},
			{name: "recent descriptor", value: ModelDescriptor{Provider: "openai", Model: "gpt-5.2"}, exact: `{"provider":"openai","model":"gpt-5.2"}`},
		},
	},
	{
		name: "Turn", typ: reflect.TypeFor[Turn](),
		fields: "id items,omitempty itemsView elision,omitempty status error,omitempty version,omitempty hasEarlierItems,omitempty hasLaterItems,omitempty startedAt,omitempty completedAt,omitempty durationMs,omitempty usage,omitempty cost,omitempty",
		cases: []wireShapeCase{
			{name: "turn usage and cost", value: Turn{Usage: &EvenerUsage{InputTokens: 1}, Cost: "~$0.01"}, contain: []string{`"usage":{"inputTokens":1}`, `"cost":"~$0.01"`}, roundTrip: true},
			{name: "zero turn omits usage and cost", value: Turn{}, absent: []string{`"usage"`, `"cost"`}},
		},
	},
	{
		name: "InstanceModelEntry", typ: reflect.TypeFor[InstanceModelEntry](), fields: "id disabled,omitempty customized,omitempty contextWindow,omitempty compactionThreshold,omitempty",
		cases: []wireShapeCase{
			{name: "model entry full", value: InstanceModelEntry{ID: "deepseek/deepseek-4.1-flash", Disabled: true, Customized: true, ContextWindow: new(1_000_000), CompactionThreshold: new(250_000)},
				contain: []string{`"id":"deepseek/deepseek-4.1-flash"`, `"disabled":true`, `"customized":true`, `"contextWindow":1000000`, `"compactionThreshold":250000`}, roundTrip: true},
			{name: "bare model entry", value: InstanceModelEntry{ID: "gpt-5"}, exact: `{"id":"gpt-5"}`},
		},
	},
	{
		name: "InstanceModelDetailResponse", typ: reflect.TypeFor[InstanceModelDetailResponse](),
		fields: "name model disabled disabledLockstepTarget,omitempty authoredOnly effective provenance authored thinkingFormats thinkingShapes warnings,omitempty",
		cases: []wireShapeCase{{
			name: "model detail roundtrip",
			value: InstanceModelDetailResponse{
				Name: "work", Model: "claude-opus-4-5[1m]", Disabled: false, DisabledLockstepTarget: "claude-opus-4-5", AuthoredOnly: true,
				Effective:       wireEffectiveModel,
				Provenance:      map[string]string{"ContextWindow": "overlay", "CompactionThreshold": "config", "Protocol": "provider"},
				Authored:        wireAuthoredModel,
				ThinkingFormats: []string{"anthropic", "openai"},
				ThinkingShapes:  []string{"adaptive", "budget", "budget+effort", "level"},
				Warnings:        []string{"warning 1"},
			},
			roundTrip: true,
		}},
	},
	{
		name: "InstanceModelEffective", typ: reflect.TypeFor[InstanceModelEffective](),
		fields: "contextWindow,omitempty maxInputTokens,omitempty compactionThreshold,omitempty maxOutputTokens,omitempty reasoning,omitempty defaultEffort,omitempty effortValues,omitempty inputModalities,omitempty tools,omitempty protocol,omitempty surface,omitempty thinkingFormat,omitempty thinkingShape,omitempty wireId,omitempty aliasOf,omitempty",
		cases:  []wireShapeCase{{name: "effective model roundtrip", value: wireEffectiveModel, roundTrip: true}},
	},
	{
		name: "InstanceModelAuthored", typ: reflect.TypeFor[InstanceModelAuthored](),
		fields: "compactionThreshold,omitempty contextWindow,omitempty maxOutputTokens,omitempty reasoning,omitempty defaultEffort,omitempty effortValues,omitempty inputModalities,omitempty tools,omitempty protocol,omitempty surface,omitempty thinkingFormat,omitempty thinkingShape,omitempty wireId,omitempty aliasOf,omitempty",
		cases:  []wireShapeCase{{name: "authored model roundtrip", value: wireAuthoredModel, roundTrip: true}},
	},
	{
		name: "InstanceModelEditParams", typ: reflect.TypeFor[InstanceModelEditParams](),
		fields: "name model create,omitempty removeCustom,omitempty resetAll,omitempty compactionThreshold,omitempty clearCompactionThreshold,omitempty contextWindow,omitempty clearContextWindow,omitempty maxOutputTokens,omitempty clearMaxOutputTokens,omitempty reasoning,omitempty clearReasoning,omitempty defaultEffort,omitempty clearDefaultEffort,omitempty effortValues,omitempty clearEffortValues,omitempty inputModalities,omitempty clearInputModalities,omitempty tools,omitempty clearTools,omitempty protocol,omitempty clearProtocol,omitempty surface,omitempty clearSurface,omitempty thinkingFormat,omitempty clearThinkingFormat,omitempty thinkingShape,omitempty clearThinkingShape,omitempty wireId,omitempty clearWireId,omitempty aliasOf,omitempty clearAliasOf,omitempty expectedEndpointFingerprint,omitempty originClientId,omitempty",
		cases: []wireShapeCase{
			{name: "model edit set roundtrip", value: InstanceModelEditParams{Name: "work", Model: "deepseek/deepseek-4.1-flash", Create: true,
				CompactionThreshold: new(250_000), ContextWindow: new(1_000_000), MaxOutputTokens: new(64_000), Reasoning: new(true),
				DefaultEffort: "high", EffortValues: []string{"low", "high"}, InputModalities: []string{"text", "image"}, Tools: new(false),
				Protocol: "openai-chat", Surface: "generic", ThinkingFormat: "openai", ThinkingShape: "level", WireID: "deepseek-v4.1",
				AliasOf: "openai/gpt-5", ExpectedEndpointFingerprint: "fp-1", OriginClientId: "tab-1"}, roundTrip: true},
			{name: "model edit clears roundtrip", value: InstanceModelEditParams{Name: "work", Model: "deepseek/deepseek-4.1-flash",
				ClearCompactionThreshold: true, ClearContextWindow: true, ClearMaxOutputTokens: true, ClearReasoning: true, ClearDefaultEffort: true,
				ClearEffortValues: true, ClearInputModalities: true, ClearTools: true, ClearProtocol: true, ClearSurface: true,
				ClearThinkingFormat: true, ClearThinkingShape: true, ClearWireID: true, ClearAliasOf: true}, roundTrip: true},
		},
	},
	{
		name: "ThreadModelChangedParams", typ: reflect.TypeFor[ThreadModelChangedParams](),
		fields: "threadId ref modelProvider model reasoningEffortLevels,omitempty supportsReasoning,omitempty defaultReasoningEffort,omitempty contextUsed,omitempty contextWindow,omitempty contextPressure,omitempty contextAssumed,omitempty compactionThreshold,omitempty",
		cases: []wireShapeCase{{
			name: "thread model changed context fields",
			value: ThreadModelChangedParams{ThreadID: "th_1", Ref: "local:th_1", ModelProvider: "work", Model: "deepseek/deepseek-4.1-flash",
				ReasoningEffortLevels: []string{"low", "high"}, SupportsReasoning: true, ContextUsed: 200_000, ContextWindow: 1_000_000, ContextPressure: 0.20,
				ContextAssumed: true, CompactionThreshold: 250_000},
			contain:   []string{`"contextUsed":200000`, `"contextWindow":1000000`, `"contextPressure":0.2`, `"contextAssumed":true`, `"compactionThreshold":250000`},
			roundTrip: true,
		}},
	},
	{
		name: "AuthDevicePollResponse", typ: reflect.TypeFor[AuthDevicePollResponse](), fields: "state status,omitempty",
		cases: []wireShapeCase{
			{name: "pending poll omits status", value: AuthDevicePollResponse{State: "pending"}, absent: []string{`"status"`}},
			{name: "authorized poll carries status", value: AuthDevicePollResponse{State: "authorized", Status: &AuthStatusResponse{Provider: "openai", SignedIn: true}}, keys: []string{"state", "status"}, contain: []string{`"state":"authorized"`, `"status":{"provider":"openai"`}, roundTrip: true},
		},
	},
	{
		name: "AuthStatusResponse", typ: reflect.TypeFor[AuthStatusResponse](),
		fields: "provider supported signedIn activeSource authModes,omitempty hasStoredOAuth hasStoredFile,omitempty envVar,omitempty shadowedEnvVar,omitempty email,omitempty storedEmail,omitempty accountId,omitempty workspaceId,omitempty needsRefresh,omitempty needsLogin,omitempty refreshRejected,omitempty error,omitempty configRevision,omitempty",
		cases:  []wireShapeCase{{name: "populated status provider", value: AuthStatusResponse{Provider: "openai", SignedIn: true}, contain: []string{`"provider":"openai"`}, roundTrip: true}},
	},
	{
		name: "ThreadVisionModelSetParams", typ: reflect.TypeFor[ThreadVisionModelSetParams](), fields: "ref visionModel",
		decodes: []wireShapeDecode{{name: "vision model params decode", raw: `{"ref":"local:01X","visionModel":"anthropic/claude-haiku-4-5"}`, want: ThreadVisionModelSetParams{Ref: "local:01X", VisionModel: "anthropic/claude-haiku-4-5"}}},
	},
	{
		name: "PinSection", typ: reflect.TypeFor[PinSection](), fields: "id name memberCount",
		cases: []wireShapeCase{
			{name: "renamed section", value: PinSection{ID: "section-a", Name: "Research", MemberCount: 2}, exact: `{"id":"section-a","name":"Research","memberCount":2}`, roundTrip: true},
			{name: "assigned section", value: wireSection, exact: `{"id":"section-a","name":"Research","memberCount":1}`, roundTrip: true},
		},
	},
	{
		name: "PinSectionRenameParams", typ: reflect.TypeFor[PinSectionRenameParams](), fields: "sectionId name",
		cases: []wireShapeCase{{name: "rename params", value: PinSectionRenameParams{SectionID: "section-a", Name: "Research"}, exact: `{"sectionId":"section-a","name":"Research"}`}},
	},
	{
		name: "PinSectionDeleteParams", typ: reflect.TypeFor[PinSectionDeleteParams](), fields: "sectionId",
		cases: []wireShapeCase{{name: "delete params", value: PinSectionDeleteParams{SectionID: "section-a"}, exact: `{"sectionId":"section-a"}`}},
	},
	{
		name: "SessionPinAssignParams", typ: reflect.TypeFor[SessionPinAssignParams](), fields: "sessionRef sectionId,omitempty sectionName,omitempty",
		cases: []wireShapeCase{
			{name: "assign by id", value: SessionPinAssignParams{SessionRef: "local:session-a", SectionID: new("section-a")}, exact: `{"sessionRef":"local:session-a","sectionId":"section-a"}`},
			{name: "assign by name", value: SessionPinAssignParams{SessionRef: "local:session-a", SectionName: new("Research")}, exact: `{"sessionRef":"local:session-a","sectionName":"Research"}`},
		},
	},
	{
		name: "SessionPinUnpinParams", typ: reflect.TypeFor[SessionPinUnpinParams](), fields: "sessionRef",
		cases: []wireShapeCase{{name: "unpin params", value: SessionPinUnpinParams{SessionRef: "local:session-a"}, exact: `{"sessionRef":"local:session-a"}`}},
	},
	{
		name: "PinSectionRenameResponse", typ: reflect.TypeFor[PinSectionRenameResponse](), fields: "ok changed section navigation",
		cases: []wireShapeCase{{
			name: "rename response", value: PinSectionRenameResponse{OK: true, Changed: true, Section: PinSection{ID: "section-a", Name: "Research", MemberCount: 2}, Navigation: wireNavigation},
			keys: []string{"ok", "changed", "section", "navigation"}, contain: []string{`"ok":true`, `"changed":true`},
			exact: `{"ok":true,"changed":true,"section":{"id":"section-a","name":"Research","memberCount":2},"navigation":{"generation_id":"generation-a","targets":[]}}`,
		}},
	},
	{
		name: "PinSectionDeleteResponse", typ: reflect.TypeFor[PinSectionDeleteResponse](), fields: "ok changed memberCount navigation",
		cases: []wireShapeCase{{
			name: "delete response", value: PinSectionDeleteResponse{OK: true, Changed: true, MemberCount: 2, Navigation: wireNavigation},
			keys: []string{"ok", "changed", "memberCount", "navigation"}, contain: []string{`"ok":true`, `"changed":true`, `"memberCount":2`},
			exact: `{"ok":true,"changed":true,"memberCount":2,"navigation":{"generation_id":"generation-a","targets":[]}}`,
		}},
	},
	{
		name: "SessionPinAssignment", typ: reflect.TypeFor[SessionPinAssignment](), fields: "sessionRef section",
		cases: []wireShapeCase{{name: "session assignment", value: SessionPinAssignment{SessionRef: "local:session-a", Section: wireSection}, keys: []string{"sessionRef", "section"}, roundTrip: true}},
	},
	{
		name: "SessionPinAssignResponse", typ: reflect.TypeFor[SessionPinAssignResponse](), fields: "ok changed assignment navigation",
		cases: []wireShapeCase{{
			name: "assign response", value: SessionPinAssignResponse{OK: true, Changed: true, Assignment: SessionPinAssignment{SessionRef: "local:session-a", Section: wireSection}, Navigation: wireNavigation},
			keys: []string{"ok", "changed", "assignment", "navigation"}, contain: []string{`"ok":true`, `"changed":true`},
			exact: `{"ok":true,"changed":true,"assignment":{"sessionRef":"local:session-a","section":{"id":"section-a","name":"Research","memberCount":1}},"navigation":{"generation_id":"generation-a","targets":[]}}`,
		}},
	},
	{
		name: "SessionPinUnpinAssignment", typ: reflect.TypeFor[SessionPinUnpinAssignment](), fields: "sessionRef",
		cases: []wireShapeCase{{name: "unpin assignment", value: SessionPinUnpinAssignment{SessionRef: "local:session-a"}, exact: `{"sessionRef":"local:session-a"}`}},
	},
	{
		name: "SessionPinUnpinResponse", typ: reflect.TypeFor[SessionPinUnpinResponse](), fields: "ok changed assignment navigation",
		cases: []wireShapeCase{{
			name: "unpin response", value: SessionPinUnpinResponse{OK: true, Assignment: SessionPinUnpinAssignment{SessionRef: "local:session-a"}, Navigation: wireNavigation},
			keys: []string{"ok", "changed", "assignment", "navigation"}, contain: []string{`"ok":true`, `"changed":false`},
			exact: `{"ok":true,"changed":false,"assignment":{"sessionRef":"local:session-a"},"navigation":{"generation_id":"generation-a","targets":[]}}`,
		}},
	},
	{
		name: "DaemonIdentity", typ: reflect.TypeFor[DaemonIdentity](), fields: "ref pid startedAt generation",
		cases: []wireShapeCase{
			{
				name: "identity", value: DaemonIdentity{Ref: "local:root", PID: 4242, StartedAt: "2026-09-12T10:00:00Z", Generation: "9f86d081"},
				wantJSON: `{
					"ref": "local:root", "pid": 4242,
					"startedAt": "2026-09-12T10:00:00Z", "generation": "9f86d081"
				}`,
				roundTrip: true,
			},
			{name: "zero identity fields", value: DaemonIdentity{Ref: "local:root"}, exact: `{"ref":"local:root","pid":0,"startedAt":"","generation":""}`, roundTrip: true},
		},
	},
	{
		name: "DaemonBlocker", typ: reflect.TypeFor[DaemonBlocker](), fields: "category sessionId,omitempty delegateId,omitempty",
		cases: []wireShapeCase{
			{name: "full blocker", value: DaemonBlocker{Category: "question", SessionID: "sess_1", DelegateID: "dlg_1"}, exact: `{"category":"question","sessionId":"sess_1","delegateId":"dlg_1"}`, roundTrip: true},
			{name: "blocker omits empty ids", value: DaemonBlocker{Category: "environment"}, wantJSON: `{"category": "environment"}`},
		},
	},
	{
		name: "DaemonLifecycle", typ: reflect.TypeFor[DaemonLifecycle](), fields: "phase timeoutMillis eligibleSince,omitempty deadline,omitempty blockers failure,omitempty lastAttempt,omitempty",
		cases: []wireShapeCase{
			{
				name: "lifecycle full",
				value: DaemonLifecycle{Phase: "preparing", TimeoutMillis: 900000, EligibleSince: "2026-09-12T09:50:00Z", Deadline: "2026-09-12T10:05:00Z",
					Blockers: []DaemonBlocker{{Category: "question", SessionID: "sess_1", DelegateID: "dlg_1"}}, Failure: "prepare_failed"},
				keys:    []string{"phase", "timeoutMillis", "eligibleSince", "deadline", "blockers", "failure"},
				contain: []string{`"phase":"preparing"`, `"timeoutMillis":900000`, `"eligibleSince":"2026-09-12T09:50:00Z"`, `"deadline":"2026-09-12T10:05:00Z"`, `"failure":"prepare_failed"`},
				wantJSON: `{
					"phase": "preparing", "timeoutMillis": 900000,
					"eligibleSince": "2026-09-12T09:50:00Z", "deadline": "2026-09-12T10:05:00Z",
					"blockers": [{"category": "question", "sessionId": "sess_1", "delegateId": "dlg_1"}],
					"failure": "prepare_failed"
				}`,
				roundTrip: true,
			},
			{name: "lifecycle minimal omits empty", value: DaemonLifecycle{Phase: "resident", TimeoutMillis: 0, Blockers: []DaemonBlocker{}}, wantJSON: `{"phase": "resident", "timeoutMillis": 0, "blockers": []}`, roundTrip: true},
		},
	},
	{
		name: "DaemonResident", typ: reflect.TypeFor[DaemonResident](), fields: "identity name protocol compatibility archived probeState lifecycle,omitempty canRetire canForceStop",
		cases: []wireShapeCase{
			{
				name: "resident",
				value: DaemonResident{Identity: DaemonIdentity{Ref: "local:root", PID: 4242, StartedAt: "2026-09-12T10:00:00Z", Generation: "9f86d081"},
					Name: "evener serve", Protocol: "evener-appwire-v7", Compatibility: "compatible", Archived: false, ProbeState: "current",
					Lifecycle: &DaemonLifecycle{Phase: "resident", TimeoutMillis: 0, Blockers: []DaemonBlocker{}}, CanRetire: true, CanForceStop: true},
				keys:    []string{"identity", "name", "protocol", "compatibility", "archived", "probeState", "lifecycle", "canRetire", "canForceStop"},
				contain: []string{`"name":"evener serve"`, `"protocol":"evener-appwire-v7"`, `"compatibility":"compatible"`, `"archived":false`, `"probeState":"current"`, `"canRetire":true`, `"canForceStop":true`},
				wantJSON: `{
					"identity": {"ref": "local:root", "pid": 4242, "startedAt": "2026-09-12T10:00:00Z", "generation": "9f86d081"},
					"name": "evener serve", "protocol": "evener-appwire-v7",
					"compatibility": "compatible", "archived": false, "probeState": "current",
					"lifecycle": {"phase": "resident", "timeoutMillis": 0, "blockers": []},
					"canRetire": true, "canForceStop": true
				}`,
				roundTrip: true,
			},
			{name: "resident unknown lifecycle omits key", value: DaemonResident{Identity: DaemonIdentity{Ref: "local:root"}, Compatibility: "unknown", ProbeState: "unknown"},
				keys: []string{"identity", "name", "protocol", "compatibility", "archived", "probeState", "canRetire", "canForceStop"}, absent: []string{"lifecycle"}},
			{name: "zero timeout lifecycle roundtrip", value: DaemonResident{Lifecycle: &DaemonLifecycle{Phase: "resident", TimeoutMillis: 0, Blockers: []DaemonBlocker{}}}, roundTrip: true},
			{name: "nil lifecycle roundtrip", value: DaemonResident{}, absent: []string{`"lifecycle"`}, roundTrip: true},
		},
	},
	{
		name: "DaemonListResponse", typ: reflect.TypeFor[DaemonListResponse](), fields: "defaultTimeoutMillis daemons",
		cases: []wireShapeCase{{
			name: "daemon list", value: DaemonListResponse{DefaultTimeoutMillis: 900000, Daemons: []DaemonResident{{Identity: DaemonIdentity{Ref: "local:root"}}}},
			keys: []string{"defaultTimeoutMillis", "daemons"}, contain: []string{`"defaultTimeoutMillis":900000`},
			wantJSON: `{
				"defaultTimeoutMillis": 900000,
				"daemons": [{
					"identity": {"ref": "local:root", "pid": 0, "startedAt": "", "generation": ""},
					"name": "", "protocol": "", "compatibility": "", "archived": false,
					"probeState": "", "canRetire": false, "canForceStop": false
				}]
			}`, roundTrip: true,
		}},
	},
	{
		name: "DaemonRetireParams", typ: reflect.TypeFor[DaemonRetireParams](), fields: "identity",
		cases: []wireShapeCase{{
			name: "retire params", value: DaemonRetireParams{Identity: DaemonIdentity{Ref: "local:root", PID: 4242, StartedAt: "2026-09-12T10:00:00Z", Generation: "9f86d081"}},
			keys:      []string{"identity"},
			wantJSON:  `{"identity": {"ref": "local:root", "pid": 4242, "startedAt": "2026-09-12T10:00:00Z", "generation": "9f86d081"}}`,
			roundTrip: true,
		}},
	},
	{
		name: "DaemonRetireResponse", typ: reflect.TypeFor[DaemonRetireResponse](), fields: "accepted lifecycle",
		cases: []wireShapeCase{{
			name: "retire response", value: DaemonRetireResponse{Accepted: false, Lifecycle: DaemonLifecycle{Phase: "resident", TimeoutMillis: 900000, Blockers: []DaemonBlocker{{Category: "question", SessionID: "sess_1"}}}},
			keys: []string{"accepted", "lifecycle"}, contain: []string{`"accepted":false`},
			wantJSON: `{
				"accepted": false,
				"lifecycle": {"phase": "resident", "timeoutMillis": 900000,
					"blockers": [{"category": "question", "sessionId": "sess_1"}]}
			}`, roundTrip: true,
		}},
	},
	{
		name: "DaemonStatusResponse", typ: reflect.TypeFor[DaemonStatusResponse](), fields: "lifecycle",
		cases: []wireShapeCase{{
			name: "status response", value: DaemonStatusResponse{Lifecycle: DaemonLifecycle{Phase: "retiring", TimeoutMillis: 900000, Blockers: []DaemonBlocker{}}},
			keys:      []string{"lifecycle"},
			wantJSON:  `{"lifecycle": {"phase": "retiring", "timeoutMillis": 900000, "blockers": []}}`,
			roundTrip: true,
		}},
	},
	{
		name: "LifecycleErrorData", typ: reflect.TypeFor[LifecycleErrorData](), fields: "evenerErrorInfo clientMutationId,omitempty mutationOutcome,omitempty retryDisposition,omitempty cause,omitempty lifecycleReason retryable",
		cases: []wireShapeCase{{
			name: "lifecycle error data", value: LifecycleUnavailable("preparing").Data,
			wantJSON: `{
				"evenerErrorInfo": "actionUnavailable",
				"mutationOutcome": "unknown",
				"retryDisposition": "automatic",
				"lifecycleReason": "preparing",
				"retryable": true
			}`, roundTrip: true,
		}},
		extra: func(t *testing.T) {
			t.Helper()
			werr := LifecycleUnavailable("preparing")
			if werr.Code != CodeUnavailable {
				t.Fatalf("code=%d, want CodeUnavailable", werr.Code)
			}
			if strings.TrimSpace(werr.Message) == "" {
				t.Fatal("message is empty")
			}
		},
	},
	{
		name: "ThreadForceStopParams", typ: reflect.TypeFor[ThreadForceStopParams](), fields: "ref expectedDaemon,omitempty",
		cases: []wireShapeCase{
			{name: "ref-only force stop", value: ThreadForceStopParams{Ref: "local:root"}, wantJSON: `{"ref": "local:root"}`},
			{name: "force stop with expected daemon", value: ThreadForceStopParams{Ref: "local:root", ExpectedDaemon: &DaemonIdentity{Ref: "local:root", PID: 4242, StartedAt: "2026-09-12T10:00:00Z", Generation: "9f86d081"}},
				keys: []string{"ref", "expectedDaemon"}, contain: []string{`"ref":"local:root"`, `"expectedDaemon":{`},
				wantJSON: `{
					"ref": "local:root",
					"expectedDaemon": {"ref": "local:root", "pid": 4242, "startedAt": "2026-09-12T10:00:00Z", "generation": "9f86d081"}
				}`, roundTrip: true},
		},
		decodes: []wireShapeDecode{{name: "ref-only caller", raw: `{"ref":"local:root"}`, want: ThreadForceStopParams{Ref: "local:root"}}},
	},
}
