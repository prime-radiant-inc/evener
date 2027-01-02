package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
)

func writeSkillBodyFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "SKILL.md")
	if err := os.WriteFile(path, []byte("---\nname: simplify\ndescription: test\n---\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func drainSlashEvents(s *Session) []events.SessionEvent {
	var got []events.SessionEvent
	for {
		select {
		case ev := <-s.Events():
			got = append(got, ev)
		default:
			return got
		}
	}
}

func TestExpandSlashCommandStandaloneSkillResolution(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		skills     skill.Catalog
		want       string
		wantArgs   string
		wantOK     bool
		wantActive string
	}{
		{
			name:  "body and context",
			input: "/simplify this diff",
			skills: skill.Catalog{Entries: map[string]skill.Descriptor{
				"simplify": {CatalogName: "simplify", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{Name: "simplify", SkillFile: writeSkillBodyFile(t, "follow these steps")}},
			}},
			want:       "follow these steps",
			wantArgs:   "this diff",
			wantOK:     true,
			wantActive: "simplify",
		},
		{
			name:  "plugin qualified",
			input: "/plugin:simplify",
			skills: skill.Catalog{Entries: map[string]skill.Descriptor{
				"plugin:simplify": {CatalogName: "plugin:simplify", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{Name: "simplify", SkillFile: writeSkillBodyFile(t, "plugin steps")}},
			}},
			want:       "plugin steps",
			wantOK:     true,
			wantActive: "plugin:simplify",
		},
		{
			name:  "tabs and newlines around context",
			input: " \n/simplify \t this diff \n ",
			skills: skill.Catalog{Entries: map[string]skill.Descriptor{
				"simplify": {CatalogName: "simplify", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{Name: "simplify", SkillFile: writeSkillBodyFile(t, "follow these steps")}},
			}},
			want:       "follow these steps",
			wantArgs:   "this diff",
			wantOK:     true,
			wantActive: "simplify",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestSession(t)
			s.skills.SetDiscovery(tt.skills, nil)
			_ = drainSlashEvents(s)

			got := s.expandSlashCommand(context.Background(), tt.input)
			if got.Handled != tt.wantOK || got.Text != tt.input {
				t.Fatalf("expanded = %+v; want handled=%v with the original input preserved", got, tt.wantOK)
			}
			if tt.wantOK {
				// The skill route keeps the original text; the prepared batch
				// carries the complete loaded body, and the typed selection
				// records the canonical name. The activation event itself
				// belongs to final dispatch admission, not expansion.
				if got.Activations == nil || len(got.Activations.Items) != 1 {
					t.Fatalf("activations = %+v, want one prepared item", got.Activations)
				}
				item := got.Activations.Items[0]
				if item.Invocation.Name != tt.wantActive || item.Loaded.Body != tt.want {
					t.Fatalf("prepared = %q/%q, want %q with body %q", item.Invocation.Name, item.Loaded.Body, tt.wantActive, tt.want)
				}
				if got.Selection == nil || len(got.Selection.Names) != 1 || got.Selection.Names[0] != tt.wantActive {
					t.Fatalf("selection = %+v, want [%q]", got.Selection, tt.wantActive)
				}
				if got.Selection.Arguments != tt.wantArgs {
					t.Fatalf("selection arguments = %q, want %q", got.Selection.Arguments, tt.wantArgs)
				}
			}
			for _, ev := range drainSlashEvents(s) {
				if ev.Kind == events.EventSkillActivated {
					t.Fatal("expansion emitted a premature skill activation")
				}
			}
		})
	}
}

func TestExpandSlashCommandStandalonePreservesCommandPrecedence(t *testing.T) {
	s := newTestSession(t)
	s.skills.SetDiscovery(skill.Catalog{Entries: map[string]skill.Descriptor{
		"review": {CatalogName: "review", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{Name: "review", SkillFile: writeSkillBodyFile(t, "skill body")}},
	}}, nil)
	s.plugins.commands = map[string]plugin.Command{
		"review": {Name: "review", Body: "command $ARGUMENTS", Source: "project"},
	}
	_ = drainSlashEvents(s)

	got := s.expandSlashCommand(context.Background(), "/review diff")
	if !got.Handled || got.Text != "command diff" {
		t.Fatalf("expanded = %q, %v; want command expansion", got.Text, got.Handled)
	}
	if got.Selection != nil || got.Activations != nil {
		t.Fatal("command precedence produced skill route state")
	}
	for _, ev := range drainSlashEvents(s) {
		if ev.Kind == events.EventSkillActivated {
			t.Fatal("command precedence emitted a skill activation")
		}
	}
}

func TestExpandSlashCommandStandaloneUnknownAndAmbiguousFallThrough(t *testing.T) {
	tests := []struct {
		name      string
		skills    skill.Catalog
		input     string
		ambiguous bool
	}{
		{name: "unknown", skills: skill.Catalog{}, input: "/missing context"},
		{
			name: "ambiguous suffix",
			skills: skill.Catalog{Entries: map[string]skill.Descriptor{
				"one:review": {CatalogName: "one:review", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{Name: "review", SkillFile: writeSkillBodyFile(t, "one")}},
				"two:review": {CatalogName: "two:review", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{Name: "review", SkillFile: writeSkillBodyFile(t, "two")}},
			}},
			input:     "/review context",
			ambiguous: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestSession(t)
			s.skills.SetDiscovery(tt.skills, nil)
			_ = drainSlashEvents(s)
			got := s.expandSlashCommand(context.Background(), tt.input)
			if tt.ambiguous {
				// A known but ambiguous suffix is a visible failure reporting
				// candidates, never a chosen winner or silent ordinary chat.
				if !got.Handled || got.Err == nil || got.Text != tt.input {
					t.Fatalf("expanded = %+v; want a handled failure preserving input", got)
				}
			} else if got.Handled || got.Text != tt.input {
				t.Fatalf("expanded = %+v; want unchanged unhandled input", got)
			}
			for _, ev := range drainSlashEvents(s) {
				if ev.Kind == events.EventSkillActivated {
					t.Fatal("fall-through emitted a skill activation")
				}
			}
		})
	}
}

func TestExpandSlashCommandStandaloneBodyLoadFailureWarnsWithoutActivation(t *testing.T) {
	s := newTestSession(t)
	s.skills.SetDiscovery(skill.Catalog{Entries: map[string]skill.Descriptor{
		"simplify": {CatalogName: "simplify", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{Name: "simplify", SkillFile: filepath.Join(t.TempDir(), "missing", "SKILL.md")}},
	}}, nil)
	_ = drainSlashEvents(s)

	got := s.expandSlashCommand(context.Background(), "/simplify context")
	// A known but unreadable skill is a visible activation failure that keeps
	// the original input, never an ordinary-chat fall-through.
	if !got.Handled || got.Err == nil || got.Text != "/simplify context" {
		t.Fatalf("expanded = %+v; want a handled failure preserving input", got)
	}
	if got.Selection == nil || got.Selection.OriginalText != "/simplify context" || got.Selection.Arguments != "context" {
		t.Fatalf("failed selection lost the original input: %+v", got.Selection)
	}
	for _, ev := range drainSlashEvents(s) {
		if ev.Kind == events.EventSkillActivated {
			t.Fatal("failed skill load emitted an activation")
		}
	}
}

