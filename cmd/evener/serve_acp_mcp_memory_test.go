//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/memorypages"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// The memory surface keeps the native contract from agent/session_tools_memory.go
// and agent/session_memory.go over the memory state root, for both scopes
// ("personal" is <root>/memory, "project" is <root>/projects/<projectID>/memory):
//
//   - memory_read answers a page's text; memory_search answers grep output over
//     the scope's pages; memory_write/edit/delete run the shared file executors.
//   - memory_read("MEMORY.md") renders the scope's generated index through
//     ListPagesCtx/ProjectIndex and never calls MigrateScopeCtx, so no page on
//     disk changes.
//   - memory_write/edit/delete targeting MEMORY.md are refused as tool-level
//     error results because the index is generated.
//   - memory_read is text-only: an input the native image/document parsers
//     detect is refused, not returned as base64.
//   - Retries are honest: memory_write re-applied to the same page leaves one
//     page with one copy of the content; memory_delete re-applied is a no-op;
//     memory_edit whose old_string is gone answers the not-found refusal, and
//     the documented double-edit is pinned as such.
//   - memory_write and memory_edit stamp a stampable .md page (the native
//     stampMemoryPage rule) and skip non-.md files and flow-mapping
//     frontmatter.
//   - Each mutation appends a fail-closed "attempt" record to
//     <sessionDir>/mcp-memory-audit.jsonl and durably syncs it before the
//     filesystem mutation; a failed attempt append aborts the mutation, and a
//     "result" record follows success.
//
// The audit record keys pin the design's field list (2026-12-07-acp-mcp-surfaces-design.md,
// "Memory is a trust decision already made"): time, acting session id,
// operation, scope, page path, phase, and outcome on the result record.
//
// No assertion reads human-readable copy: only paths, contents, isError
// booleans, counts, codes, parsed frontmatter fields, and audit fields.

// mcpMemoryToolResult is the wire shape of one memory tools/call result. It
// decodes both the content-text and structuredContent forms so a pin observes
// the page text wherever the surface carries it.
type mcpMemoryToolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"` //nolint:tagliatelle // MCP tool result wire shape is camelCase
	IsError           bool            `json:"isError"`           //nolint:tagliatelle // MCP tool result wire shape is camelCase
}

// memoryCall relays one memory tool call and decodes its result when the helper
// answered one. A refusal is returned with its reply class and code so the
// caller decides which shape the contract requires.
func memoryCall(t *testing.T, session *mcpSession, id int, tool string, arguments map[string]any) (mcpMemoryToolResult, mcpReplyClass, int) {
	t.Helper()
	raw, class, code := session.call(id, "tools/call", map[string]any{
		"name":      tool,
		"arguments": arguments,
	}, mcpHelperCallWait)
	if class != mcpReplyResult {
		return mcpMemoryToolResult{}, class, code
	}
	var result mcpMemoryToolResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("tools/call %s result is not an MCP tool result: %v", tool, err)
	}
	return result, class, 0
}

// memoryResultText is the text a memory result carries: every content text,
// plus a structuredContent string or its raw bytes. A page's bytes must reach
// the caller, never only a summary of them.
func memoryResultText(t *testing.T, result mcpMemoryToolResult) string {
	t.Helper()
	var b strings.Builder
	for _, content := range result.Content {
		if content.Text != "" {
			b.WriteString(content.Text)
			b.WriteString("\n")
		}
	}
	if len(result.StructuredContent) > 0 && string(result.StructuredContent) != "null" {
		var text string
		if err := json.Unmarshal(result.StructuredContent, &text); err == nil {
			b.WriteString(text)
		} else {
			b.Write(result.StructuredContent)
		}
	}
	return b.String()
}

// memoryResultOutput is the one output field a memory result's structuredContent
// carries, so a count observes the page once rather than once per carrier.
func memoryResultOutput(t *testing.T, result mcpMemoryToolResult) string {
	t.Helper()
	if len(result.StructuredContent) == 0 || string(result.StructuredContent) == "null" {
		t.Fatalf("memory result carries no structuredContent")
	}
	var state struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal(result.StructuredContent, &state); err != nil {
		t.Fatalf("memory result structuredContent is not an object: %v", err)
	}
	return state.Output
}

// requireMemorySuccess pins that the tool ran and answered a successful result.
func requireMemorySuccess(t *testing.T, result mcpMemoryToolResult, class mcpReplyClass, code int, label string) {
	t.Helper()
	if class != mcpReplyResult {
		t.Fatalf("%s outcome = %q with code %d, want a tool result now that the memory tool is implemented", label, class, code)
	}
	if result.IsError {
		t.Fatalf("%s isError = true, want a successful result", label)
	}
}

// requireMemoryRefusal pins a tool-level refusal: a result with isError, never a
// JSON-RPC error, because the tool itself refused the input.
func requireMemoryRefusal(t *testing.T, result mcpMemoryToolResult, class mcpReplyClass, code int, label string) {
	t.Helper()
	if class != mcpReplyResult {
		t.Fatalf("%s outcome = %q with code %d, want a tool result with isError, distinct from an admission refusal", label, class, code)
	}
	if !result.IsError {
		t.Fatalf("%s isError = false, want the tool-level refusal", label)
	}
}

// bootMCPSurface starts one opted-in parent through the real serve process,
// completes the named turn so the binding commits and the parent is idle, and
// launches a helper against the recorded descriptor. A caller that needs a
// live prompt starts a held turn after seeding.
func bootMCPSurface(t *testing.T, turn string) (*acpMCPFixture, *appwire.Client, rendezvous.Entry, *mcpSession) {
	t.Helper()
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	t.Cleanup(closeOwner)
	f.completeTurn(client, entry, turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	t.Cleanup(session.close)
	initializeMCPHelper(t, session)
	return f, client, entry, session
}

// memoryProjectID reads the persisted project binding the opted-in start
// recorded. Its presence is a control pinned by
// TestServeACPMCPMemoryStateRootNotPersisted.
func memoryProjectID(t *testing.T, f *acpMCPFixture, sessionID string) string {
	t.Helper()
	meta, err := schema.LoadSessionMeta(f.state, sessionID)
	if err != nil {
		t.Fatalf("load session meta: %v", err)
	}
	if meta.Config.MemoryProjectID == "" {
		t.Fatalf("session meta MemoryProjectID is empty after an opted-in start")
	}
	return meta.Config.MemoryProjectID
}

// memoryScopeDir is a scope's host directory under the memory state root: the
// root's memory directory for personal, the project's own state directory for
// project (agent/session_memory.go memoryScopeBinding).
func memoryScopeDir(t *testing.T, root, projectID, scope string) string {
	t.Helper()
	switch scope {
	case "personal":
		return filepath.Join(root, "memory")
	case "project":
		return filepath.Join(root, "projects", projectID, "memory")
	default:
		t.Fatalf("unknown memory scope %q", scope)
		return ""
	}
}

// writeMemoryFixture writes one file in a scope directory, creating parents.
func writeMemoryFixture(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create memory fixture directory: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write memory fixture %s: %v", name, err)
	}
	return path
}

