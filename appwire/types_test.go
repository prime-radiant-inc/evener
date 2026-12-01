package appwire

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestLaunchConfigEnabledPluginsJSONPresence(t *testing.T) {
	nilRaw, err := json.Marshal(LaunchConfigLayer{})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(nilRaw, []byte(`"enabledPlugins"`)) {
		t.Fatalf("nil encoded: %s", nilRaw)
	}

	empty := []string{}
	emptyRaw, err := json.Marshal(LaunchConfigLayer{EnabledPlugins: &empty})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(emptyRaw, []byte(`"enabledPlugins":[]`)) {
		t.Fatalf("empty lost: %s", emptyRaw)
	}

	var roundTrip LaunchConfigLayer
	if err := json.Unmarshal(emptyRaw, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if roundTrip.EnabledPlugins == nil || len(*roundTrip.EnabledPlugins) != 0 {
		t.Fatalf("round trip = %#v", roundTrip.EnabledPlugins)
	}

	named := []string{"alpha", "beta"}
	namedRaw, err := json.Marshal(LaunchConfigLayer{EnabledPlugins: &named})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(namedRaw, []byte(`"enabledPlugins":["alpha","beta"]`)) {
		t.Fatalf("named selection lost: %s", namedRaw)
	}
	var namedRoundTrip LaunchConfigLayer
	if err := json.Unmarshal(namedRaw, &namedRoundTrip); err != nil {
		t.Fatal(err)
	}
	if namedRoundTrip.EnabledPlugins == nil || len(*namedRoundTrip.EnabledPlugins) != 2 || (*namedRoundTrip.EnabledPlugins)[0] != "alpha" || (*namedRoundTrip.EnabledPlugins)[1] != "beta" {
		t.Fatalf("named round trip = %#v", namedRoundTrip.EnabledPlugins)
	}
}

func TestPluginPreviewWireShape(t *testing.T) {
	empty := []string{}
	in := PluginPreviewParams{CWD: "/work", LaunchOverrides: &LaunchConfigLayer{EnabledPlugins: &empty}}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"enabledPlugins":[]`) {
		t.Fatalf("explicit empty selection lost: %s", raw)
	}
	want := PluginPreviewResponse{Plugins: []PluginLaunchCandidate{{
		Name: "alpha", Version: "1.2.3", Description: "desc", Source: "directory",
		Marketplace: "acme", Path: "/plugins/alpha", Selected: true,
		SkillCount: 1, AgentCount: 2, CommandCount: 3, HookCount: 4, MCPCount: 5,
	}}, Diagnostics: []PluginDiagnostic{{Name: "bad", Path: "/bad", Source: "directory", Message: "invalid"}}, SelectionErrors: []PluginSelectionError{{Name: "missing", Reason: "no valid plugin candidate"}}}
	raw, err = json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got PluginPreviewResponse
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Plugins) != 1 || got.Plugins[0].MCPCount != 5 || got.Diagnostics[0].Source != "directory" || got.SelectionErrors[0].Reason != "no valid plugin candidate" {
		t.Fatalf("round trip = %+v", got)
	}
}

// A preview candidate's optional component inventory survives the wire when
// present and is absent entirely when a hub does not describe it.
func TestPluginPreviewComponentsWireShape(t *testing.T) {
	components := &PluginComponents{
		Skills:     []string{"one"},
		Hooks:      []PluginHookEvent{{Event: "PreToolUse", Count: 2}},
		MCPServers: []string{"lookup"},
		Warnings:   []string{"warning-sentinel"},
	}
	withComponents := PluginPreviewResponse{Plugins: []PluginLaunchCandidate{{
		Name: "alpha", Source: "directory", Selected: true, Components: components,
	}}}
	raw, err := json.Marshal(withComponents)
	if err != nil {
		t.Fatal(err)
	}
	var roundTripped PluginPreviewResponse
	if err := json.Unmarshal(raw, &roundTripped); err != nil {
		t.Fatal(err)
	}
	if len(roundTripped.Plugins) != 1 || !reflect.DeepEqual(roundTripped.Plugins[0].Components, components) {
		t.Fatalf("round trip components = %+v, want %+v", roundTripped.Plugins, components)
	}

	without, err := json.Marshal(PluginLaunchCandidate{Name: "alpha", Source: "directory"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(without), `"components"`) {
		t.Fatalf("nil components encoded: %s", without)
	}
	var bare PluginLaunchCandidate
	if err := json.Unmarshal(without, &bare); err != nil {
		t.Fatal(err)
	}
	if bare.Components != nil {
		t.Fatalf("absent components decoded as %+v, want nil", bare.Components)
	}
}

func TestThreadResumeParamsRemainSelectionFree(t *testing.T) {
	raw, err := json.Marshal(ThreadResumeParams{Ref: "local:session", Session: "session"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "enabledPlugins") || strings.Contains(string(raw), "launchOverrides") {
		t.Fatalf("resume wire gained launch selection fields: %s", raw)
	}
}

func TestArchiveResponseNavigationDeferredWireShape(t *testing.T) {
	committed, err := json.Marshal(ArchiveResponse{OK: true, Navigation: NavigationMutation{GenerationID: "gen"}})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(committed, []byte(`"navigationDeferred"`)) {
		t.Fatalf("committed response carries the deferred flag: %s", committed)
	}
	deferred, err := json.Marshal(ArchiveResponse{OK: true, Navigation: NavigationMutation{GenerationID: "gen"}, NavigationDeferred: true})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(deferred, []byte(`"navigationDeferred":true`)) {
		t.Fatalf("deferred response lost the flag: %s", deferred)
	}
	if !bytes.Contains(deferred, []byte(`"generation_id":"gen"`)) {
		t.Fatalf("deferred response lost the live generation: %s", deferred)
	}
}

func TestThreadItemOutputImagesJSONRoundTrip(t *testing.T) {
	item := ThreadItem{
		Type:     "commandExecution",
		ID:       "item_tool_1",
		ToolName: "shell",
		OutputImages: []OutputImage{{
			Source:    "shell-path",
			Name:      "out.png",
			MediaType: "image/png",
			Size:      67,
			URL:       "/doc/image?session=01ABC&path=out.png",
			SHA:       "abc123",
			Path:      "out.png",
		}},
	}
	data, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(data), `"outputImages"`) {
		t.Fatalf("encoded item missing outputImages: %s", data)
	}
	var got ThreadItem
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(got.OutputImages) != 1 {
		t.Fatalf("OutputImages length=%d, want 1", len(got.OutputImages))
	}
	img := got.OutputImages[0]
	if img.Source != "shell-path" || img.Name != "out.png" || img.MediaType != "image/png" || img.Size != 67 ||
		img.URL != "/doc/image?session=01ABC&path=out.png" || img.SHA != "abc123" || img.Path != "out.png" {
		t.Fatalf("OutputImages[0]=%+v", img)
	}
}

// TestDiagnosticCauseJSONRoundTrip (kata cmfz) verifies the wire shape of
// DiagnosticCause: camelCase JSON tags (per the appwire camelCase
// carve-out) and omitempty on all optional fields so a nil provider
// payload encodes as an empty object rather than spurious zero fields.
func TestDiagnosticCauseJSONRoundTrip(t *testing.T) {
	in := DiagnosticCause{
		Kind:     "provider",
		Provider: "anthropic",
		Model:    "claude-opus-4-7",
		Status:   503,
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	for _, want := range []string{`"kind":"provider"`, `"provider":"anthropic"`, `"model":"claude-opus-4-7"`, `"status":503`} {
		if !strings.Contains(got, want) {
			t.Fatalf("marshal=%s missing %s", got, want)
		}
	}
	var out DiagnosticCause
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out != in {
		t.Fatalf("roundtrip=%+v, want %+v", out, in)
	}
}

// TestEvenerDiagnosticsJobsJSONRoundTrip verifies the job-control diagnostics
// wire shape uses the job surface, not the legacy subagent one.
func TestEvenerDiagnosticsJobsJSONRoundTrip(t *testing.T) {
	exitCode := 2
	in := EvenerDiagnostics{
		Jobs: []EvenerJobInfo{
			{
				JobID:            "job_1",
				JobType:          "shell",
				Status:           "failed",
				Reason:           "exit",
				ExitCode:         &exitCode,
				OutputBytes:      0,
				TranscriptRef:    "local:child",
				FromWatch:        true,
				ParentDelegateID: "dlg_parent",
			},
		},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	for _, want := range []string{
		`"jobs"`,
		`"jobId":"job_1"`,
		`"jobType":"shell"`,
		`"status":"failed"`,
		`"reason":"exit"`,
		`"exitCode":2`,
		`"outputBytes":0`,
		`"transcriptRef":"local:child"`,
		`"fromWatch":true`,
		`"parentDelegateId":"dlg_parent"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("marshal=%s missing %s", got, want)
		}
	}
	for _, banned := range []string{`"subagents"`, `"turnsUsed"`, `"job_id"`, `"job_type"`} {
		if strings.Contains(got, banned) {
			t.Fatalf("marshal=%s should not contain %s", got, banned)
		}
	}
	var out EvenerDiagnostics
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Jobs) != 1 {
		t.Fatalf("roundtrip jobs len=%d, want 1", len(out.Jobs))
	}
	job := out.Jobs[0]
	if job.JobID != "job_1" || job.JobType != "shell" || job.Status != "failed" ||
		job.Reason != "exit" || job.ExitCode == nil || *job.ExitCode != exitCode ||
		job.OutputBytes != 0 || job.TranscriptRef != "local:child" || !job.FromWatch || job.ParentDelegateID != "dlg_parent" {
		t.Fatalf("roundtrip job=%+v", job)
	}
}

