//go:build linux || darwin

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// requestAllText concatenates the text of every request message, whatever its
// role, so eligibility tests can assert on everything the provider saw —
// including generated user-role environment blocks.

func requestAllText(req llm.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		b.WriteString(m.Text())
	}
	return b.String()
}

// captureAppsRequest returns a scripted capture recording its request into dst.
func captureAppsRequest(dst *llm.Request) func(llm.Request) llm.Response {
	return func(r llm.Request) llm.Response {
		*dst = r
		return agenttest.FinalResponse("done")
	}
}

// requireAppsSurface checks the whole HTML authoring surface of a session
// that has driven one turn: the registered and wire-advertised display_html
// tool, the building-html-apps skill, the current prompt line, the bound
// environment, and readable app storage. want states whether that surface
// must be present. An ineligible session's request must omit it entirely:
// no HTML tool schema in req.Tools and no tool, skill, or directory name in
// the prompt text the provider receives.
func requireAppsSurface(t *testing.T, s *Session, req llm.Request, want bool) {
	t.Helper()
	e, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("session env = %T, want local", s.currentEnv())
	}
	if got := hasToolDef(s.ToolDefinitions(), "display_html"); got != want {
		t.Errorf("registered display_html = %t, want %t", got, want)
	}
	if got := hasToolDef(req.Tools, "display_html"); got != want {
		t.Errorf("wire-advertised display_html = %t, want %t", got, want)
	}
	if !want {
		if hasToolDef(req.Tools, "debug_html") {
			t.Error("wire-advertised debug_html on an ineligible request")
		}
		for _, leaked := range []string{"display_html", "debug_html", "building-html-apps", "EVENER_APPS_DIR"} {
			if strings.Contains(requestAllText(req), leaked) {
				t.Errorf("ineligible request names %q", leaked)
			}
		}
	}
	if got := s.skillAvailableToSession("building-html-apps"); got != want {
		t.Errorf("building-html-apps skill = %t, want %t", got, want)
	}
	if got := strings.Contains(sandboxPromptLine(e), "EVENER_APPS_DIR"); got != want {
		t.Errorf("session prompt names apps dir = %t, want %t", got, want)
	}
	dir := e.AppsDir()
	if bound := dir != ""; bound != want {
		t.Fatalf("apps dir bound = %t, want %t", bound, want)
	}
	if want {
		if err := os.WriteFile(filepath.Join(dir, "probe.html"), []byte("probe"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := e.OpenHTMLApp("probe.html")
		if err != nil {
			t.Fatalf("open probe app: %v", err)
		}
		f.Close()
		return
	}
	if _, err := e.OpenHTMLApp("probe.html"); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("open app on unbound env = %v, want fs.ErrInvalid", err)
	}
}

func TestSessionAppsEligibility(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(t *testing.T, cfg *SessionConfig)
		want  bool
	}{
		{"interactive root", func(*testing.T, *SessionConfig) {}, true},
		{"headless run", func(_ *testing.T, c *SessionConfig) { c.NonInteractive = true }, false},
		{"headless ask responder", func(_ *testing.T, c *SessionConfig) {
			c.NonInteractive = true
			c.AskResponderAttached = true
		}, false},
		{"one shot", func(_ *testing.T, c *SessionConfig) { c.TurnEndsProcess = true }, false},
		{"delegate spawn", func(_ *testing.T, c *SessionConfig) { c.spawn.parentSessionID = "parent-session" }, false},
		{"code mode root", func(t *testing.T, c *SessionConfig) {
			c.ToolMode = ToolModeCodeModeOnly
			c.CodeMode = true
			c.codeWorkerPool = newTestCodeWorkerPoolStub(t, nil)
		}, true},
		{"code mode headless", func(t *testing.T, c *SessionConfig) {
			c.NonInteractive = true
			c.ToolMode = ToolModeCodeModeOnly
			c.CodeMode = true
			c.codeWorkerPool = newTestCodeWorkerPoolStub(t, nil)
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workspace, state := t.TempDir(), t.TempDir()
			cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
			tc.setup(t, &cfg)
			var req llm.Request
			s := newSession(t, withDir(workspace), withConfig(cfg), withSteps(
				func(r llm.Request) llm.Response {
					req = r
					return agenttest.FinalResponse("done")
				},
			))
			if _, err := s.ProcessInput(tripwireCtx(t), "preview", nil); err != nil {
				t.Fatal(err)
			}
			requireAppsSurface(t, s, req, tc.want)
			if got := strings.Contains(requestAllText(req), "EVENER_APPS_DIR"); got != tc.want {
				t.Errorf("fresh request system prompt names apps dir = %t, want %t", got, tc.want)
			}
			sessionDir, err := schema.SessionDir(state, s.id)
			if err != nil {
				t.Fatal(err)
			}
			_, err = os.Stat(filepath.Join(sessionDir, "apps"))
			if got := err == nil; got != tc.want {
				t.Errorf("apps dir on disk = %t, want %t (%v)", got, tc.want, err)
			}
		})
	}
}

