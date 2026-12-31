//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

// The notes and URL tools the ACP MCP surface exposes keep the native tool
// contract from agent/session_tools_notes.go. Their arguments are:
//
//	notes_agent_set  {"note": string}
//	urls_add         {"url": string, "label": string (optional)}
//	urls_remove      {"id": string}
//	notes_read       {}
//
// A successful call answers a JSON-RPC result whose structuredContent mirrors
// the native tool's State map: {"humanNote", "agentNote", "urls"} for
// notes_read, {"agentNote"} for notes_agent_set, one URL entry for urls_add,
// and {"id"} for urls_remove. A URL entry uses schema.SessionURL's own JSON
// shape, whose id is the handle urls_remove takes back.
//
// Tool-level refusals — an unknown URL id, an invalid or out-of-scope URL, a
// label over the limit — surface the MCP way: a JSON-RPC result with isError
// true, never a protocol error. Admission refusals stay JSON-RPC error objects
// with their stable codes (-32010/-32011/-32012), so a client tells "the tool
// refused this input" from "this call was not admitted" by reply shape alone.
// No assertion here reads message text.

// mcpNotesToolResult is the wire shape of one tools/call result. Only the
// fields the contract observes are decoded; content text is never asserted.
type mcpNotesToolResult struct {
	StructuredContent json.RawMessage `json:"structuredContent"` //nolint:tagliatelle // MCP tool result wire shape is camelCase
	IsError           bool            `json:"isError"`           //nolint:tagliatelle // MCP tool result wire shape is camelCase
}

// mcpSessionURLEntry is the structured form of one session URL in a
// notes_read result. Only the fields the contract observes are decoded.
type mcpSessionURLEntry struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// callNotesTool relays one notes/URL tool call and decodes its result when the
// helper answered one. A refusal is returned with its reply class and code so
// the caller decides which shape the contract requires.
func callNotesTool(t *testing.T, session *mcpSession, id int, tool string, arguments map[string]any) (mcpNotesToolResult, mcpReplyClass, int) {
	t.Helper()
	raw, class, code := session.call(id, "tools/call", map[string]any{
		"name":      tool,
		"arguments": arguments,
	}, mcpHelperCallWait)
	if class != mcpReplyResult {
		return mcpNotesToolResult{}, class, code
	}
	var result mcpNotesToolResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("tools/call %s result is not an MCP tool result: %v", tool, err)
	}
	return result, class, 0
}

