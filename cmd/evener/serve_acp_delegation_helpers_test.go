//go:build unix

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// delegationTeardown names the close order for a booted delegation root.
type delegationTeardown int

const (
	// delegationCloseHelperFirst closes the MCP helper, interrupts the held
	// turn, then closes the owner.
	delegationCloseHelperFirst delegationTeardown = iota
	// delegationCloseHeldTurnFirst interrupts the held turn, closes the MCP
	// helper, then closes the owner.
	delegationCloseHeldTurnFirst
	// delegationCloseWithoutInterrupt closes the MCP helper and owner with the
	// held turn still in flight, as when the owner crashes mid-run.
	delegationCloseWithoutInterrupt
)

// bootDelegation boots the fixture's serve process with extra serve arguments,
// starts the held parent turn under mutationID, launches the MCP helper bound
// to that turn from the peer's recordedFile and initializes it. The returned
// close tears the helper down, then interrupts the held turn, then closes the
// owner. Each step's teardown is deferred until the whole sequence succeeds,
// so a fatal anywhere in it unwinds exactly the steps that already ran; a
// defer is required rather than t.Cleanup because Go cancels t.Context()
// before running cleanups, and the turn interrupt needs the live context.
func bootDelegation(t *testing.T, f *acpMCPFixture, extra []string, mutationID, recordedFile string) (*appwire.Client, rendezvous.Entry, appwire.TurnStartResponse, *mcpSession, func()) {
	t.Helper()
	return bootDelegationWithTeardown(t, f, extra, mutationID, recordedFile, delegationCloseHelperFirst)
}

func bootDelegationWithTeardown(t *testing.T, f *acpMCPFixture, extra []string, mutationID, recordedFile string, teardown delegationTeardown) (*appwire.Client, rendezvous.Entry, appwire.TurnStartResponse, *mcpSession, func()) {
	t.Helper()
	var ok bool
	client, entry, closeOwner := f.boot(extra...)
	defer func() {
		if !ok {
			closeOwner()
		}
	}()
	held := f.startHeldTurnAs(client, entry, mutationID)
	defer func() {
		if !ok {
			f.cancelHeldTurnAs(client, entry, held.Turn, mutationID)
		}
	}()
	stdio := requireEvenerStdio(t, f.recordedServers(recordedFile))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer func() {
		if !ok {
			session.close()
		}
	}()
	initializeMCPHelper(t, session)
	ok = true
	return client, entry, held, session, func() {
		switch teardown {
		case delegationCloseHeldTurnFirst:
			f.cancelHeldTurnAs(client, entry, held.Turn, mutationID)
			session.close()
			closeOwner()
		case delegationCloseWithoutInterrupt:
			session.close()
			closeOwner()
		default:
			session.close()
			f.cancelHeldTurnAs(client, entry, held.Turn, mutationID)
			closeOwner()
		}
	}
}

// bootDelegationRoot boots the fixture's default harness root beside its held
// parent turn.
func bootDelegationRoot(t *testing.T, f *acpMCPFixture) (*appwire.Client, rendezvous.Entry, *mcpSession, func()) {
	t.Helper()
	client, entry, _, session, closeRoot := bootDelegationRootHeld(t, f)
	return client, entry, session, closeRoot
}

// bootDelegationRootHeld is bootDelegationRoot beside the held parent turn, for
// a test that checks the turn id the journal recorded.
func bootDelegationRootHeld(t *testing.T, f *acpMCPFixture) (*appwire.Client, rendezvous.Entry, appwire.TurnStartResponse, *mcpSession, func()) {
	t.Helper()
	return bootDelegationHarnessRootHeld(t, f, "fixture")
}

// bootDelegationHarnessRoot boots the named harness root beside its held turn.
func bootDelegationHarnessRoot(t *testing.T, f *acpMCPFixture, harness string) (*appwire.Client, rendezvous.Entry, *mcpSession, func()) {
	t.Helper()
	client, entry, _, session, closeRoot := bootDelegationHarnessRootHeld(t, f, harness)
	return client, entry, session, closeRoot
}

// bootDelegationHarnessRootHeld is bootDelegationHarnessRoot beside the held
// parent turn.
func bootDelegationHarnessRootHeld(t *testing.T, f *acpMCPFixture, harness string) (*appwire.Client, rendezvous.Entry, appwire.TurnStartResponse, *mcpSession, func()) {
	t.Helper()
	return bootDelegation(t, f, []string{"--acp-harness", harness}, "mcp-hold", "session-new-mcp.json")
}

// bootDelegationRootCancelFirst boots the default harness root beside its held
// turn and returns a close that interrupts the held turn, closes the MCP
// helper and then closes the owner.
func bootDelegationRootCancelFirst(t *testing.T, f *acpMCPFixture) (*appwire.Client, rendezvous.Entry, *mcpSession, func()) {
	t.Helper()
	client, entry, _, session, closeRoot := bootDelegationWithTeardown(t, f, []string{"--acp-harness", "fixture"}, "mcp-hold", "session-new-mcp.json", delegationCloseHeldTurnFirst)
	return client, entry, session, closeRoot
}

// bootDelegationRootWithoutCancel boots the default harness root beside its
// held turn and returns a close that closes the MCP helper and owner while
// leaving the held turn in flight.
func bootDelegationRootWithoutCancel(t *testing.T, f *acpMCPFixture) (*appwire.Client, rendezvous.Entry, *mcpSession, func()) {
	t.Helper()
	client, entry, _, session, closeRoot := bootDelegationWithTeardown(t, f, []string{"--acp-harness", "fixture"}, "mcp-hold", "session-new-mcp.json", delegationCloseWithoutInterrupt)
	return client, entry, session, closeRoot
}

// bootDelegationResumedRoot resumes the fixture's serve process, starts a held
// turn under mutationID and launches the MCP helper bound to that turn.
func bootDelegationResumedRoot(t *testing.T, f *acpMCPFixture, sessionID, mutationID string) (*appwire.Client, rendezvous.Entry, *mcpSession, func()) {
	t.Helper()
	client, entry, _, session, closeRoot := bootDelegation(t, f, []string{"--resume", sessionID}, mutationID, "session-resume-mcp.json")
	return client, entry, session, closeRoot
}