// writeEvenerwideCommandFile creates <workDir>/.evener/commands/<name>.md.
func writeEvenerwideCommandFile(t *testing.T, workDir, name, content string) {
	t.Helper()
	dir := filepath.Join(workDir, ".evener", "commands")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestEvenerwideCommand_LoadsWithNoPluginDirs(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	client := llm.NewClient()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	client.Register(adapter)
	workDir := t.TempDir()
	writeEvenerwideCommandFile(t, workDir, "review", "Review $ARGUMENTS")
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	cmd, err := plugin.ResolveCommand(sess.plugins.commands, "review")
	if err != nil || cmd.Source != "project" {
		t.Fatalf("pluginCommands = %v, want project command %q", sess.plugins.commands, "review")
	}
}

// TestEvenerwideCommand_HermeticHidesOperatorGlobal pins #3487 at the session
// level: with EVENER_NO_USER_SKILLS=1 (what the tool-fluency harness sets), a
// session must not pick up the operator's user-global commands, while commands
// its own fixture declares remain.
func TestEvenerwideCommand_HermeticHidesOperatorGlobal(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv(envvars.EVENERNoUserSkills.Name, "1")
	operatorDir := filepath.Join(xdg, "evener", "commands")
	if err := os.MkdirAll(operatorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(operatorDir, "operator-cmd.md"), []byte("operator body"), 0o644); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	writeEvenerwideCommandFile(t, workDir, "review", "project body")

	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") }))
	sess := newSession(t, withClient(client), withDir(workDir), withConfig(SessionConfig{}))
	t.Cleanup(sess.Close)
	if _, err := plugin.ResolveCommand(sess.plugins.commands, "operator-cmd"); err == nil {
		t.Errorf("operator user-global command reached a hermetic session: %v", sess.plugins.commands)
	}
	if cmd, err := plugin.ResolveCommand(sess.plugins.commands, "review"); err != nil || cmd.Source != "project" {
		t.Errorf("project command must remain; got %+v", cmd)
	}
}

func TestEvenerwideCommand_ShadowsPluginBareName(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	workDir := t.TempDir()
	writeEvenerwideCommandFile(t, workDir, "greet", "evener-wide body")
	pluginDir := writePluginCommand(t, "greeter", "greet", "plugin body")
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") }))
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		PluginDirs: []string{pluginDir},
		testOnly:   testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	bare, err := plugin.ResolveCommand(sess.plugins.commands, "greet")
	if err != nil || bare.Source == "plugin" {
		t.Errorf("bare /greet resolved to %+v, want the evener-wide command", bare)
	}
	qualified, err := plugin.ResolveCommand(sess.plugins.commands, "greeter:greet")
	if err != nil || qualified.Source != "plugin" {
		t.Errorf("/greeter:greet resolved to %+v, want the plugin command", qualified)
	}
}

func TestEvenerwideCommand_DiscoveryWarningsQueued(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	workDir := t.TempDir()
	writeEvenerwideCommandFile(t, workDir, "bad name", "body") // whitespace guard fires
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") }))
	sess := newSession(t, withClient(client), withDir(workDir), withConfig(SessionConfig{}))
	t.Cleanup(sess.Close)
	if len(sess.plugins.commands) != 0 {
		t.Errorf("pluginCommands = %v, want the guarded file skipped", sess.plugins.commands)
	}
	sess.Close()
	var warned bool
	for ev := range sess.Events() {
		if warning, ok := ev.Data.(events.WarningData); ok && warning.Title == "whitespace in command name" {
			warned = true
			break
		}
	}
	if !warned {
		t.Error("no discovery warning emitted; want the whitespace-guard warning")
	}
}

// writePluginCommand creates a plugin directory named pluginName with a single
// slash command file at commands/<cmdName>.md holding the given frontmatter+body
// content, and returns the plugin dir.
func writePluginCommand(t *testing.T, pluginName, cmdName, content string) string {
	t.Helper()
	dir := makePluginDir(t, pluginName)
	commandsDir := filepath.Join(dir, "commands")
	if err := os.MkdirAll(commandsDir, 0755); err != nil {
		t.Fatalf("mkdir commands: %v", err)
	}
	if err := os.WriteFile(filepath.Join(commandsDir, cmdName+".md"), []byte(content), 0644); err != nil {
		t.Fatalf("write command %s: %v", cmdName, err)
	}
	return dir
}

func newTestSessionWithPlugins(t *testing.T, pluginDirs ...string) (*Session, *fakeAdapter) {
	t.Helper()
	client := llm.NewClient()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("captured: " + req.Messages[len(req.Messages)-1].Text())
	})
	client.Register(adapter)
	workDir := t.TempDir()
	cfg := SessionConfig{PluginDirs: pluginDirs}
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, adapter
}

func TestExpandSlashCommand_PlainTextUnchanged(t *testing.T) {
	t.Parallel()
	sess, _ := newTestSessionWithPlugins(t)
	got := sess.expandSlashCommand(context.Background(), "just chatting, not a command")
	if got.Handled {
		t.Fatalf("expected unhandled for plain text, got %+v", got)
	}
	if got.Text != "just chatting, not a command" {
		t.Errorf("got %q, want input unchanged", got.Text)
	}
}

func TestExpandSlashCommand_UnknownCommandUnchanged(t *testing.T) {
	t.Parallel()
	dir := writePluginCommand(t, "greeter", "greet", "---\nname: greet\ndescription: greet\n---\nHi $ARGUMENTS")
	sess, _ := newTestSessionWithPlugins(t, dir)
	got := sess.expandSlashCommand(context.Background(), "/nonexistent some args")
	if got.Handled {
		t.Fatalf("expected unhandled for an unrecognized command, got %+v", got)
	}
	if got.Text != "/nonexistent some args" {
		t.Errorf("got %q, want input unchanged", got.Text)
	}
}

func TestExpandSlashCommand_AmbiguousPluginCommandReportsFailure(t *testing.T) {
	t.Parallel()
	one := writePluginCommand(t, "one", "greet", "---\nname: greet\ndescription: greet\n---\nOne $ARGUMENTS")
	two := writePluginCommand(t, "two", "greet", "---\nname: greet\ndescription: greet\n---\nTwo $ARGUMENTS")
	sess, _ := newTestSessionWithPlugins(t, one, two)
	got := sess.expandSlashCommand(context.Background(), "/greet world")
	if !got.Handled || !errors.Is(got.Err, plugin.ErrAmbiguousCommand) || got.Text != "/greet world" {
		t.Fatalf("expanded = %+v; want a handled ambiguity failure preserving input", got)
	}
	qualified := sess.expandSlashCommand(context.Background(), "/one:greet world")
	if !qualified.Handled || qualified.Err != nil || !strings.Contains(qualified.Text, "One") {
		t.Fatalf("qualified expansion = %+v; want plugin one's expansion", qualified)
	}
}