func TestNavigationReadWireTypesPreservePagingAndRawData(t *testing.T) {
	zero := uint32(0)
	params := NavigationReadParams{
		Resource:              "project_page",
		Section:               "live",
		SectionID:             "pin-a",
		Catalog:               "projects",
		ProjectKey:            "project-a",
		Tier:                  "recent",
		Ref:                   "local:session-a",
		Offset:                &zero,
		Limit:                 &zero,
		RepresentationVersion: 3,
		Base:                  &NavigationReadBase{GenerationID: "generation-a", Revision: 7, ETag: "etag-a"},
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal params fields: %v", err)
	}
	for name, want := range map[string]string{
		"resource":              `"project_page"`,
		"section":               `"live"`,
		"sectionId":             `"pin-a"`,
		"catalog":               `"projects"`,
		"projectKey":            `"project-a"`,
		"tier":                  `"recent"`,
		"ref":                   `"local:session-a"`,
		"offset":                "0",
		"limit":                 "0",
		"representationVersion": "3",
		"base":                  `{"generationId":"generation-a","revision":7,"etag":"etag-a"}`,
	} {
		if got := string(fields[name]); got != want {
			t.Fatalf("field %q = %s, want %s in %s", name, got, want, raw)
		}
	}
	var decoded NavigationReadParams
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal params: %v", err)
	}
	if decoded.Offset == nil {
		t.Fatal("decoded offset is nil; explicit zero must remain distinguishable from omitted")
	}
	if *decoded.Offset != 0 {
		t.Fatalf("decoded offset = %d, want 0", *decoded.Offset)
	}
	if decoded.Limit == nil {
		t.Fatal("decoded limit is nil; explicit zero must remain distinguishable from omitted")
	}
	if *decoded.Limit != 0 {
		t.Fatalf("decoded limit = %d, want 0", *decoded.Limit)
	}

	withoutPage, err := json.Marshal(NavigationReadParams{Resource: "manifest"})
	if err != nil {
		t.Fatalf("marshal unpaged params: %v", err)
	}
	if got, want := string(withoutPage), `{"representationVersion":0,"resource":"manifest"}`; got != want {
		t.Fatalf("omitted paging = %s, want %s", got, want)
	}

	response := NavigationReadResponse{
		Status:       "ok",
		GenerationID: "generation-a",
		Revision:     7,
		ETag:         "etag-a",
		Data:         json.RawMessage(`{"generation_id":"generation-a","revision":7,"sessions":[]}`),
	}
	raw, err = json.Marshal(response)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	var decodedResponse NavigationReadResponse
	if err := json.Unmarshal(raw, &decodedResponse); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if decodedResponse.Status != "ok" || decodedResponse.GenerationID != "generation-a" || decodedResponse.Revision != 7 || decodedResponse.ETag != "etag-a" {
		t.Fatalf("decoded response envelope = %+v", decodedResponse)
	}
	if string(decodedResponse.Data) != string(response.Data) {
		t.Fatalf("decoded response data = %s, want %s", decodedResponse.Data, response.Data)
	}

	notModified, err := json.Marshal(NavigationReadResponse{
		Status:       "not_modified",
		GenerationID: "generation-a",
		Revision:     7,
		ETag:         "etag-a",
	})
	if err != nil {
		t.Fatalf("marshal not-modified response: %v", err)
	}
	if got, want := string(notModified), `{"status":"not_modified","generationId":"generation-a","revision":7,"etag":"etag-a"}`; got != want {
		t.Fatalf("not-modified response = %s, want %s", got, want)
	}
}