// structured decodes a result's structuredContent as the object the notes
// tools answer with.
func (r mcpNotesToolResult) structured(t *testing.T, tool string) map[string]json.RawMessage {
	t.Helper()
	if len(r.StructuredContent) == 0 || string(r.StructuredContent) == "null" {
		t.Fatalf("tools/call %s result carries no structuredContent", tool)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(r.StructuredContent, &fields); err != nil {
		t.Fatalf("tools/call %s structuredContent is not an object: %v", tool, err)
	}
	return fields
}

// stringField returns one structuredContent field that must be present and a
// string. A JSON null reads as the empty string, which is how an unset
// whiteboard is reported.
func stringField(t *testing.T, fields map[string]json.RawMessage, key string) string {
	t.Helper()
	raw, ok := fields[key]
	if !ok {
		t.Fatalf("structuredContent carries no %s field", key)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("structuredContent %s is not a string: %v", key, err)
	}
	return value
}

// urlList decodes a notes_read result's urls field. An absent field is a
// contract violation; a null or empty list reads as no entries.
func urlList(t *testing.T, fields map[string]json.RawMessage) []mcpSessionURLEntry {
	t.Helper()
	raw, ok := fields["urls"]
	if !ok {
		t.Fatalf("notes_read structuredContent carries no urls field")
	}
	var urls []mcpSessionURLEntry
	if err := json.Unmarshal(raw, &urls); err != nil {
		t.Fatalf("notes_read urls is not a list of entries: %v", err)
	}
	return urls
}

// waitSessionURL reads the persisted session meta until the URL entry with id
// exists, so the assertion observes the durable write the tool call made.
func waitSessionURL(t *testing.T, stateDir, sessionID, id string) schema.SessionURL {
	t.Helper()
	var entry schema.SessionURL
	testwait.Until(t, "the added URL entry to reach the session meta", func() bool {
		meta, err := schema.LoadSessionMeta(stateDir, sessionID)
		if err != nil {
			return false
		}
		for _, candidate := range meta.SessionURLs {
			if candidate.ID == id {
				entry = candidate
				return true
			}
		}
		return false
	})
	return entry
}

// waitSessionURLGone reads the persisted session meta until the URL entry with
// id is no longer listed.
func waitSessionURLGone(t *testing.T, stateDir, sessionID, id string) {
	t.Helper()
	testwait.Until(t, "the removed URL entry to leave the session meta", func() bool {
		meta, err := schema.LoadSessionMeta(stateDir, sessionID)
		if err != nil {
			return false
		}
		for _, candidate := range meta.SessionURLs {
			if candidate.ID == id {
				return false
			}
		}
		return true
	})
}

// TestServeACPMCPNotesToolsAnswer pins the four tools' successful wire
// contract through the real serve process and the real helper. The read has no
// live-prompt gate, so it answers at an idle parent; the three mutators belong
// to a live prompt, so they run under a held turn. The agent whiteboard is
// written through the surface while the human whiteboard stays untouched, and
// the URL add/remove move the persisted session meta.
func TestServeACPMCPNotesToolsAnswer(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	// One completed turn commits the binding and leaves the parent idle.
	f.completeTurn(client, entry, "mcp-notes-idle")

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	// (a) notes_read answers a result even though the parent is idle.
	read, class, code := callNotesTool(t, session, 10, "notes_read", map[string]any{})
	if class != mcpReplyResult {
		t.Fatalf("idle notes_read outcome = %q with code %d, want a result", class, code)
	}
	if read.IsError {
		t.Fatalf("idle notes_read isError = true, want false")
	}
	fields := read.structured(t, "notes_read")
	humanBefore := stringField(t, fields, "humanNote")
	stringField(t, fields, "agentNote")
	if urls := urlList(t, fields); len(urls) != 0 {
		t.Fatalf("idle notes_read lists %d URL(s), want none before any add", len(urls))
	}

	// (b)-(d) run with a live prompt: the mutators belong to it.
	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	// (b) notes_agent_set writes the agent whiteboard.
	const agentNote = "Now: verifying notes tools.\nNext: add a URL."
	set, class, code := callNotesTool(t, session, 11, "notes_agent_set", map[string]any{"note": agentNote})
	if class != mcpReplyResult {
		t.Fatalf("live notes_agent_set outcome = %q with code %d, want a result", class, code)
	}
	if set.IsError {
		t.Fatalf("live notes_agent_set isError = true, want false")
	}
	if got := stringField(t, set.structured(t, "notes_agent_set"), "agentNote"); got != agentNote {
		t.Fatalf("notes_agent_set agentNote = %q, want %q", got, agentNote)
	}

	afterSet, class, code := callNotesTool(t, session, 12, "notes_read", map[string]any{})
	if class != mcpReplyResult || afterSet.IsError {
		t.Fatalf("notes_read after notes_agent_set outcome = %q with code %d, isError = %t, want a successful result",
			class, code, afterSet.IsError)
	}
	setFields := afterSet.structured(t, "notes_read")
	if got := stringField(t, setFields, "agentNote"); got != agentNote {
		t.Fatalf("notes_read agentNote = %q, want the stored %q", got, agentNote)
	}
	if got := stringField(t, setFields, "humanNote"); got != humanBefore {
		t.Fatalf("notes_agent_set changed the human whiteboard from %q to %q", humanBefore, got)
	}

	// (c) urls_add appends an entry the persisted meta records as agent-added.
	const addedURL = "https://example.com/notes"
	added, class, code := callNotesTool(t, session, 13, "urls_add", map[string]any{
		"url":   addedURL,
		"label": "notes",
	})
	if class != mcpReplyResult {
		t.Fatalf("live urls_add outcome = %q with code %d, want a result", class, code)
	}
	if added.IsError {
		t.Fatalf("live urls_add isError = true, want false")
	}
	addedFields := added.structured(t, "urls_add")
	id := stringField(t, addedFields, "id")
	if id == "" {
		t.Fatalf("urls_add returned an empty entry id")
	}
	if got := stringField(t, addedFields, "url"); got != addedURL {
		t.Fatalf("urls_add url = %q, want %q", got, addedURL)
	}
	meta := waitSessionURL(t, f.state, entry.SessionID, id)
	if meta.AddedBy != "agent" {
		t.Fatalf("session meta URL %s added_by = %q, want agent", id, meta.AddedBy)
	}
	if meta.AddedAt == 0 {
		t.Fatalf("session meta URL %s has no added_at", id)
	}

	listed, class, code := callNotesTool(t, session, 14, "notes_read", map[string]any{})
	if class != mcpReplyResult || listed.IsError {
		t.Fatalf("notes_read after urls_add outcome = %q with code %d, isError = %t, want a successful result",
			class, code, listed.IsError)
	}
	found := false
	for _, candidate := range urlList(t, listed.structured(t, "notes_read")) {
		if candidate.ID == id {
			found = true
			if candidate.URL != addedURL {
				t.Fatalf("notes_read URL %s = %q, want %q", id, candidate.URL, addedURL)
			}
		}
	}
	if !found {
		t.Fatalf("notes_read did not list the added URL entry %s", id)
	}

	// The artifacts root the hub serves is in scope for urls_add too.
	artifactsDir, err := schema.SessionArtifactsDir(f.state, entry.SessionID)
	if err != nil {
		t.Fatalf("SessionArtifactsDir: %v", err)
	}
	artifactPath := filepath.Join(artifactsDir, "report.md")
	if err := os.MkdirAll(artifactsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifactPath, []byte("report"), 0o600); err != nil {
		t.Fatal(err)
	}
	artifactURL := (&url.URL{Scheme: "file", Path: artifactPath}).String()
	artifactAdded, class, code := callNotesTool(t, session, 16, "urls_add", map[string]any{"url": artifactURL})
	if class != mcpReplyResult || artifactAdded.IsError {
		t.Fatalf("artifacts urls_add outcome = %q with code %d, isError = %t, want a successful result",
			class, code, artifactAdded.IsError)
	}
	if got := stringField(t, artifactAdded.structured(t, "urls_add"), "url"); got != artifactURL {
		t.Fatalf("artifacts urls_add url = %q, want %q", got, artifactURL)
	}

	// (d) urls_remove deletes the entry by id.
	removed, class, code := callNotesTool(t, session, 15, "urls_remove", map[string]any{"id": id})
	if class != mcpReplyResult {
		t.Fatalf("live urls_remove outcome = %q with code %d, want a result", class, code)
	}
	if removed.IsError {
		t.Fatalf("live urls_remove isError = true, want false")
	}
	waitSessionURLGone(t, f.state, entry.SessionID, id)
}

// TestServeACPMCPNotesToolRealRefusals pins the tools' own input refusals at a
// live parent, past the admission gate. Each refusal is a JSON-RPC result with
// isError true: a different wire shape from the admission refusals, which stay
// JSON-RPC error objects with their stable codes. None of these calls changes
// the URL list.
func TestServeACPMCPNotesToolRealRefusals(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	// One completed turn commits the binding; the held turn below makes the
	// mutators admissible so only their own validation can refuse.
	f.completeTurn(client, entry, "mcp-notes-refusal")

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	cases := []struct {
		name      string
		tool      string
		arguments map[string]any
	}{
		{"unknown url id", "urls_remove", map[string]any{"id": "no-such-entry"}},
		{"unsupported url scheme", "urls_add", map[string]any{"url": "javascript:alert(1)"}},
		{"label over the limit", "urls_add", map[string]any{
			"url":   "https://example.com/over-long",
			"label": strings.Repeat("a", 281),
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, class, code := callNotesTool(t, session, 20+i, tc.tool, tc.arguments)
			if class != mcpReplyResult {
				t.Fatalf("%s outcome = %q with code %d, want a tool result with isError, distinct from the admission refusals",
					tc.tool, class, code)
			}
			if !result.IsError {
				t.Fatalf("%s isError = false, want the tool-level refusal", tc.tool)
			}
		})
	}

	// A refused add must not have appended anything.
	read, class, code := callNotesTool(t, session, 30, "notes_read", map[string]any{})
	if class != mcpReplyResult || read.IsError {
		t.Fatalf("notes_read after the refused calls outcome = %q with code %d, isError = %t, want a successful result",
			class, code, read.IsError)
	}
	if urls := urlList(t, read.structured(t, "notes_read")); len(urls) != 0 {
		t.Fatalf("refused adds left %d URL(s) in the list, want none", len(urls))
	}

	// Omitting note on notes_agent_set must refuse and leave the saved agent
	// note intact; passing an explicit empty string still clears it.
	setRes, class, code := callNotesTool(t, session, 31, "notes_agent_set", map[string]any{"note": "keep-this-note"})
	if class != mcpReplyResult || setRes.IsError {
		t.Fatalf("seed notes_agent_set outcome = %q code=%d isError=%t, want success", class, code, setRes.IsError)
	}
	omitRes, class, code := callNotesTool(t, session, 32, "notes_agent_set", map[string]any{})
	if class != mcpReplyResult || !omitRes.IsError {
		t.Fatalf("notes_agent_set omitting note: outcome = %q code=%d isError=%t, want tool-level refusal", class, code, omitRes.IsError)
	}
	afterOmit, class, code := callNotesTool(t, session, 33, "notes_read", map[string]any{})
	if class != mcpReplyResult || afterOmit.IsError {
		t.Fatalf("notes_read after omitted note failed: %q %d", class, code)
	}
	if got := stringField(t, afterOmit.structured(t, "notes_read"), "agentNote"); got != "keep-this-note" {
		t.Fatalf("agentNote after omitted note = %q, want %q preserved", got, "keep-this-note")
	}
	clearRes, class, code := callNotesTool(t, session, 34, "notes_agent_set", map[string]any{"note": ""})
	if class != mcpReplyResult || clearRes.IsError {
		t.Fatalf("notes_agent_set explicit empty string: outcome = %q code=%d isError=%t, want success", class, code, clearRes.IsError)
	}
	afterClear, class, code := callNotesTool(t, session, 35, "notes_read", map[string]any{})
	if class != mcpReplyResult || afterClear.IsError {
		t.Fatalf("notes_read after explicit clear failed: %q %d", class, code)
	}
	if got := stringField(t, afterClear.structured(t, "notes_read"), "agentNote"); got != "" {
		t.Fatalf("agentNote after explicit empty string = %q, want empty", got)
	}
}

// TestServeACPMCPLiveParentNotesAgentSetSucceeds pins the positive half of the
// live-prompt gate pair: while a prompt is live, notes_agent_set answers a
// successful result, never the live-prompt refusal or the not-implemented
// refusal. The idle half stays pinned by the gates test.
func TestServeACPMCPLiveParentNotesAgentSetSucceeds(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	f.completeTurn(client, entry, "mcp-live-agent-set")

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	const agentNote = "Now: live parent."
	result, class, code := callNotesTool(t, session, 20, "notes_agent_set", map[string]any{"note": agentNote})
	if class != mcpReplyResult {
		t.Fatalf("live notes_agent_set outcome = %q with code %d, want a successful result", class, code)
	}
	if result.IsError {
		t.Fatalf("live notes_agent_set isError = true, want false")
	}
	if got := stringField(t, result.structured(t, "notes_agent_set"), "agentNote"); got != agentNote {
		t.Fatalf("notes_agent_set agentNote = %q, want %q", got, agentNote)
	}
}

// loadSessionMeta reads the persisted session meta the surface writes through
// the Store's atomic seam, failing on a read error.
func loadSessionMeta(t *testing.T, stateDir, sessionID string) schema.SessionMeta {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("load session meta: %v", err)
	}
	return meta
}