// memoryPageFixture is a stampable Markdown page: block frontmatter with a
// description, a when line, and an updated stamp, then a body.
func memoryPageFixture(when, description, body string) string {
	return "---\ndescription: " + description + "\nwhen: " + when + "\nupdated: 2026-10-01\n---\n\n" + body + "\n"
}

// memoryDiskEntry is one file's bytes and modification time, so a read's
// no-on-disk-change pin sees content edits, renames, creations, and touch-only
// rewrites alike.
type memoryDiskEntry struct {
	Content string
	ModTime int64
}

// snapshotMemoryDir records every regular file under dir, keyed by slash path.
// A missing dir is an empty snapshot.
func snapshotMemoryDir(t *testing.T, dir string) map[string]memoryDiskEntry {
	t.Helper()
	entries := map[string]memoryDiskEntry{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entries[filepath.ToSlash(rel)] = memoryDiskEntry{Content: string(raw), ModTime: info.ModTime().UnixNano()}
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot memory directory %s: %v", dir, err)
	}
	return entries
}

// expectedMemoryIndex is the index a scope renders from its pages, read
// straight off disk through the same ListPagesCtx/ProjectIndex a native session
// uses, never through the surface under test.
func expectedMemoryIndex(t *testing.T, root, dir string) string {
	t.Helper()
	env, err := execenv.NewConfinedFileEnvironment(root, dir)
	if err != nil {
		t.Fatalf("open memory env for %s: %v", dir, err)
	}
	defer env.Cleanup()
	pages, err := memorypages.ListPagesCtx(context.Background(), env)
	if err != nil {
		t.Fatalf("list memory pages for %s: %v", dir, err)
	}
	return memorypages.RenderIndex(pages)
}

// requireIndexLines pins that text renders every index line of the expected
// rendered index: the surface's MEMORY.md output is the generated index, not a
// hand-written file's bytes.
func requireIndexLines(t *testing.T, text, index, label string) {
	t.Helper()
	if strings.TrimSpace(index) == "" {
		t.Fatalf("%s expected index is empty; the fixture must seed pages", label)
	}
	for line := range strings.SplitSeq(index, "\n") {
		if line == "" {
			continue
		}
		if !strings.Contains(text, line) {
			t.Fatalf("%s does not render the generated index line %q; result text = %q", label, line, text)
		}
	}
}

// memoryAuditPath is the session-scoped audit journal beside the session state.
func memoryAuditPath(t *testing.T, f *acpMCPFixture, sessionID string) string {
	t.Helper()
	dir, err := schema.SessionDir(f.state, sessionID)
	if err != nil {
		t.Fatalf("resolve session dir: %v", err)
	}
	return filepath.Join(dir, "mcp-memory-audit.jsonl")
}

type memoryAuditRecord map[string]any

// readMemoryAudit parses every JSONL record; a missing journal is no records.
func readMemoryAudit(t *testing.T, path string) []memoryAuditRecord {
	t.Helper()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read memory audit %s: %v", path, err)
	}
	var records []memoryAuditRecord
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record memoryAuditRecord
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("memory audit line %q is not JSON: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

// auditString is one audit field read as a string, or "" when absent.
func auditString(record memoryAuditRecord, key string) string {
	value, _ := record[key].(string)
	return value
}

// auditRecordIndex finds the first record for one phase, operation, and page
// path, or -1.
func auditRecordIndex(records []memoryAuditRecord, phase, operation, page string) int {
	for i, record := range records {
		if auditString(record, "phase") == phase &&
			auditString(record, "operation") == operation &&
			auditString(record, "path") == page {
			return i
		}
	}
	return -1
}

// requireMemoryAuditAttempt pins the fail-closed attempt record the design
// requires before a mutation: its phase, operation, scope, page path, acting
// session id, and time. It returns the record's position in the journal.
func requireMemoryAuditAttempt(t *testing.T, auditPath, sessionID, operation, scope, page string) int {
	t.Helper()
	records := readMemoryAudit(t, auditPath)
	index := auditRecordIndex(records, "attempt", operation, page)
	if index < 0 {
		t.Fatalf("audit %s holds no attempt record for %s %q; records = %v", auditPath, operation, page, records)
	}
	record := records[index]
	if got := auditString(record, "scope"); got != scope {
		t.Fatalf("audit attempt %s %q scope = %q, want %q", operation, page, got, scope)
	}
	if got := auditString(record, "session_id"); got != sessionID {
		t.Fatalf("audit attempt %s %q session_id = %q, want the acting session %q", operation, page, got, sessionID)
	}
	if record["time"] == nil {
		t.Fatalf("audit attempt %s %q carries no time field; record = %v", operation, page, record)
	}
	return index
}

// requireMemoryAuditResult pins that a result record for the same operation
// and page follows the attempt, carrying the expected outcome. The design
// calls the result best-effort, so it is awaited rather than required to be
// present the instant the call answers.
func requireMemoryAuditResult(t *testing.T, auditPath, operation, page, outcome string, after int) {
	t.Helper()
	testwait.Until(t, "memory audit result record for "+operation+" "+page, func() bool {
		records := readMemoryAudit(t, auditPath)
		return auditRecordIndex(records, "result", operation, page) > after
	})
	records := readMemoryAudit(t, auditPath)
	index := auditRecordIndex(records, "result", operation, page)
	if index < 0 || index <= after {
		t.Fatalf("audit %s result record for %s %q = position %d, want a record after the attempt at %d",
			auditPath, operation, page, index, after)
	}
	if got := auditString(records[index], "outcome"); got != outcome {
		t.Fatalf("audit result %s %q outcome = %q, want %q", operation, page, got, outcome)
	}
}

// TestServeACPMCPMemoryToolsAnswerBothScopes pins each of the five memory tools
// answering real results over a real state root in both the personal and the
// project scope. Reads and searches run at an idle parent (they have no
// live-prompt gate); the mutators run under a held turn, and each is checked
// against the durable pages on disk.
func TestServeACPMCPMemoryToolsAnswerBothScopes(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)

	for _, scope := range []string{"personal", "project"} {
		dir := memoryScopeDir(t, f.root, projectID, scope)
		writeMemoryFixture(t, dir, "read.md", memoryPageFixture("reading matters", "read page", "opaque-read-"+scope))
		writeMemoryFixture(t, dir, "search.md", memoryPageFixture("searching matters", "search page", "opaque-search-"+scope))
	}

	// Reads and searches at the idle parent.
	for i, scope := range []string{"personal", "project"} {
		dir := memoryScopeDir(t, f.root, projectID, scope)
		result, class, code := memoryCall(t, session, 10+i, "memory_read", map[string]any{
			"scope":     scope,
			"file_path": "read.md",
		})
		requireMemorySuccess(t, result, class, code, "idle memory_read "+scope)
		if text := memoryResultText(t, result); !strings.Contains(text, "opaque-read-"+scope) {
			t.Fatalf("memory_read %s result text = %q, want the page body", scope, text)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "read.md")); err != nil || !strings.Contains(string(got), "opaque-read-"+scope) {
			t.Fatalf("memory_read %s changed or lost the durable page: %q, %v", scope, got, err)
		}

		found, class, code := memoryCall(t, session, 20+i, "memory_search", map[string]any{
			"scope":   scope,
			"pattern": "opaque-search-" + scope,
		})
		requireMemorySuccess(t, found, class, code, "idle memory_search "+scope)
		text := memoryResultText(t, found)
		if !strings.Contains(text, "search.md") || !strings.Contains(text, "opaque-search-"+scope) {
			t.Fatalf("memory_search %s result text = %q, want the matching page and line", scope, text)
		}
	}

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	for i, scope := range []string{"personal", "project"} {
		dir := memoryScopeDir(t, f.root, projectID, scope)

		// memory_write creates a page holding the when line and the body.
		written, class, code := memoryCall(t, session, 30+i, "memory_write", map[string]any{
			"scope":     scope,
			"file_path": "written.md",
			"when":      "when the written page matters",
			"body":      "# Written\n\nopaque-written-" + scope,
		})
		requireMemorySuccess(t, written, class, code, "memory_write "+scope)
		path := filepath.Join(dir, "written.md")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("memory_write %s did not persist %s: %v", scope, path, err)
		}
		page := memorypages.ParsePage("written.md", raw, time.Time{})
		if page.When != "when the written page matters" {
			t.Fatalf("memory_write %s persisted when = %q, want the submitted when line", scope, page.When)
		}
		if !strings.Contains(string(raw), "opaque-written-"+scope) {
			t.Fatalf("memory_write %s persisted %q, want the submitted body", scope, raw)
		}

		// memory_edit replaces the seeded body text.
		writeMemoryFixture(t, dir, "edited.md", memoryPageFixture("editing matters", "edit page", "keep opaque-before-"+scope+" close"))
		edited, class, code := memoryCall(t, session, 40+i, "memory_edit", map[string]any{
			"scope":     scope,
			"file_path": "edited.md",
			"edits": []any{map[string]any{
				"old_string": "opaque-before-" + scope,
				"new_string": "opaque-after-" + scope,
			}},
		})
		requireMemorySuccess(t, edited, class, code, "memory_edit "+scope)
		raw, err = os.ReadFile(filepath.Join(dir, "edited.md"))
		if err != nil {
			t.Fatalf("memory_edit %s lost the page: %v", scope, err)
		}
		if !strings.Contains(string(raw), "opaque-after-"+scope) || strings.Contains(string(raw), "opaque-before-"+scope) {
			t.Fatalf("memory_edit %s persisted %q, want the replacement only", scope, raw)
		}

		// memory_delete removes the page.
		writeMemoryFixture(t, dir, "deleted.md", memoryPageFixture("deleting matters", "delete page", "opaque-deleted-"+scope))
		deleted, class, code := memoryCall(t, session, 50+i, "memory_delete", map[string]any{
			"scope":     scope,
			"file_path": "deleted.md",
		})
		requireMemorySuccess(t, deleted, class, code, "memory_delete "+scope)
		if _, err := os.Stat(filepath.Join(dir, "deleted.md")); !os.IsNotExist(err) {
			t.Fatalf("memory_delete %s left deleted.md on disk: %v", scope, err)
		}
	}
}

