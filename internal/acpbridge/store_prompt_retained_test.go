package acpbridge

import (
	"bytes"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// retainedBarrierFs makes the next appended entry whose line contains marker
// a retained record: its own fsync fails and the rollback that would take it
// back out fails too, so the whole line stays in the file. Every
// EstablishDurability barrier call that follows -- the one recordSynced makes
// inline, and any later retry -- fails as long as remaining > 0, decrementing
// it each time; once remaining reaches 0 a barrier call succeeds. armSyncBlip
// arms an unrelated shape: the next pass syncs succeed, then blips sync calls
// fail outright, a transient blip on a writer with no unsynced debt. The same
// injection lives in agent/session_fail_closed_test.go; test helpers do not
// cross package boundaries.
type retainedBarrierFs struct {
	afero.Fs
	mu         sync.Mutex
	marker     []byte
	pending    bool // the marked line's own sync (and then rollback) still owed
	rollback   bool // the marked line's rollback still owed, after its sync failed
	armed      bool // the marked line is now retained; barrier calls start counting
	remaining  int
	blipPass   int // let this many sync calls succeed before the blips start
	blips      int // fail this many sync calls outright, marker or not
	barrierErr error
}

func (fs *retainedBarrierFs) OpenFile(name string, flag int, mode os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, mode)
	if err != nil {
		return nil, err
	}
	return &retainedBarrierFile{File: f, fs: fs}, nil
}

type retainedBarrierFile struct {
	afero.File
	fs *retainedBarrierFs
}

func (file *retainedBarrierFile) Write(p []byte) (int, error) {
	file.fs.mu.Lock()
	if bytes.Contains(p, file.fs.marker) {
		file.fs.pending = true
	}
	file.fs.mu.Unlock()
	return file.File.Write(p)
}

func (file *retainedBarrierFile) Sync() error {
	file.fs.mu.Lock()
	if file.fs.blipPass > 0 {
		file.fs.blipPass--
		file.fs.mu.Unlock()
		return file.File.Sync()
	}
	if file.fs.blips > 0 {
		file.fs.blips--
		err := errors.New("injected sync blip")
		file.fs.mu.Unlock()
		return err
	}
	if file.fs.pending {
		file.fs.pending = false
		file.fs.rollback = true
		file.fs.mu.Unlock()
		return errors.New("injected marked-entry sync failure")
	}
	if file.fs.armed && file.fs.remaining > 0 {
		file.fs.remaining--
		err := file.fs.barrierErr
		file.fs.mu.Unlock()
		return err
	}
	file.fs.mu.Unlock()
	return file.File.Sync()
}

func (file *retainedBarrierFile) Truncate(size int64) error {
	file.fs.mu.Lock()
	if file.fs.rollback {
		file.fs.rollback = false
		file.fs.armed = true
		file.fs.mu.Unlock()
		return errors.New("injected marked-entry rollback failure")
	}
	file.fs.mu.Unlock()
	return file.File.Truncate(size)
}

// armSyncBlip lets the next pass sync calls succeed, then fails the next
// blips sync calls outright: a transient blip on a writer with no unsynced
// debt, the shape a re-verify barrier adds over already-durable rows.
func (fs *retainedBarrierFs) armSyncBlip(pass, blips int) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.blipPass, fs.blips = pass, blips
}

// attachStoreRetainedBarrierWrite swaps s's transcript writer for one whose
// next write of an entry of kind is retained (its own sync and rollback
// fail), then fails the durability barrier barrierFailures times before a
// barrier call succeeds.
func attachStoreRetainedBarrierWrite(t *testing.T, s *Store, kind schema.TurnKind, barrierFailures int) *retainedBarrierFs {
	t.Helper()
	fs := &retainedBarrierFs{Fs: afero.NewOsFs(), marker: []byte(`"kind":"` + string(kind) + `"`), remaining: barrierFailures, barrierErr: errors.New("injected barrier failure")}
	w, _, err := transcript.OpenWriterForSessionWithFS(fs, s.path, "thread")
	if err != nil {
		t.Fatal(err)
	}
	w.SyncInterval = time.Hour
	s.mu.Lock()
	previous := s.writer
	s.writer = w
	s.mu.Unlock()
	t.Cleanup(func() { _ = previous.Close() })
	return fs
}

