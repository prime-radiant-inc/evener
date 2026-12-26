//go:build unix

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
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
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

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
	_, entry, first, closeRoot := bootDelegationRoot(t, f)
	defer closeRoot()
	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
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
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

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
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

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
	_, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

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
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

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
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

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

func TestServeACPDelegationReadCursorCases(t *testing.T) {
	const (
		bigHarness   = "child-big"
		smallHarness = "child-small"
	)
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(bigHarness, t.TempDir(), "big-text") +
		f.delegationChildHarness(smallHarness, t.TempDir(), "echo-brief") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q]\n", bigHarness, smallHarness))
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	big := startDelegation(t, session, 10, map[string]any{
		"harness": bigHarness, "name": "big", "brief": "publish a long report", "request_id": "req-big-1",
	})
	small := startDelegation(t, session, 11, map[string]any{
		"harness": smallHarness, "name": "small", "brief": "small report", "request_id": "req-small-1",
	})
	waitDelegationSettled(t, session, 20, big.Run)
	waitDelegationSettled(t, session, 21, small.Run)

	for _, tc := range []struct {
		name           string
		id             int
		arguments      map[string]any
		argumentsAfter func() map[string]any
		wantManifest   int
		wantCode       string
	}{
		{name: "empty arguments answer the manifest", id: 30, arguments: map[string]any{}, wantManifest: 2},
		{name: "empty run and cursor answer the manifest", id: 31, arguments: map[string]any{"run": "", "cursor": ""}, wantManifest: 2},
		{name: "run-less cursor refuses", id: 32, arguments: map[string]any{"cursor": "not-a-delegate-cursor"}, wantCode: "invalid_cursor"},
		{name: "malformed cursor refuses before unknown run", id: 33, arguments: map[string]any{"run": "run-this-journal-does-not-hold", "cursor": "not-a-delegate-cursor"}, wantCode: "invalid_cursor"},
		{name: "malformed cursor on a known run refuses", id: 34, arguments: map[string]any{"run": big.Run, "cursor": "not-a-delegate-cursor"}, wantCode: "invalid_cursor"},
		{
			name: "another run's cursor refuses",
			id:   36,
			argumentsAfter: func() map[string]any {
				page := delegationReadReportFrom(t, delegationReadAnswerRaw(t, session, 35, map[string]any{
					"run": big.Run, "wait_ms": 5000,
				}))
				if page.NextCursor == "" {
					t.Fatalf("the long report answered no next_cursor, so the cross-run case cannot be posed")
				}
				return map[string]any{"run": small.Run, "cursor": page.NextCursor}
			},
			wantCode: "invalid_cursor",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arguments := tc.arguments
			if tc.argumentsAfter != nil {
				arguments = tc.argumentsAfter()
			}
			if tc.wantManifest > 0 {
				manifest := delegationReadManifestFrom(t, delegationReadAnswerRaw(t, session, tc.id, arguments))
				if len(manifest.Children) != tc.wantManifest {
					t.Fatalf("manifest carries %d children, want %d", len(manifest.Children), tc.wantManifest)
				}
				return
			}
			if code := delegationToolErrorCode(t, session, tc.id, "delegate_read", arguments); code != tc.wantCode {
				t.Fatalf("%s refusal code = %q, want %q", tc.name, code, tc.wantCode)
			}
		})
	}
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
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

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
	for _, harness := range []string{"fixture", "pi"} {
		t.Run(harness, func(t *testing.T) {
			f := newACPMCPFixture(t)
			rootRow := f.rootHarness(harness, "acp-wire-resumable-peer")
			childRows := func() string {
				return f.delegationChildHarness(narrowHarness, t.TempDir(), "resume-capable") +
					f.delegationChildHarness(keepHarness, t.TempDir(), "echo-brief")
			}
			f.writeHarnesses(rootRow + childRows() +
				fmt.Sprintf("\n[mcp.%s]\nchildren = [%q, %q]\n", harness, narrowHarness, keepHarness))
			_, entry, session, closeRoot := bootDelegationHarnessRoot(t, f, harness)

			narrow := startDelegation(t, session, 10, map[string]any{
				"harness": narrowHarness, "name": "narrow",
				"brief": "settle before the allowlist narrows", "request_id": "req-narrow-1",
			})
			settled := waitDelegationSettled(t, session, 20, narrow.Run)

			closeRoot()

			// The current profile admits only the kept harness, so the resumed root's
			// live intersection is non-empty while the existing child's harness is out.
			f.writeHarnesses(rootRow + childRows() +
				fmt.Sprintf("\n[mcp.%s]\nchildren = [%q]\n", harness, keepHarness))
			if err := os.Remove(filepath.Join(f.wd, "prompt-count")); err != nil && !os.IsNotExist(err) {
				t.Fatalf("clear the first boot's prompt count: %v", err)
			}
			// A resumed root replays the first boot's admitted mutation, so the held
			// turn needs an id the previous worker never used to reach the vendor.
			_, entry, session, closeRoot = bootDelegationResumedRoot(t, f, entry.SessionID, "mcp-hold-resumed")
			defer closeRoot()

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
		})
	}
}

// assertNoDelegationRunGeneration fails when the journal holds a run start for
// one child's generation, so a refused delegate_send is proven to admit nothing.
func assertNoDelegationRunGeneration(t *testing.T, stateDir, sessionID, childID string, generation uint64) {
	t.Helper()
	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(stateDir, sessionID))
	for _, event := range journalEventsOfKind(events, childID, "delegate_run_started") {
		if delegationEventGeneration(t, event, "run_started") == generation {
			t.Fatalf("the refused send journaled a generation-%d run start for %s: %v", generation, childID, event)
		}
	}
}

// assertNonResumableFollowupRefuses sends one follow-up to a settled child that
// never offered resume: it must refuse typed, journal no second run generation,
// and carry the single resumability closure.
func assertNonResumableFollowupRefuses(t *testing.T, f *acpMCPFixture, sessionID string, session *mcpSession, child delegationStartResult, brief, requestID string) {
	t.Helper()
	if code := delegationToolErrorCode(t, session, 30, "delegate_send", map[string]any{
		"child_id":   child.ChildID,
		"after_run":  child.Run,
		"brief":      brief,
		"request_id": requestID,
	}); code != "not_resumable" {
		t.Fatalf("non-resumable follow-up refusal code = %q, want %q", code, "not_resumable")
	}
	assertNoDelegationRunGeneration(t, f.state, sessionID, child.ChildID, 2)
	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, sessionID))
	closed := journalEventsOfKind(events, child.ChildID, "delegate_resumability_closed")
	if len(closed) != 1 {
		t.Fatalf("the non-resumable child journaled %d resumability closures, want exactly 1: %v", len(closed), closed)
	}
}