// TestServeACPMCPMemoryIndexReadRendersWithoutMutation pins memory_read("MEMORY.md")
// answering the generated index rendered from the scope's pages, and changing
// nothing on disk: a hand-written legacy index remains byte-identical and no
// page is migrated or touched. Migration is a native-session action; the MCP
// read never calls MigrateScopeCtx.
func TestServeACPMCPMemoryIndexReadRendersWithoutMutation(t *testing.T) {
	f, _, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)
	dir := memoryScopeDir(t, f.root, projectID, "personal")
	writeMemoryFixture(t, dir, "alpha.md", memoryPageFixture("when alpha matters", "alpha description", "# Alpha\n\nbody alpha"))
	writeMemoryFixture(t, dir, "nested/beta.md", memoryPageFixture("when beta matters", "beta description", "# Beta\n\nbody beta"))
	writeMemoryFixture(t, dir, "gamma.md", memoryPageFixture("when gamma matters", "gamma description", "# Gamma\n\nbody gamma"))
	writeMemoryFixture(t, dir, "delta.md", memoryPageFixture("when delta matters", "delta description", "# Delta\n\nbody delta"))
	// A legacy hand-written index: a migrating session would consume it and
	// rewrite pages; this read must leave it and every page untouched.
	writeMemoryFixture(t, dir, "MEMORY.md", "# Memory\n\n- [alpha.md](alpha.md) — legacy alpha\n")

	index := expectedMemoryIndex(t, f.root, "memory")
	before := snapshotMemoryDir(t, dir)

	result, class, code := memoryCall(t, session, 10, "memory_read", map[string]any{
		"scope":     "personal",
		"file_path": "MEMORY.md",
	})
	requireMemorySuccess(t, result, class, code, "memory_read MEMORY.md")
	requireIndexLines(t, memoryResultText(t, result), index, "memory_read MEMORY.md")

	// Requesting numbered windows with offset and limit must slice the index
	// instead of repeating the whole rendering on every page.
	page1, class, code := memoryCall(t, session, 11, "memory_read", map[string]any{
		"scope":     "personal",
		"file_path": "MEMORY.md",
		"offset":    1,
		"limit":     2,
	})
	requireMemorySuccess(t, page1, class, code, "memory_read MEMORY.md page 1")
	page2, class, code := memoryCall(t, session, 12, "memory_read", map[string]any{
		"scope":     "personal",
		"file_path": "MEMORY.md",
		"offset":    3,
		"limit":     2,
	})
	requireMemorySuccess(t, page2, class, code, "memory_read MEMORY.md page 2")
	text1 := page1.Content[0].Text
	text2 := page2.Content[0].Text
	if text1 == text2 {
		t.Fatalf("windowed MEMORY.md reads repeated identical output:\npage1=%q\npage2=%q", text1, text2)
	}
	body1, footer1, hasFooter := strings.Cut(text1, "\n\n")
	if !hasFooter || !strings.Contains(footer1, "offset=3") {
		t.Fatalf("windowed MEMORY.md page 1 missing continuation footer with offset=3 (hasFooter=%t): %q", hasFooter, text1)
	}
	if lines1 := strings.Split(strings.TrimSuffix(body1, "\n"), "\n"); len(lines1) != 2 {
		t.Fatalf("windowed MEMORY.md page 1 had %d body lines, want 2: %q", len(lines1), text1)
	}
	if lines2 := strings.Split(strings.TrimSuffix(text2, "\n"), "\n"); len(lines2) != 2 {
		t.Fatalf("windowed MEMORY.md page 2 had %d lines, want 2: %q", len(lines2), text2)
	}

	after := snapshotMemoryDir(t, dir)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("memory_read MEMORY.md changed the scope on disk: before %v, after %v", before, after)
	}
}