// countSessionURLs counts the persisted entries whose canonical URL is want.
func countSessionURLs(meta schema.SessionMeta, want string) int {
	count := 0
	for _, entry := range meta.SessionURLs {
		if entry.URL == want {
			count++
		}
	}
	return count
}

// TestServeACPMCPNotesAgentSetResendAfterLostReply pins that a client retry of
// a notes_agent_set whose reply was lost re-applies the same note: the resent
// call succeeds, answers the same stored note, and the durable meta holds one
// agent whiteboard with that value rather than a duplicated effect.
func TestServeACPMCPNotesAgentSetResendAfterLostReply(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	f.completeTurn(client, entry, "mcp-retry-agent-set")

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	const agentNote = "Now: retry notes_agent_set.\nNext: none."
	first, class, code := callNotesTool(t, session, 10, "notes_agent_set", map[string]any{"note": agentNote})
	if class != mcpReplyResult || first.IsError {
		t.Fatalf("first notes_agent_set outcome = %q with code %d, isError = %t, want a successful result",
			class, code, first.IsError)
	}
	if got := stringField(t, first.structured(t, "notes_agent_set"), "agentNote"); got != agentNote {
		t.Fatalf("first notes_agent_set agentNote = %q, want %q", got, agentNote)
	}

	// The recovery contract: a caller that lost the reply reads the surface
	// before deciding to re-apply, and the read shows the effect already landed.
	recovered, class, code := callNotesTool(t, session, 11, "notes_read", map[string]any{})
	if class != mcpReplyResult || recovered.IsError {
		t.Fatalf("notes_read after the lost reply outcome = %q with code %d, isError = %t, want a successful result",
			class, code, recovered.IsError)
	}
	if got := stringField(t, recovered.structured(t, "notes_read"), "agentNote"); got != agentNote {
		t.Fatalf("read-first notes_read agentNote = %q, want the applied %q", got, agentNote)
	}

	// Resend the same logical call, as a client that lost the reply would.
	resent, class, code := callNotesTool(t, session, 12, "notes_agent_set", map[string]any{"note": agentNote})
	if class != mcpReplyResult || resent.IsError {
		t.Fatalf("resent notes_agent_set outcome = %q with code %d, isError = %t, want a successful result",
			class, code, resent.IsError)
	}
	if got := stringField(t, resent.structured(t, "notes_agent_set"), "agentNote"); got != agentNote {
		t.Fatalf("resent notes_agent_set agentNote = %q, want the stored %q", got, agentNote)
	}

	afterRetry, class, code := callNotesTool(t, session, 13, "notes_read", map[string]any{})
	if class != mcpReplyResult || afterRetry.IsError {
		t.Fatalf("notes_read after the retry outcome = %q with code %d, isError = %t, want a successful result",
			class, code, afterRetry.IsError)
	}
	if got := stringField(t, afterRetry.structured(t, "notes_read"), "agentNote"); got != agentNote {
		t.Fatalf("post-retry notes_read agentNote = %q, want the single stored %q", got, agentNote)
	}

	meta := loadSessionMeta(t, f.state, entry.SessionID)
	if meta.AgentNote != agentNote {
		t.Fatalf("durable agent whiteboard = %q, want the single stored %q", meta.AgentNote, agentNote)
	}
}

