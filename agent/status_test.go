package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// mustSessionMetaForTest loads a session's stored metadata for a call to
// LoadSessionDelegateStatus, which never reads meta.json itself.
func mustSessionMetaForTest(t *testing.T, stateDir, sessionID string) schema.SessionMeta {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("load meta for %s: %v", sessionID, err)
	}
	return meta
}

func TestDetailedStatusUsesNamespacedSkillCatalogKey(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.skills = skill.Catalog{Entries: map[string]skill.Descriptor{
		"plugin:simplify": {CatalogName: "plugin:simplify", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{Name: "simplify", Description: "rewrite", SkillFile: writeSkillBodyFile(t, "body")}},
	}}
	got := s.DetailedStatus()
	if len(got.Skills) != 1 || got.Skills[0].Name != "plugin:simplify" {
		t.Fatalf("skills = %+v", got.Skills)
	}
	if got.Skills[0].Dir != "" || got.Skills[0].SkillFile != "" {
		t.Fatalf("skills exposed filesystem metadata: %+v", got.Skills[0])
	}
}

func TestSession_DetailedStatus_DelegatesMatchControllerFoldAfterReopen(t *testing.T) {
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Description = "stable status description"
		descriptor.ParentWatchGranted = true
		descriptor.DelegationAllowance = 2
	})
	want, _, err := LoadSessionDelegateStatus(context.Background(), fixture.stateDir, fixture.meta.ID, fixture.meta)
	if err != nil {
		t.Fatalf("cold stable status: %v", err)
	}
	reopened, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	defer reopened.Close()
	gotStatus := reopened.DetailedStatus()
	if len(want) != 1 || len(gotStatus.Delegates) != 1 {
		t.Fatalf("cold/reopened stable delegates = %d/%d, want 1/1", len(want), len(gotStatus.Delegates))
	}
	if !reflect.DeepEqual(want, gotStatus.Delegates) {
		t.Fatalf("stable status differs from reopened fold:\ncold=%+v\nreopened=%+v", want, gotStatus.Delegates)
	}
	got := gotStatus.Delegates[0]
	if got.DelegateID != fixture.delegateID || got.ChildSessionID != fixture.childID || got.OwnerSessionID != fixture.meta.ID || got.Type != "delegate" || got.Phase != "idle" || got.ProjectionRevision == 0 {
		t.Fatalf("stable delegate status = %+v", got)
	}
	if got.Description != "stable status description" || !got.ParentWatchGranted || got.DelegationAllowance != 2 {
		t.Fatalf("descriptor fidelity = %+v", got)
	}
}