// TestServeACPMCPMemoryIndexMutationsRefused pins that a write, edit, or delete
// of the generated index is a tool-level error result and leaves the scope
// unchanged. Delete is the reviewer-note extra: the native handler refuses an
// index path for every operation, so a hand-written MEMORY.md is never removed.
func TestServeACPMCPMemoryIndexMutationsRefused(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)
	dir := memoryScopeDir(t, f.root, projectID, "personal")
	writeMemoryFixture(t, dir, "kept.md", memoryPageFixture("keeping matters", "kept page", "body kept"))
	writeMemoryFixture(t, dir, "MEMORY.md", "# Memory\n\n- [kept.md](kept.md) — kept\n")
	before := snapshotMemoryDir(t, dir)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	cases := []struct {
		tool      string
		arguments map[string]any
	}{
		{"memory_write", map[string]any{
			"scope":     "personal",
			"file_path": "MEMORY.md",
			"when":      "when the index matters",
			"body":      "replacement",
		}},
		{"memory_edit", map[string]any{
			"scope":     "personal",
			"file_path": "MEMORY.md",
			"edits": []any{map[string]any{
				"old_string": "kept",
				"new_string": "changed",
			}},
		}},
		{"memory_delete", map[string]any{
			"scope":     "personal",
			"file_path": "MEMORY.md",
		}},
	}
	for i, tc := range cases {
		result, class, code := memoryCall(t, session, 20+i, tc.tool, tc.arguments)
		requireMemoryRefusal(t, result, class, code, tc.tool+" MEMORY.md")
	}

	after := snapshotMemoryDir(t, dir)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("a refused MEMORY.md mutation changed the scope: before %v, after %v", before, after)
	}

	// Omitting body on memory_write must refuse and leave the existing page
	// intact; passing an explicit empty body still succeeds.
	omitBody, class, code := memoryCall(t, session, 40, "memory_write", map[string]any{
		"scope":     "personal",
		"file_path": "kept.md",
		"when":      "keeping matters",
	})
	requireMemoryRefusal(t, omitBody, class, code, "memory_write omitting body")
	gotKept, err := os.ReadFile(filepath.Join(dir, "kept.md"))
	if err != nil {
		t.Fatalf("ReadFile kept.md: %v", err)
	}
	if !strings.Contains(string(gotKept), "body kept") {
		t.Fatalf("memory_write omitting body overwrote kept.md: %q", string(gotKept))
	}
	emptyBody, class, code := memoryCall(t, session, 41, "memory_write", map[string]any{
		"scope":     "personal",
		"file_path": "kept.md",
		"when":      "keeping matters",
		"body":      "",
	})
	requireMemorySuccess(t, emptyBody, class, code, "memory_write explicit empty body")
}

// TestServeACPMCPMemoryMediaRefused pins that a memory_read input the native
// image/document parsers detect is refused as a tool-level error result, not
// returned as base64. The fixtures are the shapes the native detectors accept:
// a recognized extension, and magic bytes under an unrecognized extension.
func TestServeACPMCPMemoryMediaRefused(t *testing.T) {
	f, _, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)
	dir := memoryScopeDir(t, f.root, projectID, "personal")
	png := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D}
	pdf := []byte("%PDF-1.7\n1 0 obj\n")
	writeMemoryFixture(t, dir, "diagram.png", string(png))
	writeMemoryFixture(t, dir, "scan.dat", string(png))
	writeMemoryFixture(t, dir, "document.pdf", string(pdf))
	writeMemoryFixture(t, dir, "report.bin", string(pdf))
	before := snapshotMemoryDir(t, dir)

	for i, file := range []string{"diagram.png", "scan.dat", "document.pdf", "report.bin"} {
		result, class, code := memoryCall(t, session, 10+i, "memory_read", map[string]any{
			"scope":     "personal",
			"file_path": file,
		})
		requireMemoryRefusal(t, result, class, code, "memory_read "+file)
		if text := memoryResultText(t, result); strings.Contains(text, "iVBORw0KGgo") || strings.Contains(text, "JVBERi0") {
			t.Fatalf("memory_read %s returned encoded media rather than refusing it", file)
		}
	}

	after := snapshotMemoryDir(t, dir)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("refused media reads changed the scope: before %v, after %v", before, after)
	}
}

// TestServeACPMCPMemoryWriteRetryIdempotent pins the design's idempotent
// memory_write: a client re-applying the identical write after a lost reply
// answers success and leaves one page holding one copy of the content.
func TestServeACPMCPMemoryWriteRetryIdempotent(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)
	dir := memoryScopeDir(t, f.root, projectID, "personal")
	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	arguments := map[string]any{
		"scope":     "personal",
		"file_path": "retry-write.md",
		"when":      "when the retry matters",
		"body":      "# Retry\n\nopaque-retry-write",
	}
	first, class, code := memoryCall(t, session, 10, "memory_write", arguments)
	requireMemorySuccess(t, first, class, code, "first memory_write")

	// The recovery contract: a caller that lost the reply reads the page first
	// and sees the write already landed exactly once.
	recovered, class, code := memoryCall(t, session, 11, "memory_read", map[string]any{
		"scope":     "personal",
		"file_path": "retry-write.md",
	})
	requireMemorySuccess(t, recovered, class, code, "memory_read after the lost reply")
	if got := strings.Count(memoryResultOutput(t, recovered), "opaque-retry-write"); got != 1 {
		t.Fatalf("read-first memory_read holds %d copies of the body, want exactly 1", got)
	}

	resent, class, code := memoryCall(t, session, 12, "memory_write", arguments)
	requireMemorySuccess(t, resent, class, code, "resent memory_write")
	afterRetry, class, code := memoryCall(t, session, 13, "memory_read", map[string]any{
		"scope":     "personal",
		"file_path": "retry-write.md",
	})
	requireMemorySuccess(t, afterRetry, class, code, "memory_read after the retry")
	if got := strings.Count(memoryResultOutput(t, afterRetry), "opaque-retry-write"); got != 1 {
		t.Fatalf("post-retry memory_read holds %d copies of the body, want exactly 1", got)
	}

	path := filepath.Join(dir, "retry-write.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("retried memory_write left no page: %v", err)
	}
	for _, want := range []string{"opaque-retry-write", "when the retry matters", "by: " + entry.SessionID} {
		if got := strings.Count(string(raw), want); got != 1 {
			t.Fatalf("retried memory_write page holds %d copies of %q, want exactly 1; page = %q", got, want, raw)
		}
	}
	if pages := snapshotMemoryDir(t, dir); len(pages) != 1 {
		t.Fatalf("retried memory_write left %d files in the scope, want the one page", len(pages))
	}
}