// resumeDelegationServe dials a serve process resumed under --resume, waits
// for the previous held turn to settle, starts the next held turn under
// mutationID and initializes the bound MCP helper.
func resumeDelegationServe(t *testing.T, f *acpMCPFixture, sessionID string, previous appwire.Turn, mutationID string) (*appwire.Client, rendezvous.Entry, *mcpSession, func()) {
	t.Helper()
	proc := startDelegationServe(t, f, "--resume", sessionID)
	client, entry := dialDelegationServe(f.ctx, t, proc)
	var ok bool
	defer func() {
		if !ok {
			client.Close()
		}
	}()
	f.waitTurnSettled(client, entry, previous)
	_ = f.startHeldTurnAs(client, entry, mutationID)
	stdio := requireEvenerStdio(t, f.recordedServers("session-resume-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer func() {
		if !ok {
			session.close()
		}
	}()
	initializeMCPHelper(t, session)
	ok = true
	return client, entry, session, func() {
		session.close()
		client.Close()
	}
}

const (
	// delegationReportPageBytes is the largest report page a delegate_read
	// cursor walk may return.
	delegationReportPageBytes = 32 << 10
	// delegationReportCapBytes is the cap a child's captured trailing text is
	// held to before JSON encoding.
	delegationReportCapBytes = 256 << 10
	// delegationChildBigRunes is the rune count of the oversized child report.
	// Every rune is two bytes, so the cap lands exactly on a rune boundary and
	// the expected prefix length is exact.
	delegationChildBigRunes = 157286
	// delegationManifestRows is the most rows one manifest answer may list.
	delegationManifestRows = 64
	// delegationChildPeerRun selects the self-exec child harness peer.
	delegationChildPeerRun = "^TestServeACPDelegationChildPeer$"
	// delegationChildTrailingText is the text a child's tool-call reset must
	// leave as the trailing report.
	delegationChildTrailingText = "final-trailing-text"
)

// delegationChildPeerArgs returns the invocation a delegation fixture hands its
// self-exec child harness peer: the record directory, the worker's state
// directory and the behavior mode. A plain package test run carries no such
// tail, so the peer test returns without acting.
func delegationChildPeerArgs(args []string) (recordDir, stateDir, mode string, ok bool) {
	for i, arg := range args {
		if arg != "--" || i+3 >= len(args) {
			continue
		}
		return args[i+1], args[i+2], args[i+3], true
	}
	return "", "", "", false
}

// delegationChildHarness renders one manual harness row pointing this test
// binary's child peer at recordDir. The peer records what session/new handed it
// and behaves as mode names.
func (f *acpMCPFixture) delegationChildHarness(id, recordDir, mode string) string {
	return fmt.Sprintf("[[harness]]\nid=%q\ncommand=%q\nargs=[%q,%q,%q,%q,%q]\n",
		id, f.exe, "-test.run="+delegationChildPeerRun, "--", recordDir, f.state, mode)
}

// delegationChildBigText is the oversized report the big-text child emits: two
// bytes per rune, well past the capture cap.
func delegationChildBigText() string {
	return strings.Repeat("é", delegationChildBigRunes)
}

// awaitDelegationExit keeps a resident child peer alive until the test retires
// it through its exit-now file, so an idle child can outlive its settlement.
func awaitDelegationExit(recordDir string) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(recordDir, "exit-now")); err == nil {
			os.Exit(0)
		}
		if time.Now().After(deadline) {
			os.Exit(24)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// awaitDelegationFile holds a child peer until the test creates one release
// file, so a caller can observe a negotiation or a cancel answer in flight.
func awaitDelegationFile(recordDir, name string) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(recordDir, name)); err == nil {
			return
		}
		if time.Now().After(deadline) {
			os.Exit(24)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// writeDelegationChildRaw records one raw payload beside the child peer's
// session exchange. The peer owns these files, so a failed write is the peer's
// own failure, never the worker's.
func writeDelegationChildRaw(dir, name string, raw []byte) {
	if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
		os.Exit(22)
	}
}

// delegationJournalKinds lists the event kinds a journal snapshot carries, read
// as raw JSON because the child peer is outside every Evener package.
func delegationJournalKinds(raw []byte) []string {
	kinds := []string{}
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var snapshot struct {
			Events []struct {
				Kind string `json:"kind"`
			} `json:"events"`
		}
		if json.Unmarshal(line, &snapshot) != nil {
			continue
		}
		for _, event := range snapshot.Events {
			kinds = append(kinds, event.Kind)
		}
	}
	return kinds
}

// recordDelegationChildJournalEvidence records, at child process start, what
// the parent's delegate journal already held. A child that sees the admission
// batch here proves the journal committed before the spawn.
func recordDelegationChildJournalEvidence(recordDir, stateDir string) {
	evidence := struct {
		JournalFiles int      `json:"journal_files"`
		JournalBytes int      `json:"journal_bytes"`
		Kinds        []string `json:"kinds"`
	}{Kinds: []string{}}
	paths, _ := filepath.Glob(filepath.Join(stateDir, "sessions", "*", "delegates.jsonl"))
	evidence.JournalFiles = len(paths)
	if len(paths) == 1 {
		if raw, err := os.ReadFile(paths[0]); err == nil {
			evidence.JournalBytes = len(raw)
			evidence.Kinds = delegationJournalKinds(raw)
		}
	}
	encoded, err := json.Marshal(evidence)
	if err != nil {
		os.Exit(20)
	}
	writeDelegationChildRaw(recordDir, "spawn.json", encoded)
}