func TestNavigationReadParamsRequiresRepresentationVersion3(t *testing.T) {
	for _, raw := range []string{
		`{"resource":"manifest"}`,
		`{"resource":"manifest","representationVersion":1}`,
		`{"resource":"manifest","representationVersion":2}`,
		`{"resource":"manifest","representationVersion":3,"etag":"legacy"}`,
		`{"resource":"manifest","etag":"legacy"}`,
	} {
		var params NavigationReadParams
		if err := json.Unmarshal([]byte(raw), &params); err == nil {
			t.Fatalf("Unmarshal(%s) = nil, want invalid-params error", raw)
		}
	}
	var params NavigationReadParams
	if err := json.Unmarshal([]byte(`{"resource":"manifest","representationVersion":3}`), &params); err != nil {
		t.Fatalf("Unmarshal(v3) = %v, want nil", err)
	}
	// The discriminator is required on the wire: marshaling must always emit
	// it so callers cannot serialize a request the server rejects.
	raw, err := json.Marshal(NavigationReadParams{Resource: "manifest"})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal params fields: %v", err)
	}
	if _, ok := fields["representationVersion"]; !ok {
		t.Fatalf("representationVersion omitted in %s, want required discriminator", raw)
	}
}

func TestNavigationReadParamsRejectsIncompleteBase(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{
			name: "complete base with explicit zero revision",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0,"etag":"e"}}`,
		},
		{
			name: "generation omitted",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"revision":0,"etag":"e"}}`, wantErr: true,
		},
		{
			name: "revision omitted reviewer body",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","etag":"e"}}`, wantErr: true,
		},
		{
			name: "etag omitted",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0}}`, wantErr: true,
		},
		{
			name: "generation null",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":null,"revision":0,"etag":"e"}}`, wantErr: true,
		},
		{
			name: "revision null reviewer body",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":null,"etag":"e"}}`, wantErr: true,
		},
		{
			name: "etag null",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0,"etag":null}}`, wantErr: true,
		},
		{
			name: "generation wrong type",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":1,"revision":0,"etag":"e"}}`, wantErr: true,
		},
		{
			name: "revision wrong type",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":"0","etag":"e"}}`, wantErr: true,
		},
		{
			name: "etag wrong type",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0,"etag":false}}`, wantErr: true,
		},
		{
			name: "nested unknown field",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0,"etag":"e","future":true}}`, wantErr: true,
		},
		{
			name: "outer unknown field",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0,"etag":"e"},"future":true}`, wantErr: true,
		},
		{
			name: "trailing value",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0,"etag":"e"}} {}`, wantErr: true,
		},
		{
			name: "base null with whitespace",
			raw:  "{\"resource\":\"manifest\",\"representationVersion\":2,\"base\": \n null }", wantErr: true,
		},
		{
			name: "base wrong type",
			raw:  `{"resource":"manifest","representationVersion":3,"base":[]}`, wantErr: true,
		},
		{
			name: "revision above safe integer",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":9007199254740992,"etag":"e"}}`, wantErr: true,
		},
		{
			name: "representation version too large",
			raw:  `{"resource":"manifest","representationVersion":256}`, wantErr: true,
		},
		{
			name: "v1 rejects base",
			raw:  `{"resource":"manifest","representationVersion":1,"base":{"generationId":"g","revision":0,"etag":"e"}}`, wantErr: true,
		},
		{
			name: "v3 rejects legacy etag",
			raw:  `{"resource":"manifest","representationVersion":3,"etag":"legacy"}`, wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var params NavigationReadParams
			err := json.Unmarshal([]byte(test.raw), &params)
			if test.wantErr {
				if err == nil {
					t.Fatal("invalid params accepted")
				}
				return
			}
			if err != nil {
				t.Fatalf("valid params rejected: %v", err)
			}
			if params.Base == nil || params.Base.GenerationID != "g" || params.Base.Revision != 0 || params.Base.ETag != "e" {
				t.Fatalf("decoded base = %+v", params.Base)
			}
		})
	}
}

