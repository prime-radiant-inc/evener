//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpprofile"
)

// delegationReadAnswerRaw relays one delegate_read with caller-chosen
// arguments and returns the raw result, so a case can assert the answer shape
// its own arguments must produce.
func delegationReadAnswerRaw(t *testing.T, session *mcpSession, id int, arguments map[string]any) json.RawMessage {
	t.Helper()
	return delegationToolCall(t, session, id, "delegate_read", arguments)
}

// delegationReadManifestFrom decodes one delegate_read result as the manifest
// answer, failing when the result is a single-run report.
func delegationReadManifestFrom(t *testing.T, raw json.RawMessage) delegationManifestResult {
	t.Helper()
	var result struct {
		StructuredContent delegationManifestResult `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("delegate_read manifest does not decode: %v (raw %s)", err, raw)
	}
	if result.StructuredContent.Children == nil {
		t.Fatalf("delegate_read answered no manifest: %s", raw)
	}
	return result.StructuredContent
}

// delegationReadReportFrom decodes one delegate_read result as a single-run
// report, failing when the result is a manifest.
func delegationReadReportFrom(t *testing.T, raw json.RawMessage) delegationReadResult {
	t.Helper()
	var result struct {
		StructuredContent delegationReadResult `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("delegate_read report does not decode: %v (raw %s)", err, raw)
	}
	if result.StructuredContent.Run == "" {
		t.Fatalf("delegate_read answered no run report: %s", raw)
	}
	return result.StructuredContent
}

// TestServeACPDelegationAdmissionKeys pins the keyed admission contract: a
// replayed request answers its original receipt, a conflicting one refuses
// conflict, and the same request id is reusable across operations.
func TestServeACPDelegationAdmissionKeys(t *testing.T) {
	const harnessID = "child-keys"
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, t.TempDir(), "echo-brief") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	first := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "keys",
		"brief": "keyed brief", "request_id": "req-keys-1",
	})
	replayed := startDelegation(t, session, 11, map[string]any{
		"harness": harnessID, "name": "keys",
		"brief": "keyed brief", "request_id": "req-keys-1",
	})
	if replayed != first {
		t.Fatalf("replayed start receipt = %+v, want the original %+v", replayed, first)
	}
	if code := delegationToolErrorCode(t, session, 12, "delegate_start", map[string]any{
		"harness": harnessID, "name": "keys",
		"brief": "a different brief", "request_id": "req-keys-1",
	}); code != "conflict" {
		t.Fatalf("conflicting start refusal code = %q, want %q", code, "conflict")
	}
	settled := waitDelegationSettled(t, session, 13, first.Run)

	// The same request id belongs to a different operation, so it admits a
	// follow-up rather than replaying or conflicting with the start.
	follow := sendDelegation(t, session, 20, map[string]any{
		"child_id": first.ChildID, "after_run": settled.Run,
		"brief": "follow-up brief", "request_id": "req-keys-1",
	})
	if follow.Run == first.Run || follow.ChildID != first.ChildID {
		t.Fatalf("cross-operation receipt = %+v, want a new run under child %q", follow, first.ChildID)
	}
	waitDelegationSettled(t, session, 21, follow.Run)

	if code := delegationToolErrorCode(t, session, 22, "delegate_send", map[string]any{
		"child_id": first.ChildID, "after_run": follow.Run,
		"brief": "a conflicting follow-up", "request_id": "req-keys-1",
	}); code != "conflict" {
		t.Fatalf("conflicting follow-up refusal code = %q, want %q", code, "conflict")
	}
}

