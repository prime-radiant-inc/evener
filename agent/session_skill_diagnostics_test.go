package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/llm"
)

func TestInitPlugins_SkillCompatibilityWarningsAreInformational(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	pluginDir := makePluginDir(t, "compatibility-plugin")
	writeSkillMD(t, pluginDir, "advisory", "---\nname: advisory\ndescription: fixture\nallowed-tools: [read_file]\ncontext: fork\n---\nBODY\n")
	writeSkillMD(t, pluginDir, "invalid", "---\nname: invalid\ndescription: fixture\nuser-invocable: \"true\"\n---\nBODY\n")
	// A skill written from scratch without its opening delimiter is read
	// tolerantly; the recovery is advisory, not an error the user must act on.
	writeSkillMD(t, pluginDir, "recovered", "name: recovered\ndescription: fixture\n---\nBODY\n")

	warnings := sessionWarnings(t, pluginDir)
	counts := map[string]int{}
	for _, warning := range warnings {
		counts[warning.Code]++
	}
	if want := map[string]int{events.WarningCodePluginCompatibility: 3, "skill_diagnostic": 1}; !reflect.DeepEqual(counts, want) {
		t.Errorf("warning codes=%v want=%v", counts, want)
	}
}

func TestSkillDescriptionSessionJourney(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	initGitRepo(t, root)
	pluginDir := makePluginDir(t, "recovery-plugin")
	body := skillSelectionFixtureBody("COMPLETE_RECOVERY_752")
	sources := map[string]string{
		"recovered": "---\nname: recovered\ndescription: LEGACY: fixture\nuser-invocable: false\n---\n" + body,
		"broken":    "---\nname: broken\ndescription: [\n---\nBROKEN_752\n",
		"invalid":   "---\nname: invalid\ndescription: fixture\nuser-invocable: 'false'\n---\nINVALID_752\n",
		"healthy":   "---\nname: healthy\ndescription: fixture\n---\nHEALTHY_752\n",
	}
	for name, source := range sources {
		writeSkillMD(t, pluginDir, name, source)
	}
	writeSkillMD(t, root, "shadowed", "---\nname: recovery-plugin:healthy\ndescription: shadowed fixture\n---\nSHADOWED_752\n")
	adapter := newFakeAdapter("anthropic", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(useSkillCall("skill-752", "recovery-plugin:recovered"))
	}, func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-752", "DONE_752"))
	})
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, newAnthropicProfile("claude-test"), execenv.NewLocalExecutionEnvironment(root), SessionConfig{PluginDirs: []string{pluginDir}, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatal(err)
	}
	seen, stop := captureEvents(sess)
	t.Cleanup(stop)
	for _, name := range []string{"recovered", "healthy"} {
		d, err := sess.skills.ResolveExact("recovery-plugin:" + name)
		if err != nil || d.Unavailable || d.Meta.SkillFile != filepath.Join(pluginDir, "skills", name, "SKILL.md") {
			t.Fatalf("%s unavailable or wrong source: %+v err=%v", name, d, err)
		}
	}
	for _, name := range []string{"broken", "invalid"} {
		if d, err := sess.skills.ResolveExact("recovery-plugin:" + name); err == nil && !d.Unavailable {
			t.Fatalf("%s available: %+v", name, d)
		}
	}
	for _, d := range sess.skills.UserEntries() {
		if d.CatalogName == "recovery-plugin:recovered" {
			t.Fatal("user-invocable false advertised")
		}
	}
	categories := map[string]int{}
	for _, d := range sess.DetailedStatus().SkillDiagnostics {
		categories[d.Category]++
	}
	if want := map[string]int{"unquoted_description": 1, "invalid_frontmatter": 1, "invalid_control": 1, "collision": 1}; !reflect.DeepEqual(categories, want) {
		t.Fatalf("diagnostic categories=%v want=%v", categories, want)
	}
	input := "REQUEST_752: continue ordinary work"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
		t.Fatal(err)
	}
	stop()
	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("provider requests=%d want=2", len(requests))
	}
	userTexts := userMessageTexts(requests[0])
	if len(userTexts) == 0 || userTexts[len(userTexts)-1] != input {
		t.Fatalf("original input changed: %q", userTexts)
	}
	source := filepath.Join(pluginDir, "skills", "recovered", "SKILL.md")
	requireSingleEnvelope(t, requests[1], "recovery-plugin:recovered", body, source)
	if got := skillActivatedEventNames(*seen); !reflect.DeepEqual(got, []string{"recovery-plugin:recovered"}) {
		t.Fatalf("activation events=%v", got)
	}
	if hasEventKind(*seen, events.EventError) {
		t.Fatal("skill diagnostics emitted a session error")
	}
	counts := map[string]int{}
	var warnings []events.WarningData
	completed, preserved := false, false
	for _, ev := range *seen {
		switch d := ev.Data.(type) {
		case events.WarningData:
			warnings = append(warnings, d)
			counts[d.Code]++
			if d.Title == "" || d.Hint == "" {
				t.Errorf("warning lacks owner guidance: %+v", d)
			}
		case events.CommunicateData:
			completed = d.EndTurn && d.Message == "DONE_752"
		case events.UserInputData:
			preserved = d.Text == input
		}
	}
	if !completed || !preserved {
		t.Fatalf("completed=%v original input event=%v", completed, preserved)
	}
	// The collision diagnostic stays in DetailedStatus (checked above), but its
	// warning waits for an activation of the colliding name; this journey
	// activates a healthy skill instead, so only the two discovery warnings fire.
	if want := map[string]int{events.WarningCodePluginCompatibility: 1, "skill_diagnostic": 2, events.WarningCodeContextWindowAssumed: 1}; !reflect.DeepEqual(counts, want) {
		t.Errorf("warning codes=%v want=%v payloads=%+v", counts, want, warnings)
	}
	for name, want := range sources {
		got, err := os.ReadFile(filepath.Join(pluginDir, "skills", name, "SKILL.md"))
		if err != nil || string(got) != want {
			t.Errorf("%s source changed: err=%v", name, err)
		}
	}
}