func TestDelegateAttention_RestoreAndColdRead(t *testing.T) {
	tests := []struct {
		name              string
		pending           bool
		owed              bool
		journalAttention  bool
		lifecycle         string
		transcriptFailure string
		wantAttention     bool
		wantColdError     bool
		// wantLost says that the read reports the lost transcript of this
		// delegate, and that the restore closes the delegate.
		wantLost bool
	}{
		{name: "stale false with pending attention", pending: true, wantAttention: true},
		{name: "stale true without pending attention", journalAttention: true},
		{name: "closed delegate is ineligible", journalAttention: true, lifecycle: "closed", transcriptFailure: "missing"},
		{name: "stopping delegate is ineligible", journalAttention: true, lifecycle: "stopping", transcriptFailure: "missing"},
		{name: "permanently fenced delegate is ineligible", journalAttention: true, lifecycle: "fenced", transcriptFailure: "missing"},
		{name: "eligible missing transcript costs its delegate alone", journalAttention: true, transcriptFailure: "missing", wantLost: true},
		{name: "eligible unreadable transcript is an error", transcriptFailure: "unreadable", wantColdError: true},
		{name: "owed generation is admitted before boolean repair", owed: true, journalAttention: true},
	}
	const siblingDelegateID, siblingChildID = "dlg_readable_sibling", "readablesibling"

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newColdDelegateFixture(t, "")
			targetDelegateID := fixture.delegateID
			targetChildID := fixture.childID
			if tt.lifecycle == "fenced" {
				targetDelegateID = "dlg_permanently_fenced"
				targetChildID = "permanentlyfenced"
			}
			childPath := transcriptPath(fixture.stateDir, targetChildID)
			attentionID := fmt.Sprintf("watch:restore-cold-read:%02d", i)

			if tt.pending || tt.owed {
				if appended, err := appendColdDelegateNotificationDurablyWithOpen(
					childPath, targetChildID, attentionID, "restore and cold-read attention",
					time.Unix(1_700_000_500, 0).UTC(), transcript.OpenWriterForSession,
				); err != nil || !appended {
					t.Fatalf("append attention = appended:%t err:%v", appended, err)
				}
			}
			if tt.owed {
				writer, _, err := transcript.OpenWriterForSession(childPath, targetChildID)
				if err != nil {
					t.Fatalf("open owed attention transcript: %v", err)
				}
				if _, err := writer.Record(delegateAttentionResolutionTurnForGeneration(attentionID, delegateAttentionConsumed, 1), transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
					_ = writer.Close()
					t.Fatalf("append owed resolution: %v", err)
				}
				if err := writer.Close(); err != nil {
					t.Fatalf("close owed attention transcript: %v", err)
				}
			}

			if tt.journalAttention || tt.lifecycle != "" {
				store, err := delegatestore.Open(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
				if err != nil {
					t.Fatalf("open delegate store: %v", err)
				}
				events, err := store.Load()
				if err != nil {
					_ = store.Close()
					t.Fatalf("load delegate store: %v", err)
				}
				state, err := delegatestore.Fold(events)
				if err != nil {
					_ = store.Close()
					t.Fatalf("fold delegate store: %v", err)
				}
				appendEvents := make([]delegatestore.Event, 0, 3)
				if tt.lifecycle == "fenced" {
					descriptor := state[fixture.delegateID].Descriptor
					descriptor.ChildSessionID = targetChildID
					descriptor.TranscriptRef = encodeRef("", targetChildID)
					descriptor.ParentDelegateID = fixture.delegateID
					appendEvents = append(appendEvents, delegatestore.Event{
						Kind:       delegatestore.EventDelegateCreated,
						DelegateID: targetDelegateID,
						Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
					})
				}
				if tt.wantLost {
					descriptor := state[fixture.delegateID].Descriptor
					descriptor.ChildSessionID = siblingChildID
					descriptor.TranscriptRef = encodeRef("", siblingChildID)
					siblingMeta := mustSessionMetaForTest(t, fixture.stateDir, fixture.childID)
					siblingMeta.ID = siblingChildID
					if err := schema.SaveSessionMeta(fixture.stateDir, siblingMeta); err != nil {
						t.Fatalf("save sibling meta: %v", err)
					}
					writer, err := transcript.NewWriter(transcriptPath(fixture.stateDir, siblingChildID), transcript.Header{
						SessionID:       siblingChildID,
						ParentSessionID: fixture.meta.ID,
						Task:            descriptor.Task,
						ProfileID:       descriptor.ResolvedProfileID,
						Model:           descriptor.ResolvedModel,
						WorkingDir:      fixture.workspace,
						Depth:           1,
					})
					if err != nil {
						t.Fatalf("create sibling transcript: %v", err)
					}
					if err := writer.Close(); err != nil {
						t.Fatalf("close sibling transcript: %v", err)
					}
					appendEvents = append(appendEvents, delegatestore.Event{
						Kind:       delegatestore.EventDelegateCreated,
						DelegateID: siblingDelegateID,
						Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
					})
				}
				if tt.journalAttention {
					appendEvents = append(appendEvents, delegatestore.Event{
						Kind:       delegatestore.EventDelegateAttentionChanged,
						DelegateID: targetDelegateID,
						AttentionChanged: &delegatestore.DelegateAttentionChanged{
							NeedsAttention: true,
						},
					})
				}
				switch tt.lifecycle {
				case "closed":
					appendEvents = append(appendEvents, delegatestore.Event{
						Kind:               delegatestore.EventDelegateResumabilityClosed,
						DelegateID:         fixture.delegateID,
						ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test closed"},
					})
				case "stopping":
					appendEvents = append(appendEvents, delegatestore.Event{
						Kind:                 delegatestore.EventDelegateSubtreeStopRequested,
						DelegateID:           fixture.delegateID,
						SubtreeStopRequested: &delegatestore.SubtreeStopRequested{TargetDelegateID: fixture.delegateID},
					})
				case "fenced":
					appendEvents = append(appendEvents, delegatestore.Event{
						Kind:               delegatestore.EventDelegateResumabilityClosed,
						DelegateID:         fixture.delegateID,
						ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test permanent fence"},
					})
				}
				if _, _, err := store.AppendBatch(state, appendEvents); err != nil {
					_ = store.Close()
					t.Fatalf("append delegate setup: %v", err)
				}
				if err := store.Close(); err != nil {
					t.Fatalf("close delegate store: %v", err)
				}
			}

			switch tt.transcriptFailure {
			case "missing":
				if err := os.Remove(childPath); err != nil && !os.IsNotExist(err) {
					t.Fatalf("remove child transcript: %v", err)
				}
			case "unreadable":
				if err := os.WriteFile(childPath, []byte("not a transcript\n"), 0o644); err != nil {
					t.Fatalf("corrupt child transcript: %v", err)
				}
			}

			journalPath := delegateResourceStorePath(fixture.stateDir, fixture.meta.ID)
			journalBefore, err := os.ReadFile(journalPath)
			if err != nil {
				t.Fatalf("read journal before cold status: %v", err)
			}
			cold, _, coldErr := LoadSessionDelegateStatus(context.Background(), fixture.stateDir, fixture.meta.ID, fixture.meta)
			if tt.wantColdError {
				if coldErr == nil {
					t.Fatal("cold delegate status accepted an eligible unreadable transcript")
				}
				return
			}
			if coldErr != nil {
				t.Fatalf("cold delegate status: %v", coldErr)
			}
			coldIndex := slices.IndexFunc(cold, func(row DelegateStatusInfo) bool { return row.DelegateID == targetDelegateID })
			if coldIndex < 0 || cold[coldIndex].NeedsAttention != tt.wantAttention {
				t.Fatalf("cold delegate status = %+v, want needs_attention=%t", cold, tt.wantAttention)
			}
			if tt.wantLost && !slices.ContainsFunc(cold, func(row DelegateStatusInfo) bool { return row.DelegateID == siblingDelegateID }) {
				t.Fatalf("cold delegate status = %+v, want the readable sibling listed", cold)
			}
			for _, row := range cold {
				if lost := tt.wantLost && row.DelegateID == targetDelegateID; lost != (len(row.Diagnostics) > 0) {
					t.Fatalf("diagnostics of %s = %q, want some for the lost transcript alone", row.DelegateID, row.Diagnostics)
				}
			}
			if journalAfter, err := os.ReadFile(journalPath); err != nil || !bytes.Equal(journalAfter, journalBefore) {
				t.Fatalf("cold status changed the delegate journal (err=%v)", err)
			}
			journalEvents, err := delegatestore.ReadEvents(journalPath)
			if err != nil {
				t.Fatalf("read journal after cold status: %v", err)
			}
			journalState, err := delegatestore.Fold(journalEvents)
			if err != nil {
				t.Fatalf("fold journal after cold status: %v", err)
			}
			wantJournalAttention := tt.journalAttention && tt.lifecycle == ""
			if got := journalState[targetDelegateID].NeedsAttention; got != wantJournalAttention {
				t.Fatalf("cold status wrote journal needs_attention=%t, want unchanged %t", got, wantJournalAttention)
			}

			var release chan struct{}
			var launchObserved chan error
			if tt.owed {
				release = make(chan struct{})
				launchObserved = make(chan error, 1)
				fixture.adapter.setSteps([]func(llm.Request) llm.Response{func(llm.Request) llm.Response {
					events, err := delegatestore.ReadEvents(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
					if err == nil {
						runIndex := -1
						for i, event := range events {
							if event.Kind == delegatestore.EventDelegateRunStarted && event.RunStarted != nil && event.RunStarted.Generation == 1 {
								runIndex = i
							}
						}
						if runIndex < 0 {
							err = errors.New("owed launch journal holds no generation 1 start")
						} else if atLaunch, foldErr := delegatestore.Fold(events[:runIndex+1]); foldErr != nil {
							err = fmt.Errorf("fold the journal at the owed launch: %w", foldErr)
						} else if aggregate := atLaunch[targetDelegateID]; aggregate == nil || aggregate.NeedsAttention || len(aggregate.PendingAttention) != 0 {
							err = fmt.Errorf("owed launch observed before attention repair: projection at the generation 1 start = %+v", aggregate)
						}
					}
					launchObserved <- err
					<-release
					return agenttest.CommunicateResponse(true, "owed attention restored")
				}})
			}
			restored, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
			if err != nil {
				if release != nil {
					close(release)
				}
				t.Fatalf("restore delegate status: %v", err)
			}
			defer func() {
				if release != nil {
					close(release)
				}
				restored.Close()
			}()
			if tt.owed {
				if err := <-launchObserved; err != nil {
					t.Fatalf("owed launch observed before attention repair: %v", err)
				}
			}

			restored.delegateController.mu.Lock()
			aggregate := restored.delegateController.durable[targetDelegateID]
			sibling := restored.delegateController.durable[siblingDelegateID]
			wakeIDs := attentionWakeIDsOf(restored.delegateController, targetDelegateID)
			_, wakePublished := wakeIDs[attentionID]
			wakeCount := len(wakeIDs)
			restored.delegateController.mu.Unlock()
			// A recovered owed generation keeps its queued trigger unheld until
			// the run presents it, so the restored journal still owes attention.
			wantRestoredAttention := tt.wantAttention || tt.owed
			if aggregate == nil || aggregate.NeedsAttention != wantRestoredAttention {
				t.Fatalf("restored aggregate = %+v, want needs_attention=%t", aggregate, wantRestoredAttention)
			}
			if tt.wantLost && (aggregate.Resumable || aggregate.Phase != delegatestore.PhaseClosed || sibling == nil || !sibling.Resumable) {
				t.Fatalf("restored delegates = lost:%+v sibling:%+v, want only the one with the lost transcript closed", aggregate, sibling)
			}
			wantWake := wantRestoredAttention
			wantWakeCount := 0
			if wantWake {
				wantWakeCount = 1
			}
			if wakePublished != wantWake || wakeCount != wantWakeCount {
				t.Fatalf("restored unresolved attention = %#v, want attention=%t count=%d", wakeIDs, wantWake, wantWakeCount)
			}
			if tt.owed && aggregate.Generation != 1 {
				t.Fatalf("owed generation = %d, want 1", aggregate.Generation)
			}
		})
	}
}