// TestServeACPDelegationSendEnforcesAfterRun pins the follow-up's run fence: a
// send must name the child's latest settled run. A missing field, a running
// generation and an older receipt each refuse typed and admit no generation.
func TestServeACPDelegationSendEnforcesAfterRun(t *testing.T) {
	const (
		settledHarness = "child-after-run-settled"
		runningHarness = "child-after-run-running"
	)
	settledDir, runningDir := t.TempDir(), t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(settledHarness, settledDir, "echo-brief") +
		f.delegationChildHarness(runningHarness, runningDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q]\n", settledHarness, runningHarness))
	_, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	missing := startDelegation(t, session, 10, map[string]any{
		"harness": settledHarness, "name": "missing-after-run",
		"brief": "settle before the fence", "request_id": "req-after-run-settled-1",
	})
	waitDelegationSettled(t, session, 20, missing.Run)
	older := startDelegation(t, session, 21, map[string]any{
		"harness": settledHarness, "name": "older-after-run",
		"brief": "settle before the fence", "request_id": "req-after-run-settled-2",
	})
	waitDelegationSettled(t, session, 22, older.Run)
	running := startDelegation(t, session, 23, map[string]any{
		"harness": runningHarness, "name": "running-after-run",
		"brief": "stay inside the run", "request_id": "req-after-run-running",
	})
	waitDelegationChildRecord(t, runningDir, "prompt-seen.json")

	t.Run("missing after_run", func(t *testing.T) {
		code := delegationToolErrorCode(t, session, 30, "delegate_send", map[string]any{
			"child_id":   missing.ChildID,
			"brief":      "follow-up without a fence",
			"request_id": "req-after-run-missing",
		})
		if code != "invalid_arguments" {
			t.Fatalf("missing after_run refusal code = %q, want %q", code, "invalid_arguments")
		}
		assertNoDelegationRunGeneration(t, f.state, entry.SessionID, missing.ChildID, 2)
	})

	t.Run("after_run names the running generation", func(t *testing.T) {
		code := delegationToolErrorCode(t, session, 31, "delegate_send", map[string]any{
			"child_id":   running.ChildID,
			"after_run":  running.Run,
			"brief":      "follow-up on an unsettled run",
			"request_id": "req-after-run-running-send",
		})
		if code != "after_run_not_settled" {
			t.Fatalf("running after_run refusal code = %q, want %q", code, "after_run_not_settled")
		}
		assertNoDelegationRunGeneration(t, f.state, entry.SessionID, running.ChildID, 2)
	})

	t.Run("after_run names an older generation", func(t *testing.T) {
		code := delegationToolErrorCode(t, session, 32, "delegate_send", map[string]any{
			"child_id":   older.ChildID,
			"after_run":  older.ChildID + ":0",
			"brief":      "follow-up on a stale receipt",
			"request_id": "req-after-run-stale",
		})
		if code != "after_run_stale" {
			t.Fatalf("older after_run refusal code = %q, want %q", code, "after_run_stale")
		}
		assertNoDelegationRunGeneration(t, f.state, entry.SessionID, older.ChildID, 2)
	})
}

// delegationRefusalAllowlist is the children allowlist every refusal fixture
// declares: a real recipe that may or may not resolve, the managed Pi row, and
// a manual harness the sandbox case admits.
const delegationRefusalAllowlist = `["opencode", "pi", "child-sandboxed"]`

// assertDelegationJournalEmpty pins that a refused start journaled nothing: no
// journal at all, or one carrying no events.
func assertDelegationJournalEmpty(t *testing.T, stateDir, sessionID string) {
	t.Helper()
	path := schema.SessionDelegateJournalPath(stateDir, sessionID)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return
	}
	if events := readDelegationJournal(t, path); len(events) != 0 {
		t.Fatalf("a refused start journaled %d event(s): %v", len(events), events)
	}
}

// runDelegationStartRefusal boots a delegation root, calls delegate_start for
// one harness inside a live parent prompt, and pins the typed refusal code and
// the empty journal that must follow it.
func runDelegationStartRefusal(t *testing.T, extraHarness func(*acpMCPFixture) string, harness, wantCode string, prepare func(*acpMCPFixture)) {
	t.Helper()
	f := newACPMCPFixture(t)
	body := f.wireHarness("acp-wire-peer")
	if extraHarness != nil {
		body += extraHarness(f)
	}
	body +=
		fmt.Sprintf("\n[mcp.fixture]\nchildren = %s\n", delegationRefusalAllowlist)
	f.writeHarnesses(body)
	if prepare != nil {
		prepare(f)
	}
	_, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	got := delegationToolErrorCode(t, session, 10, "delegate_start", map[string]any{
		"harness":    harness,
		"name":       "refused-child",
		"brief":      "this start must be refused before anything is journaled",
		"request_id": "req-refused-1",
	})
	if got != wantCode {
		t.Fatalf("delegate_start harness %q refusal code = %q, want %q", harness, got, wantCode)
	}
	assertDelegationJournalEmpty(t, f.state, entry.SessionID)
}

// seedDamagedManagedPi writes the managed Pi installation whose recorded
// entrypoint is gone: the executables still resolve, so the row is registered,
// installed and private, and its launch gate refuses it.
func seedDamagedManagedPi(t *testing.T, root string) {
	t.Helper()
	bin := filepath.Join(root, "harnesses", "pi", "bin")
	entry := filepath.Join(bin, "node_modules", "pi-acp", "dist", "index.js")
	if err := os.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	sum := func(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }
	receipt := map[string]string{"@pi-acp": "pin"}
	for _, name := range []string{"pi-acp", "node_modules/pi-acp/dist/index.js"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(name), 0o700); err != nil {
			t.Fatal(err)
		}
		receipt[name] = sum(name)
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "harnesses", "pi", "receipt.json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses-managed.toml"), []byte("enabled=['pi']\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
}