// TestServeACPMCPURLsAddResendKeepsEntry pins that a client retry of a urls_add
// whose reply was lost answers the original entry: the same id, exactly one
// entry for the canonical URL, and the durable entry's original id, addedBy and
// addedAt, so the retry neither mints a fresh id nor bumps addedAt.
func TestServeACPMCPURLsAddResendKeepsEntry(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	f.completeTurn(client, entry, "mcp-retry-urls-add")

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	const addedURL = "https://example.com/retry-add"
	first, class, code := callNotesTool(t, session, 10, "urls_add", map[string]any{"url": addedURL})
	if class != mcpReplyResult || first.IsError {
		t.Fatalf("first urls_add outcome = %q with code %d, isError = %t, want a successful result",
			class, code, first.IsError)
	}
	firstFields := first.structured(t, "urls_add")
	id := stringField(t, firstFields, "id")
	if id == "" {
		t.Fatalf("first urls_add returned an empty entry id")
	}
	canonical := stringField(t, firstFields, "url")
	original := waitSessionURL(t, f.state, entry.SessionID, id)
	if original.AddedBy != "agent" {
		t.Fatalf("session meta URL %s added_by = %q, want agent", id, original.AddedBy)
	}
	if original.AddedAt == 0 {
		t.Fatalf("session meta URL %s has no added_at", id)
	}

	// The recovery contract: a caller that lost the reply reads the surface
	// before deciding to re-apply, and the read lists the entry already there.
	recovered, class, code := callNotesTool(t, session, 12, "notes_read", map[string]any{})
	if class != mcpReplyResult || recovered.IsError {
		t.Fatalf("notes_read after the lost reply outcome = %q with code %d, isError = %t, want a successful result",
			class, code, recovered.IsError)
	}
	if got := urlList(t, recovered.structured(t, "notes_read")); len(got) != 1 || got[0].ID != id {
		t.Fatalf("read-first notes_read lists %v, want the single added entry %q", got, id)
	}

	// Resend the same call, as a client that lost the reply would.
	resent, class, code := callNotesTool(t, session, 13, "urls_add", map[string]any{"url": addedURL})
	if class != mcpReplyResult || resent.IsError {
		t.Fatalf("resent urls_add outcome = %q with code %d, isError = %t, want a successful result",
			class, code, resent.IsError)
	}
	if got := stringField(t, resent.structured(t, "urls_add"), "id"); got != id {
		t.Fatalf("resent urls_add id = %q, want the original %q", got, id)
	}
	afterRetry, class, code := callNotesTool(t, session, 14, "notes_read", map[string]any{})
	if class != mcpReplyResult || afterRetry.IsError {
		t.Fatalf("notes_read after the retry outcome = %q with code %d, isError = %t, want a successful result",
			class, code, afterRetry.IsError)
	}
	if got := urlList(t, afterRetry.structured(t, "notes_read")); len(got) != 1 || got[0].ID != id || got[0].URL != canonical {
		t.Fatalf("post-retry notes_read lists %v, want only the original entry %q (%q)", got, id, canonical)
	}

	again := waitSessionURL(t, f.state, entry.SessionID, id)
	if again.ID != original.ID || again.AddedBy != original.AddedBy || again.AddedAt != original.AddedAt {
		t.Fatalf("retry changed the durable entry: original id/addedBy/addedAt = %q/%q/%d, after retry = %q/%q/%d",
			original.ID, original.AddedBy, original.AddedAt, again.ID, again.AddedBy, again.AddedAt)
	}
	if got := countSessionURLs(loadSessionMeta(t, f.state, entry.SessionID), canonical); got != 1 {
		t.Fatalf("session meta holds %d entries for %q after the retry, want exactly 1", got, canonical)
	}
}