// TestServeACPDelegationChildPeer is the self-exec child harness the delegation
// wire tests spawn. It sits outside every Evener package: only a successful ACP
// exchange advances it, and everything it reports it writes as raw JSON.
func TestServeACPDelegationChildPeer(t *testing.T) {
	recordDir, stateDir, mode, ok := delegationChildPeerArgs(os.Args)
	if !ok {
		return
	}
	encoded, err := json.Marshal(os.Getpid())
	if err != nil {
		os.Exit(21)
	}
	writeDelegationChildRaw(recordDir, "peer-pid", encoded)
	recordDelegationChildJournalEvidence(recordDir, stateDir)
	scan := bufio.NewScanner(os.Stdin)
	scan.Buffer(nil, 4<<20)
	send := func(message map[string]any) {
		message["jsonrpc"] = "2.0"
		if err := json.NewEncoder(os.Stdout).Encode(message); err != nil {
			os.Exit(2)
		}
	}
	reply := func(id json.RawMessage, result any) { send(map[string]any{"id": id, "result": result}) }
	chunk := func(text string) {
		send(map[string]any{"method": "session/update", "params": map[string]any{
			"sessionId": "child-vendor-id",
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": text},
			},
		}})
	}
	var active json.RawMessage
	resumed := false
	// prompted counts the session/prompt requests this process served, so a
	// follow-up run can tell its own settlement from the first one.
	prompted := 0
	for scan.Scan() {
		var msg struct {
			ID     json.RawMessage
			Method string
			Result struct {
				Outcome struct {
					Outcome string `json:"outcome"`
				} `json:"outcome"`
			}
			Params struct {
				McpServers json.RawMessage `json:"mcpServers"` //nolint:tagliatelle // the ACP session/new wire field is camelCase
				SessionID  string          `json:"sessionId"`  //nolint:tagliatelle // the ACP session/resume wire field is camelCase
				Prompt     []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"prompt"`
			}
		}
		if err := json.Unmarshal(scan.Bytes(), &msg); err != nil {
			os.Exit(3)
		}
		switch msg.Method {
		case "initialize":
			if mode == "negotiate-pause" {
				// Hold the ACP negotiation open until the test releases it, so a
				// stop that arrives before a session binds is observable.
				writeDelegationChildRaw(recordDir, "initialize-seen.json", json.RawMessage(`{"seen":true}`))
				awaitDelegationFile(recordDir, "negotiate-release")
			}
			caps := map[string]any{}
			if mode == "resume-capable" || mode == "resume-retired" || mode == "resume-failed" || mode == "settle-then-block" {
				caps["sessionCapabilities"] = map[string]any{"resume": map[string]any{}}
			}
			reply(msg.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": caps})
		case "session/resume":
			if mode == "resume-failed" {
				writeDelegationChildRaw(recordDir, "session-resume-failed.json", json.RawMessage(`{"failed":true}`))
				send(map[string]any{"id": msg.ID, "error": map[string]any{"code": -32000, "message": "resume refused"}})
				continue
			}
			if mode != "resume-retired" || msg.Params.SessionID != "child-vendor-id" {
				os.Exit(23)
			}
			writeDelegationChildRaw(recordDir, "session-resume.json", json.RawMessage(`{"resumed":true}`))
			resumed = true
			reply(msg.ID, struct{}{})
		case "session/new":
			servers := msg.Params.McpServers
			if len(servers) == 0 || string(servers) == "null" {
				servers = json.RawMessage("[]")
			}
			writeDelegationChildRaw(recordDir, "session-new.json", servers)
			switch mode {
			case "auth-refused":
				send(map[string]any{"id": msg.ID, "error": map[string]any{"code": -32000, "message": "Authentication required"}})
				os.Exit(0)
			case "session-new-exit":
				os.Exit(1)
			case "session-new-stderr-exit":
				_, _ = os.Stderr.WriteString(harnessTextMarker)
				os.Exit(1)
			}
			reply(msg.ID, map[string]any{"sessionId": "child-vendor-id"})
		case "session/prompt":
			prompted++
			writeDelegationChildRaw(recordDir, "prompt-seen.json", json.RawMessage(`{"seen":true}`))
			brief := ""
			if len(msg.Params.Prompt) > 0 {
				brief = msg.Params.Prompt[0].Text
			}
			if prompted > 1 {
				// The follow-up record carries the brief it was sent, so a
				// qualification case proves the second generation saw its text.
				encoded, err := json.Marshal(map[string]any{"seen": true, "brief": brief})
				if err != nil {
					os.Exit(24)
				}
				writeDelegationChildRaw(recordDir, "followup-prompt-seen.json", encoded)
			}
			switch mode {
			case "abrupt-exit":
				os.Exit(1)
			case "reset-text":
				// A fresh tool call resets the trailing capture, so only the
				// text after it is the report.
				chunk("before-tool-call")
				send(map[string]any{"method": "session/update", "params": map[string]any{
					"sessionId": "child-vendor-id",
					"update": map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "child-reset-tool",
						"title":         "Reset the trailing capture",
						"kind":          "other",
						"status":        "pending",
					},
				}})
				chunk(delegationChildTrailingText)
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
			case "big-text":
				chunk(delegationChildBigText())
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
			case "echo-brief", "resume-capable":
				chunk(brief)
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
			case "resume-retired":
				// A resident generation that exits once the test retires it;
				// the resumed generation serves its own prompt and stays.
				chunk(brief)
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
				if !resumed {
					awaitDelegationExit(recordDir)
				}
			case "resume-failed":
				// A resident generation that exits once the test retires it; a
				// later resume attempt is refused at session/resume, so the
				// child's resumability closes instead of respawning.
				chunk(brief)
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
				awaitDelegationExit(recordDir)
			case "block":
				// Stay inside the run: follow-up and concurrency cases need a
				// child that has not ended its prompt. Keep the prompt id so a
				// session/cancel answers the prompt instead of waiting out the
				// owner's stop budget.
				active = msg.ID
				continue
			case "slow-cancel":
				// Stay inside the run until the owner cancels it; the cancel
				// answer waits for the test's release, so a stop can be
				// observed while the prompt is still live. A follow-up
				// generation echoes its brief and settles.
				if prompted == 1 {
					active = msg.ID
					continue
				}
				chunk(brief)
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
			case "deadline-partial":
				// A partial report the run deadline cancels; the child answers
				// the cancel, so the grace path settles on the vendor's answer.
				active = msg.ID
				chunk(delegationDeadlinePartialText)
				writeDelegationChildRaw(recordDir, "partial-streamed.json", json.RawMessage(`{"streamed":true}`))
				continue
			case "deadline-partial-silent":
				// A partial report the run deadline cancels; the child never
				// answers the cancel, so the grace lapses and the owner closes it.
				chunk(delegationDeadlinePartialText)
				writeDelegationChildRaw(recordDir, "partial-streamed.json", json.RawMessage(`{"streamed":true}`))
				continue
			case "item-limit-breach-after-text":
				// A report long enough to cap the trailing capture, then one
				// observation past the item-size ceiling: the breach ending must
				// keep the capture, not replace it with its error line.
				chunk(delegationChildBigText())
				send(map[string]any{"method": "session/update", "params": map[string]any{
					"sessionId": "child-vendor-id",
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"messageId":     strings.Repeat("m", (256<<10)+1),
						"content":       map[string]any{"type": "text", "text": "after-the-item-limit"},
					},
				}})
				continue
			case "settle-then-block":
				// The first generation settles with its echoed brief; a later
				// generation stays inside the run until its owner cancels it.
				if prompted > 1 {
					active = msg.ID
					continue
				}
				chunk(brief)
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
			case "report-then-hold":
				// Stream a report, then hold the completion until the test
				// releases it, so a settlement-path failure can be injected
				// after the transcript write succeeded.
				chunk(delegationChildTrailingText)
				writeDelegationChildRaw(recordDir, "report-streamed.json", json.RawMessage(`{"streamed":true}`))
				awaitDelegationFile(recordDir, "finish-release")
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
			case "permission":
				// A delegated child has no human to answer it: it asks and then
				// reports what the worker answered.
				active = msg.ID
				send(map[string]any{"method": "session/update", "params": map[string]any{
					"sessionId": "child-vendor-id",
					"update": map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "child-tool",
						"title":         "Write a marker",
						"kind":          "edit",
						"status":        "pending",
					},
				}})
				send(map[string]any{"id": 91, "method": "session/request_permission", "params": map[string]any{
					"sessionId": "child-vendor-id",
					"toolCall":  map[string]any{"toolCallId": "child-tool", "title": "Write a marker"},
					"options": []map[string]string{
						{"optionId": "child-allow-once", "kind": "allow_once", "name": "Once"},
					},
				}})
			case "tool-call-breach":
				// One tool call past the observed-activity ceiling: the worker
				// must cancel this run, never SIGKILL it.
				active = msg.ID
				for i := range 65 {
					send(map[string]any{"method": "session/update", "params": map[string]any{
						"sessionId": "child-vendor-id",
						"update": map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    fmt.Sprintf("breach-tool-%02d", i),
							"title":         "Breach the observed call ceiling",
							"kind":          "other",
							"status":        "pending",
						},
					}})
				}
			case "item-limit-breach":
				// One observation past the item-size ceiling.
				active = msg.ID
				send(map[string]any{"method": "session/update", "params": map[string]any{
					"sessionId": "child-vendor-id",
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"messageId":     strings.Repeat("m", (256<<10)+1),
						"content":       map[string]any{"type": "text", "text": "after-the-item-limit"},
					},
				}})
			default:
				reply(msg.ID, map[string]string{"stopReason": strings.ReplaceAll(mode, "-", "_")})
			}
		case "session/cancel":
			writeDelegationChildRaw(recordDir, "cancel-seen.json", json.RawMessage(`{"cancelled":true}`))
			if mode == "slow-cancel" {
				awaitDelegationFile(recordDir, "cancel-release")
				writeDelegationChildRaw(recordDir, "cancel-replied.json", json.RawMessage(`{"replied":true}`))
			}
			if active != nil {
				reply(active, map[string]string{"stopReason": "cancelled"})
				active = nil
			}
		case "":
			if string(msg.ID) == "91" {
				writeDelegationChildRaw(recordDir, "permission-response.json", bytes.Clone(scan.Bytes()))
				if active != nil {
					reply(active, map[string]string{"stopReason": "end_turn"})
					active = nil
				}
			}
		}
	}
	os.Exit(0)
}

// waitDelegationChildRecord waits for one raw file the child peer wrote. The
// peer writes the file in place, so a readable file can still be a partial
// write; only a payload that decodes as JSON counts as arrived.
func waitDelegationChildRecord(t *testing.T, dir, name string) []byte {
	t.Helper()
	var raw []byte
	testwait.Until(t, "the child peer to record "+name, func() bool {
		loaded, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !json.Valid(loaded) {
			return false
		}
		raw = loaded
		return true
	})
	return raw
}

// readDelegationJournal decodes the on-disk delegate journal as its raw wire
// events. The journal is a version line followed by one events batch per
// append, so every line carrying events contributes.
func readDelegationJournal(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the delegates journal %s: %v", path, err)
	}
	events := []map[string]any{}
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var snapshot struct {
			Events []json.RawMessage `json:"events"`
		}
		if json.Unmarshal(line, &snapshot) != nil {
			continue
		}
		for _, event := range snapshot.Events {
			var decoded map[string]any
			if err := json.Unmarshal(event, &decoded); err != nil {
				t.Fatalf("decode delegate event %s: %v", event, err)
			}
			events = append(events, decoded)
		}
	}
	return events
}

// journalObject returns one object-valued field, failing when the field is
// absent or another JSON type.
func journalObject(t *testing.T, obj map[string]any, field string) map[string]any {
	t.Helper()
	value, ok := obj[field].(map[string]any)
	if !ok {
		t.Fatalf("journal field %q is not an object: %v", field, obj[field])
	}
	return value
}

// journalString returns one string-valued field, failing when the field is
// absent or another JSON type.
func journalString(t *testing.T, obj map[string]any, field string) string {
	t.Helper()
	value, ok := obj[field].(string)
	if !ok {
		t.Fatalf("journal field %q is not a string: %v", field, obj[field])
	}
	return value
}

// journalOptionalString returns one optional string field: absent and null both
// read as the empty string.
func journalOptionalString(obj map[string]any, field string) string {
	value, _ := obj[field].(string)
	return value
}

// journalEventsOfKind returns every event of one kind for one delegate, in
// sequence order.
func journalEventsOfKind(events []map[string]any, delegateID, kind string) []map[string]any {
	matched := []map[string]any{}
	for _, event := range events {
		if journalOptionalString(event, "kind") != kind {
			continue
		}
		if delegateID != "" && journalOptionalString(event, "delegate_id") != delegateID {
			continue
		}
		matched = append(matched, event)
	}
	return matched
}

// delegationStartResult is the receipt delegate_start answers: the child
// identity, the opaque run receipt and the child's thread ref.
type delegationStartResult struct {
	ChildID   string `json:"child_id"`
	Run       string `json:"run"`
	ThreadRef string `json:"thread_ref"` //nolint:tagliatelle // the tool's wire field is snake_case
}

// delegationReadResult is one delegate_read answer, single-run or manifest row.
type delegationReadResult struct {
	ChildID    string `json:"child_id"`
	Run        string `json:"run"`
	Generation uint64 `json:"generation"`
	Harness    string `json:"harness"`
	Name       string `json:"name"`
	ThreadRef  string `json:"thread_ref"` //nolint:tagliatelle // the tool's wire field is snake_case
	Phase      string `json:"phase"`
	Resumable  bool   `json:"resumable"`
	Outcome    string `json:"outcome"`
	Reason     string `json:"reason"`
	Text       string `json:"text"`
	Truncated  bool   `json:"truncated"`
	NextCursor string `json:"next_cursor"` //nolint:tagliatelle // the tool's wire field is snake_case
}

// delegationManifestRow is one child row of the delegate_read manifest, the
// answer with no run: it names the child's latest run rather than one run's
// report.
type delegationManifestRow struct {
	ChildID    string `json:"child_id"`
	LatestRun  string `json:"latest_run"` //nolint:tagliatelle // the tool's wire field is snake_case
	Generation uint64 `json:"generation"`
	Harness    string `json:"harness"`
	Name       string `json:"name"`
	ThreadRef  string `json:"thread_ref"` //nolint:tagliatelle // the tool's wire field is snake_case
	Phase      string `json:"phase"`
	Resumable  bool   `json:"resumable"`
	Outcome    string `json:"outcome"`
	Reason     string `json:"reason"`
}

// delegationManifestResult is the delegate_read answer with no run.
type delegationManifestResult struct {
	Children  []delegationManifestRow `json:"children"`
	Truncated bool                    `json:"truncated"`
}

// delegationToolCall relays one tool call and returns its result object, which
// every delegation success answer must be.
func delegationToolCall(t *testing.T, session *mcpSession, id int, tool string, arguments map[string]any) json.RawMessage {
	t.Helper()
	raw, class, code := session.call(id, "tools/call", map[string]any{
		"name":      tool,
		"arguments": arguments,
	}, 3*mcpHelperCallWait)
	if class != mcpReplyResult {
		t.Fatalf("%s outcome = %q with JSON-RPC code %d, want a tool result", tool, class, code)
	}
	var result struct {
		IsError bool `json:"isError"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("%s result is not an MCP tool result: %v", tool, err)
	}
	if result.IsError {
		t.Fatalf("%s answered a tool error: %s", tool, toolResultText(result.Content))
	}
	return raw
}

// toolResultText joins a result's text content for one diagnostic line.
func toolResultText(content []struct {
	Type string `json:"type"`
	Text string `json:"text"`
}) string {
	parts := make([]string, 0, len(content))
	for _, block := range content {
		parts = append(parts, block.Text)
	}
	return strings.Join(parts, "\n")
}

// startDelegation calls delegate_start and returns the receipt it answered,
// failing unless the result carries the pinned identity shape.
func startDelegation(t *testing.T, session *mcpSession, id int, arguments map[string]any) delegationStartResult {
	t.Helper()
	raw := delegationToolCall(t, session, id, "delegate_start", arguments)
	var result struct {
		StructuredContent delegationStartResult `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
		Content           []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("delegate_start result does not decode: %v (raw %s)", err, raw)
	}
	receipt := result.StructuredContent
	if !strings.HasPrefix(receipt.ChildID, "dlg_") {
		t.Fatalf("delegate_start child_id = %q, want a dlg_ prefixed child identity", receipt.ChildID)
	}
	if receipt.Run == "" {
		t.Fatalf("delegate_start run is empty in receipt %+v", receipt)
	}
	if !strings.HasPrefix(receipt.ThreadRef, "local:") {
		t.Fatalf("delegate_start thread_ref = %q, want a local: prefixed ref", receipt.ThreadRef)
	}
	if len(result.Content) == 0 {
		t.Fatalf("delegate_start result carries no text content beside its structured content")
	}
	var textReceipt delegationStartResult
	if err := json.Unmarshal([]byte(result.Content[0].Text), &textReceipt); err != nil {
		t.Fatalf("delegate_start text content is not the receipt JSON: %v (%q)", err, result.Content[0].Text)
	}
	if textReceipt != receipt {
		t.Fatalf("delegate_start text content = %+v, want the structured receipt %+v", textReceipt, receipt)
	}
	return receipt
}

// readDelegationRun asks for one run's report, optionally at one cursor,
// waiting up to waitMS for the run to settle.
func readDelegationRun(t *testing.T, session *mcpSession, id int, run, cursor string, waitMS int) delegationReadResult {
	t.Helper()
	arguments := map[string]any{"run": run}
	if waitMS > 0 {
		arguments["wait_ms"] = waitMS
	}
	if cursor != "" {
		arguments["cursor"] = cursor
	}
	raw := delegationToolCall(t, session, id, "delegate_read", arguments)
	var result struct {
		StructuredContent delegationReadResult `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("delegate_read result does not decode: %v (raw %s)", err, raw)
	}
	return result.StructuredContent
}

// waitDelegationSettled polls one run until its report carries an outcome.
func waitDelegationSettled(t *testing.T, session *mcpSession, id int, run string) delegationReadResult {
	t.Helper()
	var settled delegationReadResult
	next := id
	testwait.UntilSeen(t, "the delegate run to settle", func() (bool, string) {
		next++
		read := readDelegationRun(t, session, next, run, "", 5000)
		settled = read
		return read.Outcome != "", fmt.Sprintf("phase %q outcome %q", read.Phase, read.Outcome)
	})
	return settled
}

// readDelegationManifest asks for the child manifest.
func readDelegationManifest(t *testing.T, session *mcpSession, id int) delegationManifestResult {
	t.Helper()
	raw := delegationToolCall(t, session, id, "delegate_read", map[string]any{})
	var result struct {
		StructuredContent delegationManifestResult `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("delegate_read manifest does not decode: %v (raw %s)", err, raw)
	}
	return result.StructuredContent
}

// TestServeACPDelegationStartAndReadReport drives the two dispatched tools end
// to end: delegate_start admits and journals a child before its process spawns,
// the child archive carries lineage, doctor reads that lineage, and
// delegate_read settles the run with the exact trailing report, paged.
func TestServeACPDelegationStartAndReadReport(t *testing.T) {
	alphaDir, betaDir := t.TempDir(), t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness("child-alpha", alphaDir, "reset-text") +
		f.delegationChildHarness("child-beta", betaDir, "big-text") +
		"\n[mcp.fixture]\nchildren = [\"child-alpha\", \"child-beta\"]\n")
	// Every ward of the worker's state dir is this fixture's own: the child
	// peers read the parent journal from it.
	_, entry, held, session, closeRoot := bootDelegationRootHeld(t, f)
	defer closeRoot()

	alpha := startDelegation(t, session, 10, map[string]any{
		"harness": "child-alpha", "name": "alpha", "brief": "summarize the fixture", "request_id": "req-alpha-1",
	})
	beta := startDelegation(t, session, 20, map[string]any{
		"harness": "child-beta", "name": "beta", "brief": "publish the long report", "request_id": "req-beta-1",
	})
	if alpha.ChildID == beta.ChildID {
		t.Fatalf("both delegate_start calls admitted the same child id %q", alpha.ChildID)
	}

	// The journal exists with the admission batch by the time the call
	// returned, and the child saw that batch before it spoke ACP.
	journalPath := schema.SessionDelegateJournalPath(f.state, entry.SessionID)
	if _, err := os.Stat(journalPath); err != nil {
		t.Fatalf("delegates journal missing when delegate_start returned: %v", err)
	}
	events := readDelegationJournal(t, journalPath)

	wanted := []struct{ childID, harness, name, brief string }{
		{alpha.ChildID, "child-alpha", "alpha", "summarize the fixture"},
		{beta.ChildID, "child-beta", "beta", "publish the long report"},
	}
	// A delegate id names the journal entry; the hosted session the child
	// archives into is a bare session id of its own.
	childSessions := make(map[string]string, len(wanted))
	for _, want := range wanted {
		created := journalEventsOfKind(events, want.childID, "delegate_created")
		if len(created) != 1 {
			t.Fatalf("child %s has %d delegate_created events, want exactly 1", want.childID, len(created))
		}
		descriptor := journalObject(t, journalObject(t, created[0], "created"), "descriptor")
		childSessionID := journalString(t, descriptor, "child_session_id")
		if err := identifier.ValidateSessionID(childSessionID); err != nil {
			t.Fatalf("child %s child_session_id %q is not a minted session id: %v", want.childID, childSessionID, err)
		}
		if strings.HasPrefix(childSessionID, "dlg_") {
			t.Fatalf("child %s child_session_id %q is a delegate id, want a hosted session", want.childID, childSessionID)
		}
		if got := journalString(t, descriptor, "transcript_ref"); got != "local:"+childSessionID {
			t.Fatalf("child %s descriptor transcript_ref = %q, want %q", want.childID, got, "local:"+childSessionID)
		}
		childSessions[want.childID] = childSessionID
		for field, expected := range map[string]string{
			"owner_session_id": entry.SessionID,
			"agent_type":       "acp",
			"acp_harness":      want.harness,
			"name":             want.name,
			"task":             want.brief,
		} {
			if got := journalString(t, descriptor, field); got != expected {
				t.Fatalf("child %s descriptor %s = %q, want %q", want.childID, field, got, expected)
			}
		}
		if resumable, _ := descriptor["resumable"].(bool); !resumable {
			t.Fatalf("child %s descriptor resumable = %v, want an admitted resumable child", want.childID, descriptor["resumable"])
		}
		if ceiling, present := descriptor["tool_name_ceiling"]; present {
			t.Fatalf("child %s descriptor carries a native tool ceiling %v", want.childID, ceiling)
		}

		started := journalEventsOfKind(events, want.childID, "delegate_run_started")
		if len(started) != 1 {
			t.Fatalf("child %s has %d delegate_run_started events, want exactly 1", want.childID, len(started))
		}
		if got := journalString(t, journalObject(t, started[0], "run_started"), "parent_turn_id"); got != held.Turn.ID {
			t.Fatalf("child %s run_started parent_turn_id = %q, want the held parent turn %q", want.childID, got, held.Turn.ID)
		}
	}

	spawn := map[string]any{}
	if err := json.Unmarshal(waitDelegationChildRecord(t, alphaDir, "spawn.json"), &spawn); err != nil {
		t.Fatalf("child spawn evidence does not decode: %v", err)
	}
	if files, _ := spawn["journal_files"].(float64); files != 1 {
		t.Fatalf("child %s started with %v delegate journal(s) on disk, want the parent's one", alpha.ChildID, spawn["journal_files"])
	}
	if size, _ := spawn["journal_bytes"].(float64); size <= 0 {
		t.Fatalf("child %s started with an empty parent journal", alpha.ChildID)
	}
	kinds, _ := spawn["kinds"].([]any)
	seen := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		if name, ok := kind.(string); ok {
			seen = append(seen, name)
		}
	}
	for _, want := range []string{"delegate_created", "delegate_admission_recorded", "delegate_run_started"} {
		if !slices.Contains(seen, want) {
			t.Fatalf("child %s started before %s was durable; journal kinds at spawn: %v", alpha.ChildID, want, seen)
		}
	}

	for _, want := range wanted {
		childSessionID := childSessions[want.childID]
		metaPath := schema.SessionMetaPath(f.state, childSessionID)
		rawMeta, err := os.ReadFile(metaPath)
		if err != nil {
			t.Fatalf("child %s archive meta missing under %s: %v", want.childID, childSessionID, err)
		}
		var meta map[string]any
		if err := json.Unmarshal(rawMeta, &meta); err != nil {
			t.Fatalf("child %s archive meta does not decode: %v", want.childID, err)
		}
		if got, _ := meta["id"].(string); got != childSessionID {
			t.Fatalf("child %s archive meta id = %q, want the thread_ref session %q", want.childID, got, childSessionID)
		}
		if isSubagent, _ := meta["is_subagent"].(bool); !isSubagent {
			t.Fatalf("child %s meta is_subagent = %v, want true", want.childID, meta["is_subagent"])
		}
		for field, expected := range map[string]string{
			"parent_session_id":        entry.SessionID,
			"job_tree_root_session_id": entry.SessionID,
			"acp_harness":              want.harness,
			"name":                     want.name,
		} {
			if got, _ := meta[field].(string); got != expected {
				t.Fatalf("child %s meta %s = %q, want %q", want.childID, field, got, expected)
			}
		}

		rawTranscript, err := os.ReadFile(schema.SessionTranscriptPath(f.state, childSessionID))
		if err != nil {
			t.Fatalf("child %s transcript missing under %s: %v", want.childID, childSessionID, err)
		}
		headerLine, _, _ := bytes.Cut(rawTranscript, []byte("\n"))
		var header map[string]any
		if err := json.Unmarshal(headerLine, &header); err != nil {
			t.Fatalf("child %s transcript header does not decode: %v", want.childID, err)
		}
		if got, _ := header["session_id"].(string); got != childSessionID {
			t.Fatalf("child %s transcript header session_id = %q, want its own session %q", want.childID, got, childSessionID)
		}
		if got, _ := header["parent_session_id"].(string); got != entry.SessionID {
			t.Fatalf("child %s transcript header parent_session_id = %q, want %q", want.childID, got, entry.SessionID)
		}
	}

	// The doctor's lineage reader sees the child, its subagent marker and the
	// parent the transcript header names.
	listed, err := doctor.ListSessions(f.ctx, f.state, doctor.SessionsOpts{})
	if err != nil {
		t.Fatalf("doctor.ListSessions: %v", err)
	}
	rows := make(map[string]doctor.SessionRow, len(listed.Sessions))
	for _, row := range listed.Sessions {
		rows[row.SessionID] = row
	}
	for _, want := range wanted {
		childSessionID := childSessions[want.childID]
		row, ok := rows[childSessionID]
		if !ok {
			for _, unreadable := range listed.Unreadable {
				if unreadable.SessionID == childSessionID {
					t.Fatalf("doctor reported child %s session %s unreadable: %s", want.childID, childSessionID, unreadable.Error)
				}
			}
			t.Fatalf("doctor.ListSessions did not list child session %s", childSessionID)
		}
		if !row.IsSubagent {
			t.Fatalf("doctor row for child %s is_subagent = false, want true", childSessionID)
		}
		if row.ParentSessionID != entry.SessionID {
			t.Fatalf("doctor row for child %s parent_session_id = %q, want %q", childSessionID, row.ParentSessionID, entry.SessionID)
		}
	}

	// A child is spawned with no MCP servers: recursion is out of scope.
	var childServers []json.RawMessage
	if err := json.Unmarshal(waitDelegationChildRecord(t, alphaDir, "session-new.json"), &childServers); err != nil {
		t.Fatalf("child session/new servers do not decode: %v", err)
	}
	if len(childServers) != 0 {
		t.Fatalf("child %s received %d MCP server(s) at session/new, want none", alpha.ChildID, len(childServers))
	}

	// The small report settles completed with exactly the trailing text its
	// last tool call left behind.
	report := waitDelegationSettled(t, session, 30, alpha.Run)
	if report.ChildID != alpha.ChildID || report.Run != alpha.Run {
		t.Fatalf("delegate_read answered child %q run %q, want %q / %q", report.ChildID, report.Run, alpha.ChildID, alpha.Run)
	}
	if report.Harness != "child-alpha" || report.Name != "alpha" {
		t.Fatalf("delegate_read harness/name = %q/%q, want child-alpha/alpha", report.Harness, report.Name)
	}
	if wantRef := "local:" + childSessions[alpha.ChildID]; report.ThreadRef != wantRef {
		t.Fatalf("delegate_read thread_ref = %q, want %q", report.ThreadRef, wantRef)
	}
	if report.Outcome != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("delegate_read outcome = %q, want %q", report.Outcome, appwire.DelegateOutcomeCompleted)
	}
	if report.Phase != string(appwire.DelegatePhaseIdle) {
		t.Fatalf("delegate_read phase = %q, want the settled idle phase %q", report.Phase, appwire.DelegatePhaseIdle)
	}
	if !report.Resumable {
		t.Fatalf("delegate_read resumable = false, want a resident child that still takes a follow-up")
	}
	if report.Text != delegationChildTrailingText {
		t.Fatalf("delegate_read text = %q, want the trailing text %q a fresh tool call left", report.Text, delegationChildTrailingText)
	}
	if report.Truncated {
		t.Fatalf("delegate_read truncated = true for a %d-byte report", len(report.Text))
	}

	// The oversized report is capped on a rune boundary and pages back to the
	// exact captured bytes.
	emitted := delegationChildBigText()
	first := waitDelegationSettled(t, session, 40, beta.Run)
	if first.Outcome != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("big-report child outcome = %q, want %q", first.Outcome, appwire.DelegateOutcomeCompleted)
	}
	if len(first.Text) == 0 || len(first.Text) > delegationReportPageBytes {
		t.Fatalf("first delegate_read page is %d bytes, want 1..%d", len(first.Text), delegationReportPageBytes)
	}
	if first.NextCursor == "" {
		t.Fatalf("delegate_read answered a %d-byte report without a next_cursor", len(first.Text))
	}
	var reassembledBuilder strings.Builder
	reassembledBuilder.WriteString(first.Text)
	truncated := first.Truncated
	cursor := first.NextCursor
	pages := 1
	for cursor != "" {
		page := readDelegationRun(t, session, 50+pages, beta.Run, cursor, 0)
		if len(page.Text) > delegationReportPageBytes {
			t.Fatalf("report page %d is %d bytes, want at most %d", pages, len(page.Text), delegationReportPageBytes)
		}
		reassembledBuilder.WriteString(page.Text)
		truncated = truncated || page.Truncated
		cursor = page.NextCursor
		pages++
		if pages > 64 {
			t.Fatalf("cursor walk did not finish within 64 pages")
		}
	}
	reassembled := reassembledBuilder.String()
	if pages < 2 {
		t.Fatalf("the %d-byte capture came back in one page, want it paged", len(reassembled))
	}
	if !utf8.ValidString(reassembled) {
		t.Fatalf("reassembled report is not valid UTF-8")
	}
	if len(reassembled) != delegationReportCapBytes {
		t.Fatalf("reassembled report is %d bytes, want the %d-byte rune-aligned cap", len(reassembled), delegationReportCapBytes)
	}
	if !strings.HasPrefix(emitted, reassembled) {
		t.Fatalf("reassembled report is not a byte-for-byte prefix of the %d bytes the child emitted", len(emitted))
	}
	if !truncated {
		t.Fatalf("truncated = false for a report capped at %d of %d emitted bytes", len(reassembled), len(emitted))
	}
	if !first.Resumable {
		t.Fatalf("settled big-report child reports resumable false, want a resident child")
	}

	// A cursor minted for one run never reads another, and a malformed cursor
	// is refused the same way.
	crossRun := delegationToolErrorCode(t, session, 70, "delegate_read", map[string]any{
		"run": alpha.Run, "cursor": first.NextCursor,
	})
	if crossRun != "invalid_cursor" {
		t.Fatalf("cross-run cursor refusal code = %q, want %q", crossRun, "invalid_cursor")
	}
	malformed := delegationToolErrorCode(t, session, 71, "delegate_read", map[string]any{
		"run": beta.Run, "cursor": "not-a-cursor",
	})
	if malformed != "invalid_cursor" {
		t.Fatalf("malformed cursor refusal code = %q, want %q", malformed, "invalid_cursor")
	}

	// The manifest lists both children once, newest first, inside its bound.
	manifest := readDelegationManifest(t, session, 80)
	if len(manifest.Children) > delegationManifestRows {
		t.Fatalf("manifest listed %d rows, want at most %d", len(manifest.Children), delegationManifestRows)
	}
	if len(manifest.Children) != 2 {
		t.Fatalf("manifest listed %d children, want the two delegated ones: %+v", len(manifest.Children), manifest.Children)
	}
	if manifest.Children[0].ChildID != beta.ChildID || manifest.Children[1].ChildID != alpha.ChildID {
		t.Fatalf("manifest order = [%s %s], want newest first [%s %s]",
			manifest.Children[0].ChildID, manifest.Children[1].ChildID, beta.ChildID, alpha.ChildID)
	}
	newest := manifest.Children[0]
	if newest.LatestRun != beta.Run || newest.Harness != "child-beta" || newest.Name != "beta" {
		t.Fatalf("newest manifest row = %+v, want child-beta's latest run %q", newest, beta.Run)
	}
	if newest.Outcome != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("newest manifest row outcome = %q, want %q", newest.Outcome, appwire.DelegateOutcomeCompleted)
	}
}

// TestServeACPDelegationSendAndStopDispatch is a control: both lifecycle verbs
// are served on an admitted delegation root, so a malformed call reaches their
// own argument refusal instead of the unknown-tool refusal.
func TestServeACPDelegationSendAndStopDispatch(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\nchildren = [\"child-alpha\"]\n")
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	for id, tool := range map[int]string{10: "delegate_send", 11: "delegate_stop"} {
		if code := delegationToolErrorCode(t, session, id, tool, map[string]any{}); code != "invalid_arguments" {
			t.Fatalf("%s refusal code = %q, want %q", tool, code, "invalid_arguments")
		}
	}
}

// delegationErrorEnvelope is the tool-error body the delegation tools answer:
// a typed code and a reason line, with no structured content.
type delegationErrorEnvelope struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// delegationToolErrorCode relays one call and returns the typed refusal code a
// delegation tool answers as its tool error body.
func delegationToolErrorCode(t *testing.T, session *mcpSession, id int, tool string, arguments map[string]any) string {
	t.Helper()
	raw, class, code := session.call(id, "tools/call", map[string]any{
		"name":      tool,
		"arguments": arguments,
	}, 3*mcpHelperCallWait)
	if class != mcpReplyResult {
		t.Fatalf("%s outcome = %q with JSON-RPC code %d, want a tool result carrying the typed refusal envelope", tool, class, code)
	}
	var result struct {
		IsError           bool            `json:"isError"`           //nolint:tagliatelle // the MCP tool result wire field is camelCase
		StructuredContent json.RawMessage `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
		Content           []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("%s result is not an MCP tool result: %v", tool, err)
	}
	if !result.IsError {
		t.Fatalf("%s answered isError = false on a refused call (result %s)", tool, raw)
	}
	if len(result.StructuredContent) != 0 && string(result.StructuredContent) != "null" {
		t.Fatalf("%s refusal carries structured content %s, want none", tool, result.StructuredContent)
	}
	if len(result.Content) == 0 {
		t.Fatalf("%s refusal carries no text content", tool)
	}
	var envelope delegationErrorEnvelope
	if err := json.Unmarshal([]byte(result.Content[0].Text), &envelope); err != nil {
		t.Fatalf("%s refusal body is not the typed envelope: %v (%q)", tool, err, result.Content[0].Text)
	}
	if envelope.Code == "" || envelope.Message == "" {
		t.Fatalf("%s refusal envelope = %+v, want a code and a reason line", tool, envelope)
	}
	return envelope.Code
}

// wantDelegationInputRefusalCode is the typed refusal a delegate_start argument
// violation answers: the same input-validation code the harness gate already
// uses, never the retryable-looking unavailable.
const wantDelegationInputRefusalCode = "invalid_arguments"

// delegationStartRequiredInputs is the argument set delegate_start's advertised
// schema must mark required: every field its dispatcher reads.
var delegationStartRequiredInputs = []string{"harness", "name", "brief", "request_id"}

// bootDelegationInputRoot boots a delegation-enabled root with one child peer
// and returns the launched helper beside its parent session. The caller defers
// the returned close, which interrupts the held turn and tears the root down
// while the fixture context is still live.
func bootDelegationInputRoot(t *testing.T) (*acpMCPFixture, rendezvous.Entry, *mcpSession, func()) {
	t.Helper()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness("child-input", t.TempDir(), "end-turn") +
		"\n[mcp.fixture]\nchildren = [\"child-input\"]\n")
	_, entry, session, closeRoot := bootDelegationRootCancelFirst(t, f)
	return f, entry, session, closeRoot
}