func TestSessionAppsRestoreEligibility(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                string
		savedNonInteractive bool
		mutate              func(m *schema.SessionMeta)
		restore             func(cfg *RestoreSessionConfig)
		fallbackPrompt      bool // record the launch prompt in meta for a headerless recovery
		want                bool
	}{
		{"interactive resume", false, nil, nil, false, true},
		{"one-shot resume", false, nil, func(c *RestoreSessionConfig) { c.TurnEndsProcess = true }, false, false},
		{"non-interactive resume", false, nil, func(c *RestoreSessionConfig) { c.NonInteractiveLaunch = true }, false, false},
		{"saved non-interactive", true, nil, nil, false, false},
		{"delegate resume", false, func(m *schema.SessionMeta) { m.IsSubagent = true }, nil, false, false},
		{"one-shot fallback prompt", false, nil, func(c *RestoreSessionConfig) { c.TurnEndsProcess = true }, true, false},
		{"human fork resume", false, func(m *schema.SessionMeta) {
			m.ParentSessionID = "01PARENTSESSION0000000000"
		}, nil, false, true},
	}
	for _, tc := range cases {
		run := func(t *testing.T, disableSubagents bool) {
			workspace, state := t.TempDir(), t.TempDir()
			cfg := SessionConfig{
				StateDir:         state,
				Project:          identifier.Project{ID: "project", CanonicalPath: workspace},
				NonInteractive:   tc.savedNonInteractive,
				DisableSubagents: disableSubagents,
			}
			var req llm.Request
			s := newSession(t, withDir(workspace), withConfig(cfg), withSteps(
				func(r llm.Request) llm.Response {
					req = r
					return agenttest.FinalResponse("done")
				},
			))
			live := s.currentEnv().(*execenv.LocalExecutionEnvironment)
			savedApps := live.AppsDir()
			if savedApps != "" {
				if err := os.WriteFile(filepath.Join(savedApps, "app.html"), []byte("saved"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			launchPrompt := s.cachedSystemPrompt
			s.Close()
			meta, err := schema.LoadSessionMeta(state, s.id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.mutate != nil {
				tc.mutate(&meta)
				if err := schema.SaveSessionMeta(state, meta); err != nil {
					t.Fatal(err)
				}
			}
			if tc.fallbackPrompt {
				meta.LaunchSystemPrompt = launchPrompt
				if err := schema.SaveSessionMeta(state, meta); err != nil {
					t.Fatal(err)
				}
			}
			restoreCfg := RestoreSessionConfig{StateDir: state, Project: cfg.Project}
			if tc.restore != nil {
				tc.restore(&restoreCfg)
			}
			r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, restoreCfg)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if _, err := r.ProcessInput(tripwireCtx(t), "preview", nil); err != nil {
				t.Fatal(err)
			}
			requireAppsSurface(t, r, req, tc.want)
			if disableSubagents && tc.want && !strings.Contains(requestAllText(req), "\n- `display_html`\n") {
				t.Error("eligible restore lost display_html from the tool list")
			}
			if tc.fallbackPrompt {
				// A restore that scrubs its frozen copy must not rewrite the
				// recorded launch prompt a later restore would recover.
				saved, err := schema.LoadSessionMeta(state, r.id)
				if err != nil {
					t.Fatal(err)
				}
				if saved.LaunchSystemPrompt != launchPrompt {
					t.Errorf("saved launch prompt changed after restore:\n%q\nwant\n%q", saved.LaunchSystemPrompt, launchPrompt)
				}
			}
			if tc.want && savedApps != "" {
				if got := r.currentEnv().(*execenv.LocalExecutionEnvironment).AppsDir(); got != savedApps {
					t.Errorf("restored apps dir = %q, want the saved %q", got, savedApps)
				}
			}
			if savedApps != "" {
				if _, err := os.Stat(savedApps); err != nil {
					t.Errorf("restore removed the saved apps dir: %v", err)
				}
			}
		}
		t.Run(tc.name, func(t *testing.T) { run(t, false) })
		t.Run(tc.name+" without delegation", func(t *testing.T) { run(t, true) })
	}
}

func TestSessionAppsIneligibleDeniesBoundEnvReuse(t *testing.T) {
	t.Parallel()
	workspace, state := t.TempDir(), t.TempDir()
	parent := execenv.NewLocalExecutionEnvironment(workspace)
	if err := parent.BindAppsDir(state, "sessions/parent/apps"); err != nil {
		t.Fatal(err)
	}
	defer parent.CloseAppsDir()
	parentDir := parent.AppsDir()
	cfg := SessionConfig{
		StateDir:       state,
		Project:        identifier.Project{ID: "project", CanonicalPath: workspace},
		NonInteractive: true,
	}
	s := newSession(t, withDir(workspace), withEnv(parent), withConfig(cfg))
	e, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("session env = %T, want local", s.currentEnv())
	}
	if dir := e.AppsDir(); dir != "" {
		t.Errorf("headless session bound apps dir %q", dir)
	}
	if got := parent.AppsDir(); got != parentDir {
		t.Errorf("parent apps ownership changed: %q, want %q", got, parentDir)
	}
	if hasToolDef(s.ToolDefinitions(), "display_html") {
		t.Error("display_html registered for a headless session")
	}
	if s.skillAvailableToSession("building-html-apps") {
		t.Error("building-html-apps skill available to a headless session")
	}
	if strings.Contains(sandboxPromptLine(e), "EVENER_APPS_DIR") {
		t.Error("headless session prompt names an apps directory")
	}
	sessionDir, err := schema.SessionDir(state, s.id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "apps")); !os.IsNotExist(err) {
		t.Errorf("headless session created an apps dir: %v", err)
	}
}