func TestSession_DetailedStatus_CoreTools(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ds := sess.DetailedStatus()

	// Should have core tools.
	if len(ds.Tools) == 0 {
		t.Fatal("expected at least one tool")
	}

	// Every registered tool from a vanilla session is "core"; provider-native
	// web search is an extra capability carried by the provider.
	for _, tool := range ds.Tools {
		if tool.Name == "web_search" && tool.Source == "provider" {
			continue
		}
		if tool.Source != "core" {
			t.Errorf("tool %q has source %q, want core", tool.Name, tool.Source)
		}
	}

	// Verify some known core tools are present.
	toolNames := map[string]bool{}
	for _, tool := range ds.Tools {
		toolNames[tool.Name] = true
	}
	for _, name := range []string{"shell", "read_file", "write_file"} {
		if !toolNames[name] {
			t.Errorf("missing core tool %q", name)
		}
	}
	if !toolNames["apply_patch"] && !toolNames["edit_file"] {
		t.Error("missing core file editor tool")
	}
}

func TestSession_DetailedStatus_CustomTool(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	// Register a custom tool after session init.
	sess.registerTool("my_custom_tool", "A custom tool", map[string]any{
		"type": "object", "properties": map[string]any{},
	}, func(ctx context.Context, args any) (any, error) {
		return "ok", nil
	})

	ds := sess.DetailedStatus()

	found := false
	for _, tool := range ds.Tools {
		if tool.Name == "my_custom_tool" {
			if tool.Source != "custom" {
				t.Errorf("custom tool source = %q, want custom", tool.Source)
			}
			found = true
		}
	}
	if !found {
		t.Error("custom tool not found in DetailedStatus")
	}
}

func TestSession_DetailedStatus_Skills(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Create a skill directory.
	skillDir := filepath.Join(dir, "skills", "my-skill")
	os.MkdirAll(skillDir, 0o755)
	os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(`---
name: my-skill
description: A test skill
---
# My Skill
`), 0o644)

	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ds := sess.DetailedStatus()

	found := false
	for _, skill := range ds.Skills {
		if skill.Name == "my-skill" {
			found = true
			if skill.Description != "A test skill" {
				t.Errorf("skill description = %q, want %q", skill.Description, "A test skill")
			}
		}
	}
	if !found {
		t.Error("skill my-skill not found in DetailedStatus")
	}
}

// The user-advertised completion view (DetailedStatus.Skills) is what a live
// session offers to select. It must not offer the bundled gardening-memory
// skill to a session that cannot save memory, while inspection still retains
// every winner in SkillCatalog.
func TestSession_DetailedStatus_CompletionOmitsUnfollowableSkill(t *testing.T) {
	t.Parallel()
	hasDescriptor := func(list []skill.Descriptor) bool {
		for _, descriptor := range list {
			if descriptor.CatalogName == gardeningMemorySkillName {
				return true
			}
		}
		return false
	}
	hasMeta := func(list []skill.SkillMeta) bool {
		for _, meta := range list {
			if meta.Name == gardeningMemorySkillName {
				return true
			}
		}
		return false
	}
	for _, tc := range []struct {
		name    string
		cfg     SessionConfig
		revoke  string
		offered bool
	}{
		{"enabled", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}, "", true},
		{"write-revoked", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}, "memory_write", false},
		{"memory-disabled", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project", DisableMemory: true}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, withConfig(tc.cfg))
			if tc.revoke != "" {
				s.reg.Remove(tc.revoke)
			}
			ds := s.DetailedStatus()
			if !hasDescriptor(ds.SkillCatalog) {
				t.Fatalf("inspection dropped %s: %+v", gardeningMemorySkillName, ds.SkillCatalog)
			}
			if got := hasMeta(ds.Skills); got != tc.offered {
				t.Errorf("completion offers %s = %t, want %t: %+v", gardeningMemorySkillName, got, tc.offered, ds.Skills)
			}
		})
	}
}