// seedSandboxedLaunchConfig writes the user launch layer that asks for a native
// sandbox the ACP owner cannot enforce.
func seedSandboxedLaunchConfig(t *testing.T, configRoot string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(configRoot, "launch.toml"), []byte("sandbox = \"read-only\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestServeACPDelegationStartRefusalMatrix pins the typed refusals a start
// answers, each with its own exact code and nothing journaled.
func TestServeACPDelegationStartRefusalMatrix(t *testing.T) {
	t.Run("native harness refused", func(t *testing.T) {
		runDelegationStartRefusal(t, nil, "evener", "native_harness_refused", nil)
	})

	t.Run("not allowlisted", func(t *testing.T) {
		runDelegationStartRefusal(t, nil, "codex", "not_allowlisted", nil)
	})

	t.Run("not installed", func(t *testing.T) {
		runDelegationStartRefusal(t, nil, "opencode", "not_installed", func(f *acpMCPFixture) {
			// No PATH entry resolves the recipe's executable.
			t.Setenv("PATH", t.TempDir())
			if row := inventoryRow(t, f.root, "opencode"); row.Installed {
				t.Fatalf("fixture registry still resolves opencode from %+v", row)
			}
		})
	})

	t.Run("launch blocked", func(t *testing.T) {
		runDelegationStartRefusal(t, nil, "pi", "launch_blocked", func(f *acpMCPFixture) {
			seedDamagedManagedPi(t, f.root)
			f.installOperatorAgent("pi")
			row := inventoryRow(t, f.root, "pi")
			if !row.Registered || !row.Installed || !row.ManagedConnector || !row.LaunchBlocked {
				t.Fatalf("fixture managed Pi row = %+v, want a blocked private install", row)
			}
		})
	})

	t.Run("admission refused", func(t *testing.T) {
		configRoot := t.TempDir()
		child := func(f *acpMCPFixture) string {
			return f.delegationChildHarness("child-sandboxed", t.TempDir(), "end-turn")
		}
		runDelegationStartRefusal(t, child, "child-sandboxed", "admission_refused", func(f *acpMCPFixture) {
			seedSandboxedLaunchConfig(t, configRoot)
			t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", configRoot)
			if row := inventoryRow(t, f.root, "child-sandboxed"); !row.Installed {
				t.Fatalf("fixture manual sandboxed child is not installed: %+v", row)
			}
		})
	})
}

// TestServeACPDelegationSpawnFailureClosesChild pins the pre-vendor-session
// failure closure: the admitted run settles failed and the child loses
// resumability with the spawn_failed reason, landing closed.
func TestServeACPDelegationSpawnFailureClosesChild(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       string
		wantReason string
	}{
		{"authentication refused", "auth-refused", string(acpdiag.ClassLoginRequired)},
		{"session never opens", "session-new-exit", string(acpdiag.ClassExited)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const harnessID = "child-doomed"
			f := newACPMCPFixture(t)
			f.writeHarnesses(f.wireHarness("acp-wire-peer") +
				f.delegationChildHarness(harnessID, t.TempDir(), tc.mode) +
				fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
			_, entry, session, closeRoot := bootDelegationRoot(t, f)
			defer closeRoot()

			start := startDelegation(t, session, 10, map[string]any{
				"harness":    harnessID,
				"name":       "doomed",
				"brief":      "fail before the vendor session opens",
				"request_id": "req-doomed-1",
			})
			settled := waitDelegationSettled(t, session, 20, start.Run)
			if settled.Outcome != string(appwire.DelegateOutcomeFailed) {
				t.Fatalf("spawn failure outcome = %q, want %q", settled.Outcome, appwire.DelegateOutcomeFailed)
			}
			if settled.Reason != tc.wantReason {
				t.Fatalf("spawn failure reason = %q, want %q", settled.Reason, tc.wantReason)
			}
			if settled.Phase != string(appwire.DelegatePhaseClosed) {
				t.Fatalf("spawn failure phase = %q, want %q", settled.Phase, appwire.DelegatePhaseClosed)
			}
			if settled.Resumable {
				t.Fatalf("spawn failure reports resumable = true, want resumability closed")
			}

			events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
			finished := journalEventsOfKind(events, start.ChildID, "delegate_run_finished")
			if len(finished) != 1 {
				t.Fatalf("spawn failure journaled %d run settlements, want exactly 1", len(finished))
			}
			runFinished := journalObject(t, finished[0], "run_finished")
			if got := journalString(t, journalObject(t, runFinished, "outcome"), "status"); got != string(appwire.DelegateOutcomeFailed) {
				t.Fatalf("spawn failure settlement status = %q, want %q", got, appwire.DelegateOutcomeFailed)
			}

			closed := journalEventsOfKind(events, start.ChildID, "delegate_resumability_closed")
			if len(closed) != 1 {
				t.Fatalf("spawn failure journaled %d resumability closures, want exactly 1", len(closed))
			}
			if got := journalString(t, journalObject(t, closed[0], "resumability_closed"), "reason"); got != "spawn_failed" {
				t.Fatalf("spawn failure closure reason = %q, want %q", got, "spawn_failed")
			}
		})
	}
}

// A child that fails to launch leaves its own profile's diagnostic record, and
// nothing the harness wrote reaches the settled run or the delegate journal.
func TestDelegateChildFailureRecordsHistory(t *testing.T) {
	const harnessID = "child-doomed"
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, t.TempDir(), "session-new-stderr-exit") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	_, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	start := startDelegation(t, session, 10, map[string]any{
		"harness":    harnessID,
		"name":       "doomed",
		"brief":      "fail before the vendor session opens",
		"request_id": "req-doomed-1",
	})
	settled := waitDelegationSettled(t, session, 20, start.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeFailed) {
		t.Fatalf("spawn failure outcome = %q, want %q", settled.Outcome, appwire.DelegateOutcomeFailed)
	}
	got, found, err := acpdiag.Load(f.root, harnessID)
	if err != nil || !found {
		t.Fatalf("history for %q: found=%t err=%v, want a record", harnessID, found, err)
	}
	if got.Class != acpdiag.ClassExited || got.Launcher != acpdiag.LauncherDelegate {
		t.Fatalf("recorded class %q launcher %q, want %q %q", got.Class, got.Launcher, acpdiag.ClassExited, acpdiag.LauncherDelegate)
	}
	if got.Stderr == "" {
		t.Fatal("the record does not carry the harness text, so the check below proves nothing")
	}
	journal, err := os.ReadFile(schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	if err != nil {
		t.Fatal(err)
	}
	if settled.Reason != string(got.Class) {
		t.Fatalf("settled reason = %q, want the recorded class %q", settled.Reason, got.Class)
	}
	if settled.Text == "" {
		t.Fatal("settled run carries no text")
	}
	if got.PATH != "" && strings.Contains(settled.Text, got.PATH) {
		t.Fatalf("settled text carries the PATH detail: %q", settled.Text)
	}
	for name, text := range map[string]string{"reason": settled.Reason, "text": settled.Text, "journal": string(journal)} {
		if strings.Contains(text, harnessTextMarker) {
			t.Fatalf("settled run %s carries harness text: %q", name, text)
		}
	}
}

// A child that launches clears its profile's earlier failure record.
func TestDelegateChildSuccessClearsHistory(t *testing.T) {
	const harnessID = "child-healthy"
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, t.TempDir(), "echo-brief") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	if err := acpdiag.Record(f.root, acpdiag.Diagnostic{ID: harnessID, Class: acpdiag.ClassExited, Launcher: acpdiag.LauncherDelegate}); err != nil {
		t.Fatal(err)
	}
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	start := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "healthy", "brief": "launch fine", "request_id": "req-healthy-1",
	})
	waitDelegationSettled(t, session, 20, start.Run)
	requireNoHistory(t, f.root, harnessID)
}

// delegationOutcomeRow is one row of the terminal outcome table: how the child
// peer ends, and the status, reason, disposition and packet kind the parent's
// delegate journal must record for that ending.
type delegationOutcomeRow struct {
	name            string
	mode            string
	wantStatus      string
	wantReason      string
	wantDisposition string
	wantPacket      string
}

// delegationOutcomeRows pins every terminal ending the ACP child can reach: a
// normal end turn reports a packet, each budget stop and the vendor refusal are
// failed terminal errors carrying their own reason, and an abrupt child exit
// fails as unavailable.
var delegationOutcomeRows = []delegationOutcomeRow{
	{
		name:            "end turn reports a packet",
		mode:            "end-turn",
		wantStatus:      "completed",
		wantDisposition: "reported",
		wantPacket:      "reported",
	},
	{
		name:            "max tokens fails the generation",
		mode:            "max-tokens",
		wantStatus:      "failed",
		wantReason:      "acp_max_tokens",
		wantDisposition: "terminal_error",
		wantPacket:      "terminal_error",
	},
	{
		name:            "max turn requests fails the generation",
		mode:            "max-turn-requests",
		wantStatus:      "failed",
		wantReason:      "acp_max_turn_requests",
		wantDisposition: "terminal_error",
		wantPacket:      "terminal_error",
	},
	{
		name:            "refusal fails the generation",
		mode:            "refusal",
		wantStatus:      "failed",
		wantReason:      "refusal",
		wantDisposition: "terminal_error",
		wantPacket:      "terminal_error",
	},
	{
		name:            "abrupt exit fails the generation",
		mode:            "abrupt-exit",
		wantStatus:      "failed",
		wantReason:      "unavailable",
		wantDisposition: "terminal_error",
		wantPacket:      "terminal_error",
	},
}

// TestServeACPDelegationOutcomeTable drives one child peer per terminal ending
// and pins the outcome, disposition and packet the journal records, each with
// no resumable marker on the outcome and no delivery left unacknowledged.
func TestServeACPDelegationOutcomeTable(t *testing.T) {
	for _, row := range delegationOutcomeRows {
		t.Run(row.name, func(t *testing.T) {
			runDelegationOutcome(t, row)
		})
	}
}