func TestEvenerDiagnosticsDelegatesJSONRoundTrip(t *testing.T) {
	valid := true
	exhaustionResumable := false
	runningForMS := int64(1200)
	in := EvenerDiagnostics{
		Delegates: []EvenerDelegateInfo{{
			DelegateID: "dlg_1", OwnerSessionID: "owner", RootSessionID: "root", ChildSessionID: "child", TranscriptRef: "local:child",
			ParentDelegateID: "dlg_parent", Type: "delegate", Lifecycle: "idle", Phase: "idle", Status: "idle", Resumable: true, NeedsAttention: true,
			ProjectionRevision: 9, Message: json.RawMessage("null"), StructuredResult: json.RawMessage("null"), StructuredValid: &valid,
			StructuredReason: "valid null", ExhaustionBudget: "max_tool_rounds_per_input", ExhaustionLimit: 4,
			ExhaustionResumable: &exhaustionResumable, RunningForMS: &runningForMS, Warnings: []string{"warning"}, Diagnostics: []string{"diagnostic"},
			Usage:    &EvenerUsage{InputTokens: 3, OutputTokens: 2, CacheReadTokens: 1, TotalTokens: 5},
			Worktree: &JobActivityWorktree{Path: "/tmp/lane", Branch: "delegate/lane", HeadSHA: "abc", Ahead: 2, Dirty: true},
		}},
		TurnSlots: &EvenerTurnSlots{InUse: 2, Cap: 50, Jobs: 1, Drives: 1},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal delegates diagnostics: %v", err)
	}
	for _, want := range []string{`"delegates"`, `"delegateId":"dlg_1"`, `"message":null`, `"structuredResult":null`, `"needsAttention":true`, `"projectionRevision":9`, `"turnSlots"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("marshal=%s missing %s", raw, want)
		}
	}
	for _, forbidden := range []string{"waitIgnoredReason", "jobId", "generation"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("stable delegate diagnostics leaked %s: %s", forbidden, raw)
		}
	}
	var out EvenerDiagnostics
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal delegates diagnostics: %v", err)
	}
	if len(out.Delegates) != 1 || out.Delegates[0].DelegateID != "dlg_1" || !out.Delegates[0].NeedsAttention || string(out.Delegates[0].Message) != "null" ||
		out.Delegates[0].Usage == nil || out.Delegates[0].Usage.TotalTokens != 5 || out.Delegates[0].Worktree == nil || !out.Delegates[0].Worktree.Dirty ||
		out.TurnSlots == nil || out.TurnSlots.InUse != 2 || out.TurnSlots.Drives != 1 {
		t.Fatalf("roundtrip delegates diagnostics = %+v", out)
	}
}

func TestEvenerJobInfo_ExhaustionFields(t *testing.T) {
	resumable := true
	in := EvenerJobInfo{
		JobID:            "job_exhausted",
		JobType:          "delegate",
		Status:           "exhausted",
		Reason:           "tool_round_budget_exhausted",
		ExhaustionBudget: "max_tool_rounds_per_input",
		ExhaustionLimit:  1,
		Resumable:        &resumable,
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	encoded := string(raw)
	for _, want := range []string{
		`"status":"exhausted"`,
		`"reason":"tool_round_budget_exhausted"`,
		`"exhaustionBudget":"max_tool_rounds_per_input"`,
		`"exhaustionLimit":1`,
		`"resumable":true`,
	} {
		if !strings.Contains(encoded, want) {
			t.Fatalf("marshal=%s missing %s", encoded, want)
		}
	}
	for _, forbidden := range []string{"exhaustion_budget", "exhaustion_limit"} {
		if strings.Contains(encoded, forbidden) {
			t.Fatalf("marshal=%s should not contain %s", encoded, forbidden)
		}
	}

	var out EvenerJobInfo
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.ExhaustionBudget != "max_tool_rounds_per_input" || out.ExhaustionLimit != 1 || out.Resumable == nil || !*out.Resumable {
		t.Fatalf("roundtrip exhaustion metadata = %+v", out)
	}
}

// TestInstanceListResponseJSONRoundTrip verifies the wire shape of
// InstanceListResponse, InstanceEntry and ProviderDescriptor: camelCase JSON
// tags, the registry vocabulary, and correct field round-trip.
func TestInstanceListResponseJSONRoundTrip(t *testing.T) {
	in := InstanceListResponse{
		Instances: []InstanceEntry{
			{
				Name:               "work",
				Base:               "openai",
				ProviderID:         "openai",
				Protocol:           "openai-responses",
				Surface:            "generic",
				Auth:               "bearer",
				BaseURL:            "https://gw.example.test/v1",
				Vars:               map[string]string{"AWS_REGION": "us-east-1"},
				Implicit:           false,
				Hidden:             false,
				IsDefault:          true,
				AuthModes:          []string{"apiKey"},
				ActiveSource:       "env:WORK_KEY",
				HasStoredFile:      true,
				HasStoredOAuth:     false,
				EnvVar:             "WORK_KEY",
				CredentialRequired: true,
				Warnings:           []string{"no credential"},
			},
		},
		AvailableProviders: []ProviderDescriptor{{
			ID:        "openai",
			Name:      "OpenAI",
			Protocol:  "openai-responses",
			Auth:      "bearer",
			VarsEnv:   []string{"OPENAI_BASE_URL"},
			Vars:      map[string]string{"BASE_URL": "OPENAI_BASE_URL"},
			APIKeyEnv: []string{"OPENAI_API_KEY"},
			Implicit:  true,
		}},
		Diagnostics:   []string{"user layer: none (disabled)"},
		UserLayer:     "user layer: none (disabled)",
		WritesRefused: true,
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	for _, want := range []string{
		`"instances"`,
		`"name":"work"`,
		`"base":"openai"`,
		`"providerId":"openai"`,
		`"protocol":"openai-responses"`,
		`"surface":"generic"`,
		`"auth":"bearer"`,
		`"baseUrl":"https://gw.example.test/v1"`,
		`"vars":{"AWS_REGION":"us-east-1"}`,
		`"implicit":false`,
		`"isDefault":true`,
		`"authModes":["apiKey"]`,
		`"activeSource":"env:WORK_KEY"`,
		`"hasStoredFile":true`,
		`"hasStoredOAuth":false`,
		`"envVar":"WORK_KEY"`,
		`"credentialRequired":true`,
		`"warnings":["no credential"]`,
		`"availableProviders"`,
		`"varsEnv":["OPENAI_BASE_URL"]`,
		`"vars":{"BASE_URL":"OPENAI_BASE_URL"}`,
		`"apiKeyEnv":["OPENAI_API_KEY"]`,
		`"diagnostics":["user layer: none (disabled)"]`,
		`"userLayer":"user layer: none (disabled)"`,
		`"writesRefused":true`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("marshal=%s missing %s", got, want)
		}
	}
	// A credential value has no field to travel in: the entry carries the
	// source's name, never the secret (spec §11.2).
	if strings.Contains(got, "sk-") {
		t.Fatalf("instance entry leaked a credential: %s", got)
	}
	var out InstanceListResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("roundtrip=%+v, want %+v", out, in)
	}
}

// TestProviderDescriptorKeepsVarsEnvAListOnV3 holds the v3 wire shape: a peer
// built before Vars existed reads varsEnv as a list of environment variable
// names, and Vars travels alongside it rather than in its place.
func TestProviderDescriptorKeepsVarsEnvAListOnV3(t *testing.T) {
	raw, err := json.Marshal(ProviderDescriptor{ID: "p", VarsEnv: []string{"A_ENV"}, Vars: map[string]string{"A": "A_ENV"}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var v3 struct {
		VarsEnv []string `json:"varsEnv"`
	}
	if err := json.Unmarshal(raw, &v3); err != nil {
		t.Fatalf("v3 peer decode: %v", err)
	}
	if !reflect.DeepEqual(v3.VarsEnv, []string{"A_ENV"}) {
		t.Fatalf("v3 peer read varsEnv = %v, want [A_ENV]", v3.VarsEnv)
	}
	got := string(raw)
	for _, want := range []string{`"varsEnv":["A_ENV"]`, `"vars":{"A":"A_ENV"}`} {
		if !strings.Contains(got, want) {
			t.Fatalf("marshal=%s missing %s", got, want)
		}
	}
}

// TestInstanceEntryOmitsUnsetRegistryFields keeps the wire quiet for an
// implicit instance that sets none of the optional registry fields.
func TestInstanceEntryOmitsUnsetRegistryFields(t *testing.T) {
	raw, err := json.Marshal(InstanceEntry{Name: "groq", ProviderID: "groq", Protocol: "openai-chat", Auth: "bearer", Implicit: true, ActiveSource: "env:GROQ_API_KEY"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	for _, absent := range []string{`"base"`, `"surface"`, `"baseUrl"`, `"vars"`, `"hidden"`, `"authModes"`, `"hasStoredFile"`, `"envVar"`, `"shadowedEnvVar"`, `"storedEmail"`, `"warnings"`} {
		if strings.Contains(got, absent) {
			t.Fatalf("marshal=%s should omit %s", got, absent)
		}
	}
	// implicit, isDefault, activeSource, hasStoredOAuth and credentialRequired
	// are never omitted: false is the meaningful value for each.
	for _, want := range []string{`"implicit":true`, `"isDefault":false`, `"activeSource":"env:GROQ_API_KEY"`, `"hasStoredOAuth":false`, `"credentialRequired":false`} {
		if !strings.Contains(got, want) {
			t.Fatalf("marshal=%s missing %s", got, want)
		}
	}
}

// TestInstanceCreateParamsJSONRoundTrip verifies the wire shape of
// InstanceCreateParams: camelCase JSON tags and field preservation. APIKeyEnv
// is a variable name and CredentialHeader references a $VAR — secrets never
// cross this boundary (spec §11.2).
func TestInstanceCreateParamsJSONRoundTrip(t *testing.T) {
	in := InstanceCreateParams{
		Name:             "work",
		Base:             "openai",
		BaseURL:          "https://gw.example.test/v1",
		Protocol:         "openai-chat",
		Surface:          "generic",
		Vars:             map[string]string{"AWS_REGION": "us-east-1"},
		APIKeyEnv:        "WORK_KEY",
		CredentialHeader: "Authorization=Bearer $PORTKEY_KEY",
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	for _, want := range []string{
		`"name":"work"`,
		`"base":"openai"`,
		`"baseUrl":"https://gw.example.test/v1"`,
		`"protocol":"openai-chat"`,
		`"surface":"generic"`,
		`"vars":{"AWS_REGION":"us-east-1"}`,
		`"apiKeyEnv":"WORK_KEY"`,
		`"credentialHeader":"Authorization=Bearer $PORTKEY_KEY"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("marshal=%s missing %s", got, want)
		}
	}
	var out InstanceCreateParams
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("roundtrip=%+v, want %+v", out, in)
	}
}