func TestSession_DetailedStatus_EmptySections(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ds := sess.DetailedStatus()

	// No MCP servers in vanilla session.
	if len(ds.MCP) != 0 {
		t.Errorf("expected no MCP servers, got %d", len(ds.MCP))
	}
	// No plugins in a vanilla session.
	if ds.Plugins == nil {
		t.Fatal("expected an explicit empty plugin slice")
	}
	if len(ds.Plugins) != 0 {
		t.Errorf("expected no plugins, got %d", len(ds.Plugins))
	}
	// No jobs.
	if len(ds.Jobs) != 0 {
		t.Errorf("expected no jobs, got %d", len(ds.Jobs))
	}
	// Core agents are always present.
	foundDefault := false
	foundExplorer := false
	foundSubagent := false
	for _, name := range ds.Agents {
		if name == "default" {
			foundDefault = true
		}
		if name == "explorer" {
			foundExplorer = true
		}
		if name == "subagent" {
			foundSubagent = true
		}
	}
	if !foundDefault {
		t.Errorf("expected core 'default' agent in %v", ds.Agents)
	}
	if !foundExplorer {
		t.Errorf("expected core 'explorer' agent in %v", ds.Agents)
	}
	if !foundSubagent {
		t.Errorf("expected core 'subagent' agent in %v", ds.Agents)
	}
}

func TestSession_DetailedStatus_ConfiguredWorkflowPlugin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"), execenv.NewLocalExecutionEnvironment(dir), coordinatorWorkflowSessionConfig(t, SessionConfig{}))
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ds := sess.DetailedStatus()

	if len(ds.Plugins) != 1 {
		t.Fatalf("expected 1 coordinator workflow plugin, got %d", len(ds.Plugins))
	}
	if ds.Plugins[0].Name != coordinatorWorkflowPluginName {
		t.Fatalf("plugin name = %q, want %q", ds.Plugins[0].Name, coordinatorWorkflowPluginName)
	}

	foundReviewer := slices.Contains(ds.Agents, "reviewer")
	if !foundReviewer {
		t.Fatalf("expected configured coordinator workflow reviewer agent in %v", ds.Agents)
	}
}

func TestSession_DetailedStatus_Jobs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	exitCode := 7
	startedAt := time.Now().UTC()
	endedAt := startedAt.Add(time.Second)
	const jobID = "job_status_projection"
	const intent = "Running the test suite to find the failure"
	if err := sess.jobManager.store.Append(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               startedAt,
		JobID:            jobID,
		Type:             jobstore.JobShell,
		Command:          "go test ./...",
		Intent:           intent,
		OwnerSessionID:   sess.ID(),
		VisibleToSession: sess.ID(),
		StartedAt:        &startedAt,
	}); err != nil {
		t.Fatalf("append started event: %v", err)
	}
	if err := sess.jobManager.store.Append(jobstore.Event{
		Kind:        jobstore.EventJobFinished,
		TS:          endedAt,
		JobID:       jobID,
		Status:      jobstore.StatusCommandExitedNonzero,
		Reason:      "exit_nonzero",
		ExitCode:    &exitCode,
		EndedAt:     &endedAt,
		OutputBytes: 128,
	}); err != nil {
		t.Fatalf("append finished event: %v", err)
	}

	ds := sess.DetailedStatus()

	if len(ds.Jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(ds.Jobs))
	}
	job := ds.Jobs[0]
	if job.JobID != jobID || job.JobType != string(jobstore.JobShell) || job.Status != string(jobstore.StatusCommandExitedNonzero) ||
		job.Reason != "exit_nonzero" || job.TranscriptRef != jobstore.ShellTranscriptRef(jobID) ||
		job.OutputBytes != 128 || job.ExitCode == nil || *job.ExitCode != exitCode {
		t.Fatalf("job status = %+v", job)
	}
	if job.Intent != intent {
		t.Fatalf("job intent = %q, want %q", job.Intent, intent)
	}
}

func TestDetailedStatusJobRecords_OmitsLegacyDelegateActivations(t *testing.T) {
	t.Parallel()
	records := detailedStatusJobRecords([]*jobstore.JobRecord{{
		JobID:  "job_exhausted",
		Type:   jobstore.JobType(delegateResourceType),
		Status: jobstore.StatusExhausted,
		Reason: "tool_round_budget_exhausted",
	}})
	if len(records) != 0 {
		t.Fatalf("legacy delegate activation records = %+v, want none", records)
	}
}

