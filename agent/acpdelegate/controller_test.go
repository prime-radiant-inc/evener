package acpdelegate

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// settledDriver reports one completed run with fixed trailing text. It never
// opens a vendor session: the controller's journal and index are what these
// tests read.
type settledDriver struct {
	text string
}

func (d settledDriver) Spawn(context.Context, Child) (Ending, error) {
	return Ending{Status: OutcomeCompleted, Text: d.text}, nil
}

func (d settledDriver) Send(context.Context, Child) (Ending, error) {
	return Ending{Status: OutcomeCompleted, Text: d.text}, nil
}

func (d settledDriver) Cancel(context.Context, string) error { return nil }

func (d settledDriver) Close(context.Context, string) error { return nil }

func (d settledDriver) ReconcileChild(context.Context, Child, bool) (bool, error) {
	return false, nil
}

func (d settledDriver) CheckAdmission(context.Context, string) (LaunchState, error) {
	return LaunchReady, nil
}

func controllerOptions(t *testing.T, driver ChildDriver) Options {
	t.Helper()
	return Options{
		StateDir:       t.TempDir(),
		OwnerSessionID: identifier.MustNewSessionID(),
		WorkingDir:     t.TempDir(),
		Allowlist:      []string{"probe-harness"},
		Driver:         driver,
	}
}

