package schema

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
)

func TestNextBootGenerationIncreasesAcrossStarts(t *testing.T) {
	dir := t.TempDir()
	var got []uint64
	for range 3 {
		generation, err := NextBootGeneration(dir, "S1", 0)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, generation)
	}
	if got[0] != 1 || got[1] != 2 || got[2] != 3 {
		t.Fatalf("generations = %v, want [1 2 3]", got)
	}
	// Another session's counter is its own.
	other, err := NextBootGeneration(dir, "S2", 0)
	if err != nil {
		t.Fatal(err)
	}
	if other != 1 {
		t.Fatalf("S2 generation = %d, want 1", other)
	}
}

// TestNextBootGenerationSurvivesACrashedWrite: a daemon killed mid-increment
// leaves its temp file behind and the committed counter unchanged; the next
// start still increments past the committed value. Nothing about a clean
// shutdown is needed for the counter to move.
func TestNextBootGenerationSurvivesACrashedWrite(t *testing.T) {
	dir := t.TempDir()
	if _, err := NextBootGeneration(dir, "S1", 0); err != nil {
		t.Fatal(err)
	}
	path := BootGenerationPath(dir, "S1")
	if err := os.WriteFile(path+".tmp", []byte("99"), 0o644); err != nil {
		t.Fatal(err)
	}
	generation, err := NextBootGeneration(dir, "S1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if generation != 2 {
		t.Fatalf("generation after a crashed write = %d, want 2", generation)
	}
	if filepath.Dir(path) != filepath.Join(dir, SessionsSubdir) {
		t.Fatalf("counter %s is not beside the session's meta", path)
	}
}