func TestSession_DetailedStatus_JobsKeepsActiveAndBoundsTerminal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	base := time.Now().UTC()
	runningStartedAt := base.Add(-time.Hour)
	const runningJobID = "job_running_old"

	// Build every event up front and append it as one batch so the store fsyncs
	// once instead of ~105 times. AppendBatch assigns contiguous Seq in slice
	// order, identical to sequential Append, so Fold/sort order is unchanged.
	events := []jobstore.Event{{
		Kind:             jobstore.EventJobStarted,
		TS:               runningStartedAt,
		JobID:            runningJobID,
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		OwnerSessionID:   sess.ID(),
		VisibleToSession: sess.ID(),
		StartedAt:        &runningStartedAt,
	}}

	for i := range detailedStatusTerminalJobsLimit + 2 {
		startedAt := base.Add(time.Duration(i) * time.Second)
		endedAt := startedAt.Add(time.Second)
		jobID := fmt.Sprintf("job_terminal_%02d", i)
		events = append(events, jobstore.Event{
			Kind:             jobstore.EventJobStarted,
			TS:               startedAt,
			JobID:            jobID,
			Type:             jobstore.JobShell,
			Status:           jobstore.StatusRunning,
			OwnerSessionID:   sess.ID(),
			VisibleToSession: sess.ID(),
			StartedAt:        &startedAt,
		}, jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          endedAt,
			JobID:       jobID,
			Status:      jobstore.StatusCompleted,
			Reason:      "exit_zero",
			EndedAt:     &endedAt,
			OutputBytes: int64(i),
		})
	}

	if err := sess.jobManager.store.AppendBatch(events); err != nil {
		t.Fatalf("append job events: %v", err)
	}

	ds := sess.DetailedStatus()
	seen := map[string]JobStatusInfo{}
	terminal := 0
	for _, job := range ds.Jobs {
		seen[job.JobID] = job
		if jobstore.Status(job.Status).IsTerminal() {
			terminal++
		}
	}

	if _, ok := seen[runningJobID]; !ok {
		t.Fatalf("active job %q missing from DetailedStatus jobs: %+v", runningJobID, ds.Jobs)
	}
	if terminal != detailedStatusTerminalJobsLimit {
		t.Fatalf("terminal jobs = %d, want %d", terminal, detailedStatusTerminalJobsLimit)
	}
	if _, ok := seen["job_terminal_00"]; ok {
		t.Fatalf("oldest terminal job should be excluded from bounded DetailedStatus jobs: %+v", ds.Jobs)
	}
	if _, ok := seen[fmt.Sprintf("job_terminal_%02d", detailedStatusTerminalJobsLimit+1)]; !ok {
		t.Fatalf("newest terminal job missing from DetailedStatus jobs: %+v", ds.Jobs)
	}
}

func TestSession_DetailedStatus_JobsServesFoldWithoutReDecodingAndPreservesLiveOnStoreFault(t *testing.T) {
	// Not parallel: wraps the package-level jobstore.DecodeJournalEvent seam.
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	startedAt := time.Now().UTC().Add(-time.Minute)
	endedAt := startedAt.Add(time.Second)
	const finishedJobID = "job_finished_cached"
	if err := sess.jobManager.store.AppendBatch([]jobstore.Event{
		{
			Kind:             jobstore.EventJobStarted,
			TS:               startedAt,
			JobID:            finishedJobID,
			Type:             jobstore.JobShell,
			Command:          "go test ./pkg",
			Intent:           "intent_finished_cached",
			Task:             "task_finished_cached",
			OwnerSessionID:   sess.ID(),
			VisibleToSession: sess.ID(),
			StartedAt:        &startedAt,
		},
		{
			Kind:    jobstore.EventJobFinished,
			TS:      endedAt,
			JobID:   finishedJobID,
			Status:  jobstore.StatusCompleted,
			Reason:  "exit_zero",
			EndedAt: &endedAt,
		},
	}); err != nil {
		t.Fatalf("append finished job: %v", err)
	}

	liveRec, err := sess.jobManager.createShell(createShellOpts{
		Command:     "sleep 30",
		Description: "desc_live_running",
		Intent:      "intent_live_running",
	})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	committed, err := sess.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	journalPath := committed.Path
	savedJournal, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatalf("read journal backup: %v", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(journalPath, savedJournal, 0o600)
		finishRunningTestJob(t, sess.jobManager, liveRec.JobID)
	})

	// Prime the store fold before counting decodes on an unchanged journal.
	_ = sess.DetailedStatus()

	var decoded atomic.Int64
	oldDecode := jobstore.DecodeJournalEvent
	jobstore.DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return oldDecode(data, v)
	}
	t.Cleanup(func() { jobstore.DecodeJournalEvent = oldDecode })

	ds := sess.DetailedStatus()
	if got := decoded.Load(); got != 0 {
		t.Fatalf("DetailedStatus on unchanged journal decoded %d events, want 0", got)
	}
	byID := make(map[string]JobStatusInfo, len(ds.Jobs))
	for _, job := range ds.Jobs {
		byID[job.JobID] = job
	}
	if got := byID[finishedJobID]; got.Command != "go test ./pkg" || got.Intent != "intent_finished_cached" || got.Task != "task_finished_cached" {
		t.Fatalf("finished job in DetailedStatus = %+v", got)
	}
	if got := byID[liveRec.JobID]; got.Status != string(jobstore.StatusRunning) || got.Command != "sleep 30" || got.Intent != "intent_live_running" {
		t.Fatalf("live job in DetailedStatus = %+v", got)
	}

	// Corrupt the on-disk journal with a newer mtime so store loading fails;
	// DetailedStatus must still surface healthy live running jobs from memory.
	if err := os.WriteFile(journalPath, []byte("{\n"), 0o600); err != nil {
		t.Fatalf("corrupt journal: %v", err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(journalPath, future, future); err != nil {
		t.Fatalf("chtimes journal: %v", err)
	}

	afterFault := sess.DetailedStatus()
	foundLive := false
	for _, job := range afterFault.Jobs {
		if job.JobID == liveRec.JobID {
			foundLive = true
			if job.Status != string(jobstore.StatusRunning) || job.Command != "sleep 30" || job.Intent != "intent_live_running" {
				t.Fatalf("live job after store fault = %+v", job)
			}
		}
	}
	if !foundLive {
		t.Fatalf("DetailedStatus blanked live running job %q after store fault: %+v", liveRec.JobID, afterFault.Jobs)
	}
}

func TestSession_DetailedStatus_ToolsSorted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ds := sess.DetailedStatus()

	names := make([]string, len(ds.Tools))
	for i, tool := range ds.Tools {
		names[i] = tool.Name
	}
	if !slices.IsSorted(names) {
		t.Errorf("tools not sorted: %v", names)
	}
}