func TestSessionAppsProjectlessDeniesBoundEnvReuse(t *testing.T) {
	t.Parallel()
	workspace, state := t.TempDir(), t.TempDir()
	parent := execenv.NewLocalExecutionEnvironment(workspace)
	if err := parent.BindAppsDir(state, "sessions/parent/apps"); err != nil {
		t.Fatal(err)
	}
	defer parent.CloseAppsDir()
	parentDir := parent.AppsDir()
	s := newSession(t, withDir(workspace), withEnv(parent), withConfig(SessionConfig{StateDir: state}))
	e, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("session env = %T, want local", s.currentEnv())
	}
	if dir := e.AppsDir(); dir != "" {
		t.Errorf("projectless session kept pre-bound apps dir %q", dir)
	}
	if got := parent.AppsDir(); got != parentDir {
		t.Errorf("parent apps ownership changed: %q, want %q", got, parentDir)
	}
}

func TestSessionAppsCodeMode(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{ToolModeHybrid, ToolModeCodeModeOnly} {
		t.Run(mode, func(t *testing.T) {
			workspace := t.TempDir()
			state := t.TempDir()
			var s *Session
			var source []byte
			var readErr error
			s = newSession(t, withDir(workspace), withConfig(SessionConfig{
				StateDir: state,
				Project:  identifier.Project{ID: "project", CanonicalPath: workspace},
				ToolMode: mode, CodeMode: true, codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
			}), withSteps(
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID: "publish", Type: "function", Name: "display_html",
						Arguments: json.RawMessage(`{"path":"demo.html","intent":"Preview demo"}`),
					})
				},
				func(req llm.Request) llm.Response {
					// The viewer must be able to fetch this display before the agent finishes the turn.
					var display htmlapps.Display
					if readErr = json.Unmarshal([]byte(lastToolResultText(req.Messages)), &display); readErr == nil {
						_, source, readErr = htmlapps.ReadRecorded(t.Context(), state, s.id, display.DisplayID)
					}
					return agenttest.FinalResponse("done")
				},
			))
			direct := toolNameSetFromDefinitions(s.ToolDefinitions())
			if !direct["run_code"] {
				t.Fatal("missing run_code")
			}
			catalog := s.codeMode.BuildCatalog()
			if !direct["display_html"] {
				t.Fatal("missing direct display_html")
			}
			if direct["debug_html"] {
				t.Fatal("unexpected direct debug_html")
			}
			if _, nested := catalog.Resolve("display_html"); nested {
				t.Error("nested display_html in catalog")
			}
			out := s.codeMode.ExecNestedTool(t.Context(), t.Context(), "outer", "cell", nil, codemode.NestedToolRequest{Tool: "display_html", Args: []byte("{}")})
			if out.OK || out.ErrorCode != codemode.CodeErrRejected {
				t.Errorf("nested display_html result = %+v", out)
			}
			dir := s.currentEnv().(*execenv.LocalExecutionEnvironment).AppsDir()
			if dir == "" {
				t.Fatal("missing app directory")
			}
			const body = "<p>demo</p>"
			if err := os.WriteFile(filepath.Join(dir, "demo.html"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ProcessInput(tripwireCtx(t), "preview", nil); err != nil {
				t.Fatal(err)
			}
			if readErr != nil || string(source) != body {
				t.Fatalf("published source = %q, error = %v", source, readErr)
			}
		})
	}
}