func TestExpandSlashCommand_BareSlashUnchanged(t *testing.T) {
	t.Parallel()
	sess, _ := newTestSessionWithPlugins(t)
	got := sess.expandSlashCommand(context.Background(), "/")
	if got.Handled {
		t.Fatalf("expected unhandled for a bare slash, got %+v", got)
	}
	if got.Text != "/" {
		t.Errorf("got %q, want input unchanged", got.Text)
	}
}

func TestExpandSlashCommand_ExpandsKnownCommand(t *testing.T) {
	t.Parallel()
	dir := writePluginCommand(t, "greeter", "greet", "---\nname: greet\ndescription: greet\n---\nHi $ARGUMENTS")
	sess, _ := newTestSessionWithPlugins(t, dir)
	got := sess.expandSlashCommand(context.Background(), "/greet world")
	if !got.Handled {
		t.Fatal("expected handled for a recognized command")
	}
	if got.Text != "Hi world" {
		t.Errorf("got %q, want %q", got.Text, "Hi world")
	}
}

// execRecordingEnv wraps a local execution environment and records
// ExecCommand calls, so tests can assert a !` span never executed.
// probeCapabilities legitimately calls ExecCommand from two goroutines at
// once (its git probe and tool probe run concurrently by design), so calls
// is an atomic counter rather than a plain int.
type execRecordingEnv struct {
	execenv.ExecutionEnvironment
	calls atomic.Int64
}

func (e *execRecordingEnv) ExecCommand(ctx context.Context, command string, timeoutMs int, dir string, env map[string]string) (execenv.ExecResult, error) {
	e.calls.Add(1)
	return e.ExecutionEnvironment.ExecCommand(ctx, command, timeoutMs, dir, env)
}

func TestExpandSlashCommand_EvenerwideDoesNotExecute(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") }))
	workDir := t.TempDir()
	writeEvenerwideCommandFile(t, workDir, "deploy", "Deploying !`touch SHOULD_NOT_EXIST` for $1")
	env := &execRecordingEnv{ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(workDir)}
	sess := newSession(t, withClient(client), withEnv(env), withConfig(SessionConfig{}))
	t.Cleanup(sess.Close)
	// NewSession may inspect the workspace through ExecCommand; only calls
	// made while expanding the slash command are relevant to this assertion.
	env.calls.Store(0)

	got := sess.expandSlashCommand(context.Background(), "/deploy v2")
	if !got.Handled {
		t.Fatal("expected handled for a evener-wide command")
	}
	if calls := env.calls.Load(); calls != 0 {
		t.Errorf("ExecCommand called %d times; evener-wide expansion must never execute", calls)
	}
	if !strings.Contains(got.Text, "!`touch SHOULD_NOT_EXIST`") || !strings.Contains(got.Text, "for v2") {
		t.Errorf("expanded %q, want the !` span kept as text with $1 substituted", got.Text)
	}
	if _, statErr := os.Stat(filepath.Join(workDir, "SHOULD_NOT_EXIST")); !os.IsNotExist(statErr) {
		t.Error("the !` span executed: SHOULD_NOT_EXIST exists")
	}
}

// TestExpandSlashCommand_ExpandErrorEmitsWarning proves an Expand failure is
// surfaced to the user instead of being silently swallowed. command.Expand's
// only error path is ctx already being done at entry (every per-token
// failure — a failing !`cmd`, a missing @file — degrades to inline text
// instead), so an already-canceled context is what reliably reproduces it
// here. The command must still fall back to submitting the literal input
// (ok=false) — "surface it" means "stop being silent about it", not "block
// the input" — but now with a warning naming the failed command.
func TestExpandSlashCommand_ExpandErrorEmitsWarning(t *testing.T) {
	t.Parallel()
	dir := writePluginCommand(t, "greeter", "greet", "---\nname: greet\ndescription: greet\n---\nHi $ARGUMENTS")
	sess, _ := newTestSessionWithPlugins(t, dir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	got := sess.expandSlashCommand(ctx, "/greet world")
	if got.Handled {
		t.Fatalf("expected unhandled when Expand errors, got %+v", got)
	}
	if got.Text != "/greet world" {
		t.Errorf("got %q, want the literal input preserved as fallback", got.Text)
	}

	sess.Close()
	var warned bool
	for ev := range sess.Events() {
		if w, isWarning := ev.Data.(events.WarningData); isWarning && strings.Contains(w.Message, "greet") {
			warned = true
		}
	}
	if !warned {
		t.Fatal("expected an EventWarning naming the failed command when Expand errors")
	}
}

func TestExpandSlashCommand_QualifiedNameExpands(t *testing.T) {
	t.Parallel()
	dir := writePluginCommand(t, "greeter", "greet", "---\nname: greet\ndescription: greet\n---\nHi $ARGUMENTS")
	sess, _ := newTestSessionWithPlugins(t, dir)
	got := sess.expandSlashCommand(context.Background(), "/greeter:greet world")
	if !got.Handled {
		t.Fatal("expected handled for a fully-qualified command name")
	}
	if got.Text != "Hi world" {
		t.Errorf("got %q, want %q", got.Text, "Hi world")
	}
}

// TestProcessOneInput_SlashCommandExpandsForUserInput proves the interception
// wired into processOneInput actually reaches the model: the fake adapter
// receives the EXPANDED body, not the literal "/greet world" the user typed.
func TestProcessOneInput_SlashCommandExpandsForUserInput(t *testing.T) {
	t.Parallel()
	dir := writePluginCommand(t, "greeter", "greet", "---\nname: greet\ndescription: greet\n---\nHi $ARGUMENTS")
	sess, adapter := newTestSessionWithPlugins(t, dir)

	if _, err := sess.ProcessInput(context.Background(), "/greet world", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected at least one request to the model")
	}
	last := reqs[len(reqs)-1]
	if len(last.Messages) == 0 {
		t.Fatal("expected at least one message in the request")
	}
	gotText := last.Messages[len(last.Messages)-1].Text()
	if !strings.Contains(gotText, "Hi world") {
		t.Errorf("last message text = %q, want it to contain the expanded %q", gotText, "Hi world")
	}
	if strings.Contains(gotText, "/greet") {
		t.Errorf("last message text = %q, should not contain the literal slash command", gotText)
	}
}

// TestProcessOneInput_ContinuationDoesNotExpandSlashCommand proves the
// interception is gated on EntryUserInput: a system-framed continuation whose
// text happens to start with "/" is delivered to the model verbatim, not
// expanded as a plugin command.
func TestProcessOneInput_ContinuationDoesNotExpandSlashCommand(t *testing.T) {
	t.Parallel()
	dir := writePluginCommand(t, "greeter", "greet", "---\nname: greet\ndescription: greet\n---\nHi $ARGUMENTS")
	sess, adapter := newTestSessionWithPlugins(t, dir)

	_, _, err := sess.processOneInput(context.Background(), "/greet world", nil, EntryContinuation, nil)
	if err != nil {
		t.Fatalf("processOneInput: %v", err)
	}

	reqs := adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected at least one request to the model")
	}
	last := reqs[len(reqs)-1]
	gotText := last.Messages[len(last.Messages)-1].Text()
	if !strings.Contains(gotText, "/greet world") {
		t.Errorf("last message text = %q, want the literal unexpanded continuation text", gotText)
	}
}