// TestInstanceEditParamsJSONRoundTrip verifies the wire shape of
// InstanceEditParams: every field but Name is optional, and an omitted field
// leaves the authored entry alone (spec §11.3).
func TestInstanceEditParamsJSONRoundTrip(t *testing.T) {
	in := InstanceEditParams{
		Name:             "work",
		NewName:          "work-eu",
		BaseURL:          "https://gw.example.test/v2",
		Protocol:         "openai-responses",
		Surface:          "openai",
		Vars:             map[string]string{"GOOGLE_VERTEX_LOCATION": "global"},
		APIKeyEnv:        "WORK_KEY",
		CredentialHeader: "Authorization=Bearer $PORTKEY_KEY",
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	for _, want := range []string{
		`"name":"work"`,
		`"newName":"work-eu"`,
		`"baseUrl":"https://gw.example.test/v2"`,
		`"protocol":"openai-responses"`,
		`"surface":"openai"`,
		`"vars":{"GOOGLE_VERTEX_LOCATION":"global"}`,
		`"apiKeyEnv":"WORK_KEY"`,
		`"credentialHeader":"Authorization=Bearer $PORTKEY_KEY"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("marshal=%s missing %s", got, want)
		}
	}
	if strings.Contains(got, "clearBaseUrl") {
		t.Fatalf("marshal=%s carries clearBaseUrl, want it omitted when false", got)
	}
	bare, err := json.Marshal(InstanceEditParams{Name: "work"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(bare) != `{"name":"work"}` {
		t.Fatalf("a name-only edit marshals to %s, want {\"name\":\"work\"}", bare)
	}

	// Each clear rides its own key, so a clear request names no value at
	// all. Their exact spelling is the whole wire contract: a mistyped tag
	// still compiles and still round-trips through this Go type, and only a
	// peer reading the JSON would ever notice.
	clears := InstanceEditParams{
		Name:                  "work",
		ClearProtocol:         true,
		ClearSurface:          true,
		ClearAPIKeyEnv:        true,
		ClearCredentialHeader: true,
	}
	cleared, err := json.Marshal(clears)
	if err != nil {
		t.Fatalf("marshal(clears): %v", err)
	}
	wantCleared := `{"name":"work","clearProtocol":true,"clearSurface":true,"clearApiKeyEnv":true,"clearCredentialHeader":true}`
	if string(cleared) != wantCleared {
		t.Fatalf("a clearing edit marshals to %s, want %s", cleared, wantCleared)
	}
	var outClears InstanceEditParams
	if err := json.Unmarshal(cleared, &outClears); err != nil {
		t.Fatalf("unmarshal(cleared): %v", err)
	}
	if !reflect.DeepEqual(outClears, clears) {
		t.Fatalf("roundtrip=%+v, want %+v", outClears, clears)
	}

	var out InstanceEditParams
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("roundtrip=%+v, want %+v", out, in)
	}
}

// TestInstanceEditParamsClearBaseURLIsAdditive is #711: ClearBaseURL clears
// an authored base_url without changing what an empty BaseURL has always
// meant on this wire ("leave unchanged", v3, unchanged by this field's
// addition), so old and new v3 peers can never silently disagree about a
// clear request either sends.
func TestInstanceEditParamsClearBaseURLIsAdditive(t *testing.T) {
	cleared, err := json.Marshal(InstanceEditParams{Name: "work", ClearBaseURL: true})
	if err != nil {
		t.Fatalf("marshal(cleared): %v", err)
	}
	if string(cleared) != `{"name":"work","clearBaseUrl":true}` {
		t.Fatalf("a clear marshals to %s, want a bare clearBaseUrl flag and no baseUrl key", cleared)
	}

	// A pre-#711 decoder has no ClearBaseURL field. Decoding a new client's
	// clear request into that old shape must still succeed (Go's
	// encoding/json ignores unknown keys) and see an ordinary
	// nothing-to-apply edit — an honest no-op, never a silent wrong clear.
	type oldShape struct {
		Name     string `json:"name"`
		BaseURL  string `json:"baseUrl,omitempty"`
		Protocol string `json:"protocol,omitempty"`
	}
	var old oldShape
	if err := json.Unmarshal(cleared, &old); err != nil {
		t.Fatalf("an old decoder rejected a new clear request: %v", err)
	}
	if old.BaseURL != "" {
		t.Fatalf("an old decoder read baseUrl = %q from a clear request, want nothing set", old.BaseURL)
	}

	var out InstanceEditParams
	if err := json.Unmarshal(cleared, &out); err != nil {
		t.Fatalf("unmarshal(cleared): %v", err)
	}
	if !out.ClearBaseURL || out.BaseURL != "" {
		t.Fatalf("roundtrip = %+v, want ClearBaseURL true and BaseURL empty", out)
	}

	// A new decoder reading a pre-#711 client's ordinary "leave unchanged"
	// request (no clearBaseUrl key at all) must not spuriously clear
	// anything.
	var fromOldClient InstanceEditParams
	if err := json.Unmarshal([]byte(`{"name":"work"}`), &fromOldClient); err != nil {
		t.Fatalf("unmarshal(old client): %v", err)
	}
	if fromOldClient.ClearBaseURL {
		t.Fatal("a request with no clearBaseUrl key decoded to ClearBaseURL = true")
	}
}

// TestDiagnosticCauseOmitEmpty (kata cmfz) verifies that the optional
// fields drop out of the JSON encoding when zero, so kind-only causes
// stay compact on the wire.
func TestDiagnosticCauseOmitEmpty(t *testing.T) {
	raw, err := json.Marshal(DiagnosticCause{Kind: "provider"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	for _, banned := range []string{`"provider":`, `"model":`, `"status":`} {
		if strings.Contains(got, banned) {
			t.Fatalf("marshal=%s should have omitted %s", got, banned)
		}
	}
	if !strings.Contains(got, `"kind":"provider"`) {
		t.Fatalf("marshal=%s missing kind", got)
	}
}

// TestEvenerThreadMetricsJSONRoundTrip (WS2 A7) verifies the wire shape of the
// live working-state/token metrics on EvenerThread: camelCase JSON tags and a
// correct round trip for a populated set of values.
func TestEvenerThreadMetricsJSONRoundTrip(t *testing.T) {
	in := EvenerThread{
		Usage:               &EvenerUsage{InputTokens: 1},
		WorkMillis:          2,
		ActiveTurnStartedAt: 3,
		ContextAssumed:      true,
		CompactionThreshold: 250_000,
		ContextWindowSource: "live",
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	for _, want := range []string{
		`"usage":{"inputTokens":1}`,
		`"workMillis":2`,
		`"activeTurnStartedAt":3`,
		`"contextAssumed":true`,
		`"compactionThreshold":250000`,
		`"contextWindowSource":"live"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("marshal=%s missing %s", got, want)
		}
	}
	var out EvenerThread
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Usage == nil || *out.Usage != *in.Usage {
		t.Fatalf("roundtrip usage=%+v, want %+v", out.Usage, in.Usage)
	}
	if out.WorkMillis != in.WorkMillis || out.ActiveTurnStartedAt != in.ActiveTurnStartedAt {
		t.Fatalf("roundtrip workMillis/activeTurnStartedAt=%d/%d, want %d/%d",
			out.WorkMillis, out.ActiveTurnStartedAt, in.WorkMillis, in.ActiveTurnStartedAt)
	}
	if !out.ContextAssumed || out.CompactionThreshold != 250_000 || out.ContextWindowSource != "live" {
		t.Fatal("roundtrip lost contextAssumed, compactionThreshold, or contextWindowSource")
	}
}