func TestNextBootGenerationRefusesACorruptCounter(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, SessionsSubdir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(BootGenerationPath(dir, "S1"), []byte("not a number"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NextBootGeneration(dir, "S1", 0); err == nil {
		t.Fatal("a corrupt counter was accepted")
	}
}

func TestNextBootGenerationRejectsUnsafeSessionIDs(t *testing.T) {
	if _, err := NextBootGeneration(t.TempDir(), "../escape", 0); err == nil {
		t.Fatal("an unsafe session id was accepted")
	}
}

// TestNextBootGenerationStartsAboveTheFloor: a session that takes over a
// served ref (thread/clear) must serve above the generation clients already
// hold for it, or they would ignore it as a lower one.
func TestNextBootGenerationStartsAboveTheFloor(t *testing.T) {
	dir := t.TempDir()
	generation, err := NextBootGeneration(dir, "S1", 5)
	if err != nil {
		t.Fatal(err)
	}
	if generation != 6 {
		t.Fatalf("generation above floor 5 = %d, want 6", generation)
	}
	// A counter already past the floor keeps counting from itself.
	generation, err = NextBootGeneration(dir, "S1", 2)
	if err != nil {
		t.Fatal(err)
	}
	if generation != 7 {
		t.Fatalf("generation = %d, want 7", generation)
	}
}

// An empty state dir would resolve the counter path against the working
// directory; the counter must refuse rather than write there.
func TestNextBootGenerationRefusesEmptyDirWithoutWriting(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	if _, err := NextBootGeneration("", "S1", 0); err == nil {
		t.Fatal("NextBootGeneration with an empty dir succeeded")
	}
	entries, err := os.ReadDir(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("working directory gained %d entries", len(entries))
	}
}

func TestConfigSnapshotCloneDeepCopiesReferenceFields(t *testing.T) {
	loopDetection := false
	sandboxNet := false
	original := ConfigSnapshot{
		ToolOutputLimits: map[string]ToolOutputLimit{
			"read_file": {MaxChars: 100, MaxLines: 10, Strategy: TruncHeadTail},
		},
		SkillsDirs:            []string{"skills"},
		MCPConfigFiles:        []string{"mcp.json"},
		ProjectMCPConfigFiles: []string{"mcp.json"},
		MCPInline:             []string{"inline"},
		PluginDirs:            []string{"plugins"},
		SystemPromptAppend:    []string{"append.md"},
		EnableLoopDetection:   &loopDetection,
		ModelFallbacks:        []string{"openai/fallback"},
		SandboxNet:            &sandboxNet,
		PreloadTools:          []string{"manage_worktree"},
	}
	want := original
	want.ToolOutputLimits = map[string]ToolOutputLimit{
		"read_file": original.ToolOutputLimits["read_file"],
	}
	want.SkillsDirs = append([]string(nil), original.SkillsDirs...)
	want.MCPConfigFiles = append([]string(nil), original.MCPConfigFiles...)
	want.ProjectMCPConfigFiles = append([]string(nil), original.ProjectMCPConfigFiles...)
	want.MCPInline = append([]string(nil), original.MCPInline...)
	want.PluginDirs = append([]string(nil), original.PluginDirs...)
	want.SystemPromptAppend = append([]string(nil), original.SystemPromptAppend...)
	wantLoopDetection := *original.EnableLoopDetection
	want.EnableLoopDetection = &wantLoopDetection
	want.ModelFallbacks = append([]string(nil), original.ModelFallbacks...)
	wantSandboxNet := *original.SandboxNet
	want.SandboxNet = &wantSandboxNet
	want.PreloadTools = append([]string(nil), original.PreloadTools...)

	clone := original.Clone()
	clone.ToolOutputLimits["read_file"] = ToolOutputLimit{MaxChars: 999, Strategy: TruncTail}
	clone.SkillsDirs[0] = "mutated-skills"
	clone.MCPConfigFiles[0] = "mutated-mcp.json"
	clone.ProjectMCPConfigFiles[0] = "mutated-mcp.json"
	clone.MCPInline[0] = "mutated-inline"
	clone.PluginDirs[0] = "mutated-plugins"
	clone.SystemPromptAppend[0] = "mutated-append.md"
	*clone.EnableLoopDetection = true
	clone.ModelFallbacks[0] = "openai/mutated"
	*clone.SandboxNet = true
	clone.PreloadTools[0] = "mutated_tool"

	if !reflect.DeepEqual(original, want) {
		t.Fatalf("Clone aliases a reference-valued field:\n got %#v\nwant %#v", original, want)
	}
}

func TestValidSavedSystemPromptRejectsOnlyTheLegacyRenderFailureProse(t *testing.T) {
	t.Parallel()
	const (
		legacy    = "Template rendering failed: forced. Please report this bug."
		customHit = "Template rendering failed: an essay on why prompts fail."
	)
	for _, tc := range []struct {
		name, in, want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "prompt", in: "You are Evener.", want: "You are Evener."},
		{name: "legacy prose", in: legacy, want: ""},
		{name: "custom prompt opening with the diagnostic", in: customHit, want: customHit},
		{name: "custom prompt without the diagnostic", in: "Please report this bug.", want: "Please report this bug."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ValidSavedSystemPrompt(tc.in); got != tc.want {
				t.Fatalf("ValidSavedSystemPrompt(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

const (
	scratchRootID     = "02wMz5Txv1C3Hut0M8GCeB"
	scratchDelegateID = "02wMz5Txv1C3Hut0M8GCeC"
)

// RestoredScratchDirSession names the session whose directory a session's
// scratch occupies: the recorded owner for a delegate that shares its
// parent's environment, the session itself in every other case. The hub
// serving a session's scratch depends on exactly this answer.
func TestSessionMeta_RestoredScratchDirSession(t *testing.T) {
	t.Parallel()
	const owner = "02wMz5Txv1C3Hut0M8GCeE"
	cases := []struct {
		name string
		meta SessionMeta
		want string
	}{
		{
			name: "a session that owns its scratch",
			meta: SessionMeta{ID: scratchRootID},
			want: scratchRootID,
		},
		{
			name: "a shared-environment delegate resolves through the recorded owner",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true, ScratchTreeRootID: scratchRootID, ScratchDirSessionID: owner},
			want: owner,
		},
		{
			name: "an unparsable owner id is ignored",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true, ScratchDirSessionID: "not a session id"},
			want: scratchDelegateID,
		},
		{
			name: "a blank owner on a delegate",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true},
			want: scratchDelegateID,
		},
	}
	for _, tc := range cases {
		if got := tc.meta.RestoredScratchDirSession(); got != tc.want {
			t.Errorf("%s: RestoredScratchDirSession() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// RestoredScratchTreeRoot names the tree a session's scratch lives in: the
// session itself for a root session, the recorded tree root for a delegate,
// and a delegate resumed on its own keeps the tree of the root that spawned
// it. Callers that reconstruct a scratch directory from meta depend on exactly
// this answer.
func TestSessionMeta_RestoredScratchTreeRoot(t *testing.T) {
	t.Parallel()
	const otherRoot = "02wMz5Txv1C3Hut0M8GCeF"
	cases := []struct {
		name string
		meta SessionMeta
		want string
	}{
		{
			name: "a root session owns its own tree",
			meta: SessionMeta{ID: scratchRootID, ScratchTreeRootID: otherRoot},
			want: scratchRootID,
		},
		{
			name: "a delegate keeps the recorded tree root",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true, ScratchTreeRootID: scratchRootID},
			want: scratchRootID,
		},
		{
			name: "a resumed delegate falls back to the job tree root",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true, JobTreeRootSessionID: scratchRootID},
			want: scratchRootID,
		},
		{
			name: "an unparsable tree root id is ignored",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true, ScratchTreeRootID: "not a session id"},
			want: scratchDelegateID,
		},
		{
			name: "a blank tree root on a delegate",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true},
			want: scratchDelegateID,
		},
	}
	for _, tc := range cases {
		if got := tc.meta.RestoredScratchTreeRoot(); got != tc.want {
			t.Errorf("%s: RestoredScratchTreeRoot() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSessionLayoutPaths(t *testing.T) {
	state := filepath.Join("state", "dir")
	sessions := filepath.Join(state, "sessions")
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"sessions dir", SessionsDir(state), sessions},
		{"transcript", SessionTranscriptPath(state, "sess_a"), filepath.Join(sessions, "sess_a.transcript.jsonl")},
		{"meta", SessionMetaPath(state, "sess_a"), filepath.Join(sessions, "sess_a.meta.json")},
		{"api log", SessionAPILogPath(state, "sess_a"), filepath.Join(sessions, "sess_a.api.jsonl")},
		{"event log", SessionLogPath(state, "sess_a"), filepath.Join(sessions, "sess_a.log.jsonl")},
		{
			"delegates journal",
			SessionDelegateJournalPath(state, "sess_a"),
			filepath.Join(sessions, "sess_a", "delegates.jsonl"),
		},
		{"session work dir", SessionWorkDir(state, "sess_a"), filepath.Join(sessions, "sess_a")},
	}
	for _, tc := range tests {
		if tc.got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

func TestSessionArtifactSuffixesCoverEveryFlatFile(t *testing.T) {
	have := map[string]bool{}
	for _, s := range SessionArtifactSuffixes {
		have[s] = true
	}
	for _, p := range []string{
		SessionTranscriptPath("s", "x"), SessionMetaPath("s", "x"),
		SessionAPILogPath("s", "x"), SessionLogPath("s", "x"),
		SessionMetaPath("s", "x") + ".lock",
	} {
		base := filepath.Base(p)
		found := false
		for suffix := range have {
			if len(base) > len(suffix) && base[len(base)-len(suffix):] == suffix {
				found = true
			}
		}
		if !found {
			t.Errorf("%s has no suffix in SessionArtifactSuffixes", base)
		}
	}
}

// A state directory reached through a symlink resolves to one physical
// artifacts root whichever spelling its caller holds, so the hub's advertised
// root and an agent's saved file links agree.
func TestSessionArtifactsDirResolvesStateDir(t *testing.T) {
	realState := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(realState); err == nil {
		realState = resolved
	}
	link := filepath.Join(t.TempDir(), "state-link")
	if err := os.Symlink(realState, link); err != nil {
		t.Skipf("symlink unsupported on this platform: %v", err)
	}
	want := filepath.Join(realState, "sessions", "034MXwo6BpPH0QQCgdICSf", "artifacts")
	for _, stateDir := range []string{realState, link} {
		got, err := SessionArtifactsDir(stateDir, "034MXwo6BpPH0QQCgdICSf")
		if err != nil {
			t.Fatalf("SessionArtifactsDir(%q): %v", stateDir, err)
		}
		if got != want {
			t.Fatalf("SessionArtifactsDir(%q) = %q, want %q", stateDir, got, want)
		}
	}
}

// A session without a durable state directory keeps its work dir under this
// process's private stand-in root: owner-only, unpredictable, and shared by
// every unpersisted session in the process.
func TestUnpersistedSessionWorkDirIsUnderPrivateProcessRoot(t *testing.T) {
	root, err := unpersistedStateRoot()
	if err != nil {
		t.Fatalf("unpersistedStateRoot: %v", err)
	}
	if got, want := SessionWorkDir("", "sess_a"), filepath.Join(root, SessionsSubdir, "sess_a"); got != want {
		t.Fatalf("SessionWorkDir(\"\") = %q, want %q", got, want)
	}
	if got, want := SessionWorkDir("  ", "sess_b"), filepath.Join(root, SessionsSubdir, "sess_b"); got != want {
		t.Fatalf("SessionWorkDir(blank) = %q, want %q", got, want)
	}
	if filepath.Dir(root) != filepath.Clean(os.TempDir()) || filepath.Base(root) == "evener-jobs" {
		t.Fatalf("unpersisted root %q is not a fresh directory in the temp dir", root)
	}
	info, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("unpersisted root mode = %#o, want 0700", got)
	}
}

// TestSessionMetaFieldsRoundTrip proves that each folded SessionMeta field
// round-trips through JSON and the session-meta file helpers under its
// persisted wire key and follows its zero-value omission contract.
func TestSessionMetaFieldsRoundTrip(t *testing.T) {
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	tests := []struct {
		name            string
		wireKey         string
		set             func(*SessionMeta)
		wantJSON        string
		omittedWhenZero bool
	}{
		// LastMessage persists as last_message and is absent until the session has
		// written an agent message, so an older meta and a silent session read the
		// same.
		{
			name:            "last_message round-trips and is omitted at zero",
			wireKey:         "last_message",
			set:             func(m *SessionMeta) { m.LastMessage = "Three layouts are ready for review." },
			wantJSON:        `"last_message":"Three layouts are ready for review."`,
			omittedWhenZero: true,
		},
		// LastTurnEndedAt persists as last_turn_ended_at and round-trips exactly, and
		// is absent until a turn has ended, so an older meta and a session that never
		// ran read the same.
		{
			name:            "last_turn_ended_at round-trips and is omitted at zero",
			wireKey:         "last_turn_ended_at",
			set:             func(m *SessionMeta) { m.LastTurnEndedAt = time.Date(2026, 9, 26, 12, 0, 0, 123_000_000, time.UTC) },
			wantJSON:        `"last_turn_ended_at":"2026-09-26T12:00:00.123Z"`,
			omittedWhenZero: true,
		},
		// TestSessionMetaRoundTripsMCPChildrenMarker pins that the nonsecret ACP MCP
		// children allowlist survives a load/save cycle. A meta.json carrying the
		// marker is loaded and re-saved; the persisted bytes must still carry it with
		// the same values, so a resume keeps the session's curated child surfaces.
		{
			name:            "mcp_children_enabled round-trips and is omitted at zero",
			wireKey:         "mcp_children_enabled",
			set:             func(m *SessionMeta) { m.MCPChildrenEnabled = []string{"opencode", "claude"} },
			wantJSON:        `"mcp_children_enabled":["opencode","claude"]`,
			omittedWhenZero: true,
		},
		// TestSessionMetaRoundTripsMCPToolsMarker pins that the nonsecret ACP
		// MCP-tools opt-in marker survives a load/save cycle. A meta.json carrying the
		// marker is loaded and re-saved; the persisted bytes must still carry it.
		{
			name:            "mcp_tools_enabled round-trips and is omitted at zero",
			wireKey:         "mcp_tools_enabled",
			set:             func(m *SessionMeta) { m.MCPToolsEnabled = true },
			wantJSON:        `"mcp_tools_enabled":true`,
			omittedWhenZero: true,
		},
		{
			name:            "human_note round-trips and is omitted at zero",
			wireKey:         "human_note",
			set:             func(m *SessionMeta) { m.HumanNote = "human hello" },
			wantJSON:        `"human_note":"human hello"`,
			omittedWhenZero: true,
		},
		{
			name:            "agent_note round-trips and is omitted at zero",
			wireKey:         "agent_note",
			set:             func(m *SessionMeta) { m.AgentNote = "agent hello" },
			wantJSON:        `"agent_note":"agent hello"`,
			omittedWhenZero: true,
		},
		{
			name:    "session_urls round-trips and is omitted at zero",
			wireKey: "session_urls",
			set: func(m *SessionMeta) {
				m.SessionURLs = []SessionURL{{ID: "u1", URL: "https://x.test/y", Label: "x", AddedBy: "agent"}}
			},
			wantJSON:        `"session_urls":[{"id":"u1","url":"https://x.test/y","label":"x","added_by":"agent"}]`,
			omittedWhenZero: true,
		},
		// TestSessionMeta_CumulativeUsageOmitzero proves CumulativeUsage and WorkMillis
		// marshal onto SessionMeta when set, and are both omitted (via omitzero) on a
		// zero-valued legacy SessionMeta, so old metas without these fields round-trip
		// unchanged (WS2 working-state-metrics).
		{
			name:    "cumulative_usage round-trips and is omitted at zero",
			wireKey: "cumulative_usage",
			set: func(m *SessionMeta) {
				m.CumulativeUsage = CumulativeUsage{
					InputTokens:     100,
					OutputTokens:    200,
					CacheReadTokens: 50,
					TotalTokens:     300,
				}
			},
			wantJSON:        `"cumulative_usage":{"input_tokens":100,"output_tokens":200,"cache_read_tokens":50,"total_tokens":300}`,
			omittedWhenZero: true,
		},
		{
			name:            "work_millis round-trips and is omitted at zero",
			wireKey:         "work_millis",
			set:             func(m *SessionMeta) { m.WorkMillis = 45000 },
			wantJSON:        `"work_millis":45000`,
			omittedWhenZero: true,
		},
		// TestSessionMeta_WorktreeFieldsJSONRoundTrip covers the native worktree tools
		// spec §7 "Persistence and resume" persisted fields: WorktreePath,
		// WorktreeManaged, and WorktreeRestoreRoot must survive a JSON marshal/unmarshal
		// round-trip byte-identically, since RestoreSessionFromMeta reads them straight
		// off the decoded struct.
		// TestSessionMeta_WorktreeFieldsFileRoundTrip covers the same fields through
		// the actual SaveSessionMeta/LoadSessionMeta disk path (afero-backed).
		// The non-managed / not-in-a-worktree zero value must omit all three
		// fields from the wire form (omitempty) — a resumed session with no
		// worktree history should not grow persisted cruft.
		{
			name:            "worktree_path round-trips and is omitted at zero",
			wireKey:         "worktree_path",
			set:             func(m *SessionMeta) { m.WorktreePath = "/repo/.worktrees/proj/lane-a" },
			wantJSON:        `"worktree_path":"/repo/.worktrees/proj/lane-a"`,
			omittedWhenZero: true,
		},
		{
			name:            "worktree_managed round-trips and is omitted at zero",
			wireKey:         "worktree_managed",
			set:             func(m *SessionMeta) { m.WorktreeManaged = true },
			wantJSON:        `"worktree_managed":true`,
			omittedWhenZero: true,
		},
		{
			name:            "worktree_restore_root round-trips and is omitted at zero",
			wireKey:         "worktree_restore_root",
			set:             func(m *SessionMeta) { m.WorktreeRestoreRoot = "/repo" },
			wantJSON:        `"worktree_restore_root":"/repo"`,
			omittedWhenZero: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			meta := SessionMeta{ID: id}
			tc.set(&meta)

			data, err := json.Marshal(meta)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if !strings.Contains(string(data), tc.wantJSON) {
				t.Fatalf("marshal = %s, want %s", data, tc.wantJSON)
			}

			var back SessionMeta
			if err := json.Unmarshal(data, &back); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !reflect.DeepEqual(back, meta) {
				t.Fatalf("round trip = %+v, want %+v", back, meta)
			}

			zeroData, err := json.Marshal(SessionMeta{ID: id})
			if err != nil {
				t.Fatalf("marshal zero: %v", err)
			}
			var zeroKeys map[string]json.RawMessage
			if err := json.Unmarshal(zeroData, &zeroKeys); err != nil {
				t.Fatalf("unmarshal zero: %v", err)
			}
			_, present := zeroKeys[tc.wireKey]
			if present == tc.omittedWhenZero {
				t.Fatalf("zero meta key %q present = %v (%s), want omitted = %v", tc.wireKey, present, zeroData, tc.omittedWhenZero)
			}

			mem := afero.NewMemMapFs()
			first := meta
			first.Revision = 1
			if err := SaveSessionMetaWithFS(mem, "/state", first); err != nil {
				t.Fatalf("save: %v", err)
			}
			loaded, err := loadSessionMetaFS(mem, "/state", first.ID)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if !reflect.DeepEqual(loaded, first) {
				t.Fatalf("file round trip = %+v, want %+v", loaded, first)
			}
			if err := SaveSessionMetaWithFS(mem, "/state", loaded); err != nil {
				t.Fatalf("rewrite save: %v", err)
			}
			got, err := loadSessionMetaFS(mem, "/state", loaded.ID)
			if err != nil {
				t.Fatalf("rewrite load: %v", err)
			}
			wantRewritten := meta
			wantRewritten.Revision = 2
			if !reflect.DeepEqual(got, wantRewritten) {
				t.Fatalf("rewritten file round trip = %+v, want %+v", got, wantRewritten)
			}
			persisted, err := afero.ReadFile(mem, SessionMetaPath("/state", loaded.ID))
			if err != nil {
				t.Fatalf("read rewritten meta: %v", err)
			}
			if !strings.Contains(string(persisted), tc.wireKey) || !strings.Contains(string(persisted), tc.wantJSON) {
				t.Fatalf("rewritten meta = %s, want key %q and %s", persisted, tc.wireKey, tc.wantJSON)
			}
		})
	}
}

func TestSessionMetaSharedNotesDefaultsEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := SaveSessionMeta(dir, SessionMeta{ID: "notesempty1"}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	got, err := LoadSessionMeta(dir, "notesempty1")
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if got.HumanNote != "" || got.AgentNote != "" || len(got.SessionURLs) != 0 {
		t.Fatalf("defaults = %+v", got)
	}
}

// TestLoadSessionMetaIgnoresTheRetiredNoProjectPromptsKey pins that a meta
// written by a build that still had the no_project_prompts setting keeps
// loading after the setting's removal.
func TestLoadSessionMetaIgnoresTheRetiredNoProjectPromptsKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	id := "retiredkey1"
	if err := SaveSessionMeta(dir, SessionMeta{ID: id, Config: ConfigSnapshot{NonInteractive: true}}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	path := SessionMetaPath(dir, id)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	config, ok := doc["config"].(map[string]any)
	if !ok {
		t.Fatalf("meta has no config object: %s", raw)
	}
	config["no_project_prompts"] = true
	edited, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if !got.Config.NonInteractive {
		t.Fatalf("config = %+v, want the rest of the meta intact", got.Config)
	}
}

// TestUntombstoneSessionMetaRestoresWritability pins the deletion protocol and
// its failed-deletion rollback: after TombstoneSessionMeta, a writer (including
// an out-of-process autosave) must refuse to recreate the meta, so a deletion
// cannot be undone by an in-flight save. Once the tombstone has been rolled
// back because a deletion failed while the meta survived, a writer must be able
// to save again. Leaving the marker would fence every later save for a session
// that still exists.
func TestUntombstoneSessionMetaRestoresWritability(t *testing.T) {
	dir := t.TempDir()
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	if err := SaveSessionMeta(dir, SessionMeta{ID: id, Name: "before"}); err != nil {
		t.Fatal(err)
	}
	if err := TombstoneSessionMeta(dir, id, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sessions", id+SessionMetaTombstoneSuffix)); err != nil {
		t.Fatalf("tombstone not written: %v", err)
	}
	if err := SaveSessionMeta(dir, SessionMeta{ID: id, Name: "blocked"}); !errors.Is(err, ErrSessionDeleted) {
		t.Fatalf("save over a tombstone = %v, want ErrSessionDeleted", err)
	}
	if err := UntombstoneSessionMeta(dir, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sessions", id+SessionMetaTombstoneSuffix)); !os.IsNotExist(err) {
		t.Fatalf("tombstone not removed: %v", err)
	}
	if err := SaveSessionMeta(dir, SessionMeta{ID: id, Name: "resumed"}); err != nil {
		t.Fatalf("save after rollback = %v, want nil", err)
	}
	// Removing an absent marker is a no-op.
	if err := UntombstoneSessionMeta(dir, id); err != nil {
		t.Fatalf("second untombstone = %v, want nil", err)
	}
}

// TestTombstoneSessionMetaDoesNotCreateMissingSessionsDir pins the medium: a
// deletion of a session whose state dir is already gone must be a no-op, not
// recreate the deleted project's state directory — which the PastIndex
// projects/* glob would then surface as a live project.
func TestTombstoneSessionMetaDoesNotCreateMissingSessionsDir(t *testing.T) {
	base := t.TempDir()
	stateDir := filepath.Join(base, "projects", "project-x-0123456789")
	const id = "02wMz5Txv1C3Hut0M8GCeB"

	if err := TombstoneSessionMeta(stateDir, id, nil); err != nil {
		t.Fatalf("tombstoning an already-removed session = %v, want nil", err)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("tombstone recreated the deleted state dir: %v", err)
	}
	if err := UntombstoneSessionMeta(stateDir, id); err != nil {
		t.Fatalf("untombstoning an absent state dir = %v, want nil", err)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("untombstone recreated the deleted state dir: %v", err)
	}
}

// TestSessionMetaTombstonedReportsDeletionMarker pins the read side of the
// deletion protocol: a caller that would recreate a session's archive can tell
// a deleted session from a live one, and never asks about an unsafe id.
func TestSessionMetaTombstonedReportsDeletionMarker(t *testing.T) {
	dir := t.TempDir()
	const id = "02wMz5Txv1C3Hut0M8GCeB"

	if tombstoned, err := SessionMetaTombstoned(dir, id); err != nil || tombstoned {
		t.Fatalf("a live session reported tombstoned=%v err=%v", tombstoned, err)
	}
	if err := SaveSessionMeta(dir, SessionMeta{ID: id}); err != nil {
		t.Fatal(err)
	}
	if tombstoned, err := SessionMetaTombstoned(dir, id); err != nil || tombstoned {
		t.Fatalf("a saved session reported tombstoned=%v err=%v", tombstoned, err)
	}
	if err := TombstoneSessionMeta(dir, id, nil); err != nil {
		t.Fatal(err)
	}
	if tombstoned, err := SessionMetaTombstoned(dir, id); err != nil || !tombstoned {
		t.Fatalf("a tombstoned session reported tombstoned=%v err=%v", tombstoned, err)
	}
	if _, err := SessionMetaTombstoned(dir, "../escape"); !errors.Is(err, ErrInvalidSessionID) {
		t.Fatalf("an unsafe id = %v, want ErrInvalidSessionID", err)
	}
}

// TestSessionMetaRevisionInitializesAndIncrements pins the invariant hubcore's
// metaNewer depends on: the first save of a session sets Revision to 1, and every
// subsequent save (including an observer append) increments it by exactly one.
func TestSessionMetaRevisionInitializesAndIncrements(t *testing.T) {
	dir := t.TempDir()
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	if err := SaveSessionMeta(dir, SessionMeta{ID: id, UpdatedAt: time.Unix(1_700_000_000, 0)}); err != nil {
		t.Fatalf("first save: %v", err)
	}
	got, err := LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 1 {
		t.Fatalf("first save Revision = %d, want 1", got.Revision)
	}

	if err := SaveSessionMeta(dir, got); err != nil {
		t.Fatalf("second save: %v", err)
	}
	if got, err = LoadSessionMeta(dir, id); err != nil {
		t.Fatal(err)
	}
	if got.Revision != 2 {
		t.Fatalf("second save Revision = %d, want 2", got.Revision)
	}

	if err := AppendSessionObservedBy(dir, id, "02wMz5Txv8Vo4rqb3QYZuV"); err != nil {
		t.Fatalf("observer append: %v", err)
	}
	if got, err = LoadSessionMeta(dir, id); err != nil {
		t.Fatal(err)
	}
	if got.Revision != 3 {
		t.Fatalf("observer append Revision = %d, want 3", got.Revision)
	}
}

// TestSessionMetaRevisionOverflowErrors pins that a save over a max-revision
// meta is refused rather than wrapping Revision to zero (which would make the
// next write look like legacy metadata to metaNewer).
func TestSessionMetaRevisionOverflowErrors(t *testing.T) {
	dir := t.TempDir()
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	sessDir := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(SessionMeta{ID: id, Revision: math.MaxUint64, UpdatedAt: time.Unix(1_700_000_000, 0)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, id+".meta.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := SaveSessionMeta(dir, SessionMeta{ID: id, UpdatedAt: time.Unix(1_700_000_001, 0)}); err == nil {
		t.Fatal("expected an error saving over a max-revision meta, got nil")
	}
}

// Removing lifecycle metadata from the real persistence boundary loses this
// independent wire fixture, including explicit false controls and obligations.
func TestSkillLifecycleSnapshot_MetaRoundTrip(t *testing.T) {
	const lifecycle = `{"revision":7,"inventory":{"scope:alpha":{"ordinary":{"identity":{"name":"scope:alpha","declared_name":"alpha","source":"/fixture/alpha/SKILL.md","file_digest":"file-1","rendered_digest":"render-1"},"description":"fixture-description","controls":{"disable_model_invocation":false,"user_invocable":false},"route":"user_slash","invocation_id":"inv-1","user_authorized":true},"preload":{"name":"scope:alpha","description":"frozen-description","source":"/fixture/frozen/SKILL.md","file_digest":"frozen-file","rendered_digest":"frozen-render"}}},"obligations":[{"invocation_id":"inv-1","tool_call_id":"tool-1","client_mutation_id":"mutation-1","atomic_group_id":"group-1","identity":{"name":"scope:alpha","declared_name":"alpha","source":"/fixture/alpha/SKILL.md","file_digest":"file-1","rendered_digest":"render-1"},"route":"user_slash"}],"pinned_note_gen":19,"next_operation_gen":24,"pending_compaction":{"generation":24,"origin":"forced","instructions":"opaque-instructions","note_generation":20,"selection":{"state":"valid","names":["scope:alpha"]},"phase":"pending"}}`
	var meta SessionMeta
	if err := json.Unmarshal([]byte(`{"id":"lifecycle-fixture","pinned_note":"opaque-note","skills":`+lifecycle+`}`), &meta); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := SaveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSessionMeta(dir, meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	var wantSkills, gotSkills any
	if err := json.Unmarshal([]byte(lifecycle), &wantSkills); err != nil {
		t.Fatal(err)
	}
	if raw, ok := wire["skills"]; ok {
		if err := json.Unmarshal(raw, &gotSkills); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(gotSkills, wantSkills) {
		t.Fatalf("lifecycle metadata lost or changed by SaveSessionMeta/LoadSessionMeta: got=%s want=%s", wire["skills"], lifecycle)
	}
	if got.PinnedNote != "opaque-note" {
		t.Fatalf("pinned note=%q", got.PinnedNote)
	}
}

// TestSkillLifecycleSnapshot_PendingCompactionCloneDetached pins that Clone
// deep-copies the pending compaction operation, selection names included, so a
// snapshot (Meta()) can never alias the runtime operation.
func TestSkillLifecycleSnapshot_PendingCompactionCloneDetached(t *testing.T) {
	snap := SkillLifecycleSnapshot{
		Inventory: map[string]SkillInventoryEntry{},
		PendingCompaction: &SkillCompactionOperation{
			Generation:     9,
			Origin:         "automatic",
			NoteGeneration: 4,
			Selection:      SkillReloadSelection{State: "valid", Names: []string{"scope:alpha"}},
			Phase:          "pending",
		},
	}
	clone := snap.Clone()
	if clone.PendingCompaction == snap.PendingCompaction {
		t.Fatal("Clone aliased the pending compaction operation pointer")
	}
	clone.PendingCompaction.Phase = "published"
	clone.PendingCompaction.Selection.Names[0] = "mutated"
	if snap.PendingCompaction.Phase != "pending" {
		t.Fatal("Clone did not detach the operation phase")
	}
	if snap.PendingCompaction.Selection.Names[0] != "scope:alpha" {
		t.Fatal("Clone did not detach the operation selection names")
	}
}

// A missing or incorrectly tagged Turn.SkillState field must not silently drop
// input, provisional outcomes or their still-outstanding obligations.
func TestSkillLifecycleSnapshot_TurnRecordsRoundTrip(t *testing.T) {
	const fixture = `{"input":{"original_text":"opaque-original","arguments":"opaque-arguments","names":["scope:alpha"],"atomic_group_id":"group-1"},"outcomes":[{"revision":7,"session_id":"session-1","invocation_id":"inv-1","tool_call_id":"tool-1","client_mutation_id":"mutation-1","identity":{"name":"scope:alpha","declared_name":"alpha","source":"/fixture/alpha/SKILL.md","file_digest":"file-1","rendered_digest":"render-1"},"activation":{"identity":{"name":"scope:alpha","declared_name":"alpha","source":"/fixture/alpha/SKILL.md","file_digest":"file-1","rendered_digest":"render-1"},"description":"fixture-description","controls":{"disable_model_invocation":false,"user_invocable":false},"route":"user_slash","invocation_id":"inv-1","user_authorized":true},"status":"already_present","error_code":"","previous_identity":{"name":"scope:alpha","declared_name":"alpha","source":"/fixture/alpha/SKILL.md","file_digest":"old-file","rendered_digest":"old-render"},"previous_controls":{"disable_model_invocation":false,"user_invocable":false}}],"obligations":[{"invocation_id":"inv-1","tool_call_id":"tool-1","client_mutation_id":"mutation-1","atomic_group_id":"group-1","identity":{"name":"scope:alpha","declared_name":"alpha","source":"/fixture/alpha/SKILL.md","file_digest":"file-1","rendered_digest":"render-1"},"route":"user_slash"}]}`
	var turn Turn
	if err := json.Unmarshal([]byte(`{"kind":"USER_INPUT","skill_state":`+fixture+`}`), &turn); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(turn)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal([]byte(fixture), &want); err != nil {
		t.Fatal(err)
	}
	if raw, ok := wire["skill_state"]; ok {
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("typed turn state lost or changed: got=%s want=%s", wire["skill_state"], fixture)
	}
}