// TestServeACPDelegationStartAdvertisesRequiredInputs pins the advertised
// argument contract: delegate_start marks all four mandatory inputs required.
func TestServeACPDelegationStartAdvertisesRequiredInputs(t *testing.T) {
	_, _, session, closeRoot := bootDelegationInputRoot(t)
	defer closeRoot()

	raw, class, code := session.call(2, "tools/list", map[string]any{}, mcpHelperCallWait)
	if class != mcpReplyResult {
		t.Fatalf("tools/list outcome = %q with code %d, want a result", class, code)
	}
	var listed struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Required []string `json:"required"`
			} `json:"inputSchema"` //nolint:tagliatelle // the MCP tools/list wire key is camelCase
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("tools/list is not a tool list: %v", err)
	}
	schema, found := struct {
		Required []string `json:"required"`
	}{}, false
	for _, tool := range listed.Tools {
		if tool.Name == "delegate_start" {
			schema, found = tool.InputSchema, true
		}
	}
	if !found {
		t.Fatalf("tools/list advertises no delegate_start input schema")
	}
	sortedGot := slices.Clone(schema.Required)
	sortedWant := slices.Clone(delegationStartRequiredInputs)
	slices.Sort(sortedGot)
	slices.Sort(sortedWant)
	if !slices.Equal(sortedGot, sortedWant) {
		t.Fatalf("delegate_start required inputs = %v, want exactly %v", schema.Required, delegationStartRequiredInputs)
	}
}