const collisionSkillBody = "---\nname: dup\ndescription: fixture\n---\nBODY\n"

// newCollisionSession builds a session whose project skill "dup" shadows the
// user-config skill of the same name. It returns the catalog winner and the
// displaced source.
func newCollisionSession(t *testing.T) (*Session, string, string) {
	return newCollisionSessionWithWinnerBody(t, collisionSkillBody)
}

func newCollisionSessionWithWinnerBody(t *testing.T, winnerBody string) (*Session, string, string) {
	t.Helper()
	loserRoot := isolateSkillHomes(t)
	root := skillFixtureRoot(t)
	loser := writeSkillMD(t, loserRoot, "dup", collisionSkillBody)
	winner := writeSkillMD(t, root, "dup", winnerBody)
	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(root), SessionConfig{testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatal(err)
	}
	return sess, winner, loser
}

func requireSkillCollision(t *testing.T, sess *Session, name, winner, loser string) {
	t.Helper()
	diagnostics := sess.DetailedStatus().SkillDiagnostics
	for _, d := range diagnostics {
		if d.Category == "collision" && d.Name == name && d.Source == winner && d.OtherSource == loser {
			return
		}
	}
	t.Fatalf("missing %s collision for %q over %q: %+v", name, winner, loser, diagnostics)
}

func warningsForPaths(warnings []events.WarningData, paths ...string) []events.WarningData {
	var out []events.WarningData
	for _, w := range warnings {
		if w.Code != events.WarningCodeSkillDiagnostic {
			continue
		}
		for _, path := range paths {
			if strings.Contains(w.Message, path) {
				out = append(out, w)
				break
			}
		}
	}
	return out
}