// TestServeACPDelegationEqualKeyRaceAdmitsOnce pins the equal-key race: two
// concurrent calls carrying one request id admit one child and both answer its
// receipt.
func TestServeACPDelegationEqualKeyRaceAdmitsOnce(t *testing.T) {
	const harnessID = "child-race"
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, t.TempDir(), "echo-brief") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	first := launchMCPHelperAfterBinding(t, stdio)
	defer first.close()
	initializeMCPHelper(t, first)
	second := launchMCPHelperAfterBinding(t, stdio)
	defer second.close()
	initializeMCPHelper(t, second)

	arguments := map[string]any{
		"harness": harnessID, "name": "race",
		"brief": "one admission only", "request_id": "req-race-1",
	}
	start := make(chan struct{})
	receipts := make([]delegationStartResult, 2)
	var wg sync.WaitGroup
	for i, session := range []*mcpSession{first, second} {
		wg.Add(1)
		go func(i int, session *mcpSession) {
			defer wg.Done()
			<-start
			raw, class, code := session.call(30+i, "tools/call", map[string]any{
				"name": "delegate_start", "arguments": arguments,
			}, 3*mcpHelperCallWait)
			if class != mcpReplyResult {
				t.Errorf("racing delegate_start answered class %q code %d, want a tool result", class, code)
				return
			}
			var result struct {
				StructuredContent delegationStartResult `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
			}
			if err := json.Unmarshal(raw, &result); err != nil {
				t.Errorf("racing delegate_start result does not decode: %v", err)
				return
			}
			receipts[i] = result.StructuredContent
		}(i, session)
	}
	close(start)
	wg.Wait()
	if receipts[0].ChildID == "" || receipts[1].ChildID == "" {
		t.Fatalf("racing receipts = %+v, want both calls to answer a receipt", receipts)
	}
	if receipts[0] != receipts[1] {
		t.Fatalf("racing receipts differ: %+v and %+v, want one admission's receipt", receipts[0], receipts[1])
	}

	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	if created := journalEventsOfKind(events, receipts[0].ChildID, "delegate_created"); len(created) != 1 {
		t.Fatalf("the equal-key race journaled %d child creations, want exactly 1", len(created))
	}
	waitDelegationSettled(t, first, 40, receipts[0].Run)
}

// TestServeACPDelegationConcurrencyLimitRefusesThirdChild pins the two-running-
// child ceiling: two children still inside their runs hold the slots, so a
// third start refuses concurrency_limit.
func TestServeACPDelegationConcurrencyLimitRefusesThirdChild(t *testing.T) {
	const harnessID = "child-block"
	recordDirs := []string{t.TempDir(), t.TempDir()}
	f := newACPMCPFixture(t)
	var body strings.Builder
	body.WriteString(f.wireHarness("acp-wire-peer"))
	for i := range recordDirs {
		body.WriteString(f.delegationChildHarness(fmt.Sprintf("%s-%d", harnessID, i), recordDirs[i], "block"))
	}
	fmt.Fprintf(&body, "\n[mcp.fixture]\nchildren = [%q, %q]\n", harnessID+"-0", harnessID+"-1")
	f.writeHarnesses(body.String())
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	for i := range recordDirs {
		name := fmt.Sprintf("%s-%d", harnessID, i)
		startDelegation(t, session, 10+i, map[string]any{
			"harness": name, "name": name,
			"brief": "stay in the run", "request_id": fmt.Sprintf("req-concurrent-%d", i),
		})
		waitDelegationChildRecord(t, recordDirs[i], "prompt-seen.json")
	}
	code := delegationToolErrorCode(t, session, 20, "delegate_start", map[string]any{
		"harness": harnessID + "-0", "name": "third",
		"brief": "one child too many", "request_id": "req-concurrent-2",
	})
	if code != "concurrency_limit" {
		t.Fatalf("third concurrent start refusal code = %q, want %q", code, "concurrency_limit")
	}
}

// TestServeACPDelegationLifetimeLimitRefusesFifthChild pins the four-children-
// per-parent ceiling: four admitted children spend the parent's lifetime
// budget, so a fifth start refuses lifetime_limit.
func TestServeACPDelegationLifetimeLimitRefusesFifthChild(t *testing.T) {
	const harnessID = "child-lifetime"
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, t.TempDir(), "echo-brief") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	for i := range 4 {
		receipt := startDelegation(t, session, 10+i, map[string]any{
			"harness": harnessID, "name": fmt.Sprintf("lifetime-%d", i),
			"brief": fmt.Sprintf("settled child %d", i), "request_id": fmt.Sprintf("req-lifetime-%d", i),
		})
		waitDelegationSettled(t, session, 20+i, receipt.Run)
	}
	code := delegationToolErrorCode(t, session, 30, "delegate_start", map[string]any{
		"harness": harnessID, "name": "lifetime-4",
		"brief": "one child too many", "request_id": "req-lifetime-4",
	})
	if code != "lifetime_limit" {
		t.Fatalf("fifth lifetime start refusal code = %q, want %q", code, "lifetime_limit")
	}
}

// TestServeACPDelegationDisabledManagedHarnessRefusesWithoutSpendingSlot pins
// the managed-harness admission gate: a harness whose executable is installed
// but which is disabled in Settings is not launchable, so delegate_start
// refuses not_installed before it writes a receipt or spends one of the
// parent's four lifetime child slots.
func TestServeACPDelegationDisabledManagedHarnessRefusesWithoutSpendingSlot(t *testing.T) {
	f := newACPMCPFixture(t)
	f.installPiAdapter("acp-wire-peer")
	if err := acpprofile.Enable(f.root, "pi"); err != nil {
		t.Fatalf("enable the installed pi adapter: %v", err)
	}
	// The executable stays installed; only the Settings registration goes away.
	if err := acpprofile.Disable(f.root, "pi"); err != nil {
		t.Fatalf("disable the installed pi adapter: %v", err)
	}
	f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\nchildren = [\"pi\"]\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	if code := delegationToolErrorCode(t, session, 10, "delegate_start", map[string]any{
		"harness": "pi", "name": "disabled-pi",
		"brief": "a disabled harness must never start", "request_id": "req-disabled-pi",
	}); code != "not_installed" {
		t.Fatalf("disabled managed harness refusal code = %q, want %q", code, "not_installed")
	}
	manifest := readDelegationManifest(t, session, 11)
	if len(manifest.Children) != 0 {
		t.Fatalf("the refused start left %d child row(s) in the manifest, want none: %+v", len(manifest.Children), manifest.Children)
	}
	if _, err := os.Stat(schema.SessionDelegateJournalPath(f.state, entry.SessionID)); err == nil {
		events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
		if created := journalEventsOfKind(events, "", "delegate_created"); len(created) != 0 {
			t.Fatalf("the refused start journaled %d child creation(s), want none: %v", len(created), created)
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat the delegates journal: %v", err)
	}

	// Enabling the same installed adapter makes it launchable; the refused
	// start spent neither a receipt nor a slot, so this is the parent's first.
	if err := acpprofile.Enable(f.root, "pi"); err != nil {
		t.Fatalf("re-enable the pi adapter: %v", err)
	}
	started := startDelegation(t, session, 12, map[string]any{
		"harness": "pi", "name": "enabled-pi",
		"brief": "an enabled managed harness", "request_id": "req-enabled-pi",
	})
	waitDelegationSettled(t, session, 13, started.Run)
	manifest = readDelegationManifest(t, session, 14)
	if len(manifest.Children) != 1 || manifest.Children[0].ChildID != started.ChildID {
		t.Fatalf("the enabled start left manifest rows %+v, want the one child %q", manifest.Children, started.ChildID)
	}
	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	if created := journalEventsOfKind(events, started.ChildID, "delegate_created"); len(created) != 1 {
		t.Fatalf("the enabled start journaled %d child creations, want exactly 1: %v", len(created), created)
	}
}

// TestServeACPDelegationSendSchemaAdvertisesAfterRun pins that the follow-up
// tool advertises the run its brief follows.
func TestServeACPDelegationSendSchemaAdvertisesAfterRun(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\nchildren = [\"child-schema\"]\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	raw, class, code := session.call(2, "tools/list", map[string]any{}, mcpHelperCallWait)
	if class != mcpReplyResult {
		t.Fatalf("tools/list outcome = %q with code %d, want a result", class, code)
	}
	var listed struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"inputSchema"` //nolint:tagliatelle // the MCP tools/list wire key is camelCase
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("tools/list is not a tool list: %v", err)
	}
	for _, tool := range listed.Tools {
		if tool.Name != "delegate_send" {
			continue
		}
		for _, field := range []string{"child_id", "after_run", "brief", "request_id"} {
			if _, present := tool.InputSchema.Properties[field]; !present {
				t.Fatalf("delegate_send advertises %v, want the %q field", tool.InputSchema.Properties, field)
			}
		}
		return
	}
	t.Fatalf("tools/list advertises no delegate_send input schema")
}

// TestServeACPDelegationReadCursorRefusals pins the read contract's cursor
// checks: absent fields read as absent, and a cursor that is malformed, minted
// for another run, or given without a run refuses invalid_cursor before any
// unknown_run answer.
func TestServeACPDelegationReadCursorRefusals(t *testing.T) {
	const (
		bigHarness   = "child-big"
		smallHarness = "child-small"
	)
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(bigHarness, t.TempDir(), "big-text") +
		f.delegationChildHarness(smallHarness, t.TempDir(), "echo-brief") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q]\n", bigHarness, smallHarness))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	big := startDelegation(t, session, 10, map[string]any{
		"harness": bigHarness, "name": "big", "brief": "publish a long report", "request_id": "req-big-1",
	})
	small := startDelegation(t, session, 11, map[string]any{
		"harness": smallHarness, "name": "small", "brief": "small report", "request_id": "req-small-1",
	})
	waitDelegationSettled(t, session, 20, big.Run)
	waitDelegationSettled(t, session, 21, small.Run)

	t.Run("empty arguments answer the manifest", func(t *testing.T) {
		manifest := delegationReadManifestFrom(t, delegationReadAnswerRaw(t, session, 30, map[string]any{}))
		if len(manifest.Children) != 2 {
			t.Fatalf("manifest carries %d children, want 2", len(manifest.Children))
		}
	})
	t.Run("empty run and cursor answer the manifest", func(t *testing.T) {
		manifest := delegationReadManifestFrom(t, delegationReadAnswerRaw(t, session, 31, map[string]any{
			"run": "", "cursor": "",
		}))
		if len(manifest.Children) != 2 {
			t.Fatalf("manifest carries %d children, want 2", len(manifest.Children))
		}
	})
	t.Run("run-less cursor refuses", func(t *testing.T) {
		if code := delegationToolErrorCode(t, session, 32, "delegate_read", map[string]any{
			"cursor": "not-a-delegate-cursor",
		}); code != "invalid_cursor" {
			t.Fatalf("run-less cursor refusal code = %q, want %q", code, "invalid_cursor")
		}
	})
	t.Run("malformed cursor refuses before unknown run", func(t *testing.T) {
		if code := delegationToolErrorCode(t, session, 33, "delegate_read", map[string]any{
			"run": "run-this-journal-does-not-hold", "cursor": "not-a-delegate-cursor",
		}); code != "invalid_cursor" {
			t.Fatalf("malformed cursor on an unknown run refusal code = %q, want %q", code, "invalid_cursor")
		}
	})
	t.Run("malformed cursor on a known run refuses", func(t *testing.T) {
		if code := delegationToolErrorCode(t, session, 34, "delegate_read", map[string]any{
			"run": big.Run, "cursor": "not-a-delegate-cursor",
		}); code != "invalid_cursor" {
			t.Fatalf("malformed cursor refusal code = %q, want %q", code, "invalid_cursor")
		}
	})
	t.Run("another run's cursor refuses", func(t *testing.T) {
		page := delegationReadReportFrom(t, delegationReadAnswerRaw(t, session, 35, map[string]any{
			"run": big.Run, "wait_ms": 5000,
		}))
		if page.NextCursor == "" {
			t.Fatalf("the long report answered no next_cursor, so the cross-run case cannot be posed")
		}
		if code := delegationToolErrorCode(t, session, 36, "delegate_read", map[string]any{
			"run": small.Run, "cursor": page.NextCursor,
		}); code != "invalid_cursor" {
			t.Fatalf("cross-run cursor refusal code = %q, want %q", code, "invalid_cursor")
		}
	})
}