// startProbe admits one child and waits for its settlement.
func startProbe(t *testing.T, c *Controller) Receipt {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	receipt, err := c.Start(ctx, StartRequest{
		Harness:      "probe-harness",
		Name:         "probe",
		Brief:        "report something",
		RequestID:    "req-probe-1",
		ParentTurnID: "t_probe",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	report, ok := c.Read(ctx, receipt.Run)
	if !ok {
		t.Fatalf("Read(%q) found no run", receipt.Run)
	}
	if report.Outcome != string(OutcomeCompleted) {
		t.Fatalf("settled outcome = %q, want %q", report.Outcome, OutcomeCompleted)
	}
	return receipt
}

// TestStartNamesHostedSessionSeparatelyFromDelegate pins the two identities: the
// delegate id names the journal entry and the receipt, while the child's hosted
// session is a bare minted session id.
func TestStartNamesHostedSessionSeparatelyFromDelegate(t *testing.T) {
	c, err := New(controllerOptions(t, settledDriver{text: "hello"}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = c.Close() }()

	receipt := startProbe(t, c)
	if err := identifier.ValidateDelegateID(receipt.ChildID); err != nil {
		t.Fatalf("receipt child id %q is not a delegate id: %v", receipt.ChildID, err)
	}
	childSessionID, ok := strings.CutPrefix(receipt.ThreadRef, "local:")
	if !ok || childSessionID == "" {
		t.Fatalf("receipt thread ref = %q, want the local: prefix a hosted session carries", receipt.ThreadRef)
	}
	if err := identifier.ValidateSessionID(childSessionID); err != nil {
		t.Fatalf("thread ref session %q is not a minted session id: %v", childSessionID, err)
	}
	if childSessionID == receipt.ChildID {
		t.Fatalf("child session id and delegate id are both %q, want separate identities", childSessionID)
	}
	descriptor := c.children[receipt.ChildID]
	if descriptor == nil {
		t.Fatalf("controller holds no child record for %q", receipt.ChildID)
	}
	if got := descriptor.descriptor.ChildSessionID; got != childSessionID {
		t.Fatalf("descriptor child session id = %q, want the thread ref session %q", got, childSessionID)
	}
	if got := descriptor.descriptor.TranscriptRef; got != receipt.ThreadRef {
		t.Fatalf("descriptor transcript ref = %q, want the receipt's %q", got, receipt.ThreadRef)
	}
}

// TestReadAfterReloadKeepsSettledReport pins the reload path: a fresh controller
// over the same journal resolves the run's outcome and text from the journaled
// terminal packet, never from the settlement that appended it.
func TestReadAfterReloadKeepsSettledReport(t *testing.T) {
	const text = "the reloaded report"
	opts := controllerOptions(t, settledDriver{text: text})

	first, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	receipt := startProbe(t, first)
	if err := first.Close(); err != nil {
		t.Fatalf("close the first controller: %v", err)
	}

	reloaded, err := New(opts)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reloaded.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	report, ok := reloaded.Read(ctx, receipt.Run)
	if !ok {
		t.Fatalf("reloaded controller found no run %q", receipt.Run)
	}
	if report.Outcome != string(OutcomeCompleted) {
		t.Fatalf("reloaded outcome = %q, want %q", report.Outcome, OutcomeCompleted)
	}
	if report.Text != text {
		t.Fatalf("reloaded report text = %q, want %q", report.Text, text)
	}
	if want := string(delegatestore.PhaseIdle); report.Phase != want {
		t.Fatalf("reloaded phase = %q, want the settled idle phase %q", report.Phase, want)
	}
	if !report.Resumable {
		t.Fatalf("reloaded run reports resumable = false, want the resident child's resumability")
	}
}

// TestReadUsesThePreparedPacketWhenTheFinishOmitsIt pins the settlement shape
// other writers use: the packet rides the prepared event, so a finish without
// one must not erase the text a reload reads.
func TestReadUsesThePreparedPacketWhenTheFinishOmitsIt(t *testing.T) {
	const text = "prepared before the finish"
	opts := controllerOptions(t, settledDriver{text: ""})
	childID := identifier.MustNewDelegateID()
	childSessionID := identifier.MustNewSessionID()

	store, err := delegatestore.Open(schema.SessionDelegateJournalPath(opts.StateDir, opts.OwnerSessionID))
	if err != nil {
		t.Fatalf("open the journal: %v", err)
	}
	message, err := json.Marshal(text)
	if err != nil {
		t.Fatalf("encode the packet text: %v", err)
	}
	events := []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: childID,
			Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
				ChildSessionID: childSessionID,
				TranscriptRef:  "local:" + childSessionID,
				OwnerSessionID: opts.OwnerSessionID,
				Task:           "report something",
				AgentType:      "acp",
				ACPHarness:     "probe-harness",
				Name:           "probe",
				Resumable:      true,
			}},
		},
		{
			Kind:       delegatestore.EventDelegateRunStarted,
			DelegateID: childID,
			RunStarted: &delegatestore.RunStarted{Generation: 1, Trigger: delegatestore.TriggerInitial, StartedAt: time.Now()},
		},
		{
			Kind:       delegatestore.EventDelegateTerminalPrepared,
			DelegateID: childID,
			TerminalPrepared: &delegatestore.TerminalPrepared{
				Generation: 1,
				Packet:     delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message},
			},
		},
		{
			Kind:       delegatestore.EventDelegateRunFinished,
			DelegateID: childID,
			RunFinished: &delegatestore.RunFinished{
				Generation:  1,
				Outcome:     delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, EndedAt: time.Now()},
				Disposition: delegatestore.DispositionReported,
				DeliveryID:  runDeliveryID(childID, 1),
			},
		},
	}
	if _, _, err := store.AppendBatch(delegatestore.State{}, events); err != nil {
		t.Fatalf("append the settlement: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the journal: %v", err)
	}

	reloaded, err := New(opts)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reloaded.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	report, ok := reloaded.Read(ctx, runReceipt(childID, 1))
	if !ok {
		t.Fatalf("reloaded controller found no run for %q", childID)
	}
	if report.Text != text {
		t.Fatalf("reloaded report text = %q, want the prepared packet's %q", report.Text, text)
	}
	if report.Outcome != string(OutcomeCompleted) {
		t.Fatalf("reloaded outcome = %q, want %q", report.Outcome, OutcomeCompleted)
	}
}