func TestSkillCollision_StartupIsQuiet(t *testing.T) {
	sess, winner, loser := newCollisionSession(t)
	requireSkillCollision(t, sess, "dup", winner, loser)
	if got := warningsForPaths(drainWarnings(t, sess), winner); len(got) != 0 {
		t.Fatalf("session start emitted %d collision warnings, want none: %+v", len(got), got)
	}
}

func TestSkillCollision_WarnsOnceOnGenuineActivation(t *testing.T) {
	for _, route := range []string{"user_slash", "user_selection", "model_tool"} {
		t.Run(route, func(t *testing.T) {
			sess, winner, loser := newCollisionSession(t)
			for _, invocationID := range []string{"inv-1", "inv-2"} {
				batch, err := sess.prepareSkillActivations(context.Background(), []skillstate.Invocation{{
					Name:         "dup",
					Route:        route,
					InvocationID: invocationID,
				}})
				if err != nil || batch == nil || len(batch.Items) != 1 {
					t.Fatalf("prepare %s: batch=%+v err=%v", invocationID, batch, err)
				}
			}
			got := warningsForPaths(drainWarnings(t, sess), winner)
			if len(got) != 1 {
				t.Fatalf("activation route %s emitted %d collision warnings, want exactly 1: %+v", route, len(got), got)
			}
			if !strings.Contains(got[0].Message, loser) {
				t.Fatalf("collision warning does not name the displaced source %q: %+v", loser, got[0])
			}
		})
	}
}

func TestSkillCollision_BackgroundReloadDoesNotWarn(t *testing.T) {
	for _, route := range []string{"role_preload", "auto_disclosure"} {
		t.Run(route, func(t *testing.T) {
			sess, winner, _ := newCollisionSession(t)
			batch, err := sess.prepareSkillActivations(context.Background(), []skillstate.Invocation{{
				Name:         "dup",
				Route:        route,
				InvocationID: "inv-1",
			}})
			if err != nil || batch == nil || len(batch.Items) != 1 {
				t.Fatalf("%s: batch=%+v err=%v", route, batch, err)
			}
			if got := warningsForPaths(drainWarnings(t, sess), winner); len(got) != 0 {
				t.Fatalf("background %s emitted %d collision warnings, want none: %+v", route, len(got), got)
			}
		})
	}
}