// TestServeACPDelegationReadWaitsAreClamped pins the read wait bounds: a
// negative wait answers at once and an oversized wait answers after the 5000 ms
// ceiling, never after the requested interval.
func TestServeACPDelegationReadWaitsAreClamped(t *testing.T) {
	const harnessID = "child-wait"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	running := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "wait",
		"brief": "stay in the run", "request_id": "req-wait-1",
	})
	waitDelegationChildRecord(t, recordDir, "prompt-seen.json")

	began := time.Now()
	negative := delegationReadReportFrom(t, delegationReadAnswerRaw(t, session, 20, map[string]any{
		"run": running.Run, "wait_ms": -1,
	}))
	if elapsed := time.Since(began); elapsed > 2*time.Second {
		t.Fatalf("a negative wait_ms answered after %s, want an immediate answer", elapsed)
	}
	if negative.Outcome != "" || negative.Phase == string(appwire.DelegatePhaseClosed) {
		t.Fatalf("the running child's report = %+v, want an unsettled running report", negative)
	}

	began = time.Now()
	oversized := delegationReadReportFrom(t, delegationReadAnswerRaw(t, session, 21, map[string]any{
		"run": running.Run, "wait_ms": 20000,
	}))
	elapsed := time.Since(began)
	if elapsed < 4*time.Second || elapsed > 8*time.Second {
		t.Fatalf("a 20000 ms wait answered after %s, want the 5000 ms ceiling", elapsed)
	}
	if oversized.Outcome != "" || oversized.Phase == string(appwire.DelegatePhaseClosed) {
		t.Fatalf("the running child's report = %+v, want an unsettled running report", oversized)
	}
}