// TestServeACPMCPURLsRemoveResendRefused pins that a client retry of a
// urls_remove whose success reply was lost answers a tool-level error result —
// not a JSON-RPC error — because the entry is already gone. The durable meta
// no longer holds it and the rest of the URL list stays intact.
func TestServeACPMCPURLsRemoveResendRefused(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	f.completeTurn(client, entry, "mcp-retry-urls-remove")

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	adds := []struct {
		url string
		id  string
	}{
		{url: "https://example.com/retry-remove"},
		{url: "https://example.com/retry-keep"},
	}
	for i := range adds {
		added, class, code := callNotesTool(t, session, 10+i, "urls_add", map[string]any{"url": adds[i].url})
		if class != mcpReplyResult || added.IsError {
			t.Fatalf("urls_add %d outcome = %q with code %d, isError = %t, want a successful result",
				i, class, code, added.IsError)
		}
		adds[i].id = stringField(t, added.structured(t, "urls_add"), "id")
		if adds[i].id == "" {
			t.Fatalf("urls_add %d returned an empty entry id", i)
		}
	}
	removedID, keptID := adds[0].id, adds[1].id

	removed, class, code := callNotesTool(t, session, 20, "urls_remove", map[string]any{"id": removedID})
	if class != mcpReplyResult || removed.IsError {
		t.Fatalf("first urls_remove outcome = %q with code %d, isError = %t, want a successful result",
			class, code, removed.IsError)
	}
	if got := stringField(t, removed.structured(t, "urls_remove"), "id"); got != removedID {
		t.Fatalf("first urls_remove id = %q, want %q", got, removedID)
	}
	waitSessionURLGone(t, f.state, entry.SessionID, removedID)

	// The recovery contract: a caller that lost the success reply reads the
	// surface first, and the read shows the removal already landed.
	recovered, class, code := callNotesTool(t, session, 22, "notes_read", map[string]any{})
	if class != mcpReplyResult || recovered.IsError {
		t.Fatalf("notes_read after the lost reply outcome = %q with code %d, isError = %t, want a successful result",
			class, code, recovered.IsError)
	}
	if got := urlList(t, recovered.structured(t, "notes_read")); len(got) != 1 || got[0].ID != keptID {
		t.Fatalf("read-first notes_read lists %v, want only the kept entry %q", got, keptID)
	}

	// Resend the same removal, as a client that lost the success reply would.
	resent, class, code := callNotesTool(t, session, 23, "urls_remove", map[string]any{"id": removedID})
	if class != mcpReplyResult {
		t.Fatalf("resent urls_remove outcome = %q with code %d, want a tool result with isError, not a JSON-RPC error", class, code)
	}
	if !resent.IsError {
		t.Fatalf("resent urls_remove isError = false, want the tool-level refusal for an unknown id")
	}
	afterRetry, class, code := callNotesTool(t, session, 24, "notes_read", map[string]any{})
	if class != mcpReplyResult || afterRetry.IsError {
		t.Fatalf("notes_read after the retry outcome = %q with code %d, isError = %t, want a successful result",
			class, code, afterRetry.IsError)
	}
	if got := urlList(t, afterRetry.structured(t, "notes_read")); len(got) != 1 || got[0].ID != keptID {
		t.Fatalf("post-retry notes_read lists %v, want only the kept entry %q", got, keptID)
	}

	meta := loadSessionMeta(t, f.state, entry.SessionID)
	if len(meta.SessionURLs) != 1 || meta.SessionURLs[0].ID != keptID {
		t.Fatalf("session meta URL ids after the resent removal = %d entries, want only %q to remain",
			len(meta.SessionURLs), keptID)
	}
}