// runDelegationOutcome starts one child peer in the row's mode, settles its run
// through delegate_read, and pins the journal's run-finished record.
func runDelegationOutcome(t *testing.T, row delegationOutcomeRow) {
	t.Helper()
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness("child-outcome", recordDir, row.mode) +
		"\n[mcp.fixture]\nchildren = [\"child-outcome\"]\n")
	_, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	receipt := startDelegation(t, session, 10, map[string]any{
		"harness":    "child-outcome",
		"name":       "outcome-child",
		"brief":      "end in the mode this row pins",
		"request_id": "req-outcome-1",
	})
	settled := waitDelegationSettled(t, session, 20, receipt.Run)
	if settled.Outcome != row.wantStatus {
		t.Fatalf("delegate_read outcome = %q, want %q (report %+v)", settled.Outcome, row.wantStatus, settled)
	}
	if settled.Reason != row.wantReason {
		t.Fatalf("delegate_read reason = %q, want %q (report %+v)", settled.Reason, row.wantReason, settled)
	}

	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	finished := journalEventsOfKind(events, receipt.ChildID, "delegate_run_finished")
	if len(finished) != 1 {
		t.Fatalf("journal carries %d delegate_run_finished event(s) for %s, want exactly 1: %v",
			len(finished), receipt.ChildID, events)
	}
	runFinished := journalObject(t, finished[0], "run_finished")
	outcome := journalObject(t, runFinished, "outcome")

	if got := journalString(t, outcome, "status"); got != row.wantStatus {
		t.Fatalf("journal outcome.status = %q, want %q", got, row.wantStatus)
	}
	if got := journalOptionalString(outcome, "reason"); got != row.wantReason {
		t.Fatalf("journal outcome.reason = %q, want %q", got, row.wantReason)
	}
	if _, ok := outcome["resumable"]; ok {
		t.Fatalf("journal outcome carries a resumable marker: %v", outcome)
	}
	if budget, ok := outcome["exhaustion_budget"]; ok {
		t.Fatalf("journal outcome carries exhaustion_budget %v, want no evener-side budget", budget)
	}
	if got := journalString(t, runFinished, "disposition"); got != row.wantDisposition {
		t.Fatalf("journal disposition = %q, want %q", got, row.wantDisposition)
	}
	prepared := journalEventsOfKind(events, receipt.ChildID, "delegate_terminal_prepared")
	if len(prepared) != 1 {
		t.Fatalf("journal carries %d delegate_terminal_prepared event(s) for %s, want exactly 1: %v",
			len(prepared), receipt.ChildID, events)
	}
	packet := journalObject(t, journalObject(t, prepared[0], "terminal_prepared"), "packet")
	if got := journalString(t, packet, "kind"); got != row.wantPacket {
		t.Fatalf("journal packet.kind = %q, want %q", got, row.wantPacket)
	}

	// A settled run queues one delivery, and nothing may stay pending: the
	// journal must acknowledge the very delivery the finish recorded.
	deliveryID := journalString(t, runFinished, "delivery_id")
	acknowledged := journalEventsOfKind(events, receipt.ChildID, "delegate_delivery_acknowledged")
	if len(acknowledged) != 1 {
		t.Fatalf("journal carries %d delivery acknowledgements for %s, want exactly 1 (delivery %q): %v",
			len(acknowledged), receipt.ChildID, deliveryID, events)
	}
	ack := journalObject(t, acknowledged[0], "delivery_acknowledged")
	if got := journalString(t, ack, "delivery_id"); got != deliveryID {
		t.Fatalf("acknowledged delivery_id = %q, want the finished delivery %q", got, deliveryID)
	}
}

// managedAdapterRow names one Settings-managed connector: the recipe command
// the registry resolves from Evener's managed directory, the operator-owned
// agent the connector drives, and whether the connector runs on Node.
type managedAdapterRow struct {
	id, command, agent string
	needsNode          bool
}

// managedAdapterRows names the three Settings-managed connectors.
var managedAdapterRows = []managedAdapterRow{
	{"pi", "pi-acp", "pi", true},
	{"claude", "claude-agent-acp", "claude", false},
	{"codex", "codex-acp", "codex", true},
}

// hostConnector resolves the connector this host has for a managed recipe on
// its PATH: the fixture stages that copy where the registry looks, so the live
// gate never reads the developer's own state root.
func hostConnector(row managedAdapterRow) (string, bool) {
	path, err := exec.LookPath(row.command)
	if err != nil {
		return "", false
	}
	return path, true
}