func TestSkillCollision_SummarizesEveryShadowedSource(t *testing.T) {
	loserRoot := isolateSkillHomes(t)
	root := skillFixtureRoot(t)
	extra := t.TempDir()
	userLoser := writeSkillMD(t, loserRoot, "dup", collisionSkillBody)
	projectLoser := writeSkillMD(t, root, "dup", collisionSkillBody)
	winner := writeSkillMD(t, extra, "dup", collisionSkillBody)
	extraSkills := filepath.Join(extra, "skills")
	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(root), SessionConfig{SkillsDirs: []string{extraSkills}, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sess.prepareSkillActivations(context.Background(), []skillstate.Invocation{{
		Name:         "dup",
		Route:        "user_slash",
		InvocationID: "inv-1",
	}}); err != nil {
		t.Fatalf("activate: %v", err)
	}
	got := warningsForPaths(drainWarnings(t, sess), winner, userLoser, projectLoser)
	if len(got) != 1 {
		t.Fatalf("three-way collision emitted %d warnings, want one summary: %+v", len(got), got)
	}
	for _, path := range []string{winner, userLoser, projectLoser} {
		if !strings.Contains(got[0].Message, path) || !strings.Contains(got[0].Hint, path) {
			t.Fatalf("summary does not name %q in both fields: %+v", path, got[0])
		}
	}
}

func TestSkillCollision_WarnsWhenControlsDenyTheSelectedCopy(t *testing.T) {
	sess, winner, loser := newCollisionSessionWithWinnerBody(t, "---\nname: dup\ndescription: fixture\nuser-invocable: false\n---\nBODY\n")
	_, err := sess.prepareSkillActivations(context.Background(), []skillstate.Invocation{{
		Name:         "dup",
		Route:        "user_slash",
		InvocationID: "inv-1",
	}})
	var activationErr *skillActivationError
	if !errors.As(err, &activationErr) || activationErr.Code != "policy_denied" {
		t.Fatalf("prepare err = %v, want policy_denied", err)
	}
	got := warningsForPaths(drainWarnings(t, sess), winner)
	if len(got) != 1 {
		t.Fatalf("denied activation emitted %d collision warnings, want one: %+v", len(got), got)
	}
	if !strings.Contains(got[0].Message, loser) || !strings.Contains(got[0].Hint, loser) {
		t.Fatalf("collision warning does not name the shadowed user copy %q: %+v", loser, got[0])
	}
}

func TestSkillCatalogPluginStartupMetadataOnly(t *testing.T) {
	isolateSkillHomes(t)
	first, second := makePluginDir(t, "selected"), makePluginDir(t, "selected")
	for _, dir := range []string{first, second} {
		writeSkillMD(t, dir, "probe", "---\nname: probe\ndescription: fixture\n---\nPLUGIN_STARTUP_1\n")
	}
	if err := os.MkdirAll(filepath.Join(first, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first, "hooks", "hooks.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess, err := NewSession(llm.NewClient(), newAnthropicProfile("claude-test"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{PluginDirs: []string{first, second}, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	d, err := sess.skills.ResolveExact("selected:probe")
	if err != nil || d.Meta.SkillFile != filepath.Join(first, "skills", "probe", "SKILL.md") {
		t.Fatalf("startup source=%+v err=%v", d, err)
	}
	if len(sess.plugins) != 0 {
		t.Fatalf("malformed and reserved duplicate plugins loaded: %+v", sess.plugins)
	}
	requireSkillCollision(t, sess, "selected", first, second)
}

// TestSkillCollision_PluginManifestCollisionIsNotADisplacement covers two plugin
// dirs whose manifests share a name, beside a project skill of that same name.
// The manifest collision stays in the session's diagnostics and the duplicate
// plugin is still reported at startup, but activating the project skill must
// not claim it displaced either plugin: the collision was between the plugins.
func TestSkillCollision_PluginManifestCollisionIsNotADisplacement(t *testing.T) {
	isolateSkillHomes(t)
	root := skillFixtureRoot(t)
	writeSkillMD(t, root, "dup", collisionSkillBody)
	firstPlugin := makePluginDir(t, "dup")
	secondPlugin := makePluginDir(t, "dup")
	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(root), SessionConfig{
		PluginDirs: []string{firstPlugin, secondPlugin},
		testOnly:   testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatal(err)
	}

	requireSkillCollision(t, sess, "dup", firstPlugin, secondPlugin)

	for _, invocationID := range []string{"inv-1", "inv-2"} {
		batch, err := sess.prepareSkillActivations(context.Background(), []skillstate.Invocation{{
			Name:         "dup",
			Route:        "user_slash",
			InvocationID: invocationID,
		}})
		if err != nil || batch == nil || len(batch.Items) != 1 {
			t.Fatalf("prepare %s: batch=%+v err=%v", invocationID, batch, err)
		}
	}

	warnings := drainWarnings(t, sess)
	if got := warningsForPaths(warnings, firstPlugin, secondPlugin); len(got) != 0 {
		t.Fatalf("plugin manifest collision produced %d skill diagnostic warnings, want none: %+v", len(got), got)
	}
	duplicates := 0
	for _, w := range warnings {
		if w.PluginName == "dup" {
			duplicates++
		}
	}
	if duplicates != 1 {
		t.Fatalf("duplicate plugin warnings = %d, want 1: %+v", duplicates, warnings)
	}
}