// TestEvenerThreadMetricsOmitEmpty (WS2 A7) verifies that a zero-value
// EvenerThread omits usage, workMillis, and activeTurnStartedAt entirely — a
// nil Usage pointer (rather than a rendered zero EvenerUsage) and the omitempty
// scalars both drop out, so fresh threads, old daemons, and source-backed threads
// that omit the fields don't render ↑0 ↓0.
func TestEvenerThreadMetricsOmitEmpty(t *testing.T) {
	raw, err := json.Marshal(EvenerThread{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	for _, banned := range []string{`"usage"`, `"workMillis"`, `"activeTurnStartedAt"`, `"cost"`, `"contextAssumed"`, `"compactionThreshold"`, `"contextWindowSource"`} {
		if strings.Contains(got, banned) {
			t.Fatalf("marshal=%s should have omitted %s", got, banned)
		}
	}
}

// TestEvenerThreadCostJSONRoundTrip verifies EvenerThread.Cost is the
// session-level estimated dollar total that rides the thread snapshot in
// camelCase, exactly like the per-turn Turn.Cost string — same "~$X.XX"
// shape, same omit-when-absent honesty.
func TestEvenerThreadCostJSONRoundTrip(t *testing.T) {
	in := EvenerThread{Usage: &EvenerUsage{InputTokens: 1}, Cost: "~$0.42"}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, `"cost":"~$0.42"`) {
		t.Fatalf("marshal=%s missing cost", got)
	}
	var out EvenerThread
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Cost != in.Cost {
		t.Fatalf("roundtrip cost=%q, want %q", out.Cost, in.Cost)
	}
}

// TestModelListResponseRecentJSONRoundTrip verifies the model picker's
// Recent group rides ModelListResponse as an ordinary struct field (no new
// appwire method), uses the protocol's camelCase keys, and round-trips.
func TestModelListResponseRecentJSONRoundTrip(t *testing.T) {
	in := ModelListResponse{
		Data:   []ModelDescriptor{{Provider: "anthropic", Model: "claude-opus-4-6"}},
		Recent: []ModelDescriptor{{Provider: "openai", Model: "gpt-5.2"}},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, `"recent":[{"provider":"openai","model":"gpt-5.2"}]`) {
		t.Fatalf("marshal=%s missing recent", got)
	}
	var out ModelListResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Recent) != 1 || !reflect.DeepEqual(out.Recent[0], in.Recent[0]) {
		t.Fatalf("roundtrip recent=%+v, want %+v", out.Recent, in.Recent)
	}
}

// TestModelListResponseRecentOmitEmpty verifies a response with no recent
// models (fresh install, no history) omits the field entirely rather than
// rendering an empty array.
func TestModelListResponseRecentOmitEmpty(t *testing.T) {
	raw, err := json.Marshal(ModelListResponse{Data: []ModelDescriptor{{Provider: "a", Model: "b"}}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), `"recent"`) {
		t.Fatalf("marshal=%s should have omitted recent", raw)
	}
}

func TestModelDescriptorRichMetadataJSONRoundTrip(t *testing.T) {
	contextWindow := 200_000
	maxInputTokens := 180_000
	compactionThreshold := 150_000
	maxOutputTokens := 8_192
	supportsTools := true
	supportsVision := false
	supportsWebSearch := false
	supportsReasoning := true
	inputCost := 3.0
	outputCost := 15.0
	in := ModelDescriptor{
		Provider:              "anthropic",
		Model:                 "claude-sonnet-4-5",
		DisplayName:           "Claude Sonnet 4.5",
		ContextWindow:         &contextWindow,
		MaxInputTokens:        &maxInputTokens,
		CompactionThreshold:   &compactionThreshold,
		SupportsTools:         &supportsTools,
		SupportsVision:        &supportsVision,
		MaxOutputTokens:       &maxOutputTokens,
		SupportsWebSearch:     &supportsWebSearch,
		SupportsReasoning:     &supportsReasoning,
		InputCostPerMillion:   &inputCost,
		OutputCostPerMillion:  &outputCost,
		ReasoningEffortLevels: []string{"low", "medium", "high"},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, field := range []string{
		`"displayName":"Claude Sonnet 4.5"`,
		`"contextWindow":200000`,
		`"maxInputTokens":180000`,
		`"compactionThreshold":150000`,
		`"supportsTools":true`,
		`"supportsVision":false`,
		`"supportsWebSearch":false`,
		`"inputCostPerMillion":3`,
	} {
		if !strings.Contains(string(raw), field) {
			t.Fatalf("marshal=%s missing %s", raw, field)
		}
	}
	var out ModelDescriptor
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("roundtrip=%+v, want %+v", out, in)
	}

	unknownRaw, err := json.Marshal(ModelDescriptor{Provider: "custom", Model: "mystery"})
	if err != nil {
		t.Fatalf("marshal unknown: %v", err)
	}
	if strings.Contains(string(unknownRaw), "contextWindow") || strings.Contains(string(unknownRaw), "supportsTools") {
		t.Fatalf("unknown descriptor emitted absent metadata: %s", unknownRaw)
	}
}