// TestDetailedStatus_HookEvents_ExcludesDeadHooks verifies that /status's supported
// hook count reflects only hooks that can actually run: a hook whose handler type is
// unsupported (http) or whose matcher is an invalid regex is dispatch-time dead, so
// it must not be counted as a supported active hook. The legacy Hooks map (registered
// hooks per event) still counts them (Fix 4).
func TestDetailedStatus_HookEvents_ExcludesDeadHooks(t *testing.T) {
	t.Parallel()
	pluginDir := t.TempDir()
	metaDir := filepath.Join(pluginDir, ".claude-plugin")
	os.MkdirAll(metaDir, 0o755)
	os.WriteFile(filepath.Join(metaDir, "plugin.json"),
		[]byte(`{"name": "dead-hook-test"}`), 0o644)
	hooksDir := filepath.Join(pluginDir, "hooks")
	os.MkdirAll(hooksDir, 0o755)
	// PreToolUse: ONLY an http handler (never executes → dispatch-time dead).
	// PostToolUse: a command handler with an invalid-regex matcher (skipped at dispatch).
	os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(`{
		"hooks": {
			"PreToolUse":  [{"matcher": "*", "hooks": [{"type": "http", "url": "http://example"}]}],
			"PostToolUse": [{"matcher": "(", "hooks": [{"type": "command", "command": "echo x", "timeout": 5}]}]
		}
	}`), 0o644)

	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{PluginDirs: []string{pluginDir}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ds := sess.DetailedStatus()

	// Neither dead hook may surface as a supported active hook.
	for _, he := range ds.HookEvents {
		if !he.Supported {
			continue
		}
		if he.Event == plugin.HookPreToolUse {
			t.Errorf("PreToolUse has only an http (unsupported-type) handler; it must not be a supported active hook (got Count=%d)", he.Count)
		}
		if he.Event == plugin.HookPostToolUse {
			t.Errorf("PostToolUse's only handler has an invalid matcher; it must not be a supported active hook (got Count=%d)", he.Count)
		}
	}
}

// TestDetailedStatus_HookEvents verifies that DetailedStatus.HookEvents lists
// supported hook events with their tier and count, and lists recognized-but-
// unsupported events with Supported=false, Count=0, Tier="reserved-placeholder".
// Both kinds are merged into one list in event-name order, and plugin agents are
// listed in name order.
// The legacy Hooks map is preserved for backward compatibility.
func TestDetailedStatus_HookEvents(t *testing.T) {
	t.Parallel()
	// Build a plugin dir with PreToolUse (supported) and "Setup" and
	// "ConfigChange" (recognized but not fired by evener — reserved-placeholder).
	// ConfigChange sorts before the supported PreToolUse.
	pluginDir := t.TempDir()
	metaDir := filepath.Join(pluginDir, ".claude-plugin")
	os.MkdirAll(metaDir, 0o755)
	os.WriteFile(filepath.Join(metaDir, "plugin.json"),
		[]byte(`{"name": "hook-diag-test"}`), 0o644)
	hooksDir := filepath.Join(pluginDir, "hooks")
	os.MkdirAll(hooksDir, 0o755)
	os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(`{
		"hooks": {
			"PreToolUse": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo ok", "timeout": 5}]}],
			"Setup":      [{"matcher": "*", "hooks": [{"type": "command", "command": "echo setup", "timeout": 5}]}],
			"ConfigChange": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo config", "timeout": 5}]}]
		}
	}`), 0o644)
	agentsDir := filepath.Join(pluginDir, "agents")
	os.MkdirAll(agentsDir, 0o755)
	for _, name := range []string{"golf", "alpha", "echo", "bravo", "foxtrot"} {
		os.WriteFile(filepath.Join(agentsDir, name+".md"),
			[]byte("---\nname: "+name+"\ndescription: ordering fixture\n---\nBody\n"), 0o644)
	}

	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai")
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{PluginDirs: []string{pluginDir}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ds := sess.DetailedStatus()

	// HookEvents should include PreToolUse as supported/claude-compatible-subset.
	var foundSupported, foundUnsupported bool
	for _, he := range ds.HookEvents {
		switch he.Event {
		case plugin.HookPreToolUse:
			if he.Count < 1 {
				t.Errorf("HookEvents PreToolUse count = %d, want ≥ 1", he.Count)
			}
			if !he.Supported {
				t.Errorf("PreToolUse: Supported = false, want true")
			}
			if he.Tier != "claude-compatible-subset" {
				t.Errorf("PreToolUse: Tier = %q, want claude-compatible-subset", he.Tier)
			}
			if he.Count < 1 {
				t.Errorf("PreToolUse: Count = %d, want ≥ 1", he.Count)
			}
			foundSupported = true
		case "Setup":
			if he.Supported {
				t.Errorf("Setup: Supported = true, want false")
			}
			if he.Tier != "reserved-placeholder" {
				t.Errorf("Setup: Tier = %q, want reserved-placeholder", he.Tier)
			}
			if he.Count != 0 {
				t.Errorf("Setup: Count = %d, want 0", he.Count)
			}
			foundUnsupported = true
		}
	}
	if !foundSupported {
		t.Error("HookEvents missing PreToolUse (supported)")
	}
	if !foundUnsupported {
		t.Error("HookEvents missing Setup (unsupported/reserved-placeholder)")
	}
	var order []plugin.HookEvent
	for _, he := range ds.HookEvents {
		order = append(order, he.Event)
	}
	if want := []plugin.HookEvent{"ConfigChange", plugin.HookPreToolUse, "Setup"}; !slices.Equal(order, want) {
		t.Errorf("HookEvents order = %v, want %v", order, want)
	}
	if !slices.Contains(ds.Agents, "hook-diag-test:golf") || !slices.IsSorted(ds.Agents) {
		t.Errorf("agents = %v, want the plugin's agents included and all names in order", ds.Agents)
	}
}