// TestServeACPDelegationStartRefusesInvalidInputs pins the input-validation
// refusal: a missing brief, a missing request_id and an oversized brief all
// answer the typed input code and journal nothing.
func TestServeACPDelegationStartRefusesInvalidInputs(t *testing.T) {
	f, entry, session, closeRoot := bootDelegationInputRoot(t)
	defer closeRoot()

	for i, tc := range []struct {
		name      string
		arguments map[string]any
	}{
		{"missing brief", map[string]any{
			"harness": "child-input", "name": "no-brief", "request_id": "req-input-1",
		}},
		{"missing request id", map[string]any{
			"harness": "child-input", "name": "no-request", "brief": "a brief",
		}},
		{"oversized brief", map[string]any{
			"harness": "child-input", "name": "huge-brief",
			"brief": strings.Repeat("b", 16<<10+1), "request_id": "req-input-3",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := delegationToolErrorCode(t, session, 10+i, "delegate_start", tc.arguments)
			if got != wantDelegationInputRefusalCode {
				t.Fatalf("delegate_start %s refusal code = %q, want the input-validation code %q",
					tc.name, got, wantDelegationInputRefusalCode)
			}
			assertDelegationJournalEmpty(t, f.state, entry.SessionID)
		})
	}
}

// delegationSettlementKinds is the order a normal settlement batch commits in:
// the prepared terminal packet, the run finish, the optional resumability
// closure, and the delivery acknowledgement.
var delegationSettlementKinds = []string{
	"delegate_terminal_prepared",
	"delegate_run_finished",
	"delegate_resumability_closed",
	"delegate_delivery_acknowledged",
}

