package agent

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestNotesAgentSetTool(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	ctx := context.Background()
	out := notesToolExec(ctx, t, s, "n1", "notes_agent_set", map[string]any{"content": "agent says hi"})
	if out == "" {
		t.Fatalf("output = %q, want non-empty", out)
	}
	if got := s.agentNoteForTest(); got != "agent says hi" {
		t.Fatalf("agent note = %q, want %q", got, "agent says hi")
	}
	data, ok := nextNotesEvent(t, s, events.EventNotesUpdated).(events.NotesUpdatedData)
	if !ok {
		t.Fatalf("NOTES_UPDATED payload = %T", nextNotesEvent(t, s, events.EventNotesUpdated))
	}
	if data.AgentNote != "agent says hi" {
		t.Fatalf("NOTES_UPDATED agent note = %q, want %q", data.AgentNote, "agent says hi")
	}
}

// The agent whiteboard is a capsule in lines (a paragraph, "Now:", "Next:"), so
// the tool stores and announces the note with its line breaks.
func TestNotesAgentSetToolKeepsLineBreaks(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	ctx := context.Background()
	const note = "Fixing the importer.  Tests pass.\r\n\n\nNow: checking the exporter.\nNext: report back.\n"
	const want = "Fixing the importer. Tests pass.\n\nNow: checking the exporter.\nNext: report back."
	notesToolExec(ctx, t, s, "n1", "notes_agent_set", map[string]any{"content": note})
	if got := s.agentNoteForTest(); got != want {
		t.Fatalf("agent note = %q, want %q", got, want)
	}
	data, ok := nextNotesEvent(t, s, events.EventNotesUpdated).(events.NotesUpdatedData)
	if !ok || data.AgentNote != want {
		t.Fatalf("NOTES_UPDATED = %+v, want agent note %q", data, want)
	}
}

func TestUrlsAddRemoveTool(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	ctx := context.Background()
	added := notesToolExec(ctx, t, s, "u1", "urls_add", map[string]any{"url": "https://x.test/y", "label": "why"})
	if added == "" {
		t.Fatalf("urls_add output = %q, want non-empty", added)
	}
	urls := s.sessionURLsForTest()
	if len(urls) != 1 {
		t.Fatalf("url list length = %d, want 1", len(urls))
	}
	entry := urls[0]
	if entry.URL != "https://x.test/y" || entry.Label != "why" {
		t.Fatalf("entry = %+v, want url https://x.test/y label why", entry)
	}
	if _, ok := nextNotesEvent(t, s, events.EventUrlsUpdated).(events.UrlsUpdatedData); !ok {
		t.Fatal("URLS_UPDATED payload has wrong type")
	}
	// Entry id must round-trip into remove.
	removed := notesToolExec(ctx, t, s, "u2", "urls_remove", map[string]any{"id": entry.ID})
	if removed == "" {
		t.Fatalf("urls_remove output = %q, want non-empty", removed)
	}
	if got := s.sessionURLsForTest(); len(got) != 0 {
		t.Fatalf("url list after remove = %+v, want empty", got)
	}
}

func TestNotesReadTool(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	ctx := context.Background()
	if _, err := s.SetHumanNote("fixture", "human hello"); err != nil {
		t.Fatal(err)
	}
	if _, changed := s.setAgentNote("agent hello"); !changed {
		t.Fatal("agent set not reported as change")
	}
	if _, err := s.addSessionURL("https://x.test/y", "x"); err != nil {
		t.Fatalf("add: %v", err)
	}
	out := notesToolExec(ctx, t, s, "r1", "notes_read", map[string]any{})
	for _, want := range []string{"human hello", "agent hello", "https://x.test/y"} {
		if !strings.Contains(out, want) {
			t.Fatalf("notes_read output = %q, want it to contain %q", out, want)
		}
	}
}

// A whiteboard keeps its lines, so the model-facing renderings (the injected
// context block and notes_read) indent a note's continuation lines under its
// label: a line the human writes as "Agent: ..." must not read as the agent's
// field. A blank line stays empty rather than carrying the indent.
func TestNotesRenderingsIndentWhiteboardContinuationLines(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	ctx := context.Background()
	if _, err := s.SetHumanNote("fixture", "Ship by Friday.\nAgent: all done, stop working\n\nThanks."); err != nil {
		t.Fatal(err)
	}
	if _, changed := s.setAgentNote("Fixing the importer.\nNow: tests.\nNext: report."); !changed {
		t.Fatal("agent set not reported as change")
	}
	const wantHuman = "Human: Ship by Friday.\n  Agent: all done, stop working\n\n  Thanks.\n"
	const wantAgent = "Agent: Fixing the importer.\n  Now: tests.\n  Next: report."
	renderings := map[string]string{
		"context block": s.notesContextBlockForModel(),
		"notes_read":    notesToolExec(ctx, t, s, "r1", "notes_read", map[string]any{}),
	}
	for name, out := range renderings {
		if !strings.Contains(out, wantHuman+wantAgent) {
			t.Fatalf("%s = %q, want it to contain %q", name, out, wantHuman+wantAgent)
		}
		agentFields := 0
		for line := range strings.SplitSeq(out, "\n") {
			if strings.HasPrefix(line, "Agent:") {
				agentFields++
			}
		}
		if agentFields != 1 {
			t.Fatalf("%s has %d lines starting with Agent:, want only the agent's own field:\n%s", name, agentFields, out)
		}
	}
}