// TestServeACPMCPConcurrentToolCallsKeepBothEffects pins the seam against a
// lost update: two helpers issue one mutating call each concurrently, and once
// both answers are in, the durable meta holds both effects.
func TestServeACPMCPConcurrentToolCallsKeepBothEffects(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	f.completeTurn(client, entry, "mcp-concurrent")

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	sessions := [2]*mcpSession{
		launchMCPHelperAfterBinding(t, stdio),
		launchMCPHelperAfterBinding(t, stdio),
	}
	for _, session := range sessions {
		initializeMCPHelper(t, session)
	}
	defer func() {
		for _, session := range sessions {
			session.close()
		}
	}()

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	concurrentURLs := [2]string{
		"https://example.com/concurrent-a",
		"https://example.com/concurrent-b",
	}
	type addOutcome struct {
		raw   json.RawMessage
		class mcpReplyClass
		code  int
	}
	var outcomes [2]addOutcome
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range concurrentURLs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			raw, class, code := sessions[i].call(10, "tools/call", map[string]any{
				"name":      "urls_add",
				"arguments": map[string]any{"url": concurrentURLs[i]},
			}, mcpHelperCallWait)
			outcomes[i] = addOutcome{raw: raw, class: class, code: code}
		}(i)
	}
	close(start)
	wg.Wait()

	ids := make([]string, len(concurrentURLs))
	canonical := make([]string, len(concurrentURLs))
	for i := range concurrentURLs {
		if outcomes[i].class != mcpReplyResult {
			t.Fatalf("concurrent urls_add %d outcome = %q with code %d, want a result", i, outcomes[i].class, outcomes[i].code)
		}
		var result mcpNotesToolResult
		if err := json.Unmarshal(outcomes[i].raw, &result); err != nil {
			t.Fatalf("concurrent urls_add %d result is not an MCP tool result: %v", i, err)
		}
		if result.IsError {
			t.Fatalf("concurrent urls_add %d isError = true, want a successful result", i)
		}
		fields := result.structured(t, "urls_add")
		ids[i] = stringField(t, fields, "id")
		canonical[i] = stringField(t, fields, "url")
		if ids[i] == "" {
			t.Fatalf("concurrent urls_add %d returned an empty entry id", i)
		}
	}
	if ids[0] == ids[1] {
		t.Fatalf("concurrent adds minted the same entry id %q, want distinct entries", ids[0])
	}

	// Both answers are in: the durable meta must hold both effects.
	for i := range concurrentURLs {
		waitSessionURL(t, f.state, entry.SessionID, ids[i])
	}
	meta := loadSessionMeta(t, f.state, entry.SessionID)
	for i := range concurrentURLs {
		if got := countSessionURLs(meta, canonical[i]); got != 1 {
			t.Fatalf("session meta holds %d entries for %q after concurrent adds, want exactly 1", got, canonical[i])
		}
	}
	if len(meta.SessionURLs) != len(concurrentURLs) {
		t.Fatalf("session meta holds %d URL entries after two concurrent adds, want %d", len(meta.SessionURLs), len(concurrentURLs))
	}
}