// --- Resume fail-soft (broken/duplicate plugin dirs must not brick NewSession) ---

// TestInitPlugins_BrokenPluginDirSkippedWithWarning proves a broken plugin dir
// in PluginDirs (e.g. a stale/edited dir named by a resumed session's
// persisted config, or any directly-constructed SessionConfig) no longer
// aborts NewSession/resume: the offender is skipped and a warning is queued
// instead of the whole session failing to start.
func TestInitPlugins_BrokenPluginDirSkippedWithWarning(t *testing.T) {
	t.Parallel()
	brokenDir := t.TempDir() // no .claude-plugin/plugin.json at all: Load fails.

	warnings := sessionWarnings(t, brokenDir)

	var found *string
	for i := range warnings {
		if warnings[i].Title == "broken plugin skipped" && strings.Contains(warnings[i].Message, brokenDir) {
			found = &warnings[i].Message
			break
		}
	}
	if found == nil {
		t.Fatalf("expected a warning naming the broken plugin dir %q; got %+v", brokenDir, warnings)
	}
}

// TestInitPlugins_DuplicatePluginNameSkippedWithWarning proves two plugin dirs
// sharing the same manifest name no longer abort NewSession: the second is
// skipped with a warning and the first's components still load.
func TestInitPlugins_DuplicatePluginNameSkippedWithWarning(t *testing.T) {
	t.Parallel()
	dir1 := makePluginDir(t, "same-name")
	dir2 := makePluginDir(t, "same-name")

	warnings := sessionWarnings(t, dir1, dir2)

	var found bool
	for _, w := range warnings {
		if w.Title == "duplicate plugin skipped" && w.PluginName == "same-name" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected a duplicate-plugin warning naming %q; got %+v", "same-name", warnings)
	}
}

// TestInitPlugins_BrokenPluginDoesNotBlockHealthyPlugins proves a broken dir
// alongside a healthy one still lets the healthy plugin's components load.
func TestInitPlugins_BrokenPluginDoesNotBlockHealthyPlugins(t *testing.T) {
	t.Parallel()
	brokenDir := t.TempDir()
	healthyDir := makePluginDir(t, "healthy-plugin")
	skillDir := filepath.Join(healthyDir, "skills", "my-skill")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: my-skill\ndescription: test\n---\nbody"), 0644); err != nil {
		t.Fatal(err)
	}

	client := llm.NewClient()
	workDir := t.TempDir()
	cfg := SessionConfig{PluginDirs: []string{brokenDir, healthyDir}}
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if _, ok := sess.skills.Catalog().Entries["healthy-plugin:my-skill"]; !ok {
		t.Errorf("expected healthy-plugin's skill to load despite the broken dir, got skills: %v", keys(sess.skills.Catalog().Entries))
	}
}

// --- §14 greenfield: model/allowed-tools are parsed but not enforced ---

func TestInitPlugins_CommandModelOverrideWarnsUnenforced(t *testing.T) {
	t.Parallel()
	dir := writePluginCommand(t, "model-plugin", "special", "---\nname: special\ndescription: d\nmodel: opus\n---\nBody")

	warnings := sessionWarnings(t, dir)

	var found bool
	for _, w := range warnings {
		if w.Title == "unenforced command override" && w.PluginName == "model-plugin" && strings.Contains(w.Message, "model") {
			found = true
			if w.Code != events.WarningCodePluginCompatibility {
				t.Errorf("unenforced-model-override warning code = %q, want %q", w.Code, events.WarningCodePluginCompatibility)
			}
		}
	}
	if !found {
		t.Fatalf("expected an unenforced-model-override warning; got %+v", warnings)
	}
}

func TestInitPlugins_CommandAllowedToolsWarnsUnenforced(t *testing.T) {
	t.Parallel()
	dir := writePluginCommand(t, "tools-plugin", "special", "---\nname: special\ndescription: d\nallowed-tools:\n  - Bash\n---\nBody")

	warnings := sessionWarnings(t, dir)

	var found bool
	for _, w := range warnings {
		if w.Title == "unenforced command override" && w.PluginName == "tools-plugin" && strings.Contains(w.Message, "allowed-tools") {
			found = true
			if w.Code != events.WarningCodePluginCompatibility {
				t.Errorf("unenforced-allowed-tools warning code = %q, want %q", w.Code, events.WarningCodePluginCompatibility)
			}
		}
	}
	if !found {
		t.Fatalf("expected an unenforced-allowed-tools warning; got %+v", warnings)
	}
}

func TestInitPlugins_CommandWithoutOverridesNoWarning(t *testing.T) {
	t.Parallel()
	dir := writePluginCommand(t, "plain-plugin", "plain", "---\nname: plain\ndescription: d\n---\nBody")

	warnings := sessionWarnings(t, dir)

	for _, w := range warnings {
		if w.PluginName == "plain-plugin" {
			t.Fatalf("expected no warning for a command with no model/allowed-tools override; got %+v", w)
		}
	}
}

// commandScriptedAdapter returns the scripted provider used by the command
// selection and preparation journeys.
func commandScriptedAdapter() *agenttest.ScriptedAdapter {
	return &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
}

// newCommandSession starts a real session over root against the scripted
// command provider. The returned stop closes the session and drains events.
func newCommandSession(t *testing.T, root string, cfg SessionConfig) (*Session, *agenttest.ScriptedAdapter, func()) {
	t.Helper()
	adapter := commandScriptedAdapter()
	s := newSession(t, withAdapter(adapter), withDir(root), withProfile(newAnthropicProfile("claude-test")), withConfig(cfg))
	_, stop := captureEvents(s)
	return s, adapter, stop
}

func commandPreparationSession(t *testing.T, root, pluginDir string) (*Session, *agenttest.ScriptedAdapter) {
	t.Helper()
	s, adapter, stop := newCommandSession(t, root, SessionConfig{StateDir: root, PluginDirs: []string{pluginDir}})
	t.Cleanup(stop)
	return s, adapter
}