// TestServeACPMCPMemoryDeleteRetryIdempotent pins the design's idempotent
// memory_delete: the second delete of the same page is not a crash and not a
// false success about work it did. The native handler treats a missing file as
// a no-op success ("Removed or already absent", agent/session_tools_memory.go
// execMemoryDelete), so the re-applied delete answers a successful result and
// the page stays gone.
func TestServeACPMCPMemoryDeleteRetryIdempotent(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)
	dir := memoryScopeDir(t, f.root, projectID, "personal")
	writeMemoryFixture(t, dir, "retry-delete.md", memoryPageFixture("deleting matters", "delete page", "opaque-retry-delete"))
	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	arguments := map[string]any{"scope": "personal", "file_path": "retry-delete.md"}
	first, class, code := memoryCall(t, session, 10, "memory_delete", arguments)
	requireMemorySuccess(t, first, class, code, "first memory_delete")
	if _, err := os.Stat(filepath.Join(dir, "retry-delete.md")); !os.IsNotExist(err) {
		t.Fatalf("first memory_delete left the page on disk: %v", err)
	}

	// The recovery contract: a caller that lost the reply reads the page first;
	// the read refuses because the durable page is already gone.
	recovered, class, code := memoryCall(t, session, 11, "memory_read", map[string]any{
		"scope":     "personal",
		"file_path": "retry-delete.md",
	})
	if class != mcpReplyResult || !recovered.IsError {
		t.Fatalf("read-first memory_read outcome = %q with code %d, isError = %t, want the tool-level refusal for the removed page",
			class, code, recovered.IsError)
	}

	resent, class, code := memoryCall(t, session, 12, "memory_delete", arguments)
	// The native rule: an already-absent page is a no-op success.
	requireMemorySuccess(t, resent, class, code, "resent memory_delete")
	if _, err := os.Stat(filepath.Join(dir, "retry-delete.md")); !os.IsNotExist(err) {
		t.Fatalf("resent memory_delete recreated or left the page: %v", err)
	}
	afterRetry, class, code := memoryCall(t, session, 13, "memory_read", map[string]any{
		"scope":     "personal",
		"file_path": "retry-delete.md",
	})
	if class != mcpReplyResult || !afterRetry.IsError {
		t.Fatalf("post-retry memory_read outcome = %q with code %d, isError = %t, want the page to stay gone",
			class, code, afterRetry.IsError)
	}
}

// TestServeACPMCPMemoryEditRetryMatrix pins the design's not-idempotent edit
// cases. A re-applied edit whose old_string is already replaced answers the
// native not-found refusal as a tool-level error and changes nothing. The
// documented double-edit — new_string contains old_string — is pinned as
// documented: the second application can apply again.
func TestServeACPMCPMemoryEditRetryMatrix(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)
	dir := memoryScopeDir(t, f.root, projectID, "personal")
	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	// (a) old_string already replaced: the retry is refused, content stable.
	writeMemoryFixture(t, dir, "retry-edit.md", memoryPageFixture("editing matters", "edit page", "keep opaque-old close"))
	arguments := map[string]any{
		"scope":     "personal",
		"file_path": "retry-edit.md",
		"edits": []any{map[string]any{
			"old_string": "opaque-old",
			"new_string": "opaque-new",
		}},
	}
	first, class, code := memoryCall(t, session, 10, "memory_edit", arguments)
	requireMemorySuccess(t, first, class, code, "first memory_edit")
	path := filepath.Join(dir, "retry-edit.md")
	afterFirst, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("first memory_edit lost the page: %v", err)
	}
	if !strings.Contains(string(afterFirst), "opaque-new") {
		t.Fatalf("first memory_edit persisted %q, want the replacement", afterFirst)
	}

	// The recovery contract: a caller that lost the reply reads the page first
	// and sees the replacement already applied.
	recovered, class, code := memoryCall(t, session, 11, "memory_read", map[string]any{
		"scope":     "personal",
		"file_path": "retry-edit.md",
	})
	requireMemorySuccess(t, recovered, class, code, "memory_read after the lost reply")
	if text := memoryResultText(t, recovered); !strings.Contains(text, "opaque-new") || strings.Contains(text, "opaque-old") {
		t.Fatalf("read-first memory_read = %q, want the replacement without the old string", text)
	}

	resent, class, code := memoryCall(t, session, 12, "memory_edit", arguments)
	requireMemoryRefusal(t, resent, class, code, "resent memory_edit after the old string was replaced")
	afterRetry, class, code := memoryCall(t, session, 13, "memory_read", map[string]any{
		"scope":     "personal",
		"file_path": "retry-edit.md",
	})
	requireMemorySuccess(t, afterRetry, class, code, "memory_read after the refused retry")
	if text := memoryResultText(t, afterRetry); !strings.Contains(text, "opaque-new") || strings.Contains(text, "opaque-old") {
		t.Fatalf("post-retry memory_read = %q, want the replacement unchanged", text)
	}
	afterResent, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("resent memory_edit lost the page: %v", err)
	}
	if !bytes.Equal(afterResent, afterFirst) {
		t.Fatalf("refused memory_edit changed the page: before %q, after %q", afterFirst, afterResent)
	}

	// (b) documented double-edit: new_string contains old_string, so a second
	// application finds the old string inside the replacement and applies again.
	writeMemoryFixture(t, dir, "double-edit.md", memoryPageFixture("double edit matters", "double edit page", "keep alpha close"))
	doubleEdit := map[string]any{
		"scope":     "personal",
		"file_path": "double-edit.md",
		"edits": []any{map[string]any{
			"old_string": "alpha",
			"new_string": "alpha beta",
		}},
	}
	for i := range 2 {
		result, class, code := memoryCall(t, session, 20+i, "memory_edit", doubleEdit)
		requireMemorySuccess(t, result, class, code, "documented double memory_edit")
	}
	doubled, err := os.ReadFile(filepath.Join(dir, "double-edit.md"))
	if err != nil {
		t.Fatalf("documented double edit lost the page: %v", err)
	}
	if !strings.Contains(string(doubled), "keep alpha beta beta close") {
		t.Fatalf("documented double edit persisted %q, want the second application pinned as documented", doubled)
	}
}

