//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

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
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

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
	immutable := readDelegationRun(t, session, 50, first.Run, "")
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
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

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