func TestEvenerThread_AskPendingRoundTrips(t *testing.T) {
	th := EvenerThread{Ref: "local:01A", AskPending: true}
	data, err := json.Marshal(th)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"askPending":true`) {
		t.Fatalf("expected askPending:true in wire JSON, got %s", data)
	}
}

// TestTurnUsageCostJSONRoundTrip verifies Turn.Usage/Turn.Cost are per-turn
// (not cumulative-session) fields that round-trip on the wire in camelCase,
// matching appwire's own JSON convention.
func TestTurnUsageCostJSONRoundTrip(t *testing.T) {
	in := Turn{Usage: &EvenerUsage{InputTokens: 1}, Cost: "~$0.01"}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, `"usage":{"inputTokens":1}`) {
		t.Fatalf("marshal=%s missing usage", got)
	}
	if !strings.Contains(got, `"cost":"~$0.01"`) {
		t.Fatalf("marshal=%s missing cost", got)
	}
}

// TestTurnUsageCostOmitEmpty verifies a zero-value Turn omits usage and cost
// entirely (mirrors TestEvenerThreadMetricsOmitEmpty's pattern) — a turn with
// no computable usage/cost shouldn't render an empty cluster.
func TestTurnUsageCostOmitEmpty(t *testing.T) {
	raw, err := json.Marshal(Turn{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	for _, banned := range []string{`"usage"`, `"cost"`} {
		if strings.Contains(got, banned) {
			t.Fatalf("marshal=%s should have omitted %s", got, banned)
		}
	}
}

func TestInstanceModelWireTypesJSONRoundTrip(t *testing.T) {
	cw := 1_000_000
	ct := 250_000
	maxIn := 900_000
	maxOut := 64_000
	reasoning := true
	tools := false

	entry := InstanceModelEntry{
		ID:                  "deepseek/deepseek-4.1-flash",
		Disabled:            true,
		Customized:          true,
		ContextWindow:       &cw,
		CompactionThreshold: &ct,
	}
	entryRaw, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("marshal InstanceModelEntry: %v", err)
	}
	for _, want := range []string{
		`"id":"deepseek/deepseek-4.1-flash"`,
		`"disabled":true`,
		`"customized":true`,
		`"contextWindow":1000000`,
		`"compactionThreshold":250000`,
	} {
		if !strings.Contains(string(entryRaw), want) {
			t.Fatalf("marshal InstanceModelEntry=%s missing %s", entryRaw, want)
		}
	}
	var entryOut InstanceModelEntry
	if err := json.Unmarshal(entryRaw, &entryOut); err != nil {
		t.Fatalf("unmarshal InstanceModelEntry: %v", err)
	}
	if !reflect.DeepEqual(entryOut, entry) {
		t.Fatalf("InstanceModelEntry roundtrip=%+v, want %+v", entryOut, entry)
	}

	bareEntryRaw, err := json.Marshal(InstanceModelEntry{ID: "gpt-5"})
	if err != nil {
		t.Fatalf("marshal bare InstanceModelEntry: %v", err)
	}
	if string(bareEntryRaw) != `{"id":"gpt-5"}` {
		t.Fatalf("bare InstanceModelEntry=%s, want {\"id\":\"gpt-5\"}", bareEntryRaw)
	}

	detail := InstanceModelDetailResponse{
		Name:                   "work",
		Model:                  "claude-opus-4-5[1m]",
		Disabled:               false,
		DisabledLockstepTarget: "claude-opus-4-5",
		AuthoredOnly:           true,
		Effective: InstanceModelEffective{
			ContextWindow:       &cw,
			MaxInputTokens:      &maxIn,
			CompactionThreshold: &ct,
			MaxOutputTokens:     &maxOut,
			Reasoning:           &reasoning,
			DefaultEffort:       "high",
			EffortValues:        []string{"low", "medium", "high"},
			InputModalities:     []string{"text", "image"},
			Tools:               &tools,
			Protocol:            "anthropic",
			Surface:             "anthropic",
			ThinkingFormat:      "anthropic",
			ThinkingShape:       "budget+effort",
			WireID:              "claude-opus-4-5-20251101",
			AliasOf:             "claude-opus-4-5",
		},
		Provenance: map[string]string{
			"ContextWindow":       "overlay",
			"CompactionThreshold": "config",
			"Protocol":            "provider",
		},
		Authored: InstanceModelAuthored{
			CompactionThreshold: &ct,
			Tools:               &tools,
		},
		ThinkingFormats: []string{"anthropic", "openai"},
		ThinkingShapes:  []string{"adaptive", "budget", "budget+effort", "level"},
		Warnings:        []string{"warning 1"},
	}
	detailRaw, err := json.Marshal(detail)
	if err != nil {
		t.Fatalf("marshal InstanceModelDetailResponse: %v", err)
	}
	var detailOut InstanceModelDetailResponse
	if err := json.Unmarshal(detailRaw, &detailOut); err != nil {
		t.Fatalf("unmarshal InstanceModelDetailResponse: %v", err)
	}
	if !reflect.DeepEqual(detailOut, detail) {
		t.Fatalf("InstanceModelDetailResponse roundtrip=%+v, want %+v", detailOut, detail)
	}

	editSet := InstanceModelEditParams{
		Name:                        "work",
		Model:                       "deepseek/deepseek-4.1-flash",
		Create:                      true,
		CompactionThreshold:         &ct,
		ContextWindow:               &cw,
		MaxOutputTokens:             &maxOut,
		Reasoning:                   &reasoning,
		DefaultEffort:               "high",
		EffortValues:                []string{"low", "high"},
		InputModalities:             []string{"text", "image"},
		Tools:                       &tools,
		Protocol:                    "openai-chat",
		Surface:                     "generic",
		ThinkingFormat:              "openai",
		ThinkingShape:               "level",
		WireID:                      "deepseek-v4.1",
		AliasOf:                     "openai/gpt-5",
		ExpectedEndpointFingerprint: "fp-1",
		OriginClientId:              "tab-1",
	}
	editSetRaw, err := json.Marshal(editSet)
	if err != nil {
		t.Fatalf("marshal InstanceModelEditParams(set): %v", err)
	}
	var editSetOut InstanceModelEditParams
	if err := json.Unmarshal(editSetRaw, &editSetOut); err != nil {
		t.Fatalf("unmarshal InstanceModelEditParams(set): %v", err)
	}
	if !reflect.DeepEqual(editSetOut, editSet) {
		t.Fatalf("InstanceModelEditParams(set) roundtrip=%+v, want %+v", editSetOut, editSet)
	}

	editClears := InstanceModelEditParams{
		Name:                     "work",
		Model:                    "deepseek/deepseek-4.1-flash",
		ClearCompactionThreshold: true,
		ClearContextWindow:       true,
		ClearMaxOutputTokens:     true,
		ClearReasoning:           true,
		ClearDefaultEffort:       true,
		ClearEffortValues:        true,
		ClearInputModalities:     true,
		ClearTools:               true,
		ClearProtocol:            true,
		ClearSurface:             true,
		ClearThinkingFormat:      true,
		ClearThinkingShape:       true,
		ClearWireID:              true,
		ClearAliasOf:             true,
	}
	editClearsRaw, err := json.Marshal(editClears)
	if err != nil {
		t.Fatalf("marshal InstanceModelEditParams(clears): %v", err)
	}
	var editClearsOut InstanceModelEditParams
	if err := json.Unmarshal(editClearsRaw, &editClearsOut); err != nil {
		t.Fatalf("unmarshal InstanceModelEditParams(clears): %v", err)
	}
	if !reflect.DeepEqual(editClearsOut, editClears) {
		t.Fatalf("InstanceModelEditParams(clears) roundtrip=%+v, want %+v", editClearsOut, editClears)
	}
}

func TestThreadModelChangedParamsContextFieldsJSONRoundTrip(t *testing.T) {
	in := ThreadModelChangedParams{
		ThreadID:              "th_1",
		Ref:                   "local:th_1",
		ModelProvider:         "work",
		Model:                 "deepseek/deepseek-4.1-flash",
		ReasoningEffortLevels: []string{"low", "high"},
		SupportsReasoning:     true,
		ContextUsed:           200_000,
		ContextWindow:         1_000_000,
		ContextPressure:       0.20,
		ContextAssumed:        true,
		CompactionThreshold:   250_000,
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal ThreadModelChangedParams: %v", err)
	}
	for _, want := range []string{
		`"contextUsed":200000`,
		`"contextWindow":1000000`,
		`"contextPressure":0.2`,
		`"contextAssumed":true`,
		`"compactionThreshold":250000`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("marshal ThreadModelChangedParams=%s missing %s", raw, want)
		}
	}
	var out ThreadModelChangedParams
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal ThreadModelChangedParams: %v", err)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("ThreadModelChangedParams roundtrip=%+v, want %+v", out, in)
	}
}

// TestAuthDevicePollResponse_StatusOmittedUnlessAuthorized locks in that
// Status is now a pointer: encoding/json can genuinely omit a nil pointer,
// so "pending"/"expired" polls (which never set Status) no longer ship a
// zero-valued status object, matching the type's own doc comment ("Status is
// nil ... except when authorized") and the already-optional generated
// TypeScript type. The lone frontend consumer (oauthDialogs.tsx) branches
// only on State and never reads Status, so this is wire-safe.
func TestAuthDevicePollResponse_StatusOmittedUnlessAuthorized(t *testing.T) {
	pending, err := json.Marshal(AuthDevicePollResponse{State: "pending"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(pending), `"status"`) {
		t.Fatalf("marshal=%s should have omitted status for a pending poll", pending)
	}

	authorized, err := json.Marshal(AuthDevicePollResponse{
		State:  "authorized",
		Status: &AuthStatusResponse{Provider: "openai", SignedIn: true},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(authorized)
	if !strings.Contains(got, `"status":{"provider":"openai"`) {
		t.Fatalf("marshal=%s missing populated status", got)
	}
}

func TestThreadVisionModelSetParamsDecode(t *testing.T) {
	raw := []byte(`{"ref":"local:01X","visionModel":"anthropic/claude-haiku-4-5"}`)
	var p ThreadVisionModelSetParams
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	if p.Ref != "local:01X" || p.VisionModel != "anthropic/claude-haiku-4-5" {
		t.Fatalf("params = %+v", p)
	}
}

// TestEvenerDiagnosticsPluginsJSONPresence pins the plugin inventory's wire
// contract: a nil inventory (a source that cannot report one) is absent, and an
// explicit empty inventory is sent as [].
func TestEvenerDiagnosticsPluginsJSONPresence(t *testing.T) {
	nilRaw, err := json.Marshal(EvenerDiagnostics{Tools: []EvenerToolInfo{{Name: "shell", Source: "builtin"}}})
	if err != nil {
		t.Fatalf("marshal nil plugins: %v", err)
	}
	if bytes.Contains(nilRaw, []byte(`"plugins"`)) {
		t.Fatalf("nil plugin inventory must be absent: %s", nilRaw)
	}
	emptyRaw, err := json.Marshal(EvenerDiagnostics{Plugins: []EvenerPluginInfo{}})
	if err != nil {
		t.Fatalf("marshal empty plugins: %v", err)
	}
	if !bytes.Contains(emptyRaw, []byte(`"plugins":[]`)) {
		t.Fatalf("empty plugin inventory must be explicit: %s", emptyRaw)
	}
	var roundTrip EvenerDiagnostics
	if err := json.Unmarshal(emptyRaw, &roundTrip); err != nil {
		t.Fatalf("unmarshal empty plugins: %v", err)
	}
	if roundTrip.Plugins == nil || len(roundTrip.Plugins) != 0 {
		t.Fatalf("empty plugin inventory round trip = %#v", roundTrip.Plugins)
	}
}

// ClientMutationTurnID is a pure
// format function.
func TestClientMutationTurnID(t *testing.T) {
	cases := []struct {
		seq  uint64
		want string
	}{
		{0, "turn_m0"},
		{1, "turn_m1"},
		{42, "turn_m42"},
		{18446744073709551615, "turn_m18446744073709551615"},
	}
	for _, c := range cases {
		if got := ClientMutationTurnID(c.seq); got != c.want {
			t.Errorf("ClientMutationTurnID(%d) = %q, want %q", c.seq, got, c.want)
		}
	}
}