// stageManagedConnector places the host's connector in the fixture's managed
// directory, the way an install publishes it there: the registry resolves a
// managed recipe's connector from that directory alone. The staged launcher
// execs the host's real installation, so the adapter under test stays the one
// the operator runs rather than a stand-in.
func stageManagedConnector(t *testing.T, root, id, command, connector string) {
	t.Helper()
	bin := filepath.Join(root, "harnesses", id, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	launcher := fmt.Sprintf("#!/bin/sh\nexec %q \"$@\"\n", connector)
	writeExecutable(t, filepath.Join(bin, command), launcher)
}

// TestServeACPDelegationInstalledAdapterOpensSession qualifies every managed
// adapter this host actually has, at the same boundary the product's "Check
// connection" uses: the real adapter process runs ACP initialize and
// session/new and nothing else. No prompt is sent, so no provider is reached.
// A missing adapter skips with its own name; the default suite never substitutes
// a stand-in for a real installation.
func TestServeACPDelegationInstalledAdapterOpensSession(t *testing.T) {
	if os.Getenv("EVENER_LIVE_TESTS") != "1" {
		t.Skip("set EVENER_LIVE_TESTS=1 to qualify installed ACP adapters on this host")
	}
	const (
		grantName  = "EVENER_MCP_GRANT"
		grantValue = "adapter-qualification-grant-4c2b"
		tokenName  = "ADAPTER_QUALIFICATION_TOKEN"
		tokenValue = "adapter-qualification-secret-9e8d"
	)
	t.Setenv(grantName, grantValue)
	t.Setenv(tokenName, tokenValue)

	for _, row := range managedAdapterRows {
		t.Run(row.id, func(t *testing.T) {
			connector, ok := hostConnector(row)
			if !ok {
				t.Skipf("%s connector %q is not installed on this host", row.id, row.command)
			}
			if _, err := exec.LookPath(row.agent); err != nil {
				t.Skipf("%s agent %q is not installed on this host: %v", row.id, row.agent, err)
			}
			if row.needsNode {
				if _, err := exec.LookPath("node"); err != nil {
					t.Skipf("%s connector runs on Node, which is not installed on this host: %v", row.id, err)
				}
			}
			f := newACPMCPFixture(t)
			stageManagedConnector(t, f.root, row.id, row.command, connector)
			if err := acpprofile.Enable(f.root, row.id); err != nil {
				t.Fatalf("enable the installed %s adapter: %v", row.id, err)
			}
			profile, err := acpprofile.Lookup(f.root, row.id)
			if err != nil {
				t.Fatalf("resolve the installed %s adapter: %v", row.id, err)
			}
			cwd := testfs.CanonicalTempDir(t)
			cmd := profile.NewCommand(f.ctx, cwd)
			session, err := acpclient.Open(f.ctx, cmd, cwd, "", nil, nil, nil)
			if err != nil {
				t.Fatalf("%s adapter did not open an ACP session without a prompt: %v", row.id, err)
			}
			if id := session.ID(); id == "" {
				_ = session.Close()
				t.Fatalf("%s adapter session/new answered no session id", row.id)
			}

			// The adapter process is still running, so its command line and
			// initial environment are inspectable.
			if pid, _, ok := session.ProcessIdentity(); ok {
				if argv, ok := readProcArgv(pid); ok {
					for i, arg := range argv {
						if strings.Contains(arg, grantValue) || strings.Contains(arg, tokenValue) {
							_ = session.Close()
							t.Fatalf("%s adapter argv element %d carries a secret", row.id, i)
						}
					}
				}
				if environ, ok := readProcEnv(pid); ok {
					for name, value := range environ {
						if strings.HasPrefix(name, "EVENER_") {
							_ = session.Close()
							t.Fatalf("%s adapter environment carries the Evener variable %q", row.id, name)
						}
						if strings.Contains(value, grantValue) || strings.Contains(value, tokenValue) {
							_ = session.Close()
							t.Fatalf("%s adapter environment value for %q carries a secret", row.id, name)
						}
					}
				}
			}
			if err := session.Close(); err != nil {
				t.Fatalf("close the %s adapter session: %v", row.id, err)
			}

			// Opening a session spends no provider call and writes no Evener
			// state: the only file the fixture's roots gained is the managed
			// registry this test enabled.
			for _, location := range []struct{ label, dir string }{
				{"state-dir", f.state},
				{"run-dir", f.run},
				{"registry-root", f.root},
			} {
				for _, needle := range []string{grantValue, tokenValue} {
					if hits := regularFileHits(t, location.dir, []byte(needle)); len(hits) != 0 {
						t.Fatalf("%s: the %s adapter left a secret in %d file(s): %v", location.label, row.id, len(hits), hits)
					}
				}
			}
		})
	}
}

// delegationChildTranscriptRows decodes a child's transcript as its raw entry
// lines, so a case can bound the observation a run left behind.
func delegationChildTranscriptRows(t *testing.T, stateDir, childSessionID string) []struct {
	Turn schema.Turn
	Line string
} {
	t.Helper()
	f, err := os.Open(schema.SessionTranscriptPath(stateDir, childSessionID))
	if err != nil {
		t.Fatalf("open the child transcript: %v", err)
	}
	defer func() { _ = f.Close() }()
	reader := bufio.NewReaderSize(f, 64*1024)
	if _, err := transcript.ReadHeader(t.Context(), reader, transcript.DefaultMaxLineBytes); err != nil {
		t.Fatalf("read the child transcript header: %v", err)
	}
	rows := []struct {
		Turn schema.Turn
		Line string
	}{}
	for {
		line, complete, _, err := transcript.ReadLine(reader, transcript.DefaultMaxLineBytes)
		if err != nil {
			t.Fatalf("read a child transcript row: %v", err)
		}
		if !complete {
			return rows
		}
		line = []byte(strings.TrimSpace(string(line)))
		if len(line) == 0 {
			continue
		}
		entry, err := transcript.DecodeEntry(line)
		if err != nil {
			t.Fatalf("decode a child transcript row: %v", err)
		}
		rows = append(rows, struct {
			Turn schema.Turn
			Line string
		}{Turn: entry.Turn, Line: string(line)})
	}
}

// TestServeACPDelegationPermissionRequestsAreAutoCancelled pins the delegated
// child's permission contract: a child that asks its parent's worker for
// permission is cancelled at once, never surfacing a card on the root, and the
// refusal leaves one bounded observation in the child's transcript.
func TestServeACPDelegationPermissionRequestsAreAutoCancelled(t *testing.T) {
	const harnessID = "child-permission"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "permission") +
		"\n[mcp.fixture]\nchildren = [\"" + harnessID + "\"]\n")
	client, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	receipt := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "permission",
		"brief": "ask for permission", "request_id": "req-permission-1",
	})

	raw := waitDelegationChildRecord(t, recordDir, "permission-response.json")
	var answered struct {
		Result struct {
			Outcome struct {
				Outcome string `json:"outcome"`
			} `json:"outcome"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &answered); err != nil {
		t.Fatalf("the recorded permission answer does not decode: %v (raw %s)", err, raw)
	}
	if got := answered.Result.Outcome.Outcome; got != "cancelled" {
		t.Fatalf("the child's permission answer outcome = %q, want %q", got, "cancelled")
	}
	// Nothing about the child's request reaches the root's permission surface.
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: entry.WorkspaceRef})
	if err != nil {
		t.Fatalf("read the root thread: %v", err)
	}
	if pending := read.Thread.Evener.PendingACPPermissions; len(pending) != 0 {
		t.Fatalf("the root holds %d pending ACP permission card(s), want none: %+v", len(pending), pending)
	}

	settled := waitDelegationSettled(t, session, 20, receipt.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("the auto-cancelled run outcome = %q, want %q", settled.Outcome, appwire.DelegateOutcomeCompleted)
	}

	rows := delegationChildTranscriptRows(t, f.state, delegationChildSessionID(t, receipt))
	observations := 0
	for _, row := range rows {
		if row.Turn.Kind != schema.TurnSystem {
			continue
		}
		observations++
		if len(row.Line) > 16<<10 {
			t.Fatalf("the child's permission observation is %d bytes, want a bounded row", len(row.Line))
		}
	}
	if observations != 1 {
		t.Fatalf("the child transcript carries %d system observation(s), want exactly one auto-cancel record", observations)
	}
}

// sendDelegation calls delegate_send and returns the follow-up receipt it
// answers, which names the child, the new run and the child's thread ref.
func sendDelegation(t *testing.T, session *mcpSession, id int, arguments map[string]any) delegationStartResult {
	t.Helper()
	raw, class, code := session.call(id, "tools/call", map[string]any{
		"name":      "delegate_send",
		"arguments": arguments,
	}, 3*mcpHelperCallWait)
	if class != mcpReplyResult {
		t.Fatalf("delegate_send answered JSON-RPC code %d, want the follow-up receipt", code)
	}
	var result struct {
		IsError           bool                  `json:"isError"`           //nolint:tagliatelle // the MCP tool result wire field is camelCase
		StructuredContent delegationStartResult `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
		Content           []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("delegate_send result does not decode: %v (raw %s)", err, raw)
	}
	if result.IsError {
		t.Fatalf("delegate_send answered a tool error: %s", toolResultText(result.Content))
	}
	receipt := result.StructuredContent
	if receipt.ChildID == "" || receipt.Run == "" || receipt.ThreadRef == "" {
		t.Fatalf("delegate_send receipt is incomplete: %+v", receipt)
	}
	if len(result.Content) == 0 {
		t.Fatalf("delegate_send result carries no text content beside its structured content")
	}
	var textReceipt delegationStartResult
	if err := json.Unmarshal([]byte(result.Content[0].Text), &textReceipt); err != nil {
		t.Fatalf("delegate_send text content is not the receipt JSON: %v (%q)", err, result.Content[0].Text)
	}
	if textReceipt != receipt {
		t.Fatalf("delegate_send text content = %+v, want the structured receipt %+v", textReceipt, receipt)
	}
	return receipt
}

// delegationChildSessionID returns the hosted session a start receipt's thread
// ref names: the child's archive is keyed by it, not by the delegate id.
func delegationChildSessionID(t *testing.T, receipt delegationStartResult) string {
	t.Helper()
	if !strings.HasPrefix(receipt.ThreadRef, "local:") {
		t.Fatalf("child thread_ref = %q, want a local: prefixed ref", receipt.ThreadRef)
	}
	return strings.TrimPrefix(receipt.ThreadRef, "local:")
}

// delegationChildDir returns one child's session directory, which owns its
// archive, journal and vendor-group claim.
func delegationChildDir(t *testing.T, stateDir string, receipt delegationStartResult) string {
	t.Helper()
	dir, err := schema.SessionDir(stateDir, delegationChildSessionID(t, receipt))
	if err != nil {
		t.Fatalf("resolve child session dir: %v", err)
	}
	return dir
}

// delegationJournalFieldBool decodes one durable boolean fact. An omitted field
// reads as false so a writer that only persists the true case stays honest.
func delegationJournalFieldBool(t *testing.T, path, field string) bool {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("%s does not decode as JSON: %v", path, err)
	}
	value, present := decoded[field]
	if !present || value == nil {
		return false
	}
	flag, ok := value.(bool)
	if !ok {
		t.Fatalf("%s field %q is not a JSON boolean: %v", path, field, value)
	}
	return flag
}