func acceptedCommandPreparation(t *testing.T, s *Session, id, original string, names ...string) queuedInput {
	t.Helper()
	input := []appwire.InputItem{{Type: "text", Text: original}}
	for _, name := range names {
		input = append(input, appwire.InputItem{Type: "command", Name: name})
	}
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: id, Input: input}); err != nil {
		t.Fatal(err)
	}
	for _, entry := range s.clientMutations.Snapshot().InputQueue {
		if entry.ClientMutationID == id {
			queued := queuedInputFromClientMutation(entry)
			queued.ClientMutationID = entry.ClientMutationID
			return queued
		}
	}
	t.Fatal("accepted input missing")
	return queuedInput{}
}

func assertCommandEffect(t *testing.T, root, file, want string) {
	t.Helper()
	actual, err := os.ReadFile(filepath.Join(root, file))
	if err != nil || string(actual) != want {
		t.Fatalf("%s effect=%q err=%v, want %q", file, actual, err, want)
	}
}

// writePluginCommandFile adds one command file to an existing plugin
// directory.
func writePluginCommandFile(t *testing.T, pluginDir, cmdName, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(pluginDir, "commands", cmdName+".md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func acceptDrainAsSteer(t *testing.T, s *Session, id string) error {
	t.Helper()
	queue, _ := s.ClientMutationProjection()
	_, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: id, ExpectedQueueRevision: queue.Revision})
	return err
}

// failOnEffectSnapshotWrite runs onFail on the at-th durable snapshot rename,
// counting from one, and lets earlier writes through.
func failOnEffectSnapshotWrite(s *Session, at int, onFail func() error) {
	writes := 0
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		writes++
		if writes == at {
			return onFail()
		}
		return nil
	}
}

// restoreCommandSession reopens a session from disk and registers its cleanup.
func restoreCommandSession(t *testing.T, root, id string, adapter llm.ProviderAdapter) *Session {
	t.Helper()
	restored := restoreSkillSelectionDiskSession(t, root, id, adapter)
	t.Cleanup(restored.Close)
	return restored
}

func TestClientMutationCommandPreparationStartAndSteerRetry(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"start/environment", "start/user", "steer", "drain"} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			pluginDir := writePluginCommand(t, "pkg", "probe", "PREPARED_ROUTE_318 !`printf x >> invoked`")
			s, adapter := commandPreparationSession(t, root, pluginDir)
			const original = "ORIGINAL_ROUTE_318 /pkg:probe prose"
			input := []appwire.InputItem{{Type: "text", Text: original}, {Type: "command", Name: "pkg:probe"}}
			id := "route-318"
			var err error
			switch route {
			case "start/environment", "start/user":
				_, err = s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: id, Input: input})
			case "steer":
				_, err = s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: id, Input: input})
			case "drain":
				acceptedCommandPreparation(t, s, "source-318", original, "pkg:probe")
				err = acceptDrainAsSteer(t, s, id)
			}
			if err != nil {
				t.Fatal(err)
			}
			if route == "start/user" {
				if err := s.maybeAppendEnvironmentContext(); err != nil {
					t.Fatal(err)
				}
			}
			fs := attachEnvironmentFailureFS(t, s)
			failure := errors.New("zero-byte selected input transcript failure")
			fs.mu.Lock()
			fs.writeFailure = failure
			fs.mu.Unlock()
			if strings.HasPrefix(route, "start/") {
				if _, _, err := s.ProcessClientMutationStart(context.Background(), nil); !errors.Is(err, failure) {
					t.Fatalf("initial admission: %v", err)
				}
			} else if s.injectDrainedSteering() {
				t.Fatal("failed steering append reported delivery")
			}
			assertCommandEffect(t, root, "invoked", "x")
			if len(adapter.Requests()) != 0 {
				t.Fatal("failed input dispatched")
			}
			delete(s.plugins.commands, "pkg:probe")
			if strings.HasPrefix(route, "start/") {
				if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
					t.Fatalf("retry ran=%v err=%v", ran, err)
				}
			} else if _, err := s.ProcessInput(context.Background(), "CARRIER_ROUTE_318", nil); err != nil {
				t.Fatal(err)
			}
			assertCommandEffect(t, root, "invoked", "x")
			kind := schema.TurnUserInput
			if !strings.HasPrefix(route, "start/") {
				kind = schema.TurnSteering
			}
			turn := findClientMutationTurn(s, id, kind)
			if turn == nil || turn.CommandInput == nil || turn.CommandInput.OriginalText != original || !strings.Contains(turn.Message.Text(), "PREPARED_ROUTE_318") {
				t.Fatalf("retry lost prepared body/prompt: %+v", turn)
			}
		})
	}
}

func TestClientMutationCommandPreparationPartialRetry(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pluginDir := writePluginCommand(t, "pkg", "first", "FIRST_BODY_318 !`printf x >> first-invoked`")
	writePluginCommandFile(t, pluginDir, "second", "SECOND_BODY_318 !`printf x >> second-invoked`")
	s, _ := commandPreparationSession(t, root, pluginDir)
	queued := acceptedCommandPreparation(t, s, "partial-318", "PARTIAL_ORIGINAL_318", "pkg:first", "pkg:second", "pkg:first")
	ctx := withQueuedClientMutation(context.Background(), queued)
	failure := errors.New("second preparation intent cannot persist")
	failOnEffectSnapshotWrite(s, 3, func() error { return failure })
	if _, err := s.prepareSelectedCommands(ctx, queued.CommandNames); !errors.Is(err, failure) {
		t.Fatalf("partial error=%v", err)
	}
	s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	assertCommandEffect(t, root, "first-invoked", "x")
	if _, err := os.Stat(filepath.Join(root, "second-invoked")); !os.IsNotExist(err) {
		t.Fatalf("second executed before intent persisted: %v", err)
	}
	bodies, err := s.prepareSelectedCommands(ctx, queued.CommandNames)
	if err != nil || len(bodies) != 2 || !strings.Contains(bodies[0], "FIRST_BODY_318") || !strings.Contains(bodies[1], "SECOND_BODY_318") {
		t.Fatalf("partial retry bodies=%q err=%v", bodies, err)
	}
	assertCommandEffect(t, root, "first-invoked", "x")
	assertCommandEffect(t, root, "second-invoked", "x")
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("consume prepared input: ran=%v err=%v", ran, err)
	}
	assertCommandEffect(t, root, "first-invoked", "x")
	assertCommandEffect(t, root, "second-invoked", "x")
}