// TestLoadSessionDelegateStatus_OversizedDelegateJournalLineDegradesWithDiagnosticInsteadOfFailing
// asserts an oversized delegates.jsonl line does not hard-fail the
// chat/transcript view for every session sharing that root -- live or
// historical -- on a single corrupt line: the posture is "loud but
// CONTAINED". LoadSessionDelegateStatus must not fail, and must carry a
// diagnosed error (with file + line info) rather than propagating
// ErrLineTooLong unclassified or swallowing it silently.
func TestLoadSessionDelegateStatus_OversizedDelegateJournalLineDegradesWithDiagnosticInsteadOfFailing(t *testing.T) {
	stateDir := t.TempDir()
	rootID := "oversizedelegateroot"
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, "child1", "a task long enough to exceed a tiny test line cap"))
	savePastActivityMeta(t, stateDir, rootID, "Root")

	// Inject a small MaxLineBytes so this test's fixture doesn't need an
	// actual 128 MiB line to trip delegatestore's package default -- same
	// established pattern as
	// TestLoadSessionJobActivityTree_PathologicalLineErrorsLoudlyNotSilently,
	// this test is about the CONTAINMENT property, not re-proving the cap
	// fires (delegatestore's own tests already do that).
	original := scanDelegateJournal
	scanDelegateJournal = func(ctx context.Context, path string, fromOffset int64, limits delegatestore.ScanLimits) ([]delegatestore.Event, int64, delegatestore.ReadDiagnostics, error) {
		limits.MaxLineBytes = 20
		return original(ctx, path, fromOffset, limits)
	}
	defer func() { scanDelegateJournal = original }()

	status, diagnostics, err := LoadSessionDelegateStatus(context.Background(), stateDir, rootID, mustSessionMetaForTest(t, stateDir, rootID))
	if err != nil {
		t.Fatalf("LoadSessionDelegateStatus: %v, want nil error -- an oversized delegate journal line must degrade, not fail the whole ThreadRead RPC this feeds", err)
	}
	if len(status) != 0 {
		t.Fatalf("status = %+v, want empty (nothing is safely decodable once a line in the shared journal exceeds the cap)", status)
	}
	found := false
	for _, d := range diagnostics {
		if strings.Contains(d, "delegates.jsonl") && strings.Contains(d, "line") {
			found = true
		}
	}
	if !found {
		t.Fatalf("diagnostics = %v, want one identifying the oversized delegates.jsonl line (file + line info), visible rather than silently dropped", diagnostics)
	}
}

func TestSessionOwnsDelegateCancellationDuringJournalFold(t *testing.T) {
	stateDir := t.TempDir()
	ownerID := "02wMz5Txv1C3Hut0M8GCeC"
	childID := "02wMz5Txv1C3Hut0M8GCeD"
	writePastDelegates(t, stateDir, ownerID, pastStableDescriptor(ownerID, childID, "inspect ownership"))
	savePastActivityMeta(t, stateDir, ownerID, "Owner")
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		original := scanDelegateJournal
		scanDelegateJournal = func(ctx context.Context, path string, fromOffset int64, limits delegatestore.ScanLimits) ([]delegatestore.Event, int64, delegatestore.ReadDiagnostics, error) {
			close(started)
			<-release
			return original(ctx, path, fromOffset, limits)
		}
		defer func() { scanDelegateJournal = original }()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, err := SessionOwnsDelegate(ctx, stateDir, ownerID, childID); done <- err }()
		<-started
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("ownership error=%v, want cancellation", err)
			}
		default:
			t.Error("ownership caller still waits for the journal fold after cancellation")
		}
		close(release)
		synctest.Wait()
		owned, err := SessionOwnsDelegate(context.Background(), stateDir, ownerID, childID)
		if err != nil || !owned {
			t.Errorf("shared fold lost healthy caller's result: owned=%v, err=%v", owned, err)
		}
	})
}

func TestSessionOwnsDelegateVerifiesRootOwnerAndImmediateParent(t *testing.T) {
	t.Parallel()
	const rootID = "02wMz5Txv1C3Hut0M8GCeC"
	const parentID = "02wMz5Txv1C3Hut0M8GCeD"
	const childID = "02wMz5Txv1C3Hut0M8GCeE"
	const siblingID = "02wMz5Txv1C3Hut0M8GCeF"
	stateDir := t.TempDir()
	parent := pastStableDescriptor(rootID, parentID, "parent task")
	child := pastStableDescriptor(rootID, childID, "nested task")
	child.ParentDelegateID = "dlg_" + parentID
	sibling := pastStableDescriptor(rootID, siblingID, "sibling task")
	writePastDelegates(t, stateDir, rootID, parent, child, sibling)
	savePastActivityMeta(t, stateDir, rootID, "root")
	savePastActivityMetaWithTreeRevision(t, stateDir, parentID, "parent", rootID, 1)
	savePastActivityMetaWithTreeRevision(t, stateDir, siblingID, "sibling", rootID, 1)
	for _, tc := range []struct {
		parent, child string
		want          bool
	}{
		{rootID, parentID, true}, {parentID, childID, true}, {rootID, childID, false}, {siblingID, childID, false},
	} {
		t.Run(tc.parent+"/"+tc.child, func(t *testing.T) {
			got, err := SessionOwnsDelegate(t.Context(), stateDir, tc.parent, tc.child)
			if err != nil || got != tc.want {
				t.Fatalf("owned=%v error=%v, want %v", got, err, tc.want)
			}
		})
	}
}

