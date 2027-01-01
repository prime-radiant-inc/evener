package plugin

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/frontmatter"
	"primeradiant.com/evener/fuzz/edgeseeds"
)

// FuzzParseAgent drives ParseAgent — the markdown-with-YAML-frontmatter parser
// that turns a plugin agent file into an Agent (name/description validation,
// model/color defaulting, the tools scalar-vs-list discrimination with the
// "all" special case, skills and tasks coercion). Only unit tests with fixed
// fixtures touched it; the agent-file decode path is otherwise unfuzzed.
//
// Oracles (never bare no-panic):
//   - on success: Name and Description are non-empty; Model and Color are non-empty
//     (defaulting to "inherit"/"blue"); PluginName is threaded through verbatim;
//     SystemPrompt equals the frontmatter body.
//   - tools discrimination: AllTools and an explicit Tools list are mutually
//     exclusive (AllTools implies no per-tool list).
//   - determinism: parsing the same bytes twice yields the same Name, Description,
//     AllTools flag, and tool/skill/task counts.
//
// SAFETY: pure parse — no I/O, no network, no spawn.
func FuzzParseAgent(f *testing.F) {
	seeds := []string{
		"---\nname: helper\ndescription: helps out\n---\nbody text",
		"---\nname: a\ndescription: d\nmodel: opus\ncolor: red\ntools: all\n---\n",
		"---\nname: a\ndescription: d\ntools:\n  - read_file\n  - shell\nskills:\n  - x\n---\nprompt",
		"---\nname: a\ndescription: d\ntools:\n  - \"*\"\n---\n",
		"---\nname: a\ndescription: d\ntools: Read, Grep, Glob, Skill, mcp__plugin_x_y__z\n---\nbody",
		"---\nname: a\ndescription: d\ntools: \"Read ,  Bash,, shell , \"\nskills: \"a:one, b:two, \"\n---\n",
		"---\nname: a\ndescription: d\ntools: Read, all\n---\n",
		"---\nname: a\ndescription: d\ntools: \",,,\"\nskills: sp:browsing\n---\n",
		"---\nname: a\ndescription: d\ntasks:\n  - title: t\n    prompt: p\n    type: research\n---\n",
		"---\nname: a\n---\nmissing description",
		"---\ndescription: d\n---\nmissing name",
		"no frontmatter at all",
		"",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	for _, s := range edgeseeds.FrontmatterYAML() {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		agent, err := ParseAgent(data, "myplugin")
		if err != nil {
			return // rejected inputs prove only the no-panic floor
		}

		if agent.Name == "" {
			t.Fatalf("accepted agent has empty Name")
		}
		if agent.Description == "" {
			t.Fatalf("accepted agent has empty Description")
		}
		if agent.Model == "" {
			t.Fatalf("accepted agent has empty Model (should default to inherit)")
		}
		if agent.Color == "" {
			t.Fatalf("accepted agent has empty Color (should default to blue)")
		}
		if agent.PluginName != "myplugin" {
			t.Fatalf("PluginName = %q, want myplugin", agent.PluginName)
		}
		if agent.AllTools && len(agent.Tools) != 0 {
			t.Fatalf("AllTools set but Tools list non-empty: %v", agent.Tools)
		}
		// Comma-string splitting must never yield empty or "all"/"*" entries;
		// skills likewise never contain empty entries.
		for _, tool := range agent.Tools {
			switch tool {
			case "", "all", "*":
				t.Fatalf("accepted agent has invalid tool entry %q in %v", tool, agent.Tools)
			}
		}
		for _, sk := range agent.Skills {
			if sk == "" {
				t.Fatalf("accepted agent has empty skill entry in %v", agent.Skills)
			}
		}

		// SystemPrompt must equal the frontmatter body. A successful ParseAgent
		// implies frontmatter.Parse succeeded, so re-parsing to recover the body is
		// safe and lets us assert the body passed through verbatim.
		if doc, perr := frontmatter.Parse(string(data)); perr == nil && agent.SystemPrompt != doc.Body {
			t.Fatalf("SystemPrompt != frontmatter body:\n prompt=%q\n body=%q", agent.SystemPrompt, doc.Body)
		}

		// Determinism.
		again, err2 := ParseAgent(data, "myplugin")
		if err2 != nil {
			t.Fatalf("second parse errored after first succeeded: %v", err2)
		}
		if again.Name != agent.Name || again.Description != agent.Description ||
			again.AllTools != agent.AllTools || len(again.Tools) != len(agent.Tools) ||
			len(again.Skills) != len(agent.Skills) || len(again.Tasks) != len(agent.Tasks) {
			t.Fatalf("ParseAgent not deterministic for the same input")
		}
	})
}

// FuzzDiscoverEvenerwideFrontmatter fuzzes command-file content and filenames
// through evener-wide discovery: no panics, bare keys only, every rejected
// file produces a warning.
func FuzzDiscoverEvenerwideFrontmatter(f *testing.F) {
	f.Add("review", "body")
	f.Add("a b", "---\nmodel: x\n---\n!`ls`")
	f.Add("p:q", "---\n[bad\n---\nx")
	f.Add("", "body")
	f.Fuzz(func(t *testing.T, name, content string) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "evener", "commands")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0644); err != nil {
			t.Skip() // filename not representable on disk
		}
		got, warnings := DiscoverEvenerWideCommands(nil)
		for key := range got {
			if strings.ContainsAny(key, ": \t\n") || key == "" {
				t.Fatalf("bad key %q escaped the guards", key)
			}
		}
		if len(got) == 0 && len(warnings) == 0 && name != "" && filepath.Base(name) == name {
			t.Fatalf("valid-looking file %q produced neither command nor warning", name)
		}
	})
}