func TestClientMutationCommandPreparationUncertainTransform(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"drain/completed-first", "drain/uncertain-first", "promote"} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			pluginDir := writePluginCommand(t, "pkg", "probe", "UNCERTAIN_BODY_318 !`printf x >> invoked`")
			s, adapter := commandPreparationSession(t, root, pluginDir)
			completed := queuedInput{}
			uncertain := queuedInput{}
			if route == "drain/uncertain-first" {
				uncertain = acceptedCommandPreparation(t, s, "uncertain-318", "UNCERTAIN_ORIGINAL_318", "pkg:probe", "pkg:probe")
				completed = acceptedCommandPreparation(t, s, "completed-318", "COMPLETED_ORIGINAL_318", "pkg:probe")
			} else {
				completed = acceptedCommandPreparation(t, s, "completed-318", "COMPLETED_ORIGINAL_318", "pkg:probe")
				uncertain = acceptedCommandPreparation(t, s, "uncertain-318", "UNCERTAIN_ORIGINAL_318", "pkg:probe", "pkg:probe")
			}
			if _, err := s.prepareSelectedCommands(withQueuedClientMutation(context.Background(), completed), completed.CommandNames); err != nil {
				t.Fatal(err)
			}
			failure := errors.New("shell effects happened, completion save failed")
			failOnEffectSnapshotWrite(s, 2, func() error { return failure })
			if _, err := s.prepareSelectedCommands(withQueuedClientMutation(context.Background(), uncertain), uncertain.CommandNames); !errors.Is(err, failure) {
				t.Fatalf("uncertain completion error=%v", err)
			}
			s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
			assertCommandEffect(t, root, "invoked", "xx")
			id := "transformed-318"
			if route == "promote" {
				if _, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: id, Index: 1}); err != nil {
					t.Fatal(err)
				}
			} else if err := acceptDrainAsSteer(t, s, id); err != nil {
				t.Fatal(err)
			}
			if s.injectDrainedSteering() {
				t.Fatal("uncertain transformed input delivered")
			}
			if len(adapter.Requests()) != 0 {
				t.Fatal("uncertain input dispatched")
			}
			assertCommandEffect(t, root, "invoked", "xx")
			turn := findClientMutationTurn(s, id, schema.TurnFailure)
			if turn == nil || turn.CommandInput == nil || !strings.Contains(turn.CommandInput.OriginalText, "UNCERTAIN_ORIGINAL_318") || !slices.Contains(turn.CommandInput.Names, "pkg:probe") || turn.Error == nil || !strings.Contains(turn.Error.Message, "uncertain") {
				t.Fatalf("uncertainty/original input lost: %+v", turn)
			}
			if route != "promote" && !strings.Contains(turn.CommandInput.OriginalText, "COMPLETED_ORIGINAL_318") {
				t.Fatalf("drain discarded completed source prompt: %+v", turn.CommandInput)
			}
			if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "healthy-318", Input: []appwire.InputItem{{Type: "text", Text: "HEALTHY_ORIGINAL_318"}}}); err != nil {
				t.Fatal(err)
			}
			runServeProbes(t, s)
			if findClientMutationTurn(s, "healthy-318", schema.TurnUserInput) == nil || len(adapter.Requests()) == 0 {
				t.Fatal("uncertain input blocked healthy input")
			}
			assertCommandEffect(t, root, "invoked", "xx")
		})
	}
}

func TestClientMutationCommandPreparationInterruptedRestore(t *testing.T) {
	t.Parallel()
	for _, interruption := range []string{"between-commands", "completion-save"} {
		t.Run(interruption, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			pluginDir := writePluginCommand(t, "pkg", "first", "FIRST_RESTORE_318 !`printf x >> first-invoked`")
			writePluginCommandFile(t, pluginDir, "second", "SECOND_RESTORE_318 !`printf x >> second-invoked`")
			s, adapter := commandPreparationSession(t, root, pluginDir)
			queued := acceptedCommandPreparation(t, s, "interrupted-318", "INTERRUPTED_ORIGINAL_318", "pkg:first", "pkg:second")
			ctx, cancel := context.WithCancel(withQueuedClientMutation(context.Background(), queued))
			defer cancel()
			failure := errors.New("completion snapshot did not commit")
			failOnEffectSnapshotWrite(s, 2, func() error {
				if interruption == "between-commands" {
					cancel()
					return nil
				}
				return failure
			})
			_, err := s.prepareSelectedCommands(ctx, queued.CommandNames)
			if interruption == "between-commands" && !errors.Is(err, context.Canceled) || interruption == "completion-save" && !errors.Is(err, failure) {
				t.Fatalf("interrupted preparation: %v", err)
			}
			assertCommandEffect(t, root, "first-invoked", "x")
			if _, err := os.Stat(filepath.Join(root, "second-invoked")); !os.IsNotExist(err) {
				t.Fatalf("interrupted preparation executed second command: %v", err)
			}
			s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
			id := s.ID()
			s.Close()
			restored := restoreCommandSession(t, root, id, adapter)
			_, stop := captureEvents(restored)
			defer stop()
			if _, ran, err := restored.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
				t.Fatalf("restore consumption: ran=%v err=%v", ran, err)
			}
			assertCommandEffect(t, root, "first-invoked", "x")
			turn := findClientMutationTurn(restored, "interrupted-318", schema.TurnUserInput)
			if turn == nil || turn.CommandInput == nil || turn.CommandInput.OriginalText != queued.Text || !slices.Equal(turn.CommandInput.Names, queued.CommandNames) {
				t.Fatalf("restored original input/selections lost: %+v", turn)
			}
			if interruption == "between-commands" {
				assertCommandEffect(t, root, "second-invoked", "x")
				if !strings.Contains(turn.Message.Text(), "FIRST_RESTORE_318") || !strings.Contains(turn.Message.Text(), "SECOND_RESTORE_318") {
					t.Fatalf("partial completed bytes missing: %+v", turn.Message)
				}
			} else {
				var failureTurn *schema.Turn
				restored.mu.Lock()
				for _, candidate := range restored.history {
					if candidate.Kind == schema.TurnFailure && candidate.Error != nil && strings.Contains(candidate.Error.Message, "uncertain") {
						failureTurn = &candidate
					}
				}
				restored.mu.Unlock()
				if failureTurn == nil || failureTurn.Error == nil || !strings.Contains(failureTurn.Error.Message, "uncertain") || len(adapter.Requests()) != 0 {
					t.Fatalf("restored uncertain result not visible or dispatched: turn=%+v requests=%d", failureTurn, len(adapter.Requests()))
				}
				if _, err := os.Stat(filepath.Join(root, "second-invoked")); !os.IsNotExist(err) {
					t.Fatalf("uncertain input continued effects: %v", err)
				}
				if _, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "healthy-restored-318", Input: []appwire.InputItem{{Type: "text", Text: "HEALTHY_RESTORED_318"}}}); err != nil {
					t.Fatal(err)
				}
				if _, ran, err := restored.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran || len(adapter.Requests()) == 0 {
					t.Fatalf("healthy restored input: ran=%v err=%v requests=%d", ran, err, len(adapter.Requests()))
				}
			}
		})
	}
}