// TestServeACPMCPHumanMutationRetryReplays pins the retry-replay contract the
// ACP root's headless human mutations share with the native daemon: a settled
// clientMutationId answers its settled receipt first, so a retried human-note
// save and URL removal do not re-apply. The retry's receipt reports the replay
// and a subsequent surface read shows the durable state the first attempt
// produced.
func TestServeACPMCPHumanMutationRetryReplays(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	f.completeTurn(client, entry, "mcp-human-mutation")

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	// A human-note save settles under its client mutation ID and replays.
	const note = "opaque human whiteboard"
	setParams := appwire.NotesHumanSetParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "human-note-ack",
		Note:               note,
	}
	var first appwire.NotesHumanSetResponse
	if err := client.Request(f.ctx, appwire.MethodNotesHumanSet, setParams, &first); err != nil {
		t.Fatalf("first human note save: %v", err)
	}
	if first.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("first human note disposition = %q, want %q", first.Receipt.Disposition, appwire.MutationDispositionApplied)
	}
	var replay appwire.NotesHumanSetResponse
	if err := client.Request(f.ctx, appwire.MethodNotesHumanSet, setParams, &replay); err != nil {
		t.Fatalf("replayed human note save: %v", err)
	}
	if replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("retried human note disposition = %q, want %q", replay.Receipt.Disposition, appwire.MutationDispositionReplayed)
	}
	if replay.Note != first.Note {
		t.Fatalf("replayed human note = %q, want the settled %q", replay.Note, first.Note)
	}
	read, class, code := callNotesTool(t, session, 10, "notes_read", map[string]any{})
	if class != mcpReplyResult || read.IsError {
		t.Fatalf("notes_read after the human note outcome = %q with code %d, isError = %t, want a successful result",
			class, code, read.IsError)
	}
	if got := stringField(t, read.structured(t, "notes_read"), "humanNote"); got != first.Note {
		t.Fatalf("notes_read humanNote = %q, want the settled %q", got, first.Note)
	}

	// The note steering carrier starts at the next turn boundary; wait for it
	// to settle before opening another turn.
	testwait.Until(t, "human-note steering carrier settled", func() bool {
		page, err := client.ThreadRead(f.ctx, appwire.ThreadReadParams{
			Ref: entry.WorkspaceRef, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull),
		})
		if err != nil || page.Thread.Status.Type != appwire.ThreadStatusIdle {
			return false
		}
		for _, turn := range page.Thread.Turns {
			for _, item := range turn.Items {
				if item.Type == "steering" && item.SteeringKind == "human-note" {
					return true
				}
			}
		}
		return false
	})

	// A URL removal settles under its client mutation ID and replays.
	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)
	added, class, code := callNotesTool(t, session, 11, "urls_add", map[string]any{
		"url": "https://example.com/human-retry-remove",
	})
	if class != mcpReplyResult || added.IsError {
		t.Fatalf("seed urls_add outcome = %q with code %d, isError = %t, want a successful result",
			class, code, added.IsError)
	}
	id := stringField(t, added.structured(t, "urls_add"), "id")
	if id == "" {
		t.Fatalf("seed urls_add returned an empty entry id")
	}

	removeParams := appwire.UrlsRemoveParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "human-url-ack",
		ID:                 id,
	}
	if err := client.Request(f.ctx, appwire.MethodUrlsRemove, removeParams, &appwire.UrlsRemoveResponse{}); err != nil {
		t.Fatalf("first human url removal: %v", err)
	}
	if err := client.Request(f.ctx, appwire.MethodUrlsRemove, removeParams, &appwire.UrlsRemoveResponse{}); err != nil {
		t.Fatalf("replayed human url removal: %v", err)
	}
	gone, class, code := callNotesTool(t, session, 12, "notes_read", map[string]any{})
	if class != mcpReplyResult || gone.IsError {
		t.Fatalf("notes_read after the human url removal outcome = %q with code %d, isError = %t, want a successful result",
			class, code, gone.IsError)
	}
	if urls := urlList(t, gone.structured(t, "notes_read")); len(urls) != 0 {
		t.Fatalf("notes_read after the replayed removal lists %v, want the URL gone", urls)
	}
}