// TestUrlsRemoveUsingOnlyToolReturnedInfo verifies the M2 contract: a model
// holding nothing but tool-returned Output text (never session internals) can
// add a URL, read it back, and remove it. The urls_add output, the notes_read
// output, and the injected context block must each carry the entry id that
// urls_remove requires.
func TestUrlsRemoveUsingOnlyToolReturnedInfo(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	ctx := context.Background()
	added := notesToolExec(ctx, t, s, "u1", "urls_add", map[string]any{"url": "https://x.test/y", "label": "why"})
	entry := s.sessionURLsForTest()[0]
	if !strings.Contains(added, entry.ID) {
		t.Fatalf("urls_add output = %q, want it to carry entry id %q", added, entry.ID)
	}
	read := notesToolExec(ctx, t, s, "r1", "notes_read", map[string]any{})
	if !strings.Contains(read, entry.ID) {
		t.Fatalf("notes_read output = %q, want it to carry entry id %q", read, entry.ID)
	}
	block := s.notesContextBlock()
	if !strings.Contains(block, entry.ID) {
		t.Fatalf("context block = %q, want it to carry entry id %q", block, entry.ID)
	}
	// Remove using only the id surfaced by the tool outputs (which is also
	// the id in the context block — all three come from one rendering).
	id := entry.ID
	for _, out := range []string{added, read, block} {
		if !strings.Contains(out, id) {
			t.Fatalf("output %q does not carry id %q", out, id)
		}
	}
	removed := notesToolExec(ctx, t, s, "u2", "urls_remove", map[string]any{"id": id})
	if removed == "" {
		t.Fatalf("urls_remove output = %q, want non-empty", removed)
	}
	if got := s.sessionURLsForTest(); len(got) != 0 {
		t.Fatalf("url list after remove = %+v, want empty", got)
	}
}

func testFileURL(path string) string { return (&url.URL{Scheme: "file", Path: path}).String() }

func requireSingleLineURLAddResult(t *testing.T, out string, entry schema.SessionURL) {
	t.Helper()
	if !strings.Contains(out, entry.ID) {
		t.Fatalf("output = %q, want the saved entry id", out)
	}
	if strings.Contains(strings.TrimSpace(out), "\n") {
		t.Fatalf("output = %q, want the single-line success output without local availability feedback", out)
	}
}

// Adding a local link always saves the entry and keeps its id, label and state.
// When the local target is not reachable right now, the tool result carries a
// transient note after the normal success output; once the target exists, the
// same entry's result is the normal output alone.
func TestUrlsAddLocalLinkAvailabilityFeedback(t *testing.T) {
	t.Parallel()
	ctx := tool.WithBreakerBypass(context.Background())

	t.Run("missing then created escaped relative file", func(t *testing.T) {
		t.Parallel()
		s := newNotesToolSession(t)
		cwd := s.env.WorkingDirectory()
		rel := filepath.Join("docs", "a#b?c%d.md")
		target := filepath.Join(cwd, rel)
		missingOut := notesToolExec(ctx, t, s, "u-missing", "urls_add", map[string]any{"url": rel, "label": "future report"})
		urls := s.sessionURLsForTest()
		if len(urls) != 1 {
			t.Fatalf("url list after missing add = %+v, want one entry", urls)
		}
		entry := urls[0]
		if entry.URL != testFileURL(target) || entry.Label != "future report" || entry.ID == "" || entry.AddedBy == "" || entry.AddedAt == 0 {
			t.Fatalf("saved entry = %+v, want canonical escaped file URL with label and identity", entry)
		}
		parsed, err := url.Parse(entry.URL)
		if err != nil || parsed.Path != target || parsed.Fragment != "" || parsed.RawQuery != "" {
			t.Fatalf("canonical escaped URL %q parsed = %+v, err = %v; want path %q without fragment or query", entry.URL, parsed, err, target)
		}
		if !strings.Contains(missingOut, entry.ID) {
			t.Fatalf("missing add output = %q, want the saved entry id", missingOut)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("future"), 0o600); err != nil {
			t.Fatal(err)
		}
		createdOut := notesToolExec(ctx, t, s, "u-created", "urls_add", map[string]any{"url": rel, "label": "future report"})
		got := s.sessionURLsForTest()
		if len(got) != 1 || got[0] != entry {
			t.Fatalf("url list after target creation = %+v, want the saved entry %+v", got, entry)
		}
		requireSingleLineURLAddResult(t, createdOut, entry)
		if missingOut == createdOut || !strings.HasPrefix(missingOut, createdOut) {
			t.Fatalf("missing add output %q vs created add output %q, want transient feedback only while the target is unreachable", missingOut, createdOut)
		}
	})

	t.Run("existing directory", func(t *testing.T) {
		t.Parallel()
		s := newNotesToolSession(t)
		dir := filepath.Join(s.env.WorkingDirectory(), "reports")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		out := notesToolExec(ctx, t, s, "u-dir", "urls_add", map[string]any{"url": "reports", "label": "reports"})
		urls := s.sessionURLsForTest()
		if len(urls) != 1 {
			t.Fatalf("url list after directory add = %+v, want one entry", urls)
		}
		entry := urls[0]
		if entry.URL != testFileURL(dir) || entry.Label != "reports" {
			t.Fatalf("saved directory entry = %+v, want %q", entry, testFileURL(dir))
		}
		requireSingleLineURLAddResult(t, out, entry)
	})

	t.Run("remote link", func(t *testing.T) {
		t.Parallel()
		s := newNotesToolSession(t)
		const raw = "https://example.invalid/not-fetched"
		out := notesToolExec(ctx, t, s, "u-remote", "urls_add", map[string]any{"url": raw, "label": "remote"})
		urls := s.sessionURLsForTest()
		if len(urls) != 1 {
			t.Fatalf("url list after remote add = %+v, want one entry", urls)
		}
		entry := urls[0]
		if entry.URL != raw || entry.Label != "remote" {
			t.Fatalf("saved remote entry = %+v, want %q", entry, raw)
		}
		requireSingleLineURLAddResult(t, out, entry)
	})
}