// TestServeACPMCPMemoryByStamping pins the native by: stamping rule on writes
// and edits: a stampable .md page gains the acting session's by line, while a
// non-.md file and a page whose frontmatter is a flow mapping are skipped
// rather than broken.
func TestServeACPMCPMemoryByStamping(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)
	dir := memoryScopeDir(t, f.root, projectID, "personal")
	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	// memory_write of a .md page stamps by.
	written, class, code := memoryCall(t, session, 10, "memory_write", map[string]any{
		"scope":     "personal",
		"file_path": "stamped.md",
		"when":      "when stamping matters",
		"body":      "# Stamped\n\nbody",
	})
	requireMemorySuccess(t, written, class, code, "memory_write stamped page")
	raw, err := os.ReadFile(filepath.Join(dir, "stamped.md"))
	if err != nil {
		t.Fatalf("stamped write left no page: %v", err)
	}
	if page := memorypages.ParsePage("stamped.md", raw, time.Time{}); page.By != entry.SessionID {
		t.Fatalf("memory_write stamped page by = %q, want the acting session %q", page.By, entry.SessionID)
	}

	// memory_edit of a .md page stamps by.
	writeMemoryFixture(t, dir, "stamped-edit.md", "---\ndescription: edit stamp\nupdated: 2026-10-01\n---\n\nkeep opaque-before close")
	edited, class, code := memoryCall(t, session, 11, "memory_edit", map[string]any{
		"scope":     "personal",
		"file_path": "stamped-edit.md",
		"edits": []any{map[string]any{
			"old_string": "opaque-before",
			"new_string": "opaque-after",
		}},
	})
	requireMemorySuccess(t, edited, class, code, "memory_edit stamped page")
	raw, err = os.ReadFile(filepath.Join(dir, "stamped-edit.md"))
	if err != nil {
		t.Fatalf("stamped memory_edit left no page: %v", err)
	}
	if page := memorypages.ParsePage("stamped-edit.md", raw, time.Time{}); page.By != entry.SessionID {
		t.Fatalf("memory_edit stamped page by = %q, want the acting session %q", page.By, entry.SessionID)
	}

	// memory_write of a non-.md file inserts no stamp.
	plain, class, code := memoryCall(t, session, 12, "memory_write", map[string]any{
		"scope":     "personal",
		"file_path": "stamped.txt",
		"when":      "when a non markdown file matters",
		"body":      "plain body",
	})
	requireMemorySuccess(t, plain, class, code, "memory_write non-.md file")
	raw, err = os.ReadFile(filepath.Join(dir, "stamped.txt"))
	if err != nil {
		t.Fatalf("non-.md write left no file: %v", err)
	}
	if strings.Contains(string(raw), "by:") || strings.Contains(string(raw), "updated:") {
		t.Fatalf("non-.md write gained a stamp: %q", raw)
	}

	// memory_edit of flow-mapping frontmatter inserts no stamp and leaves the
	// frontmatter readable as written.
	writeMemoryFixture(t, dir, "flow.md", "---\n{when: flow page}\n---\n\nkeep opaque-before close")
	flow, class, code := memoryCall(t, session, 13, "memory_edit", map[string]any{
		"scope":     "personal",
		"file_path": "flow.md",
		"edits": []any{map[string]any{
			"old_string": "opaque-before",
			"new_string": "opaque-after",
		}},
	})
	requireMemorySuccess(t, flow, class, code, "memory_edit flow-mapping page")
	raw, err = os.ReadFile(filepath.Join(dir, "flow.md"))
	if err != nil {
		t.Fatalf("flow-mapping edit left no page: %v", err)
	}
	if strings.Contains(string(raw), "by:") || strings.Contains(string(raw), "updated:") {
		t.Fatalf("flow-mapping page gained a stamp: %q", raw)
	}
	if !strings.Contains(string(raw), "{when: flow page}") || !strings.Contains(string(raw), "opaque-after") {
		t.Fatalf("flow-mapping edit persisted %q, want the frontmatter kept and the body edited", raw)
	}
}

// TestServeACPMCPMemoryAuditTwoPhase pins the two-phase audit for all three
// mutations: a fail-closed attempt record is present before the mutation runs
// and a result record follows success, in <sessionDir>/mcp-memory-audit.jsonl.
func TestServeACPMCPMemoryAuditTwoPhase(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)
	dir := memoryScopeDir(t, f.root, projectID, "personal")
	writeMemoryFixture(t, dir, "audit-edit.md", memoryPageFixture("auditing edits", "audit edit page", "keep opaque-before close"))
	writeMemoryFixture(t, dir, "audit-delete.md", memoryPageFixture("auditing deletes", "audit delete page", "opaque-audit-delete"))
	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)
	auditPath := memoryAuditPath(t, f, entry.SessionID)

	cases := []struct {
		tool      string
		arguments map[string]any
		operation string
		page      string
	}{
		{"memory_write", map[string]any{
			"scope":     "personal",
			"file_path": "audit-write.md",
			"when":      "auditing writes",
			"body":      "# Audit\n\nopaque-audit-write",
		}, "write", "audit-write.md"},
		{"memory_edit", map[string]any{
			"scope":     "personal",
			"file_path": "audit-edit.md",
			"edits": []any{map[string]any{
				"old_string": "opaque-before",
				"new_string": "opaque-after",
			}},
		}, "edit", "audit-edit.md"},
		{"memory_delete", map[string]any{
			"scope":     "personal",
			"file_path": "audit-delete.md",
		}, "delete", "audit-delete.md"},
	}
	for i, tc := range cases {
		result, class, code := memoryCall(t, session, 10+i, tc.tool, tc.arguments)
		requireMemorySuccess(t, result, class, code, tc.tool+" audit")
		attempt := requireMemoryAuditAttempt(t, auditPath, entry.SessionID, tc.operation, "personal", tc.page)
		requireMemoryAuditResult(t, auditPath, tc.operation, tc.page, "ok", attempt)
	}
}

// TestServeACPMCPMemoryAuditFailedAppendAborts pins the fail-closed half: when
// the attempt record cannot be appended, the mutation does not run and the page
// is unchanged. The audit path is made unappendable with a directory, so any
// append attempt for this call fails.
func TestServeACPMCPMemoryAuditFailedAppendAborts(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)
	dir := memoryScopeDir(t, f.root, projectID, "personal")
	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	auditPath := memoryAuditPath(t, f, entry.SessionID)
	if err := os.MkdirAll(filepath.Dir(auditPath), 0o700); err != nil {
		t.Fatalf("create the session directory: %v", err)
	}
	if err := os.Mkdir(auditPath, 0o700); err != nil {
		t.Fatalf("make the audit path unappendable: %v", err)
	}

	result, class, code := memoryCall(t, session, 10, "memory_write", map[string]any{
		"scope":     "personal",
		"file_path": "aborted.md",
		"when":      "when the audit fails",
		"body":      "# Aborted\n\nopaque-aborted",
	})
	requireMemoryRefusal(t, result, class, code, "memory_write with a failed attempt append")
	if _, err := os.Stat(filepath.Join(dir, "aborted.md")); !os.IsNotExist(err) {
		t.Fatalf("memory_write ran despite the failed attempt append: %v", err)
	}
}