// TestServeACPDelegationSendRefusesNarrowedAllowlist pins the narrowed
// allowlist: a resumed root whose live intersection dropped an existing child's
// harness still reads delegates, but refuses a follow-up to that child with
// not_allowlisted.
func TestServeACPDelegationSendRefusesNarrowedAllowlist(t *testing.T) {
	const (
		narrowHarness = "child-narrow"
		keepHarness   = "child-keep"
	)
	f := newACPMCPFixture(t)
	rootRow := func() string { return f.wireHarness("acp-wire-resumable-peer") }
	childRows := func() string {
		return f.delegationChildHarness(narrowHarness, t.TempDir(), "resume-capable") +
			f.delegationChildHarness(keepHarness, t.TempDir(), "echo-brief")
	}
	f.writeHarnesses(rootRow() + childRows() +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q]\n", narrowHarness, keepHarness))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	held := f.startHeldTurn(client, entry)
	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	initializeMCPHelper(t, session)

	narrow := startDelegation(t, session, 10, map[string]any{
		"harness": narrowHarness, "name": "narrow",
		"brief": "settle before the allowlist narrows", "request_id": "req-narrow-1",
	})
	settled := waitDelegationSettled(t, session, 20, narrow.Run)

	f.cancelHeldTurn(client, entry, held.Turn)
	session.close()
	closeOwner()

	// The current profile admits only the kept harness, so the resumed root's
	// live intersection is non-empty while the existing child's harness is out.
	f.writeHarnesses(rootRow() + childRows() +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", keepHarness))
	if err := os.Remove(filepath.Join(f.wd, "prompt-count")); err != nil && !os.IsNotExist(err) {
		t.Fatalf("clear the first boot's prompt count: %v", err)
	}
	client, entry, closeOwner = f.boot("--resume", entry.SessionID)
	defer closeOwner()
	// A resumed root replays the first boot's admitted mutation, so the held
	// turn needs an id the previous worker never used to reach the vendor.
	held = f.startHeldTurnAs(client, entry, "mcp-hold-resumed")
	defer f.cancelHeldTurnAs(client, entry, held.Turn, "mcp-hold-resumed")
	stdio = requireEvenerStdio(t, f.recordedServers("session-resume-mcp.json"))
	session = launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	if code := delegationToolErrorCode(t, session, 30, "delegate_send", map[string]any{
		"child_id": narrow.ChildID, "after_run": settled.Run,
		"brief": "a follow-up the narrowed allowlist refuses", "request_id": "req-narrow-2",
	}); code != "not_allowlisted" {
		t.Fatalf("narrowed-allowlist follow-up refusal code = %q, want %q", code, "not_allowlisted")
	}
	manifest := readDelegationManifest(t, session, 31)
	if len(manifest.Children) != 1 || manifest.Children[0].ChildID != narrow.ChildID {
		t.Fatalf("delegate_read manifest = %+v, want the narrowed child still readable", manifest.Children)
	}
}