func TestSessionAppsRestore(t *testing.T) {
	workspace, state := t.TempDir(), t.TempDir()
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
	s := newSession(t, withDir(workspace), withConfig(cfg))
	for name, key := range map[string]string{"display_html": "path"} {
		found := false
		for _, def := range s.ToolDefinitions() {
			if def.Name == name {
				props, _ := def.Parameters["properties"].(map[string]any)
				found = props[key] != nil
			}
		}
		if !found {
			t.Fatalf("missing wire parameter %s.%s", name, key)
		}
	}
	e := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	guide, err := s.skills.Catalog().Resolve("building-html-apps")
	if err != nil || !guide.Bundled {
		t.Fatalf("bundled guide discovery: %v", err)
	}
	for _, route := range []string{"model_tool", "user_slash"} {
		batch, err := s.prepareSkillActivations(t.Context(), []skillstate.Invocation{{Name: "building-html-apps", Route: route, InvocationID: "html-guide"}})
		if err != nil || len(batch.Items) != 1 || batch.Items[0].Loaded.Descriptor.CatalogName != "building-html-apps" || batch.Items[0].Loaded.Body == "" {
			t.Fatalf("HTML guide activation via %s: %v", route, err)
		}
	}
	dir := e.AppsDir()
	if dir == "" || !strings.Contains(sandboxPromptLine(e), dir) {
		t.Fatal("missing authoring root")
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("private root: %v %v", info, err)
	}
	path := filepath.Join(dir, "app.html")
	if _, _, err := tool.ApplyPatch(context.Background(), e, "*** Begin Patch\n*** Add File: "+path+"\n+saved\n*** End Patch"); err != nil {
		t.Fatal(err)
	}
	child, owns, err := s.prepareSubagentEnvironmentFor("", nil, "child", "")
	if err != nil || !owns || child.(*execenv.LocalExecutionEnvironment).AppsDir() != "" {
		t.Fatalf("child inherited root: %v", err)
	}
	s.Close()
	meta, err := schema.LoadSessionMeta(state, s.id)
	if err != nil {
		t.Fatal(err)
	}
	r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{StateDir: state, Project: cfg.Project})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	restored := r.currentEnv().(*execenv.LocalExecutionEnvironment)
	if restored.AppsDir() != dir || restored.WorkingDirectory() != workspace {
		t.Fatal("restore changed workspace or apps root")
	}
	f, err := restored.OpenHTMLApp("app.html")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}