func TestClientMutationCommandPreparationCanceledShell(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pluginDir := writePluginCommand(t, "pkg", "probe", "!`printf x >> invoked; printf PARTIAL_STDOUT_318; sleep 10`")
	s, adapter := commandPreparationSession(t, root, pluginDir)
	queued := acceptedCommandPreparation(t, s, "canceled-shell-318", "CANCELED_ORIGINAL_318", "pkg:probe")
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	if err := watcher.Add(root); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(withQueuedClientMutation(context.Background(), queued), 5*time.Second)
	defer cancel()
	observed := make(chan bool, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				observed <- false
				return
			case <-watcher.Errors:
				cancel()
				observed <- false
				return
			case <-watcher.Events:
				if data, err := os.ReadFile(filepath.Join(root, "invoked")); err == nil && string(data) == "x" {
					cancel()
					observed <- true
					return
				}
			}
		}
	}()
	if _, err := s.prepareSelectedCommands(ctx, queued.CommandNames); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled expansion accepted partial output: %v", err)
	}
	if !<-observed {
		t.Fatal("shell did not reach its external effect before cancellation")
	}
	assertCommandEffect(t, root, "invoked", "x")
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("uncertain retry: ran=%v err=%v", ran, err)
	}
	assertCommandEffect(t, root, "invoked", "x")
	if len(adapter.Requests()) != 0 {
		t.Fatal("canceled shell's partial output dispatched")
	}
	turn := findClientMutationTurn(s, "canceled-shell-318", schema.TurnUserInput)
	if turn == nil || turn.CommandInput == nil || turn.CommandInput.OriginalText != queued.Text || strings.Contains(turn.Message.Text(), "PARTIAL_STDOUT_318") {
		t.Fatalf("canceled input lost prompt or delivered partial body: %+v", turn)
	}
}

func TestClientMutationCommandPreparationAdmissionRetry(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"environment", "user"} {
		for _, retry := range []string{"queue", "restore", "promote", "drain"} {
			t.Run(boundary+"/"+retry, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				pluginDir := writePluginCommand(t, "pkg", "probe", "BODY_PINNED_318 !`printf x >> invoked; printf OUTPUT_PINNED_318`")
				s, adapter, stop := newCommandSession(t, root, SessionConfig{StateDir: root, PluginDirs: []string{pluginDir}})
				defer stop()
				const original = "ORIGINAL_RETRY_318 /pkg:probe prose"
				if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "retry-318", Input: []appwire.InputItem{{Type: "text", Text: original}, {Type: "command", Name: "pkg:probe"}, {Type: "command", Name: "pkg:probe"}}}); err != nil {
					t.Fatal(err)
				}
				if boundary == "user" {
					if err := s.maybeAppendEnvironmentContext(); err != nil {
						t.Fatal(err)
					}
				}
				fs := attachEnvironmentFailureFS(t, s)
				failure := errors.New("zero-byte " + boundary + " admission failure")
				fs.mu.Lock()
				fs.writeFailure = failure
				fs.mu.Unlock()
				if _, _, err := s.ProcessPendingUserInput(context.Background(), nil); !errors.Is(err, failure) {
					t.Fatalf("first attempt = %v, want %v", err, failure)
				}
				if invoked, err := os.ReadFile(filepath.Join(root, "invoked")); err != nil || string(invoked) != "x" || len(adapter.Requests()) != 0 {
					t.Fatalf("failed admission: invoked=%q err=%v requests=%d", invoked, err, len(adapter.Requests()))
				}
				owner := "retry-318"
				switch retry {
				case "restore":
					id := s.ID()
					stop()
					s.Close()
					s = restoreCommandSession(t, root, id, adapter)
					_, stopRestored := captureEvents(s)
					defer stopRestored()
				case "promote":
					owner = "promoted-318"
					if _, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: owner, Index: 0}); err != nil {
						t.Fatal(err)
					}
				case "drain":
					owner = "drained-318"
					if err := acceptDrainAsSteer(t, s, owner); err != nil {
						t.Fatal(err)
					}
				}
				// The accepted input owns the prepared bytes, not a fresh expansion
				// of whatever the same catalog key happens to contain on retry.
				delete(s.plugins.commands, "pkg:probe")
				if retry == "promote" || retry == "drain" {
					if _, err := s.ProcessInput(context.Background(), "CARRIER_RETRY_318", nil); err != nil {
						t.Fatal(err)
					}
				} else if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
					t.Fatalf("retry: ran=%v err=%v", ran, err)
				}
				assertCommandEffect(t, root, "invoked", "x")
				kind := schema.TurnUserInput
				if retry == "promote" || retry == "drain" {
					kind = schema.TurnSteering
				}
				turn := findClientMutationTurn(s, owner, kind)
				if turn == nil || turn.CommandInput == nil || turn.CommandInput.OriginalText != original || strings.Count(turn.Message.Text(), "OUTPUT_PINNED_318") != 1 {
					t.Fatalf("prepared bytes/original prompt lost after retry: %+v", turn)
				}
			})
		}
	}
}

func TestClientMutationQueueEditingLocationsRestore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic"}
	s := newSkillSelectionDiskSession(t, root, adapter)
	id := s.ID()
	seen, stop := captureEvents(s)
	var params appwire.TurnQueueParams
	if err := json.Unmarshal([]byte(`{"clientMutationId":"locations-318","input":[{"type":"text","text":"/same /same /same","mentions":[{"kind":"command","name":"same","offset":0},{"kind":"skill","name":"same","offset":6}]},{"type":"command","name":"same"},{"type":"skill","name":"same"}]}`), &params); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcceptClientMutationQueue(params); err != nil {
		t.Fatal(err)
	}
	stop()
	var pushed *events.QueueChangedData
	for _, event := range *seen {
		if event.Kind == events.EventQueueChanged {
			data := event.Data.(events.QueueChangedData)
			if data.Depth == 1 {
				pushed = &data
			}
		}
	}
	if pushed == nil || !reflect.DeepEqual(pushed.Mentions, [][]appwire.InputMention{params.Input[0].Mentions}) {
		t.Fatalf("accepted queue push lost editing locations: %+v", pushed)
	}
	restored := restoreCommandSession(t, root, id, adapter)
	queue, pending := restored.ClientMutationProjection()
	for label, value := range map[string]any{"queue": queue, "acceptedInput": pending[0].Input[0]} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		var mentions any
		if err := json.Unmarshal(fields["mentions"], &mentions); err != nil {
			t.Fatalf("%s dropped authoritative mentions: %s (%v)", label, data, err)
		}
		want := `[{"kind":"command","name":"same","offset":0},{"kind":"skill","name":"same","offset":6}]`
		if label == "queue" {
			want = "[" + want + "]"
		}
		var expected any
		if err := json.Unmarshal([]byte(want), &expected); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(mentions, expected) {
			t.Fatalf("%s mentions = %v, want %v", label, mentions, expected)
		}
	}
}