// TestServeACPMCPMutatorsRefuseWhenMetaSaveFails pins that a mutator whose
// durable save fails answers a tool-level error result, never a success that
// claims a change the session meta does not hold. The fault is the session's
// own tombstone: LoadSessionMeta still reads the existing meta file, while
// SaveSessionMeta refuses with ErrSessionDeleted (schema.writeSessionMetaLocked
// checks the tombstone at save time only, not at load time).
func TestServeACPMCPMutatorsRefuseWhenMetaSaveFails(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	f.completeTurn(client, entry, "mcp-save-fault")

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	// Seed a URL entry before the tombstone: under the fault every save fails,
	// so urls_remove needs an existing id to target. The add itself succeeds
	// because it runs before the fault is installed.
	seeded, class, code := callNotesTool(t, session, 39, "urls_add", map[string]any{
		"url": "https://example.com/save-fault-seed",
	})
	if class != mcpReplyResult || seeded.IsError {
		t.Fatalf("seed urls_add outcome = %q with code %d, isError = %t, want a successful result",
			class, code, seeded.IsError)
	}
	seededID := stringField(t, seeded.structured(t, "urls_add"), "id")
	if seededID == "" {
		t.Fatalf("seed urls_add returned an empty entry id")
	}
	waitSessionURL(t, f.state, entry.SessionID, seededID)

	if err := schema.TombstoneSessionMeta(f.state, entry.SessionID, nil); err != nil {
		t.Fatalf("tombstone the session meta: %v", err)
	}
	// Run before the deferred turn interrupt, so settling the held turn is not
	// itself refused by the tombstone.
	defer func() {
		if err := schema.UntombstoneSessionMeta(f.state, entry.SessionID); err != nil {
			t.Errorf("untombstone the session meta: %v", err)
		}
	}()

	// Prove the fault is load-succeeds-save-fails before relying on it.
	meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
	if err != nil {
		t.Fatalf("load session meta under the tombstone: %v", err)
	}
	if err := schema.SaveSessionMeta(f.state, meta); !errors.Is(err, schema.ErrSessionDeleted) {
		t.Fatalf("save session meta under the tombstone = %v, want ErrSessionDeleted", err)
	}

	cases := []struct {
		name      string
		tool      string
		arguments map[string]any
	}{
		{"notes_agent_set", "notes_agent_set", map[string]any{"note": "Now: the save fails."}},
		{"urls_add", "urls_add", map[string]any{"url": "https://example.com/save-fault"}},
		{"urls_remove", "urls_remove", map[string]any{"id": seededID}},
	}
	for i, tc := range cases {
		result, class, code := callNotesTool(t, session, 40+i, tc.tool, tc.arguments)
		if class != mcpReplyResult {
			t.Fatalf("%s under a failed meta save outcome = %q with code %d, want a tool result", tc.name, class, code)
		}
		if !result.IsError {
			t.Errorf("%s under a failed meta save isError = false (structuredContent present: %t), want a tool-level error result",
				tc.name, len(result.StructuredContent) != 0)
			continue
		}
		if len(result.StructuredContent) != 0 && string(result.StructuredContent) != "null" {
			t.Errorf("%s under a failed meta save carried a success payload, want none", tc.name)
		}
	}
}