// TestSessionAppsForkChildPromptUsesOwnAppsPath proves that an eligible
// same-role fork child's effective prompt names the child's own apps
// directory, never the parent's absolute path carried by the inherited
// saved launch prompt.
func TestSessionAppsForkChildPromptUsesOwnAppsPath(t *testing.T) {
	t.Parallel()
	workspace, state := t.TempDir(), t.TempDir()
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
	var first, second llm.Request
	s := newSession(t, withDir(workspace), withConfig(cfg), withSteps(captureAppsRequest(&first), captureAppsRequest(&second)))
	if _, err := s.ProcessInput(tripwireCtx(t), "preview", nil); err != nil {
		t.Fatal(err)
	}
	parentApps := s.currentEnv().(*execenv.LocalExecutionEnvironment).AppsDir()
	requireAppsSurface(t, s, first, true) // sanity: the parent prompt names its own path
	s.Close()

	childID, err := ForkSession(state, s.id, 2, "forked task", "label")
	if err != nil {
		t.Fatal(err)
	}
	childMeta, err := schema.LoadSessionMeta(state, childID)
	if err != nil {
		t.Fatal(err)
	}
	r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), childMeta, RestoreSessionConfig{StateDir: state, Project: cfg.Project})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.ProcessInput(tripwireCtx(t), "continue", nil); err != nil {
		t.Fatal(err)
	}
	requireAppsSurface(t, r, second, true) // the child is fully eligible on its own
	childApps := r.currentEnv().(*execenv.LocalExecutionEnvironment).AppsDir()
	if childApps == "" || childApps == parentApps {
		t.Fatalf("child apps dir = %q, want the child's own, not the parent's %q", childApps, parentApps)
	}
	if text := requestAllText(second); !strings.Contains(text, childApps) || !strings.Contains(text, "building-html-apps") {
		t.Errorf("fork child request text lacks the child apps dir %q or building-html-apps", childApps)
	}
	if strings.Contains(requestAllText(second), parentApps) {
		t.Errorf("fork child request names the parent apps path %q; want only the child's %q", parentApps, childApps)
	}
}

func TestSessionAppsUnattendedResumeDropsRetainedDisclosure(t *testing.T) {
	t.Parallel()
	workspace, state := t.TempDir(), t.TempDir()
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
	var first, second llm.Request
	s := newSession(t, withDir(workspace), withConfig(cfg), withSteps(captureAppsRequest(&first), captureAppsRequest(&second)))
	s.envTracker.RequireFullInventory()
	if _, err := s.ProcessInput(tripwireCtx(t), "preview", nil); err != nil {
		t.Fatal(err)
	}
	requireAppsSurface(t, s, first, true)
	snap, err := s.snapshotDelegateContextWithWorkspace()
	if err != nil {
		t.Fatal(err)
	}
	inventory := false
	for _, e := range snap.entries {
		if e.Turn.Kind != schema.TurnEnvironment {
			continue
		}
		for _, p := range e.Turn.Message.Content {
			inventory = inventory || strings.Contains(p.Text, "display_html")
		}
	}
	if !inventory {
		t.Fatalf("inherited context %d entries lack a display_html environment turn", len(snap.entries))
	}
	s.Close()
	meta, err := schema.LoadSessionMeta(state, s.id)
	if err != nil {
		t.Fatal(err)
	}
	r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{StateDir: state, Project: cfg.Project, NonInteractiveLaunch: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.ProcessInput(tripwireCtx(t), "again", nil); err != nil {
		t.Fatal(err)
	}
	requireAppsSurface(t, r, second, false)
	var childRequest llm.Request
	child := newSession(t, withDir(workspace), withConfig(SessionConfig{StateDir: state, Project: cfg.Project,
		spawn: spawnConfig{parentSessionID: s.id, inheritedContext: snap.entries}}), withSteps(captureAppsRequest(&childRequest)))
	if _, err := child.ProcessInput(tripwireCtx(t), "child task", nil); err != nil {
		t.Fatal(err)
	}
	requireAppsSurface(t, child, childRequest, false)
}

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
	launch := conversation.PromptWithoutAppsDisclosure(s.cachedSystemPrompt, "")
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

func assertFailedInitReleasedApps(t *testing.T, env *execenv.LocalExecutionEnvironment, state, id string, err, want error) {
	t.Helper()
	defer env.CloseAppsDir()
	if !errors.Is(err, want) {
		t.Fatalf("constructor error = %v, want %v", err, want)
	}
	apps := filepath.Join(state, schema.SessionsSubdir, id, "apps")
	if writeErr := os.WriteFile(filepath.Join(apps, "probe.html"), []byte("probe"), 0o600); writeErr != nil {
		t.Fatalf("constructor never bound an authoring root at %s: %v", apps, writeErr)
	}
	if f, openErr := env.OpenHTMLApp("probe.html"); openErr == nil {
		f.Close()
		t.Errorf("failed constructor left the caller's env holding the pinned apps descriptor over %q", apps)
	}
}

func TestFailedNewSessionReleasesPinnedAppsDescriptor(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	want := errors.New("ownership refused")
	var sessionID string
	_, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), env, SessionConfig{
		StateDir: state,
		Project:  identifier.Project{ID: "project"},
		AcquireSessionOwnership: func(id string) error {
			sessionID = id
			return want
		},
	})
	assertFailedInitReleasedApps(t, env, state, sessionID, err, want)
}
func TestFailedRestoreReleasesPinnedAppsDescriptor(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	meta := schema.SessionMeta{ID: "02wMz5Txv1C3Hut0M8GCeB"}
	if err := schema.SaveSessionMeta(state, meta); err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	want := errors.New("injected restore failure")
	_, err := RestoreSessionFromMetaWithConfig(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), env, meta, RestoreSessionConfig{
		StateDir: state,
		Project:  identifier.Project{ID: "project"},
		testOnly: testConfig{sessionInitFault: func(point string) error {
			if point == "builtin_agents" {
				return want
			}
			return nil
		}},
	})
	assertFailedInitReleasedApps(t, env, state, meta.ID, err, want)
}