// A user row whose fsync and rollback both fail is retained: the whole line
// reached the file, so it is a record every returning reader finds, and the
// writer's synced door requires its caller to adopt it rather than re-append.
// The prompt store adopts it like a synced row: the prompt turn it opened
// still runs to its completion row, the store does not latch a fault, and the
// reopen index still names the mutation as recorded.
func TestRecordPromptTurnAdoptsRetainedUnsyncedRow(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	attachStoreRetainedBarrierWrite(t, s, schema.TurnUserInput, 1)

	if err := s.BeginPromptTurn("turn_retained"); err != nil {
		t.Fatalf("BeginPromptTurn: %v", err)
	}
	user := schema.NewTurn(schema.TurnUserInput, llm.User("hello"))
	user.ClientMutationID = "start-retained"
	user.StableTurnID = "turn_retained"
	if err := s.RecordPromptTurn(user); err != nil {
		t.Fatalf("RecordPromptTurn adopts the retained row: %v", err)
	}
	// The retained row must not latch the store's fault: the turn completes,
	// and the completion write's own fsync settles the retained debt.
	if err := s.FinishPromptTurn("turn_retained", StatusCompleted, "end_turn"); err != nil {
		t.Fatalf("FinishPromptTurn after a retained user row: %v", err)
	}
	mark, ok := s.TranscriptMutationIndex().Turns["start-retained"]
	if !ok || !mark.User {
		t.Fatalf("retained user row index mark = %+v ok=%t", mark, ok)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openStore(t, dir)
	index := reopened.TranscriptMutationIndex()
	if mark, ok := index.Turns["start-retained"]; !ok || !mark.User || mark.StableTurnID != "turn_retained" {
		t.Fatalf("reopened retained user row mark = %+v ok=%t", mark, ok)
	}
	if _, ok := index.Completions["turn_retained"]; !ok {
		t.Fatal("reopened transcript is missing the completion row")
	}
}

// A completion row licenses retiring the input execution, and a recovered
// completion row licenses acknowledging the recovery outcome: the caller
// drops the journal's recovery copy only once the row is durable. A retained
// completion row is recorded but not durable, so finishing must report the
// unsettled durability rather than success, latch nothing, and leave the
// recorded row in place for reopen reconciliation.
func TestFinishPromptTurnReportsUndurableCompletion(t *testing.T) {
	for name, finish := range map[string]struct {
		begin  bool
		finish func(s *Store) error
	}{
		"active turn": {begin: true, finish: func(s *Store) error {
			return s.FinishPromptTurn("turn_undurable", StatusCompleted, "end_turn")
		}},
		"recovered turn": {finish: func(s *Store) error {
			return s.FinishRecoveredPromptTurn("turn_undurable", StatusCompleted, "end_turn")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := openStore(t, dir)
			attachStoreRetainedBarrierWrite(t, s, schema.TurnCompletion, 2)
			if finish.begin {
				if err := s.BeginPromptTurn("turn_undurable"); err != nil {
					t.Fatalf("BeginPromptTurn: %v", err)
				}
			}
			if err := finish.finish(s); err == nil {
				t.Fatal("finishing reported a retained completion row as durable")
			}
			// The undurable completion latches nothing: the store still records
			// outside the fault path.
			if err := s.RecordSystemObservation("still recording"); err != nil {
				t.Fatalf("store latched the undurable completion: %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened := openStore(t, dir)
			if _, ok := reopened.TranscriptMutationIndex().Completions["turn_undurable"]; !ok {
				t.Fatal("reopen is missing the recorded-but-undurable completion row")
			}
		})
	}
}

// A steering row licenses dropping the steer's pending journal copy when the
// claim incorporates it. A retained steering row is recorded but not durable,
// so recording it must report the unsettled durability rather than success,
// latch nothing, and leave the row in place for reopen reconciliation.
func TestRecordPromptTurnReportsUndurableSteeringRow(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	attachStoreRetainedBarrierWrite(t, s, schema.TurnSteering, 2)
	if err := s.BeginPromptTurn("turn_steer"); err != nil {
		t.Fatalf("BeginPromptTurn: %v", err)
	}
	steer := schema.NewTurn(schema.TurnSteering, llm.User("redirect"))
	steer.ClientMutationID = "steer-undurable"
	steer.StableTurnID = "turn_steer"
	if err := s.RecordPromptTurn(steer); err == nil {
		t.Fatal("RecordPromptTurn reported a retained steering row as ready to finalize")
	}
	// The undurable steering row latches nothing: the open turn still records.
	if err := s.Append("turn_steer", schema.NewTurn(schema.TurnAssistant, llm.Assistant("ok"))); err != nil {
		t.Fatalf("store latched the undurable steering row: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openStore(t, dir)
	if mark, ok := reopened.TranscriptMutationIndex().Turns["steer-undurable"]; !ok || !mark.Steering {
		t.Fatalf("reopened steering row mark = %+v ok=%t", mark, ok)
	}
}

// Begin drops the admission's PendingText repair copy once the user row is
// recorded, and reopen's recover() refuses a dispatched receipt whose user
// row is missing. A retained user row is recorded but not durable, so Begin
// must report the unsettled durability instead of dispatching, keep the
// repair copy in the journal, and latch nothing; reopen then repairs or
// settles the admission from what survived.
func TestBeginReportsUndurableUserRowKeepingItsRepairCopy(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	attachStoreRetainedBarrierWrite(t, s, schema.TurnUserInput, 2)
	if _, send, err := s.Begin("m-undurable", "repair me", nil); err == nil || send {
		t.Fatalf("Begin dispatched on a user row the barrier could not make durable: send=%t err=%v", send, err)
	}
	if s.disk.PendingText != "repair me" {
		t.Fatalf("admission repair copy = %q, want it kept", s.disk.PendingText)
	}
	// The undurable user row latches nothing: the store still records.
	if err := s.RecordSystemObservation("still recording"); err != nil {
		t.Fatalf("store latched the undurable admission: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openStore(t, dir)
	index := reopened.TranscriptMutationIndex()
	if mark, ok := index.Turns["m-undurable"]; !ok || !mark.User {
		t.Fatalf("reopened admission user row mark = %+v ok=%t", mark, ok)
	}
	// A successful reopen whose receipt settled interrupted proves recover
	// re-wrote and completed the admission; a failed completion row would
	// have failed the open itself.
	if a := reopened.disk.Receipts["m-undurable"]; a == nil || a.Status != StatusInterrupted {
		t.Fatalf("reopened admission = %+v, want it settled interrupted", a)
	}
}

// settle clears the admission's repair pointers (PendingText, the active
// receipt) only once the recorded rows are durable: a crash that loses an
// unsynced completion row must find the admission still active so reopen's
// recover settles or rewrites it, where a cleared pointer would strand the
// turn with nothing to repair from.
func TestSettleKeepsTheActiveAdmissionWhileDurabilitySettles(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	attachStoreRetainedBarrierWrite(t, s, schema.TurnCompletion, 2)
	receipt, send, err := s.Begin("m-settle", "run me", nil)
	if err != nil || !send {
		t.Fatalf("Begin: send=%t err=%v", send, err)
	}
	if err := s.Finish(receipt.TurnID, StatusCompleted, "end_turn"); err == nil {
		t.Fatal("Finish reported a retained completion row as settled")
	}
	if s.disk.Active == "" {
		t.Fatal("Finish cleared the active admission while its completion row was unsettled")
	}
	// The report latches nothing: the store still records.
	if err := s.RecordSystemObservation("still recording"); err != nil {
		t.Fatalf("store latched the unsettled completion: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openStore(t, dir)
	if a := reopened.disk.Receipts["m-settle"]; a == nil || reopened.disk.Active != "" {
		t.Fatalf("reopen did not settle the admission from the recorded rows: active=%q receipt=%+v", reopened.disk.Active, a)
	}
	if _, ok := reopened.TranscriptMutationIndex().Completions[receipt.TurnID]; !ok {
		t.Fatal("reopen is missing the recorded completion row")
	}
}

// A recorded completion frees the prompt slot even while its durability is
// still settling: the input journal retains the turn's outcome until the
// barrier succeeds, and a slot left set by an unsettled barrier would refuse
// every later prompt as already active.
func TestFinishPromptTurnFreesTheSlotWhileDurabilitySettles(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	attachStoreRetainedBarrierWrite(t, s, schema.TurnCompletion, 2)
	if err := s.BeginPromptTurn("turn_slot"); err != nil {
		t.Fatalf("BeginPromptTurn: %v", err)
	}
	if err := s.FinishPromptTurn("turn_slot", StatusCompleted, "end_turn"); err == nil {
		t.Fatal("FinishPromptTurn reported a retained completion row as durable")
	}
	if err := s.BeginPromptTurn("turn_next"); err != nil {
		t.Fatalf("the unsettled completion left the prompt slot wedged: %v", err)
	}
	next := schema.NewTurn(schema.TurnUserInput, llm.User("after the wedge"))
	next.ClientMutationID = "after-slot"
	next.StableTurnID = "turn_next"
	if err := s.RecordPromptTurn(next); err != nil {
		t.Fatalf("RecordPromptTurn after the freed slot: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openStore(t, dir)
	index := reopened.TranscriptMutationIndex()
	if _, ok := index.Completions["turn_slot"]; !ok {
		t.Fatal("reopen is missing the unsettled turn's completion row")
	}
	if mark, ok := index.Turns["after-slot"]; !ok || !mark.User {
		t.Fatalf("reopened post-wedge user row mark = %+v ok=%t", mark, ok)
	}
}

// SettleDurability is the recovery pass's durability probe: it reports an
// unsettled barrier without latching, and the next call settles once the
// sync succeeds, so an outcome is acknowledged only from durable rows.
func TestSettleDurabilityReportsAndRecovers(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	attachStoreRetainedBarrierWrite(t, s, schema.TurnUserInput, 2)
	if err := s.BeginPromptTurn("turn_probe"); err != nil {
		t.Fatalf("BeginPromptTurn: %v", err)
	}
	user := schema.NewTurn(schema.TurnUserInput, llm.User("probe"))
	user.ClientMutationID = "probe"
	user.StableTurnID = "turn_probe"
	if err := s.RecordPromptTurn(user); err != nil {
		t.Fatalf("RecordPromptTurn: %v", err)
	}
	if err := s.SettleDurability(); err == nil {
		t.Fatal("SettleDurability reported a retained row as durable")
	}
	// The report latches nothing, and the next barrier settles the debt.
	if err := s.SettleDurability(); err != nil {
		t.Fatalf("SettleDurability did not settle the retained debt: %v", err)
	}
	if err := s.RecordSystemObservation("still recording"); err != nil {
		t.Fatalf("store latched the unsettled durability: %v", err)
	}
}

// A sync blip on the barrier's re-verify must not fail a turn whose rows are
// already durable: the barrier exists to settle unsynced debt, and a writer
// whose rows synced has none. Failing the re-verify would report the
// completed turn as uncertain, leave its input execution pending, and close
// the harness over a durable outcome.
func TestFinishPromptTurnSurvivesABlipAfterDurableRows(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	// The steering marker matches no row this test writes, so the twin only
	// supplies the blip: one sync passes (the completion row's own), the next
	// fails (the barrier's re-verify over the durable prefix).
	fs := attachStoreRetainedBarrierWrite(t, s, schema.TurnSteering, 0)
	if err := s.BeginPromptTurn("turn_blip"); err != nil {
		t.Fatalf("BeginPromptTurn: %v", err)
	}
	user := schema.NewTurn(schema.TurnUserInput, llm.User("settled text"))
	user.ClientMutationID = "blip"
	user.StableTurnID = "turn_blip"
	if err := s.RecordPromptTurn(user); err != nil {
		t.Fatalf("RecordPromptTurn: %v", err)
	}
	fs.armSyncBlip(1, 1)
	if err := s.FinishPromptTurn("turn_blip", StatusCompleted, "end_turn"); err != nil {
		t.Fatalf("Finish failed an already-durable turn on the barrier's re-verify blip: %v", err)
	}
	// The turn settled normally: the slot freed and the next prompt begins.
	if err := s.BeginPromptTurn("turn_after"); err != nil {
		t.Fatalf("the settled turn left the prompt slot wedged: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reopened := openStore(t, dir)
	index := reopened.TranscriptMutationIndex()
	if _, ok := index.Completions["turn_blip"]; !ok {
		t.Fatal("reopen is missing the settled turn's completion row")
	}
	if mark, ok := index.Turns["blip"]; !ok || !mark.User {
		t.Fatalf("reopened settled user row mark = %+v ok=%t", mark, ok)
	}
}

// A retained assistant row must not fail the turn that produced it: the
// completion write's own sync settles the output debt, where a barrier run
// ahead of it would report a delegate that finished normally as unsettled
// and close its harness.
func TestFinishSettlesRetainedAssistantOutputThroughTheCompletionWrite(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	fs := attachStoreRetainedBarrierWrite(t, s, schema.TurnAssistant, 1)
	receipt, send, err := s.Begin("m-assistant", "run me", nil)
	if err != nil || !send {
		t.Fatalf("Begin: send=%t err=%v", send, err)
	}
	if err := s.Append(receipt.TurnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant("partial output"))); err != nil {
		t.Fatalf("Append: %v", err)
	}
	// Storage recovers for exactly one sync: the turn's output debt gets one
	// good fsync, then storage fails again. The completion write is the
	// operation that should spend it -- a barrier run ahead of it steals the
	// turn's only chance to settle its own output.
	fs.armSyncBlip(1, 1)
	if err := s.Finish(receipt.TurnID, StatusCompleted, "end_turn"); err != nil {
		t.Fatalf("Finish failed a normally-completed turn over its retained output: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reopened := openStore(t, dir)
	defer func() { _ = reopened.Close() }()
	if a := reopened.disk.Receipts["m-assistant"]; a == nil || reopened.disk.Active != "" {
		t.Fatalf("reopen did not settle the completed admission: active=%q receipt=%+v", reopened.disk.Active, a)
	}
	if _, ok := reopened.TranscriptMutationIndex().Completions[receipt.TurnID]; !ok {
		t.Fatal("reopen is missing the completed turn's row")
	}
}