func TestClientMutationCommandSelection(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"start", "queue", "steer", "drain"} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			const sentinel = "BODY_318[]|[]"
			pluginDir := writePluginCommand(t, "pkg", "probe", "BODY_318[$ARGUMENTS]|[$1] !`printf x >> invoked; printf /pkg:nested`")
			writePluginCommandFile(t, pluginDir, "nested", "!`printf x >> nested-invoked`")
			writeEvenerwideCommandFile(t, root, "inert", "!`printf x >> inert-invoked` @missing [$ARGUMENTS][$1]")
			writeSkillMD(t, root, "inert", "---\nname: inert\ndescription: fixture\n---\nSKILL_318")
			s, adapter, stop := newCommandSession(t, root, SessionConfig{PluginDirs: []string{pluginDir}})
			defer stop()
			const original = "REQUEST_318 /pkg:probe tail /nested"
			input := []appwire.InputItem{{Type: "text", Text: original}, {Type: "command", Name: "pkg:probe"}, {Type: "command", Name: "pkg:probe"}, {Type: "command", Name: "inert"}, {Type: "skill", Name: "inert"}}
			var err error
			switch route {
			case "start":
				_, err = s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "command-start", Input: input})
				if err == nil {
					_, _, err = s.ProcessClientMutationStart(context.Background(), nil)
				}
			case "queue":
				_, err = s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "command-queue", Input: input})
				if err == nil {
					_, _, err = s.ProcessPendingUserInput(context.Background(), nil)
				}
			case "steer":
				_, err = s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "command-steer", Input: input})
				if err == nil {
					_, err = s.ProcessInput(context.Background(), "CARRIER_318", nil)
				}
			case "drain":
				_, err = s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "command-queue", Input: input})
				if err == nil {
					err = acceptDrainAsSteer(t, s, "command-drain")
				}
				if err == nil {
					_, err = s.ProcessInput(context.Background(), "CARRIER_318", nil)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			assertCommandEffect(t, root, "invoked", "x")
			if _, err := os.Stat(filepath.Join(root, "inert-invoked")); !os.IsNotExist(err) {
				t.Fatalf("discovered command executed: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, "nested-invoked")); !os.IsNotExist(err) {
				t.Fatalf("generated output invoked another command: %v", err)
			}
			requests := adapter.Requests()
			if len(requests) != 1 {
				t.Fatalf("requests=%d", len(requests))
			}
			texts := userMessageTexts(requests[0])
			data := strings.Join(texts, "\n")
			if strings.Count(data, original) != 1 {
				t.Fatalf("original data missing or duplicated: %q", texts)
			}
			// Opaque fixture output proves empty args and body transport. It is
			// command data, not an assertion on assembled prompt instructions.
			if strings.Count(data, sentinel+" /pkg:nested") != 1 {
				t.Fatalf("empty-argument fixture output missing: %q", texts)
			}
			if envelopes := requestSkillEnvelopes(t, requests[0]); len(envelopes) != 1 || envelopes[0].Doc.Name != "inert" {
				t.Fatalf("same-spelling skill lost its intent: %+v", envelopes)
			}
		})
	}
}

func TestClientMutationCommandSelectionUnavailableThenRecovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pluginDir := writePluginCommand(t, "pkg", "probe", "BODY_RECOVERY_318[$ARGUMENTS]")
	s, adapter, stop := newCommandSession(t, root, SessionConfig{PluginDirs: []string{pluginDir}})
	defer stop()
	for index, name := range []string{"probe", "pkg:probe"} {
		id := []string{"unavailable-318", "recovered-318"}[index]
		if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: id, Input: []appwire.InputItem{{Type: "command", Name: name}}}); err != nil {
			t.Fatal(err)
		}
		if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
			t.Fatalf("process: ran=%v err=%v", ran, err)
		}
		turn := findClientMutationTurn(s, id, schema.TurnUserInput)
		if turn == nil || turn.CommandInput == nil || !slices.Equal(turn.CommandInput.Names, []string{name}) || turn.SkillState != nil {
			t.Fatalf("command intent lost or disguised as skill: %+v", turn)
		}
		if len(adapter.Requests()) != index {
			t.Fatalf("unavailable exact identity dispatched or recovery failed: requests=%d", len(adapter.Requests()))
		}
	}
}

func TestClientMutationCommandSelectionQueueRestore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeEvenerwideCommandFile(t, root, "probe", "BODY_RESTORE_318[$ARGUMENTS]")
	adapter := commandScriptedAdapter()
	s := newSkillSelectionDiskSession(t, root, adapter)
	id := s.ID()
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "restore-318", Input: []appwire.InputItem{{Type: "command", Name: "probe"}}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	restored := restoreCommandSession(t, root, id, adapter)
	queue, _ := restored.ClientMutationProjection()
	if len(queue.CommandNames) != 1 || !slices.Equal(queue.CommandNames[0], []string{"probe"}) {
		t.Fatalf("restored queue intent: %+v", queue)
	}
	_, stop := captureEvents(restored)
	defer stop()
	if _, ran, err := restored.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("restored consumption: ran=%v err=%v", ran, err)
	}
	turn := findClientMutationTurn(restored, "restore-318", schema.TurnUserInput)
	if turn == nil || turn.CommandInput == nil || turn.CommandInput.OriginalText != "" || !slices.Equal(turn.CommandInput.Names, []string{"probe"}) {
		t.Fatalf("restored command intent: %+v", turn)
	}
	if !strings.Contains(turn.Message.Text(), "BODY_RESTORE_318[]") {
		t.Fatalf("restored body data missing: %+v", turn.Message)
	}
}

func TestDetailedStatusLoadedCommands(t *testing.T) {
	s := newSession(t)
	s.plugins.commands = map[string]plugin.Command{
		"pkg:z": {Name: "z", PluginName: "pkg", Source: "plugin", Body: "PRIVATE_BODY", File: "/private/command.md"},
		"a":     {Name: "a", Source: "project", Description: "loaded winner", ArgumentHint: "[input]"},
	}
	ds := s.DetailedStatus()
	if len(ds.Commands) != 2 || ds.Commands[0] != (appwire.CommandDescriptor{Name: "a", Source: "project", Description: "loaded winner", ArgumentHint: "[input]"}) || ds.Commands[1].PluginName != "pkg" {
		t.Fatalf("loaded sorted descriptors = %#v", ds.Commands)
	}
	raw, err := json.Marshal(ds.Commands)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "PRIVATE_BODY") || strings.Contains(string(raw), "/private/") {
		t.Fatalf("command source leaked into completion: %s", raw)
	}
	ds.Commands[0].Description = "changed copy"
	if s.DetailedStatus().Commands[0].Description != "loaded winner" {
		t.Fatal("status mutated loaded inventory")
	}
	s.plugins.commands = nil
	if s.DetailedStatus().Commands == nil {
		t.Fatal("loaded empty inventory must be explicit")
	}
}