// defaultStateRootWithMode points the default state root at a fresh directory
// with mode, and returns it.
func defaultStateRootWithMode(t *testing.T, mode os.FileMode) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", home)
	root := filepath.Join(home, "evener")
	mkdirWithMode(t, root, mode)
	return root
}

func mkdirWithMode(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(dir, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
}

func TestSessionTightensTheDefaultStateRootAroundItsBucket(t *testing.T) {
	root := defaultStateRootWithMode(t, 0o755)
	bucket := filepath.Join(root, "projects", "project-0123456789")
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = bucket
	s := newSession(t, withDir(bucket), withConfig(cfg))
	id := s.ID()
	s.Close()
	assertDirMode(t, root, 0o700)

	mkdirWithMode(t, root, 0o755)
	restored := restoreQueuePersistTestSessionWith(t, bucket, id, RestoreSessionConfig{})
	defer restored.Close()
	assertDirMode(t, root, 0o700)
}

// Other accounts may read a state dir the user chose, so starting and resuming
// a session there leaves its mode alone.
func TestSessionKeepsTheModeOfAChosenStateDir(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "override-state")
	mkdirWithMode(t, dir, 0o755)
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = dir
	s := newSession(t, withDir(dir), withConfig(cfg))
	id := s.ID()
	s.Close()
	assertDirMode(t, dir, 0o755)

	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{})
	defer restored.Close()
	assertDirMode(t, dir, 0o755)
}

func TestNewSessionCreatesAMissingChosenStateDirOwnerOnly(t *testing.T) {
	t.Parallel()
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = filepath.Join(t.TempDir(), "override-state")
	s := newSession(t, withConfig(cfg))
	defer s.Close()
	assertDirMode(t, cfg.StateDir, 0o700)
}

// Native memory lives under the default state root whatever state dir the
// session keeps its transcript in, so a session with an explicit state dir
// tightens the default root too.
func TestSessionTightensTheDefaultStateRootItsMemoryLivesUnder(t *testing.T) {
	memoryRoot := defaultStateRootWithMode(t, 0o755)
	dir := t.TempDir()
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = dir
	cfg.MemoryStateRoot = memoryRoot
	s := newSession(t, withDir(dir), withConfig(cfg))
	id := s.ID()
	s.Close()
	assertDirMode(t, memoryRoot, 0o700)

	mkdirWithMode(t, memoryRoot, 0o755)
	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{MemoryStateRoot: memoryRoot})
	defer restored.Close()
	assertDirMode(t, memoryRoot, 0o700)
}