// hooksFuzzPluginDir is the sentinel plugin root the hooks fuzzer expands
// placeholders against, so the oracle can assert no placeholder survived.
const hooksFuzzPluginDir = "/PLUGIN_ROOT_SENTINEL"

// FuzzParsePluginHooks drives parsePluginHooksDiag (via parsePluginHooksDiagWithSource)
// and its helpers (dropHookMetaKeys, captureUnknownFields, expandPluginRootArgs)
// over arbitrary hook-config JSON in both the wrapper ({"hooks":{...}}) and direct
// (events at top level) shapes. This is evener's Claude-compatible hook classifier;
// only unit tests with fixed configs touched it, and FuzzPluginManifestParse /
// FuzzPluginLoad do not reach the hook parser.
//
// Oracles (never bare no-panic):
//   - classification soundness: every event in the returned hooks map is in
//     validHookEvents; every "unsupported" key is recognized-but-not-fired; every
//     "unknown" key is neither recognized nor a dropped meta key ("description" /
//     "$"-prefixed).
//   - the three buckets are disjoint.
//   - placeholder expansion is total: no RegisteredHook's Command, Prompt, or Args
//     still contains ${CLAUDE_PLUGIN_ROOT} / ${PLUGIN_ROOT} after parsing against a
//     sentinel plugin dir.
//   - timeout defaulting: a command or prompt handler never ends up with Timeout 0
//     (the parser defaults 0 to 60/30 for those types).
//   - indices are well-formed and determinism holds: re-parsing the same bytes
//     yields a byte-identical hooks map.
//
// SAFETY: pure JSON parse + string expansion. The fuzzer calls parsePluginHooksDiag
// directly (not discoverPluginHooksDiag), so it never reads a file or spawns a hook.
func FuzzParsePluginHooks(f *testing.F) {
	seeds := []string{
		`{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"${CLAUDE_PLUGIN_ROOT}/h.sh","args":["${PLUGIN_ROOT}/x","y"]}]}]}}`,
		`{"PostToolUse":[{"matcher":"Edit","hooks":[{"type":"prompt","prompt":"check ${CLAUDE_PLUGIN_ROOT}"}]}]}`,
		`{"hooks":{"$schema":"x","description":"d","Stop":[{"hooks":[{"type":"command","command":"c","timeout":5}]}]}}`,
		`{"WorktreeCreate":[{"hooks":[{"type":"command","command":"c"}]}],"TotallyMadeUp":[]}`,
		`{"SessionStart":[{"matcher":"resume","hooks":[{"type":"command","command":"c","mystery":true,"Command":"cased"}]}]}`,
		`{"PreToolUse":[{"hooks":[{"type":"command","timeout":0,"command":"x"}]}]}`,
		`{"hooks":"not-an-object"}`,
		`{}`,
		`not json`,
		``,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	for _, s := range edgeseeds.JSON() {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		hooks, unsupported, unknown, err := parsePluginHooksDiagWithSource(data, hooksFuzzPluginDir, "p", "")
		if err != nil {
			// Rejected config must not leak partial buckets.
			if hooks != nil || unsupported != nil || unknown != nil {
				t.Fatalf("error result leaked non-nil buckets: %v", err)
			}
			return
		}

		for event, handlers := range hooks {
			if !validHookEvents[event] {
				t.Fatalf("hooks map contains non-fired event %q", event)
			}
			for hi, h := range handlers {
				if h.Event != event {
					t.Fatalf("handler %d under %q carries Event %q", hi, event, h.Event)
				}
				if h.GroupIndex < 0 || h.HandlerIndex < 0 {
					t.Fatalf("handler under %q has negative index", event)
				}
				assertNoPlaceholder(t, event, h.Command)
				assertNoPlaceholder(t, event, h.Prompt)
				for _, a := range h.Args {
					assertNoPlaceholder(t, event, a)
				}
				if (h.Type == "command" || h.Type == "prompt") && h.Timeout == 0 {
					t.Fatalf("handler under %q type %q kept Timeout 0 (should default)", event, h.Type)
				}
			}
		}

		for event := range unsupported {
			if !recognizedClaudeEvents[event] || validHookEvents[event] {
				t.Fatalf("unsupported bucket has misclassified event %q", event)
			}
			if _, dup := hooks[event]; dup {
				t.Fatalf("event %q in both hooks and unsupported", event)
			}
		}

		for name := range unknown {
			if recognizedClaudeEvents[HookEvent(name)] {
				t.Fatalf("unknown bucket has recognized event %q", name)
			}
			if name == "description" || strings.HasPrefix(name, "$") {
				t.Fatalf("unknown bucket has a meta key %q that should be dropped", name)
			}
			if _, dup := hooks[HookEvent(name)]; dup {
				t.Fatalf("event %q in both hooks and unknown", name)
			}
			if unsupported[HookEvent(name)] {
				t.Fatalf("event %q in both unsupported and unknown", name)
			}
		}

		// Determinism: a second parse yields a byte-identical hooks map.
		hooks2, _, _, err2 := parsePluginHooksDiagWithSource(data, hooksFuzzPluginDir, "p", "")
		if err2 != nil {
			t.Fatalf("second parse errored after first succeeded: %v", err2)
		}
		if a, b := mustJSON(t, hooks), mustJSON(t, hooks2); !bytes.Equal(a, b) {
			t.Fatalf("parse not deterministic:\n once=%s\n twice=%s", a, b)
		}
	})
}

func assertNoPlaceholder(t *testing.T, event HookEvent, s string) {
	t.Helper()
	if strings.Contains(s, "${CLAUDE_PLUGIN_ROOT}") || strings.Contains(s, "${PLUGIN_ROOT}") {
		t.Fatalf("unexpanded plugin-root placeholder under %q: %q", event, s)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}
