//go:build linux || darwin

package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// admitHTMLGuideActivation runs a real user_slash building-html-apps activation.
func admitHTMLGuideActivation(t *testing.T, s *Session) {
	t.Helper()
	batch, err := s.prepareSkillActivations(t.Context(), []skillstate.Invocation{{Name: "building-html-apps", Route: "user_slash", InvocationID: "html-guide"}})
	if err != nil || len(batch.Items) != 1 {
		t.Fatalf("prepare activation: batch=%+v err=%v", batch, err)
	}
	if err := s.admitSkillActivationBatch(batch); err != nil {
		t.Fatal(err)
	}
	if got := lifecycleObligations(s); len(got) != 1 {
		t.Fatalf("admitted obligations = %+v, want exactly one", got)
	}
}

func restoreAppsOneShot(t *testing.T, s *Session, workspace string) *Session {
	t.Helper()
	s.Close()
	meta := loadMetaForTest(t, s)
	r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{StateDir: s.stateDir, Project: s.cfg.Project, TurnEndsProcess: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	sendOneUserInput(t, r, "again")
	return r
}

func TestSessionAppsSkillCarrierOmittedOnOneShotRestore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		consumed bool
	}{{name: "pending"}, {name: "consumed", consumed: true}} {
		t.Run(tc.name, func(t *testing.T) {
			workspace, state := t.TempDir(), t.TempDir()
			cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
			var last llm.Request
			step := captureAppsRequest(&last)
			steps := slices.Repeat([]func(llm.Request) llm.Response{step}, 3)
			s := newSession(t, withDir(workspace), withConfig(cfg), withSteps(steps...))
			sendOneUserInput(t, s, "KEEP_54f1")
			admitHTMLGuideActivation(t, s)
			if tc.consumed {
				sendOneUserInput(t, s, "use it")
				if lifecycleInventory(s)["building-html-apps"].Ordinary == nil || len(lifecycleObligations(s)) != 0 {
					t.Fatalf("guide not delivered: inventory=%+v obligations=%+v", lifecycleInventory(s), lifecycleObligations(s))
				}
			}
			path := transcriptPath(state, s.id)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			r := restoreAppsOneShot(t, s, workspace)
			requireAppsSurface(t, r, last, false)
			if !agenttest.RequestContainsUserMarker(last, "KEEP_54f1") {
				t.Error("lost the original user turn")
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(before, []byte("building-html-apps")) || !bytes.HasPrefix(after, before) {
				t.Error("restore rewrote the stored conversation")
			}
		})
	}
}

func TestSessionAppsSkillCarrierOmittedFromDelegate(t *testing.T) {
	t.Parallel()
	workspace, state := t.TempDir(), t.TempDir()
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
	var first, childRequest llm.Request
	s := newSession(t, withDir(workspace), withConfig(cfg), withSteps(captureAppsRequest(&first)))
	sendOneUserInput(t, s, "preview")
	admitHTMLGuideActivation(t, s)
	snap, err := s.snapshotDelegateContextWithWorkspace()
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	childCfg := SessionConfig{StateDir: state, Project: cfg.Project, spawn: spawnConfig{parentSessionID: s.id, inheritedContext: snap.entries}}
	child := newSession(t, withDir(workspace), withConfig(childCfg), withSteps(captureAppsRequest(&childRequest)))
	defer child.Close()
	sendOneUserInput(t, child, "child task")
	requireAppsSurface(t, child, childRequest, false)
}

// TestSessionAppsRestorePromptWithoutAppsSegment: an eligible session restored
// from a pre-apps frozen prompt must still surface its own bound apps dir.
func TestSessionAppsRestorePromptWithoutAppsSegment(t *testing.T) {
	t.Parallel()
	workspace, state := t.TempDir(), t.TempDir()
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
	var first, second llm.Request
	s := newSession(t, withDir(workspace), withConfig(cfg), withSteps(captureAppsRequest(&first), captureAppsRequest(&second)))
	sendOneUserInput(t, s, "preview")
	requireAppsSurface(t, s, first, true)
	meta := loadMetaForTest(t, s)
	// Simulate a prompt authored before the apps feature: strip its apps rows.
	launch := withoutAppsRows(s.cachedSystemPrompt)
	meta.LaunchSystemPrompt = launch
	s.Close()
	if err := schema.SaveSessionMeta(state, meta); err != nil {
		t.Fatal(err)
	}
	r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{StateDir: state, Project: cfg.Project})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	sendOneUserInput(t, r, "again")
	requireAppsSurface(t, r, second, true)
	apps := r.currentEnv().(*execenv.LocalExecutionEnvironment).AppsDir()
	if apps == "" || !strings.Contains(requestAllText(second), apps) {
		t.Error("restored request does not name its bound apps directory")
	}
	if !strings.Contains(requestAllText(second), "building-html-apps") {
		t.Error("restored request omits the authoring skill")
	}
	if saved := loadMetaForTest(t, r); saved.LaunchSystemPrompt != launch {
		t.Error("restore changed the saved launch prompt")
	}
}