// delegationJournalBatches decodes the on-disk journal as its append batches,
// so a test can require two records to ride the same durable batch.
func delegationJournalBatches(t *testing.T, path string) [][]map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the delegates journal %s: %v", path, err)
	}
	batches := [][]map[string]any{}
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var snapshot struct {
			Events []json.RawMessage `json:"events"`
		}
		if json.Unmarshal(line, &snapshot) != nil || len(snapshot.Events) == 0 {
			continue
		}
		batch := make([]map[string]any, 0, len(snapshot.Events))
		for _, event := range snapshot.Events {
			var decoded map[string]any
			if err := json.Unmarshal(event, &decoded); err != nil {
				t.Fatalf("decode delegate event %s: %v", event, err)
			}
			batch = append(batch, decoded)
		}
		batches = append(batches, batch)
	}
	return batches
}

// delegationBatchSettlement returns the append batch that settled one
// generation of one child, or nil when the journal holds no such batch.
func delegationBatchSettlement(t *testing.T, batches [][]map[string]any, childID string, generation uint64) []map[string]any {
	t.Helper()
	for _, batch := range batches {
		for _, event := range batch {
			if journalOptionalString(event, "kind") != "delegate_run_finished" {
				continue
			}
			if journalOptionalString(event, "delegate_id") != childID {
				continue
			}
			if delegationEventGeneration(t, event, "run_finished") == generation {
				return batch
			}
		}
	}
	return nil
}

// TestServeACPDelegationResidentFollowupClosesChild pins the resident follow-up
// lifecycle: a settled generation-1 child stays follow-up-able, one follow-up
// runs in the same resident process, and the spent generation-2 child is closed
// for good with its runtime fully torn down.
func TestServeACPDelegationResidentFollowupClosesChild(t *testing.T) {
	const harnessID = "child-followup"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "echo-brief") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	_, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	first := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "followup",
		"brief": "gen-one-brief", "request_id": "req-followup-1",
	})
	firstReport := waitDelegationSettled(t, session, 20, first.Run)
	if firstReport.Text != "gen-one-brief" {
		t.Fatalf("generation-1 text = %q, want the brief the child echoed %q", firstReport.Text, "gen-one-brief")
	}
	if !firstReport.Resumable || firstReport.Phase == string(appwire.DelegatePhaseClosed) {
		t.Fatalf("settled generation-1 child reports phase %q resumable %v, want a resident follow-up-able child",
			firstReport.Phase, firstReport.Resumable)
	}

	second := sendDelegation(t, session, 30, map[string]any{
		"child_id":   first.ChildID,
		"after_run":  first.Run,
		"brief":      "gen-two-brief",
		"request_id": "req-followup-2",
	})
	if second.ChildID != first.ChildID || second.ThreadRef != first.ThreadRef {
		t.Fatalf("follow-up receipt = %+v, want the same child %q and thread %q", second, first.ChildID, first.ThreadRef)
	}
	if second.Run == first.Run {
		t.Fatalf("follow-up run = %q, want a new run receipt beside generation 1", first.Run)
	}
	secondReport := waitDelegationSettled(t, session, 40, second.Run)
	if secondReport.Generation != 2 {
		t.Fatalf("follow-up generation = %d, want 2", secondReport.Generation)
	}
	if secondReport.Text != "gen-two-brief" {
		t.Fatalf("generation-2 text = %q, want the follow-up brief %q", secondReport.Text, "gen-two-brief")
	}
	if secondReport.Resumable {
		t.Fatalf("spent generation-2 child still reports resumable = true: %+v", secondReport)
	}
	if secondReport.Phase != string(appwire.DelegatePhaseClosed) {
		t.Fatalf("spent generation-2 phase = %q, want %q", secondReport.Phase, appwire.DelegatePhaseClosed)
	}

	// A generation-1 report is immutable: the follow-up must not rewrite it.
	immutable := readDelegationRun(t, session, 50, first.Run, "", 0)
	if immutable.Text != firstReport.Text || immutable.Outcome != firstReport.Outcome ||
		immutable.Generation != firstReport.Generation || immutable.Resumable != firstReport.Resumable {
		t.Fatalf("generation-1 report changed after generation 2: %+v, was %+v", immutable, firstReport)
	}

	childSessionID := delegationChildSessionID(t, first)
	var pid int
	if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "peer-pid"), &pid); err != nil {
		t.Fatalf("decode the child peer pid: %v", err)
	}
	testwait.UntilSeen(t, "the spent child process to exit", func() (bool, string) {
		err := unix.Kill(pid, 0)
		return errors.Is(err, unix.ESRCH), fmt.Sprintf("kill probe for pid %d: %v", pid, err)
	})
	vendorGroup := filepath.Join(delegationChildDir(t, f.state, first), "acp-vendor-group.json")
	testwait.UntilSeen(t, "the spent child vendor group to retire", func() (bool, string) {
		_, err := os.Stat(vendorGroup)
		return errors.Is(err, os.ErrNotExist), fmt.Sprintf("vendor group %s: %v", vendorGroup, err)
	})
	testwait.UntilSeen(t, "the spent child livelock to release", func() (bool, string) {
		heldLock, exists, err := schema.SessionLivelockHeld(f.state, childSessionID)
		if err != nil {
			return false, err.Error()
		}
		return !heldLock && exists, fmt.Sprintf("livelock held %v exists %v", heldLock, exists)
	})
	// The report stays readable after the store released ownership.
	if _, err := os.Stat(filepath.Join(delegationChildDir(t, f.state, first), "acp.json")); err != nil {
		t.Fatalf("the spent child's stored report is unreadable: %v", err)
	}

	// The closure rides the generation-2 settlement batch: a spent child never
	// reports resumable and never leaves a resumability reason for the next boot.
	batches := delegationJournalBatches(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	settlement := delegationBatchSettlement(t, batches, first.ChildID, 2)
	if settlement == nil {
		t.Fatalf("the journal holds no generation-2 settlement batch for %s", first.ChildID)
	}
	closures := journalEventsOfKind(settlement, first.ChildID, "delegate_resumability_closed")
	if len(closures) != 1 {
		t.Fatalf("the generation-2 settlement batch carries %d resumability closures, want exactly 1: %v",
			len(closures), settlement)
	}
	if got := journalString(t, journalObject(t, closures[0], "resumability_closed"), "reason"); got != "followup_limit" {
		t.Fatalf("generation-2 closure reason = %q, want %q", got, "followup_limit")
	}

	thirdCode := delegationToolErrorCode(t, session, 60, "delegate_send", map[string]any{
		"child_id":   first.ChildID,
		"after_run":  second.Run,
		"brief":      "gen-three-brief",
		"request_id": "req-followup-3",
	})
	if thirdCode != "followup_limit" {
		t.Fatalf("a third send refusal code = %q, want %q", thirdCode, "followup_limit")
	}

	// Replay is looked up before the dynamic limits, so the original receipt
	// comes back even after the child spent its follow-up.
	replay := sendDelegation(t, session, 70, map[string]any{
		"child_id":   first.ChildID,
		"after_run":  first.Run,
		"brief":      "gen-two-brief",
		"request_id": "req-followup-2",
	})
	if replay != second {
		t.Fatalf("replayed follow-up receipt = %+v, want the original %+v", replay, second)
	}
}

// TestServeACPDelegationSupportsResumePersisted pins the per-child resume fact:
// a peer that advertises sessionCapabilities.resume is recorded as resumable in
// its own acp.json, and a peer that advertises nothing is not.
func TestServeACPDelegationSupportsResumePersisted(t *testing.T) {
	const (
		resumeHarness = "child-resume"
		plainHarness  = "child-plain"
	)
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(resumeHarness, t.TempDir(), "resume-capable") +
		f.delegationChildHarness(plainHarness, t.TempDir(), "echo-brief") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q]\n", resumeHarness, plainHarness))
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	resumeChild := startDelegation(t, session, 10, map[string]any{
		"harness": resumeHarness, "name": "resume",
		"brief": "advertise resume", "request_id": "req-resume-1",
	})
	waitDelegationSettled(t, session, 20, resumeChild.Run)
	if !delegationJournalFieldBool(t,
		filepath.Join(delegationChildDir(t, f.state, resumeChild), "acp.json"),
		"supports_resume") {
		t.Fatalf("a resume-advertising child was not recorded with supports_resume")
	}

	plainChild := startDelegation(t, session, 30, map[string]any{
		"harness": plainHarness, "name": "plain",
		"brief": "advertise nothing", "request_id": "req-plain-1",
	})
	waitDelegationSettled(t, session, 40, plainChild.Run)
	if delegationJournalFieldBool(t,
		filepath.Join(delegationChildDir(t, f.state, plainChild), "acp.json"),
		"supports_resume") {
		t.Fatalf("a child that advertised no resume capability was recorded as resumable")
	}
}