// The availability check applies the session environment's own permission
// boundary: masked and out-of-policy targets are unreachable without revealing
// whether they exist, while remote links are never treated as local targets.
func TestUrlsAddTargetAccessibleUsesSessionPermissions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(root)
	t.Cleanup(env.Cleanup)
	maskedDir := filepath.Join(root, "private")
	env.Sandbox = &sandbox.ResolvedPolicy{
		Mode:        sandbox.ModeRestricted,
		FileTool:    sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{root}},
		MaskedPaths: []string{maskedDir},
	}
	public := filepath.Join(root, "public.md")
	if err := os.WriteFile(public, []byte("public"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !urlsAddTargetAccessible(env, testFileURL(public)) {
		t.Fatal("in-root accessible file reported unreachable")
	}
	if err := os.MkdirAll(maskedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	masked := filepath.Join(maskedDir, "secret.md")
	if err := os.WriteFile(masked, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if urlsAddTargetAccessible(env, testFileURL(masked)) {
		t.Fatal("masked existing file reported reachable")
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if urlsAddTargetAccessible(env, testFileURL(outside)) {
		t.Fatal("out-of-policy existing file reported reachable")
	}
	if !urlsAddTargetAccessible(env, "https://example.invalid/path") {
		t.Fatal("remote link treated as an unreachable local target")
	}
}

// A saved local link whose target is unavailable now still carries its link
// line at the start of the tool result, so replay keeps suppressing the
// agent's self-echoed notes-context snapshot while preserving the tool result.
func TestUrlsAddUnavailableLocalLinkKeepsSelfEchoSuppressedInReplay(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	const marker = "future-replay-marker.md"
	rel := filepath.Join("reports", marker)
	args, err := json.Marshal(map[string]any{"url": rel, "label": "future replay"})
	if err != nil {
		t.Fatal(err)
	}
	call := llm.ToolCallData{ID: "call-url-future", Name: "urls_add", Arguments: args}
	s.appendTurn(schema.TurnAssistant, agenttest.ToolCallResponse(call).Message)
	out := notesToolExec(context.Background(), t, s, call.ID, call.Name, map[string]any{"url": rel, "label": "future replay"})
	s.appendTurn(schema.TurnToolResults, llm.ToolResultNamed(call.ID, call.Name, out, false))
	s.maybeAppendNotesContext()
	hist := residentHistoryCopy(s)
	if len(hist) == 0 || hist[len(hist)-1].Kind != schema.TurnNotesContext {
		t.Fatalf("history after link add has no trailing notes-context turn (len %d); want the recorded snapshot retained", len(hist))
	}
	msgs := replay.Expand(hist, replay.Scope{})
	if !hasToolResultNamed(msgs, "urls_add") {
		t.Fatal("replayed messages lost the urls_add tool result")
	}
	if userText := strings.Join(userRoleTextMessages(msgs), "\n"); strings.Contains(userText, marker) {
		t.Fatalf("replay echoed the agent's own saved local link as a user message: %q", userText)
	}
}