// TestServeACPMCPMemoryFailedMutationRecordsFailedOutcome pins the failure
// half of the two-phase audit: a mutation whose operation fails after the
// attempt record still appends a result record naming the failed outcome, so
// the journal never holds an attempt a reader must attribute to a crash. A
// directory at the page path makes each mutator fail after its attempt.
func TestServeACPMCPMemoryFailedMutationRecordsFailedOutcome(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)
	dir := memoryScopeDir(t, f.root, projectID, "personal")
	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)
	auditPath := memoryAuditPath(t, f, entry.SessionID)

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create the personal memory scope: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "blocked.md"), 0o700); err != nil {
		t.Fatalf("block the page path with a directory: %v", err)
	}

	cases := []struct {
		tool      string
		arguments map[string]any
		operation string
	}{
		{"memory_write", map[string]any{
			"scope":     "personal",
			"file_path": "blocked.md",
			"when":      "when the page path is blocked",
			"body":      "# Blocked\n\nopaque-blocked",
		}, "write"},
		{"memory_edit", map[string]any{
			"scope":     "personal",
			"file_path": "blocked.md",
			"edits": []any{map[string]any{
				"old_string": "opaque-before",
				"new_string": "opaque-after",
			}},
		}, "edit"},
		{"memory_delete", map[string]any{
			"scope":     "personal",
			"file_path": "blocked.md",
		}, "delete"},
	}
	for i, tc := range cases {
		result, class, code := memoryCall(t, session, 10+i, tc.tool, tc.arguments)
		requireMemoryRefusal(t, result, class, code, tc.tool+" against a blocked page path")
		attempt := requireMemoryAuditAttempt(t, auditPath, entry.SessionID, tc.operation, "personal", "blocked.md")
		requireMemoryAuditResult(t, auditPath, tc.operation, "blocked.md", "failed", attempt)
	}
}

// TestServeACPMCPMemorySchemaOmitsVisionAndPages is a CONTROL (expected PASS on
// the clean tip): the advertised memory_read schema carries neither
// vision_prompt nor pages, because the MCP read is text-only. It is vacuous
// under today's intentionally-minimal schema and load-bearing once typed
// schemas land.
func TestServeACPMCPMemorySchemaOmitsVisionAndPages(t *testing.T) {
	_, _, _, session := bootMCPSurface(t, "mcp-memory-surface")

	raw, class, code := session.call(5, "tools/list", map[string]any{}, mcpHelperCallWait)
	if class != mcpReplyResult {
		t.Fatalf("tools/list outcome = %q with code %d, want a result", class, code)
	}
	var listed struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"` //nolint:tagliatelle // tools/list wire shape is camelCase
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("tools/list is not a tool list: %v", err)
	}
	var schema json.RawMessage
	for _, tool := range listed.Tools {
		if tool.Name == "memory_read" {
			schema = tool.InputSchema
			break
		}
	}
	if len(schema) == 0 {
		t.Fatalf("tools/list advertises no memory_read input schema")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(schema, &fields); err != nil {
		t.Fatalf("memory_read input schema is not an object: %v", err)
	}
	properties := map[string]json.RawMessage{}
	if rawProperties, ok := fields["properties"]; ok {
		if err := json.Unmarshal(rawProperties, &properties); err != nil {
			t.Fatalf("memory_read input schema properties is not an object: %v", err)
		}
	}
	for _, name := range []string{"vision_prompt", "pages"} {
		if _, ok := fields[name]; ok {
			t.Fatalf("memory_read input schema carries a %s property, want it omitted", name)
		}
		if _, ok := properties[name]; ok {
			t.Fatalf("memory_read input schema properties contain %s, want it omitted", name)
		}
	}
}

// TestServeACPMCPMemoryStateRootNotPersisted is a CONTROL (expected PASS on the
// clean tip): MemoryStateRoot is never serialized into meta.json (json:"-"),
// while the persisted binding carries MemoryProjectID.
func TestServeACPMCPMemoryStateRootNotPersisted(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	f.completeTurn(client, entry, "mcp-memory-root-not-persisted")

	meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
	if err != nil {
		t.Fatalf("load session meta: %v", err)
	}
	if meta.Config.MemoryProjectID == "" {
		t.Fatalf("session meta MemoryProjectID is empty after an opted-in start")
	}
	raw, err := os.ReadFile(schema.SessionMetaPath(f.state, entry.SessionID))
	if err != nil {
		t.Fatalf("read the persisted session meta: %v", err)
	}
	// The key check is quoted, so a project id that happens to spell the
	// field's name is not mistaken for the field.
	for _, banned := range []string{"\"MemoryStateRoot\":", "\"memory_state_root\":"} {
		if strings.Contains(string(raw), banned) {
			t.Fatalf("persisted meta.json carries the MemoryStateRoot key %q, want it absent: %s", banned, raw)
		}
	}
}

// TestServeACPMCPMemoryResumeResolvesFreshStateRoot pins the binding fact that
// makes the state root fresh on every start: a resumed session whose
// XDG_STATE_HOME moved resolves memory reads against the NEW root's pages,
// using the persisted MemoryProjectID. It fails today because the tools are not
// implemented; the control above covers the persisted-shape half.
func TestServeACPMCPMemoryResumeResolvesFreshStateRoot(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") + "\n[mcp.fixture]\ntools = true\n")
	_, entry, closeOwner := f.boot("--acp-harness", "fixture")
	projectID := memoryProjectID(t, f, entry.SessionID)
	closeOwner()

	// Move the evener-wide state root between the start and the resume.
	movedHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", movedHome)
	movedRoot, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatalf("resolve the moved state root: %v", err)
	}
	if movedRoot == f.root {
		t.Fatalf("the moved state root %q equals the original %q, so the fixture cannot tell them apart", movedRoot, f.root)
	}
	// The harness registry the resume resolves lives under the moved root, so
	// carry it over; only the memory state root is under test here.
	if err := os.MkdirAll(movedRoot, 0o700); err != nil {
		t.Fatalf("create the moved state root: %v", err)
	}
	registry, err := os.ReadFile(filepath.Join(f.root, "acp-harnesses.toml"))
	if err != nil {
		t.Fatalf("read the harness registry: %v", err)
	}
	if err := os.WriteFile(filepath.Join(movedRoot, "acp-harnesses.toml"), registry, 0o600); err != nil {
		t.Fatalf("carry the harness registry to the moved root: %v", err)
	}
	dir := memoryScopeDir(t, movedRoot, projectID, "project")
	writeMemoryFixture(t, dir, "moved.md", memoryPageFixture("after the move", "moved page", "opaque-moved-page"))

	_, _, closeResumed := f.boot("--resume", entry.SessionID)
	defer closeResumed()
	stdio := requireEvenerStdio(t, f.recordedServers("session-resume-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	result, class, code := memoryCall(t, session, 10, "memory_read", map[string]any{
		"scope":     "project",
		"file_path": "moved.md",
	})
	requireMemorySuccess(t, result, class, code, "resumed memory_read against the moved root")
	if text := memoryResultText(t, result); !strings.Contains(text, "opaque-moved-page") {
		t.Fatalf("resumed memory_read result text = %q, want the page from the moved state root", text)
	}
}