// delegationQualificationHarness is one loopback child row in the lifecycle
// suite: a manual harness id behind the self-exec wire peer. The id is ordinary
// data here; the tool allowlist is what admits it.
//
// The root side of every row is the fixture harness, so the ids below name
// child harnesses. An installed Pi stays a legal delegated child, and an
// opted-in Pi root delegates like any other profile.
var delegationQualificationHarnesses = []string{"opencode", "pi", "claude", "codex"}

// delegationStopStatus asks delegate_stop for its structured status and fails
// on a tool error. A settled-latest run answers already_settled; a queued
// close answers a phase.
func delegationStopStatus(t *testing.T, session *mcpSession, id int, arguments map[string]any) string {
	t.Helper()
	raw := delegationToolCall(t, session, id, "delegate_stop", arguments)
	var result struct {
		StructuredContent struct {
			ChildID string `json:"child_id"`
			Status  string `json:"status"`
		} `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("delegate_stop result does not decode: %v (raw %s)", err, raw)
	}
	return result.StructuredContent.Status
}

// delegationPeerPID reads the process the child peer recorded at its start.
func delegationPeerPID(t *testing.T, recordDir string) int {
	t.Helper()
	var pid int
	if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "peer-pid"), &pid); err != nil {
		t.Fatalf("decode the child peer pid: %v", err)
	}
	return pid
}

// TestServeACPDelegationLoopbackHarnessLifecycle qualifies the delegated child
// lifecycle once per loopback harness row, over the real wire boundary: the
// child is a real subprocess started by delegate_start, its first generation
// settles with the brief it echoed, a follow-up runs in the same resident
// process, delegate_stop cancels its running generation, and a worker restart
// leaves the child's report readable while the stop verbs still reach it.
func TestServeACPDelegationLoopbackHarnessLifecycle(t *testing.T) {
	for _, harnessID := range delegationQualificationHarnesses {
		t.Run(harnessID, func(t *testing.T) {
			recordDir := t.TempDir()
			f := newACPMCPFixture(t)
			f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") +
				f.delegationChildHarness(harnessID, recordDir, "settle-then-block") +
				fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))

			proc := startDelegationServe(t, f)
			client, entry := dialDelegationServe(f.ctx, t, proc)
			held := f.startHeldTurn(client, entry)

			stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
			session := launchMCPHelperAfterBinding(t, stdio)
			initializeMCPHelper(t, session)

			// Launch: the child is a real process, admitted and journaled
			// before it spoke ACP.
			child := startDelegation(t, session, 10, map[string]any{
				"harness": harnessID, "name": harnessID + "-child",
				"brief": "first-generation-brief", "request_id": "req-" + harnessID + "-1",
			})
			first := waitDelegationSettled(t, session, 20, child.Run)
			if first.Outcome != string(appwire.DelegateOutcomeCompleted) {
				t.Fatalf("%s child outcome = %q/%q, want %q", harnessID, first.Outcome, first.Reason, appwire.DelegateOutcomeCompleted)
			}
			if first.Text != "first-generation-brief" {
				t.Fatalf("%s child report = %q, want the brief it echoed", harnessID, first.Text)
			}
			if !first.Resumable || first.Phase == string(appwire.DelegatePhaseClosed) {
				t.Fatalf("%s settled child reports phase %q resumable %v, want a resident child",
					harnessID, first.Phase, first.Resumable)
			}
			firstPID := delegationPeerPID(t, recordDir)

			// Follow-up: the same resident process serves the second
			// generation, which stays inside its run.
			followBrief := "second-generation-brief"
			follow := sendDelegation(t, session, 30, map[string]any{
				"child_id": child.ChildID, "after_run": child.Run,
				"brief": followBrief, "request_id": "req-" + harnessID + "-2",
			})
			var followRecord struct {
				Seen  bool   `json:"seen"`
				Brief string `json:"brief"`
			}
			if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "followup-prompt-seen.json"), &followRecord); err != nil {
				t.Fatalf("%s decode the follow-up record: %v", harnessID, err)
			}
			if !followRecord.Seen || followRecord.Brief != followBrief {
				t.Fatalf("%s follow-up prompt record = %+v, want the brief %q", harnessID, followRecord, followBrief)
			}
			if got := delegationPeerPID(t, recordDir); got != firstPID {
				t.Fatalf("%s follow-up ran in child pid %d, want the resident pid %d", harnessID, got, firstPID)
			}

			// Stop: delegate_stop cancels the running generation. It is the
			// child's last, so the settlement closes its resumability and
			// retires the process in the same stop.
			delegationToolCall(t, session, 40, "delegate_stop", map[string]any{
				"child_id": follow.ChildID, "after_run": follow.Run,
				"request_id": "req-" + harnessID + "-3",
			})
			waitDelegationChildRecord(t, recordDir, "cancel-seen.json")
			stopped := waitDelegationSettled(t, session, 50, follow.Run)
			if stopped.Outcome != "cancelled" || stopped.Reason != "parent_interrupt" {
				t.Fatalf("%s stopped run = %q/%q, want cancelled/parent_interrupt", harnessID, stopped.Outcome, stopped.Reason)
			}
			if stopped.Resumable || stopped.Phase != string(appwire.DelegatePhaseClosed) {
				t.Fatalf("%s spent child reports phase %q resumable %v after its last run stopped, want a closed child",
					harnessID, stopped.Phase, stopped.Resumable)
			}

			// Restart: a bare SIGTERM retires the resident processes without
			// closing a child's resumability, so the stop's closure stays the
			// only one in the journal.
			if err := proc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatalf("%s signal the serve process: %v", harnessID, err)
			}
			if err := proc.wait(t, 15*time.Second); err != nil {
				t.Fatalf("%s serve exit after SIGTERM: %v\n%s", harnessID, err, proc.out.String())
			}
			session.close()
			client.Close()
			waitDelegationPeerExit(t, recordDir)

			events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
			closed := journalEventsOfKind(events, child.ChildID, "delegate_resumability_closed")
			if len(closed) != 1 {
				t.Fatalf("%s journal holds %d resumability closures, want the single stop closure", harnessID, len(closed))
			}
			if got := journalString(t, journalObject(t, closed[0], "resumability_closed"), "reason"); got != "followup_limit" {
				t.Fatalf("%s stop closure reason = %q, want %q", harnessID, got, "followup_limit")
			}

			client, entry, session, closeResumed := resumeDelegationServe(t, f, entry.SessionID, held.Turn, "mcp-hold-restart-"+harnessID)
			defer closeResumed()

			// Recovery: the resumed root projects the child again, so its
			// settled reports stay readable.
			manifest := readDelegationManifest(t, session, 60)
			if !slices.ContainsFunc(manifest.Children, func(row delegationManifestRow) bool {
				return row.ChildID == child.ChildID
			}) {
				t.Fatalf("%s manifest = %+v, want the child %q after the restart", harnessID, manifest.Children, child.ChildID)
			}
			replayed := readDelegationRun(t, session, 61, child.Run, "", 0)
			if replayed.Outcome != string(appwire.DelegateOutcomeCompleted) || replayed.Text != first.Text {
				t.Fatalf("%s generation-1 report after restart = %+v, want outcome %q text %q",
					harnessID, replayed, first.Outcome, first.Text)
			}

			// Both stop verbs still reach a recovered child: the single-run
			// verb sees its latest run settled, and the owned-delegate stop
			// reports the closed child a previous stop already retired.
			if status := delegationStopStatus(t, session, 62, map[string]any{
				"child_id": child.ChildID, "after_run": follow.Run,
				"request_id": "req-" + harnessID + "-4",
			}); status != "already_settled" {
				t.Fatalf("%s recovered delegate_stop status = %q, want %q", harnessID, status, "already_settled")
			}
			response, err := delegationJobsStop(t, f, client, entry.WorkspaceRef, child.ChildID, 5000)
			if err != nil {
				t.Fatalf("%s recovered owned-delegate stop: %v", harnessID, err)
			}
			if response.Job == nil || response.Job.Status != "closed" || response.Job.Outcome != "already_closed" {
				t.Fatalf("%s recovered stop receipt = %+v, want closed/already_closed", harnessID, response.Job)
			}
			requireDelegationChildClosed(t, f, child, recordDir)
		})
	}
}

// TestServeACPDelegationSupportsResumeBranches qualifies both halves of the
// per-child resume fact with the deterministic wire peer: a child that
// advertised session resume survives a bare SIGTERM restart and takes a
// follow-up through a re-established vendor session, while a child that ended
// without offering resume settles cleanly and refuses the follow-up typed.
func TestServeACPDelegationSupportsResumeBranches(t *testing.T) {
	t.Run("resumable child takes a follow-up after a restart", func(t *testing.T) {
		const harnessID = "child-branch-resumable"
		recordDir := t.TempDir()
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") +
			f.delegationChildHarness(harnessID, recordDir, "resume-retired") +
			fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))

		proc := startDelegationServe(t, f)
		client, entry := dialDelegationServe(f.ctx, t, proc)
		held := f.startHeldTurn(client, entry)
		stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
		session := launchMCPHelperAfterBinding(t, stdio)
		initializeMCPHelper(t, session)

		child := startDelegation(t, session, 10, map[string]any{
			"harness": harnessID, "name": "branch-resumable",
			"brief": "survive the signal", "request_id": "req-branch-resumable-1",
		})
		first := waitDelegationSettled(t, session, 20, child.Run)
		if first.Outcome != string(appwire.DelegateOutcomeCompleted) || !first.Resumable {
			t.Fatalf("generation-1 report = %+v, want a completed resumable child", first)
		}

		if err := proc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("signal the serve process: %v", err)
		}
		if err := proc.wait(t, 15*time.Second); err != nil {
			t.Fatalf("serve exit after SIGTERM: %v\n%s", err, proc.out.String())
		}
		session.close()
		client.Close()
		waitDelegationPeerExit(t, recordDir)

		client, entry, session, closeResumed := resumeDelegationServe(t, f, entry.SessionID, held.Turn, "mcp-hold-branch-resumable")
		defer closeResumed()

		follow := sendDelegation(t, session, 30, map[string]any{
			"child_id": child.ChildID, "after_run": child.Run,
			"brief": "after the signal", "request_id": "req-branch-resumable-2",
		})
		if follow.Run == child.Run {
			t.Fatalf("follow-up reused the settled run %q", follow.Run)
		}
		settled := waitDelegationSettled(t, session, 40, follow.Run)
		if settled.Outcome != string(appwire.DelegateOutcomeCompleted) || settled.Text != "after the signal" {
			t.Fatalf("post-restart generation = %+v, want a completed run carrying its brief", settled)
		}
		waitDelegationChildRecord(t, recordDir, "session-resume.json")
	})

	t.Run("non-resumable child refuses the follow-up and settles cleanly", func(t *testing.T) {
		const harnessID = "child-branch-non-resumable"
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-peer") +
			f.delegationChildHarness(harnessID, t.TempDir(), "abrupt-exit") +
			fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
		_, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
		defer closeDelegationRoot()

		child := startDelegation(t, session, 10, map[string]any{
			"harness": harnessID, "name": "branch-non-resumable",
			"brief": "end without a vendor session", "request_id": "req-branch-non-resumable-1",
		})
		settled := waitDelegationSettled(t, session, 20, child.Run)
		if settled.Outcome != string(appwire.DelegateOutcomeFailed) {
			t.Fatalf("abrupt-exit outcome = %q/%q, want %q", settled.Outcome, settled.Reason, appwire.DelegateOutcomeFailed)
		}
		assertNonResumableFollowupRefuses(t, f, entry.SessionID, session, child, "follow-up to a dead child", "req-branch-non-resumable-2")
	})
}

// TestDelegateAdmissionNamesTheMissingProgram pins that a harness refused
// because a program it needs is missing carries that program's install step,
// and that a harness refused only because it is disabled carries none.
func TestDelegateAdmissionNamesTheMissingProgram(t *testing.T) {
	driver := &acpDelegateDriver{workingDir: t.TempDir()}

	t.Run("missing program", func(t *testing.T) {
		f := newACPMCPFixture(t)
		f.installPiAdapter("acp-wire-peer")
		f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\nchildren = [\"pi\"]\n")
		if err := acpprofile.Enable(f.root, "pi"); err != nil {
			t.Fatalf("enable the installed pi adapter: %v", err)
		}
		t.Setenv("PATH", t.TempDir())
		row := inventoryRow(t, f.root, "pi")
		if !row.Registered || row.Installed || row.Missing == nil {
			t.Fatalf("fixture registry resolves pi as %+v, want a missing program", row)
		}
		check, err := driver.CheckAdmission(context.Background(), "pi")
		if err != nil {
			t.Fatalf("CheckAdmission: %v", err)
		}
		if check.State != acpdelegate.LaunchNotInstalled {
			t.Fatalf("state = %q, want %q", check.State, acpdelegate.LaunchNotInstalled)
		}
		if !strings.Contains(check.NextStep, row.Missing.Program) || !strings.Contains(check.NextStep, row.Missing.Install) {
			t.Fatalf("next step %q does not name program %q and install pointer %q", check.NextStep, row.Missing.Program, row.Missing.Install)
		}
	})

	t.Run("not enabled and missing a program", func(t *testing.T) {
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\nchildren = [\"opencode\"]\n")
		t.Setenv("PATH", t.TempDir())
		row := inventoryRow(t, f.root, "opencode")
		if row.Registered || row.Missing == nil {
			t.Fatalf("fixture registry resolves opencode as %+v, want an unregistered row with a missing program", row)
		}
		check, err := driver.CheckAdmission(context.Background(), "opencode")
		if err != nil {
			t.Fatalf("CheckAdmission: %v", err)
		}
		if check.State != acpdelegate.LaunchNotInstalled || check.NextStep != "" {
			t.Fatalf("check = %+v, want not_installed with no next step", check)
		}
	})

	t.Run("disabled harness", func(t *testing.T) {
		f := newACPMCPFixture(t)
		f.installPiAdapter("acp-wire-peer")
		if err := acpprofile.Enable(f.root, "pi"); err != nil {
			t.Fatalf("enable the installed pi adapter: %v", err)
		}
		if err := acpprofile.Disable(f.root, "pi"); err != nil {
			t.Fatalf("disable the installed pi adapter: %v", err)
		}
		f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\nchildren = [\"pi\"]\n")
		check, err := driver.CheckAdmission(context.Background(), "pi")
		if err != nil {
			t.Fatalf("CheckAdmission: %v", err)
		}
		if check.State != acpdelegate.LaunchNotInstalled || check.NextStep != "" {
			t.Fatalf("check = %+v, want not_installed with no next step", check)
		}
	})
}