// A default state root whose mode cannot be changed leaves the session and its
// memory running.
func TestSessionKeepsMemoryWhenTheDefaultStateRootCannotBeTightened(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can change the probe directory's mode")
	}
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", home)
	memoryRoot := filepath.Join(home, "evener")
	// /usr belongs to uid 0 on every supported host.
	if err := os.Symlink("/usr", memoryRoot); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = dir
	cfg.MemoryStateRoot = memoryRoot
	s := newSession(t, withDir(dir), withConfig(cfg))
	id := s.ID()
	if memoryNamespaceUnavailable(&s.cfg) {
		t.Fatal("new session lost memory")
	}
	s.Close()

	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{MemoryStateRoot: memoryRoot})
	defer restored.Close()
	if memoryNamespaceUnavailable(&restored.cfg) {
		t.Fatal("restored session lost memory")
	}
}

func assertDirMode(t *testing.T, dir string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %#o, want %#o", dir, got, want)
	}
}

func TestUnpersistedSessionRemovesItsWorkDirOnClose(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	dir := schema.SessionWorkDir("", s.ID())
	if _, err := os.Stat(filepath.Join(dir, "jobs.jsonl")); err != nil {
		t.Fatalf("unpersisted session has no job journal in its work dir: %v", err)
	}
	s.Close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("work dir after close: stat error = %v, want not exist", err)
	}
}

// Round-6 regression for livelock mint hygiene (issue #5471's reporting PR,
// RoboRev finding 4): a construction that fails AFTER initSessionState —
// which minted the root's process livelock as its last step — must give the
// lock back in its failure cleanup, or the session that never came to life
// reads as live until the process exits. Both constructors are pinned
// through their existing late-failure path (an unknown context strategy
// fails after init), and the probe asserts the released state: the file
// exists (the mint created it) but nothing holds it.

// requireLivelockReleasedAfterFailedConstruction asserts the reporting
// contract's post-failure state: exists (the mint created the file) but not
// held (the failure cleanup released it), so a later probe answers
// dead-looking rather than false-live.

func requireLivelockReleasedAfterFailedConstruction(t *testing.T, stateDir, sid string) {
	t.Helper()
	held, exists, err := schema.SessionLivelockHeld(stateDir, sid)
	if err != nil {
		t.Fatalf("probe livelock for %s: %v", sid, err)
	}
	if !exists {
		t.Fatalf("livelock file for %s missing; the mint must have created it", sid)
	}
	if held {
		t.Fatal("a construction that failed after init left its minted livelock held: false-live evidence until process exit")
	}
}

// TestNewSessionFailureReleasesMintedLivelock: NewSession mints inside
// initSessionState and then fails on an unknown context strategy; the
// initComplete-guarded cleanup must release the livelock.
func TestNewSessionFailureReleasesMintedLivelock(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sid := identifier.MustNewSessionID()
	cfg := SessionConfig{StateDir: stateDir, ContextStrategy: "r6-bogus-strategy"}
	cfg.spawn.sessionID = sid

	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err == nil {
		sess.Close()
		t.Fatal("expected NewSession to fail on an unknown context strategy")
	}
	if sess != nil {
		t.Fatal("expected a nil session on error")
	}
	requireLivelockReleasedAfterFailedConstruction(t, stateDir, sid)
}

// TestRestoreSessionFailureReleasesMintedLivelock is the restore twin: the
// mint happens inside the restored root's initSessionState, and the
// restore-replay failure below it must release through the
// restoreComplete-guarded cleanup.
func TestRestoreSessionFailureReleasesMintedLivelock(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sid := identifier.MustNewSessionID()
	snap := SessionConfig{ContextStrategy: "r6-bogus-strategy"}.toSnapshot()
	meta := schema.SessionMeta{ID: sid, ProfileID: "openai", Model: "gpt-5.2", Config: snap}

	sess, err := RestoreSessionFromMetaWithConfig(
		w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err == nil {
		sess.Close()
		t.Fatal("expected the restore to fail on an unknown context strategy")
	}
	if sess != nil {
		t.Fatal("expected a nil session on error")
	}
	requireLivelockReleasedAfterFailedConstruction(t, stateDir, sid)
}