// SessionOwnedDelegateIDs lists the sessions below a session in its tree: the
// whole tree for a root, the subtree under a subagent's own delegate for a
// subagent, never the session itself, and never a row the root does not own
// nor one whose parentage runs through such a row. The foreign row hangs
// under a root-owned delegate, so only the ownership rule keeps it out.
func TestSessionOwnedDelegateIDs_ListsDescendantSessionsTheRootOwns(t *testing.T) {
	t.Parallel()
	const rootID = "02wMz5Txv1C3Hut0M8GCeG"
	const aID = "02wMz5Txv1C3Hut0M8GCeH"
	const bID = "02wMz5Txv1C3Hut0M8GCeI"
	const cID = "02wMz5Txv1C3Hut0M8GCeJ"
	const dID = "02wMz5Txv1C3Hut0M8GCeK"
	const foreignOwnerID = "02wMz5Txv1C3Hut0M8GCeL"
	const foreignID = "02wMz5Txv1C3Hut0M8GCeM"
	const underForeignID = "02wMz5Txv1C3Hut0M8GCeN"
	stateDir := t.TempDir()
	under := func(descriptor delegatestore.Descriptor, parentID string) delegatestore.Descriptor {
		descriptor.ParentDelegateID = "dlg_" + parentID
		return descriptor
	}
	writePastDelegates(t, stateDir, rootID,
		pastStableDescriptor(rootID, aID, "a"),
		under(pastStableDescriptor(rootID, bID, "b"), aID),
		under(pastStableDescriptor(rootID, cID, "c"), bID),
		pastStableDescriptor(rootID, dID, "d"),
		under(pastStableDescriptor(foreignOwnerID, foreignID, "foreign"), aID),
		under(pastStableDescriptor(rootID, underForeignID, "under foreign"), foreignID),
	)
	for _, id := range []string{aID, bID, cID} {
		savePastActivityMetaWithTreeRevision(t, stateDir, id, id, rootID, 1)
	}
	for _, tc := range []struct {
		name      string
		sessionID string
		want      []string
	}{
		{name: "root", sessionID: rootID, want: []string{aID, bID, cID, dID}},
		{name: "subagent a", sessionID: aID, want: []string{bID, cID}},
		{name: "subagent b", sessionID: bID, want: []string{cID}},
		{name: "leaf c", sessionID: cID, want: nil},
	} {
		got, err := SessionOwnedDelegateIDs(t.Context(), stateDir, tc.sessionID)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("%s: descendant sessions = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// cancelAfterFoldWait reports the context canceled once a caller has started
// waiting on Done: the journal fold waits on Done for its result, so the
// cancellation lands after the fold however often the fold checks Err first.
type cancelAfterFoldWait struct {
	context.Context
	waited bool
}

func (ctx *cancelAfterFoldWait) Done() <-chan struct{} {
	ctx.waited = true
	return ctx.Context.Done()
}

func (ctx *cancelAfterFoldWait) Err() error {
	if ctx.waited {
		return context.Canceled
	}
	return ctx.Context.Err()
}

// A force-stop that gives up after the journal fold gets its cancellation back
// rather than a walk's result.
func TestSessionOwnedDelegateIDs_HonorsCancellationAfterTheFold(t *testing.T) {
	t.Parallel()
	const rootID = "02wMz5Txv1C3Hut0M8GCeP"
	const childID = "02wMz5Txv1C3Hut0M8GCeQ"
	stateDir := t.TempDir()
	writePastDelegates(t, stateDir, rootID, pastStableDescriptor(rootID, childID, "child"))
	ctx := &cancelAfterFoldWait{Context: t.Context()}
	if ids, err := SessionOwnedDelegateIDs(ctx, stateDir, rootID); !errors.Is(err, context.Canceled) {
		t.Fatalf("SessionOwnedDelegateIDs after cancellation = %v, %v; want context.Canceled", ids, err)
	}
}

// A subagent's own thread lists the delegates in its subtree, as a root's
// thread lists its whole tree: a transcript opened on the subagent then has a
// roster entry for every subagent row it shows. Rows keep the tree's owner and
// root (the root session), so only the membership is per session.
func TestSessionDelegateStatus_SubagentListsItsOwnSubtree(t *testing.T) {
	t.Parallel()
	tree := newRealDelegateTree(t, nil)
	rootID := tree.s.ID()
	middleID := tree.parent.ChildSessionID
	delegateIDs := func(rows []DelegateStatusInfo) []string {
		ids := make([]string, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.DelegateID)
		}
		return ids
	}
	wholeTree := []string{tree.parent.DelegateID, tree.grandchildID}
	slices.Sort(wholeTree)
	for _, tc := range []struct {
		name      string
		sessionID string
		live      *Session
		want      []string
	}{
		{name: "root lists the whole tree", sessionID: rootID, live: tree.s, want: wholeTree},
		{name: "middle subagent lists its child", sessionID: middleID, live: tree.parentRuntime, want: []string{tree.grandchildID}},
		{name: "leaf subagent lists nothing", sessionID: tree.grandchildSessionID, live: tree.grandchildRuntime, want: []string{}},
	} {
		cold, _, err := LoadSessionDelegateStatus(t.Context(), tree.s.StateDir(), tc.sessionID, mustSessionMetaForTest(t, tree.s.StateDir(), tc.sessionID))
		if err != nil {
			t.Fatalf("%s: cold status: %v", tc.name, err)
		}
		if got := delegateIDs(cold); !slices.Equal(got, tc.want) {
			t.Fatalf("%s: cold delegates = %v, want %v", tc.name, got, tc.want)
		}
		live := tc.live.DetailedStatus().Delegates
		if got := delegateIDs(live); !slices.Equal(got, tc.want) {
			t.Fatalf("%s: live delegates = %v, want %v", tc.name, got, tc.want)
		}
		for _, row := range append(cold, live...) {
			if row.OwnerSessionID != rootID || row.RootSessionID != rootID {
				t.Fatalf("%s: row %s owner/root = %s/%s, want the tree root %s", tc.name, row.DelegateID, row.OwnerSessionID, row.RootSessionID, rootID)
			}
		}
	}
}

// Subtree membership is transitive: a subagent lists its grandchildren too,
// not only the delegates it spawned itself.
func TestSessionSubtreeDelegateIDs_ReachesEveryDepth(t *testing.T) {
	t.Parallel()
	created := func(parentID, childSessionID string) *delegatestore.Aggregate {
		return &delegatestore.Aggregate{Descriptor: delegatestore.Descriptor{OwnerSessionID: "root", ParentDelegateID: parentID, ChildSessionID: childSessionID}}
	}
	state := delegatestore.State{
		"dlg_a": created("", "session-a"),
		"dlg_b": created("dlg_a", "session-b"),
		"dlg_c": created("dlg_b", "session-c"),
		"dlg_d": created("", "session-d"),
	}
	for sessionID, want := range map[string][]string{
		"root":      {"dlg_a", "dlg_b", "dlg_c", "dlg_d"},
		"session-a": {"dlg_b", "dlg_c"},
		"session-b": {"dlg_c"},
		"session-c": nil,
		"session-d": nil,
	} {
		if got := sessionSubtreeDelegateIDs(state, sessionID); !slices.Equal(got, want) {
			t.Fatalf("%s subtree = %v, want %v", sessionID, got, want)
		}
	}
}
