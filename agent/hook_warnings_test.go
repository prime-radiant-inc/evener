package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/llm"
)

// writePluginHooks creates a plugin directory named name with the given
// hooks.json contents and returns the plugin dir.
func writePluginHooks(t *testing.T, name, hooksJSON string) string {
	t.Helper()
	dir := makePluginDir(t, name)
	hooksDir := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(hooksJSON), 0644); err != nil {
		t.Fatalf("write hooks.json: %v", err)
	}
	return dir
}

// sessionWarnings builds a session that loads the given plugin dir(s), closes
// it, and returns every WarningData emitted on the session event stream.
func sessionWarnings(t *testing.T, pluginDirs ...string) []events.WarningData {
	t.Helper()
	client := llm.NewClient()
	workDir := t.TempDir()
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{PluginDirs: pluginDirs, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.Close()

	var warnings []events.WarningData
	for ev := range sess.Events() {
		if w, ok := ev.Data.(events.WarningData); ok {
			warnings = append(warnings, w)
		}
	}
	return warnings
}

// TestInitPlugins_UnknownHookEventWarnsLoudly asserts that a plugin declaring a
// hook for an unknown event name (a typo such as "PreToolUze") produces a loud
// WARNING on the session stream naming the plugin and the offending event, and
// saying the hook will never fire. Silent non-execution is the failure mode this
// guards against.
func TestInitPlugins_UnknownHookEventWarnsLoudly(t *testing.T) {
	t.Parallel()
	dir := writePluginHooks(t, "typo-plugin", `{
		"hooks": {
			"PreToolUze": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo oops"}]}
			]
		}
	}`)

	warnings := sessionWarnings(t, dir)

	var found *events.WarningData
	for i := range warnings {
		if warnings[i].EventName == "PreToolUze" {
			found = &warnings[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected a WARNING naming the unknown event PreToolUze; got %+v", warnings)
	}
	if found.PluginName != "typo-plugin" {
		t.Errorf("PluginName = %q, want %q", found.PluginName, "typo-plugin")
	}
	msg := strings.ToLower(found.Message)
	if !strings.Contains(msg, "not") || !strings.Contains(msg, "fire") {
		t.Errorf("warning %q should say the event is not recognized and the hook will not fire", found.Message)
	}
}

// TestInitPlugins_UnsupportedHookEventWarns asserts that a plugin declaring a
// hook for a recognized-but-unsupported Claude event (one evener does not fire
// yet, e.g. WorktreeCreate) produces a visible WARNING that the hook is
// declared for a reserved event evener does not yet fire, so it will not run.
func TestInitPlugins_UnsupportedHookEventWarns(t *testing.T) {
	t.Parallel()
	dir := writePluginHooks(t, "reserved-plugin", `{
		"hooks": {
			"WorktreeCreate": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo reserved"}]}
			]
		}
	}`)

	warnings := sessionWarnings(t, dir)

	var found *events.WarningData
	for i := range warnings {
		if warnings[i].EventName == "WorktreeCreate" {
			found = &warnings[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected a WARNING naming the reserved event WorktreeCreate; got %+v", warnings)
	}
	if found.PluginName != "reserved-plugin" {
		t.Errorf("PluginName = %q, want %q", found.PluginName, "reserved-plugin")
	}
}

// TestInitPlugins_UnsupportedHandlerTypeWarns asserts that a plugin declaring a
// hook whose handler "type" is reserved/unsupported (http, mcp_tool, agent, or
// anything other than command/prompt) on a SUPPORTED event produces a visible
// WARNING naming the plugin, event, and the unsupported type, and saying the
// handler will not run. Today such a handler is a silent no-op at dispatch; this
// guards the docs' claim that these are "reserved and skipped WITH A DIAGNOSTIC".
func TestInitPlugins_UnsupportedHandlerTypeWarns(t *testing.T) {
	t.Parallel()
	dir := writePluginHooks(t, "http-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [{"type": "http", "url": "http://example"}]}
			]
		}
	}`)

	warnings := sessionWarnings(t, dir)

	var found *events.WarningData
	for i := range warnings {
		if warnings[i].PluginName == "http-plugin" && strings.Contains(warnings[i].Message, "http") {
			found = &warnings[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected a WARNING naming the unsupported handler type http; got %+v", warnings)
	}
	if found.EventName != "PreToolUse" {
		t.Errorf("EventName = %q, want %q", found.EventName, "PreToolUse")
	}
	msg := strings.ToLower(found.Message)
	if !strings.Contains(msg, "http") {
		t.Errorf("warning %q should name the unsupported handler type", found.Message)
	}
	if !strings.Contains(msg, "not run") && !strings.Contains(msg, "will not") {
		t.Errorf("warning %q should say the handler will not run", found.Message)
	}
}

// TestInitPlugins_SupportedHandlerTypesNoTypeWarning is the negative control:
// command and prompt handlers must NOT trigger an unsupported-handler-type
// warning (Fix 4 must not over-warn on the supported types).
func TestInitPlugins_SupportedHandlerTypesNoTypeWarning(t *testing.T) {
	t.Parallel()
	dir := writePluginHooks(t, "typed-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [
					{"type": "command", "command": "echo ok"},
					{"type": "prompt", "prompt": "check it"}
				]}
			]
		}
	}`)

	for _, w := range sessionWarnings(t, dir) {
		if w.PluginName == "typed-plugin" && strings.Contains(strings.ToLower(w.Title), "handler") {
			t.Errorf("command/prompt handlers must not warn as unsupported type; got %+v", w)
		}
	}
}

// TestInitPlugins_MCPPrefixedMatcherWarns proves a Claude-style
// mcp__<server>__<tool> hook matcher — the form evener does not use, because
// dispatch presents MCP tools by their registered <server>__<tool> name —
// produces one recorded load diagnostic naming the matcher, and that the
// flagged hook still registers. The registered-form plugin is the negative
// control: a matcher that will match must stay silent.
func TestInitPlugins_MCPPrefixedMatcherWarns(t *testing.T) {
	t.Parallel()
	claudeForm := writePluginHooks(t, "porting-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "mcp__memory__search", "hooks": [{"type": "command", "command": "echo claude-form"}]}
			]
		}
	}`)
	registeredForm := writePluginHooks(t, "registered-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "memory__.*", "hooks": [{"type": "command", "command": "echo registered-form"}]}
			]
		}
	}`)

	// The session itself, so the same run also proves the flagged hook was not
	// dropped: a diagnostic never refuses a matcher, it only reports one.
	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{PluginDirs: []string{claudeForm, registeredForm}, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var found []events.WarningData
	var registered int
	for _, w := range drainWarnings(t, sess) {
		switch w.PluginName {
		case "porting-plugin":
			found = append(found, w)
		case "registered-plugin":
			registered++
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected exactly 1 diagnostic for the mcp__-form matcher, got %d: %+v", len(found), found)
	}
	if found[0].EventName != "PreToolUse" {
		t.Errorf("EventName = %q, want %q", found[0].EventName, "PreToolUse")
	}
	if registered != 0 {
		t.Errorf("a registered <server>__<tool> matcher must not warn; got %d warnings", registered)
	}
	if got := sess.hookRunner.SupportedSummary()[plugin.HookPreToolUse]; got != 2 {
		t.Errorf("SupportedSummary[PreToolUse] = %d, want 2: both matchers must still register and load", got)
	}
}

// TestInitPlugins_ValidHooksProduceNoWarning is the negative control: a plugin
// whose hooks are all well-formed and target supported events must produce no
// hook-misconfiguration warning (this is purely additive diagnostics; it must
// not warn on healthy configs).
func TestInitPlugins_ValidHooksProduceNoWarning(t *testing.T) {
	t.Parallel()
	dir := writePluginHooks(t, "good-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "Bash|Edit", "hooks": [{"type": "command", "command": "echo ok"}]}
			]
		}
	}`)

	for _, w := range sessionWarnings(t, dir) {
		if w.PluginName == "good-plugin" {
			t.Errorf("well-formed hooks must not warn; got %+v", w)
		}
	}
}

// A plugin with one malformed command file still starts the session with its
// healthy commands usable, and the skipped file is reported on the event stream
// against the plugin that owns it.
func TestNewSession_MalformedPluginCommandFileSkippedWithDiagnostic(t *testing.T) {
	t.Parallel()
	dir := makePluginDir(t, "partial")
	commandsDir := filepath.Join(dir, "commands")
	if err := os.MkdirAll(commandsDir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"good.md": "do the good thing\n",
		"bad.md":  "---\n: : not valid yaml :\n---\nbody\n",
	} {
		if err := os.WriteFile(filepath.Join(commandsDir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatalf("NewSession must start with the healthy commands of a plugin that has a malformed one: %v", err)
	}
	if _, err := plugin.ResolveCommand(sess.pluginCommands, "partial:good"); err != nil {
		t.Errorf("healthy command is not usable: %v", err)
	}
	if _, err := plugin.ResolveCommand(sess.pluginCommands, "partial:bad"); err == nil {
		t.Error("malformed command resolved")
	}

	var named bool
	for _, w := range drainWarnings(t, sess) {
		if w.PluginName == "partial" && strings.Contains(w.Message, "bad.md") {
			named = true
		}
	}
	if !named {
		t.Fatal("no warning for the plugin names the skipped file")
	}
}

// A registered handler that declares no type is not one evener runs, so it is
// reported once for its plugin and event like any other unsupported type.
func TestUnsupportedHandlerTypeWarnings_UntypedHandlerWarns(t *testing.T) {
	t.Parallel()
	p := plugin.Instance{
		Manifest: plugin.Manifest{Name: "untyped-plugin"},
		Hooks: map[plugin.HookEvent][]plugin.RegisteredHook{
			plugin.HookPreToolUse: {
				{Matcher: "*", Type: "command", Command: "echo ok"},
				{Matcher: "*"},
			},
		},
	}
	got := unsupportedHandlerTypeWarnings(p)
	if len(got) != 1 {
		t.Fatalf("warnings = %+v, want exactly the untyped handler", got)
	}
	if got[0].PluginName != "untyped-plugin" || got[0].EventName != string(plugin.HookPreToolUse) {
		t.Fatalf("warning = %+v, want it attributed to the plugin and event", got[0])
	}
}