// withoutAppsRows strips the generated apps rows from a saved prompt.
func withoutAppsRows(prompt string) string {
	var kept []string
	for line := range strings.SplitSeq(prompt, "\n") {
		if !strings.Contains(line, appsPromptSegment) && !strings.Contains(line, appsCatalogLine) && !appsInventoryRow.MatchString(line) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

func startAppsSkillCarrierWithSibling(t *testing.T, followups ...func(llm.Request) llm.Response) (*Session, string) {
	t.Helper()
	workspace, state := t.TempDir(), t.TempDir()
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
	writeTestFile(t, filepath.Join(workspace, "note.txt"), "SIBLING_7d93")
	var live llm.Request
	steps := []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(
				useSkillCall("skill-1", "building-html-apps"),
				llm.ToolCallData{ID: "sib-1", Name: "read_file", Type: "function", Arguments: []byte(`{"path":"note.txt"}`)},
			)
		},
		captureAppsRequest(&live),
	}
	s := newSession(t, withDir(workspace), withConfig(cfg), withSteps(append(steps, followups...)...))
	sendOneUserInput(t, s, "ORIGIN_195c")
	if lifecycleInventory(s)["building-html-apps"].Ordinary == nil || len(lifecycleObligations(s)) != 0 {
		t.Fatalf("tool activation not delivered: inventory=%+v obligations=%+v", lifecycleInventory(s), lifecycleObligations(s))
	}
	if result := findRequestToolResult(live.Messages, "skill-1"); result == nil || !strings.Contains(result.Content.(string), "<skill-context>") {
		t.Fatal("interactive request lacks the skill envelope")
	}
	sibling := findRequestToolResult(live.Messages, "sib-1")
	if sibling == nil || !strings.Contains(sibling.Content.(string), "SIBLING_7d93") {
		t.Fatal("missing original sibling payload")
	}
	return s, sibling.Content.(string)
}

func requireProjectedAppsRound(t *testing.T, r *Session, req llm.Request, sibling string) {
	t.Helper()
	requireAppsSurface(t, r, req, false)
	if req.HistoryMode != llm.HistoryModeFullHistory || !agenttest.RequestContainsUserMarker(req, "ORIGIN_195c") {
		t.Fatalf("expected full replay, mode=%q", req.HistoryMode)
	}
	paired := slices.ContainsFunc(req.Messages, func(msg llm.Message) bool {
		calls := map[string]string{}
		for _, call := range conversation.AssistantToolCalls(msg) {
			calls[call.ID] = call.Name
		}
		return msg.Role == llm.RoleAssistant && calls["skill-1"] == "use_skill" && calls["sib-1"] == "read_file"
	})
	if !paired {
		t.Fatal("missing paired calls")
	}
	for id, want := range map[string]string{"skill-1": "", "sib-1": sibling} {
		if err := validateSingleSuccessfulToolResult(req.Messages, id); err != nil {
			t.Fatal(err)
		}
		if findRequestToolResult(req.Messages, id).Content != want {
			t.Errorf("unexpected replay payload for %s", id)
		}
	}
}

func TestSessionAppsSkillCarrierPreservesPairedToolResults(t *testing.T) {
	t.Parallel()
	var restored llm.Request
	s, sibling := startAppsSkillCarrierWithSibling(t, captureAppsRequest(&restored))
	r := restoreAppsOneShot(t, s, s.cfg.Project.CanonicalPath)
	requireProjectedAppsRound(t, r, restored, sibling)
}

func TestSessionAppsSkillCarrierPreservesPairedToolResultsAfterHydration(t *testing.T) {
	t.Parallel()
	var first, second llm.Request
	s, sibling := startAppsSkillCarrierWithSibling(t,
		replyStep("first reply"), replyStep("second reply"),
		captureAppsRequest(&first), captureAppsRequest(&second))
	// Age the tool round past the normal recent window by the end of the first resumed input.
	sendOneUserInput(t, s, "OLDER_721c")
	sendOneUserInput(t, s, "OLDER_66dc")
	s.Close()
	env := execenv.NewLocalExecutionEnvironment(s.cfg.Project.CanonicalPath)
	r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, env, loadMetaForTest(t, s), RestoreSessionConfig{
		StateDir: s.stateDir, Project: s.cfg.Project, NonInteractiveLaunch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	serveSession(t, r)
	before := residentStubCount(t, r)
	sendOneUserInput(t, r, "RESUME_163c")
	requireProjectedAppsRound(t, r, first, sibling)
	if residentStubCount(t, r) <= before {
		t.Fatal("expected a completed history sweep")
	}
	sendOneUserInput(t, r, "RESUME_f42d")
	requireProjectedAppsRound(t, r, second, sibling)
}