// delegationEventGeneration returns one settlement event's nested generation.
func delegationEventGeneration(t *testing.T, event map[string]any, field string) uint64 {
	t.Helper()
	generation, ok := journalObject(t, event, field)["generation"].(float64)
	if !ok {
		t.Fatalf("journal %s carries no numeric generation: %v", field, event[field])
	}
	return uint64(generation)
}

// TestServeACPDelegationSettlementJournalsThePacketOnce pins the division of
// labour inside one normal settlement batch: the terminal packet belongs to
// delegate_terminal_prepared alone, delegate_run_finished carries none, and
// the batch commits prepared, finished, [closed], acknowledged in that order.
func TestServeACPDelegationSettlementJournalsThePacketOnce(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness("child-settlement", t.TempDir(), "reset-text") +
		"\n[mcp.fixture]\nchildren = [\"child-settlement\"]\n")
	_, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	receipt := startDelegation(t, session, 10, map[string]any{
		"harness": "child-settlement", "name": "settlement",
		"brief": "report once", "request_id": "req-settlement-1",
	})
	settled := waitDelegationSettled(t, session, 20, receipt.Run)
	if settled.Text != delegationChildTrailingText {
		t.Fatalf("delegate_read text = %q, want the trailing report %q", settled.Text, delegationChildTrailingText)
	}

	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))

	prepared := journalEventsOfKind(events, receipt.ChildID, "delegate_terminal_prepared")
	if len(prepared) != 1 {
		t.Fatalf("journal carries %d delegate_terminal_prepared events for %s, want exactly 1",
			len(prepared), receipt.ChildID)
	}
	if got := delegationEventGeneration(t, prepared[0], "terminal_prepared"); got != settled.Generation {
		t.Fatalf("terminal_prepared generation = %d, want the settled run's %d", got, settled.Generation)
	}
	packet := journalObject(t, journalObject(t, prepared[0], "terminal_prepared"), "packet")
	if got := journalString(t, packet, "message"); got != delegationChildTrailingText {
		t.Fatalf("terminal_prepared packet message = %q, want the report %q", got, delegationChildTrailingText)
	}

	finished := journalEventsOfKind(events, receipt.ChildID, "delegate_run_finished")
	if len(finished) != 1 {
		t.Fatalf("journal carries %d delegate_run_finished events for %s, want exactly 1",
			len(finished), receipt.ChildID)
	}
	if got := delegationEventGeneration(t, finished[0], "run_finished"); got != settled.Generation {
		t.Fatalf("run_finished generation = %d, want the settled run's %d", got, settled.Generation)
	}
	committed := []string{}
	for _, event := range events {
		if journalOptionalString(event, "delegate_id") != receipt.ChildID {
			continue
		}
		if kind := journalOptionalString(event, "kind"); slices.Contains(delegationSettlementKinds, kind) {
			committed = append(committed, kind)
		}
	}
	want := []string{"delegate_terminal_prepared", "delegate_run_finished"}
	if slices.Contains(committed, "delegate_resumability_closed") {
		want = append(want, "delegate_resumability_closed")
	}
	want = append(want, "delegate_delivery_acknowledged")
	if !slices.Equal(committed, want) {
		t.Fatalf("settlement batch commits %v, want exactly %v", committed, want)
	}

	runFinished := journalObject(t, finished[0], "run_finished")
	if runPacket, present := runFinished["packet"]; present && runPacket != nil {
		t.Fatalf("delegate_run_finished carries the packet %v, want the terminal packet only in delegate_terminal_prepared",
			runPacket)
	}
}