// TestServeACPMCPMemoryResultsCarryObjectStateAndRawText pins the memory tools'
// wire shape. The pinned SDK requires structuredContent to marshal to a JSON
// object, so each result carries an object whose path names the page (or the
// search target) and whose output is the native result text, and
// content[0].text is that same text RAW: a harness rendering content text must
// see the page, never the JSON-quoted form.
//
// The native memory tools return text rather than a State map, so the object
// fields are the native names the result text is built from: path (the page
// the native result names, also the audit record's key) and output
// (tool.TextResult.Output, the field a native read carries its text in).
func TestServeACPMCPMemoryResultsCarryObjectStateAndRawText(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)
	dir := memoryScopeDir(t, f.root, projectID, "personal")
	writeMemoryFixture(t, dir, "wire-read.md", memoryPageFixture("wire shaping matters", "wire read page", "opaque-wire-read body"))
	writeMemoryFixture(t, dir, "wire-search.md", memoryPageFixture("wire search matters", "wire search page", "opaque-wire-search"))
	writeMemoryFixture(t, dir, "wire-edit.md", memoryPageFixture("wire edit matters", "wire edit page", "keep opaque-wire-before close"))
	writeMemoryFixture(t, dir, "wire-delete.md", memoryPageFixture("wire delete matters", "wire delete page", "opaque-wire-delete"))
	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	cases := []struct {
		label     string
		tool      string
		arguments map[string]any
		path      string
		carries   string
	}{
		{"memory_read page", "memory_read", map[string]any{
			"scope":     "personal",
			"file_path": "wire-read.md",
		}, "wire-read.md", "opaque-wire-read"},
		{"memory_read index", "memory_read", map[string]any{
			"scope":     "personal",
			"file_path": "MEMORY.md",
		}, "MEMORY.md", "- [wire-read.md](wire-read.md)"},
		{"memory_search", "memory_search", map[string]any{
			"scope":   "personal",
			"pattern": "opaque-wire-search",
		}, ".", "opaque-wire-search"},
		{"memory_write", "memory_write", map[string]any{
			"scope":     "personal",
			"file_path": "wire-write.md",
			"when":      "wire write matters",
			"body":      "# Wire\n\nopaque-wire-write",
		}, "wire-write.md", "wire-write.md"},
		{"memory_edit", "memory_edit", map[string]any{
			"scope":     "personal",
			"file_path": "wire-edit.md",
			"edits": []any{map[string]any{
				"old_string": "opaque-wire-before",
				"new_string": "opaque-wire-after",
			}},
		}, "wire-edit.md", "wire-edit.md"},
		{"memory_delete", "memory_delete", map[string]any{
			"scope":     "personal",
			"file_path": "wire-delete.md",
		}, "wire-delete.md", "wire-delete.md"},
	}
	for i, tc := range cases {
		result, class, code := memoryCall(t, session, 20+i, tc.tool, tc.arguments)
		if class != mcpReplyResult || result.IsError {
			t.Errorf("%s outcome = %q with code %d and isError = %t, want a successful tool result", tc.label, class, code, result.IsError)
			continue
		}
		object := map[string]any{}
		if err := json.Unmarshal(result.StructuredContent, &object); err != nil {
			t.Errorf("%s structuredContent is not a JSON object: %v (raw %q)", tc.label, err, result.StructuredContent)
			continue
		}
		if got := object["path"]; got != tc.path {
			t.Errorf("%s structuredContent path = %v, want %q", tc.label, got, tc.path)
		}
		output, ok := object["output"].(string)
		if !ok {
			t.Errorf("%s structuredContent output = %v, want the raw result text", tc.label, object["output"])
			continue
		}
		if len(result.Content) == 0 || result.Content[0].Type != "text" {
			t.Errorf("%s carries no content text", tc.label)
			continue
		}
		text := result.Content[0].Text
		if output != text {
			t.Errorf("%s content[0].text = %q, want the structuredContent output %q", tc.label, text, output)
		}
		if strings.HasPrefix(text, "\"") {
			t.Errorf("%s content[0].text = %q, want the raw text, not a JSON-quoted form", tc.label, text)
		}
		if strings.Contains(text, "\\n") {
			t.Errorf("%s content[0].text carries escaped newlines instead of the raw text: %q", tc.label, text)
		}
		if !strings.Contains(text, tc.carries) {
			t.Errorf("%s content[0].text = %q, want it to carry %q", tc.label, text, tc.carries)
		}
	}
}

// TestServeACPMCPMemoryIndexSliceReportsContinuationOffset pins that reading a
// truncated window of MEMORY.md appends the native continuation offset so the
// harness knows more entries exist, while a full read omits it.
func TestServeACPMCPMemoryIndexSliceReportsContinuationOffset(t *testing.T) {
	f, _, entry, session := bootMCPSurface(t, "mcp-memory-surface")
	projectID := memoryProjectID(t, f, entry.SessionID)
	dir := memoryScopeDir(t, f.root, projectID, "personal")
	for _, name := range []string{"alpha.md", "beta.md", "gamma.md", "delta.md"} {
		writeMemoryFixture(t, dir, name, memoryPageFixture("when "+name, name, "# "+name+"\n\nbody"))
	}

	sliced, class, code := memoryCall(t, session, 10, "memory_read", map[string]any{
		"scope":     "personal",
		"file_path": "MEMORY.md",
		"offset":    1,
		"limit":     2,
	})
	if class != mcpReplyResult || sliced.IsError {
		t.Fatalf("sliced MEMORY.md outcome = %q code=%d isError=%t, want result", class, code, sliced.IsError)
	}
	if len(sliced.Content) == 0 || !strings.Contains(sliced.Content[0].Text, "offset=3") {
		t.Fatalf("sliced MEMORY.md output omitted next offset=3: %+v", sliced.Content)
	}

	full, class, code := memoryCall(t, session, 11, "memory_read", map[string]any{
		"scope":     "personal",
		"file_path": "MEMORY.md",
		"offset":    1,
		"limit":     20,
	})
	if class != mcpReplyResult || full.IsError {
		t.Fatalf("full MEMORY.md outcome = %q code=%d isError=%t, want result", class, code, full.IsError)
	}
	if len(full.Content) == 0 || strings.Contains(full.Content[0].Text, "offset=") {
		t.Fatalf("full MEMORY.md output carried an unexpected continuation offset: %+v", full.Content)
	}
}
