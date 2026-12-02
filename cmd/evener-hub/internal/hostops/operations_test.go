package hostops

// Operations read tests (deploy pipeline 08b §4, §8, §10; §12's "Operations
// incarnation scope" and "Protocol shapes" rows). The store-level half: the
// bounded listing in id-ascending order, the limit's default and cap, the
// host-pinned effective pair, the unfiltered current window, the query filters,
// the compacted-record detail replay, and the read's one-mutex, no-write
// posture.

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
)

// readTestRecord persists one pending deploy record pinned to the pair.
func readTestRecord(t *testing.T, store *Store, host, clientOperationID string, generation uint64, incarnationID string) Record {
	t.Helper()
	outcome, err := store.Create(OperationCreateRequest{
		ClientOperationID: clientOperationID,
		Host:              host,
		Kind:              KindDeploy,
		Pair:              OperationPair{Generation: generation, IncarnationID: incarnationID},
		BootID:            "test-boot",
		SequenceBefore:    store.Sequence(),
	})
	if err != nil {
		t.Fatalf("Create(%s/%s): %v", host, clientOperationID, err)
	}
	return outcome.Record
}

// mirrorTestBoundary writes one host's boundary triple via the production
// HostRecords mirror path.
func mirrorTestBoundary(t *testing.T, store *Store, host string, generation uint64, incarnationID string, presenceEpoch uint64) {
	t.Helper()
	mirror := HostMirror{
		Boundaries: map[string]Boundary{
			host: {Generation: generation, IncarnationID: incarnationID, PresenceEpoch: presenceEpoch},
		},
	}
	family, _, imported := store.HostRecords()
	if !imported {
		if err := store.ImportHostRecords(HostRecords{}, mirror); err != nil {
			t.Fatalf("ImportHostRecords(%s): %v", host, err)
		}
		return
	}
	if err := store.CommitHostRecords(family, mirror); err != nil {
		t.Fatalf("CommitHostRecords(%s): %v", host, err)
	}
}

// setRecordCreatedAt stamps one stored record's display-only createdAt, so a
// test can model a wall-clock rollback that stamps a later record earlier.
func setRecordCreatedAt(t *testing.T, store *Store, id string, at time.Time) {
	t.Helper()
	store.cell.mu.Lock()
	defer store.cell.mu.Unlock()
	for i := range store.cell.state.Records {
		if store.cell.state.Records[i].ID == id {
			store.cell.state.Records[i].CreatedAt = at
			return
		}
	}
	t.Fatalf("no stored record %q", id)
}

// quarantineEpoch is the test-only probe for the durable quarantine counter
// the store was opened at.
func (s *Store) quarantineEpoch() uint64 {
	s.cell.mu.Lock()
	defer s.cell.mu.Unlock()
	return s.cell.quarantineEpoch
}

// recordIDs is the ids of a page's records, for failure messages.
func recordIDs(records []Record) []string {
	ids := make([]string, len(records))
	for i, record := range records {
		ids[i] = record.ID
	}
	return ids
}

// TestOperationsReadListsByIDAscending pins §8's ordering: records sort by the
// controller-assigned id ascending, and createdAt is display-only, so a
// wall-clock rollback that stamps a later record earlier never moves it.
func TestOperationsReadListsByIDAscending(t *testing.T) {
	store, _ := openTestStore(t)
	mirrorTestBoundary(t, store, "m4", 2, "inc-m4", 3)
	first := readTestRecord(t, store, "m4", "op-1", 2, "inc-m4")
	second := readTestRecord(t, store, "m4", "op-2", 2, "inc-m4")
	third := readTestRecord(t, store, "m4", "op-3", 2, "inc-m4")
	// The rollback: the newest record's display-only stamp lands before the
	// oldest's. The listing must still follow the ids.
	setRecordCreatedAt(t, store, third.ID, first.CreatedAt.Add(-time.Hour))
	if first.ID >= second.ID || second.ID >= third.ID {
		t.Fatalf("ids are not ascending: %q %q %q", first.ID, second.ID, third.ID)
	}

	page, err := store.ReadOperations(OperationsQuery{Limit: 2})
	if err != nil {
		t.Fatalf("ReadOperations(limit 2): %v", err)
	}
	if len(page.Records) != 2 || page.Records[0].ID != first.ID || page.Records[1].ID != second.ID {
		t.Fatalf("limited listing ids = %v, want %q, %q", recordIDs(page.Records), first.ID, second.ID)
	}

	page, err = store.ReadOperations(OperationsQuery{})
	if err != nil {
		t.Fatalf("ReadOperations: %v", err)
	}
	if len(page.Records) != 3 ||
		page.Records[0].ID != first.ID || page.Records[1].ID != second.ID || page.Records[2].ID != third.ID {
		t.Fatalf("listing ids = %v, want %q, %q, %q", recordIDs(page.Records), first.ID, second.ID, third.ID)
	}
}

// TestOperationsReadLimitDefaultsAndCaps pins §8's "limit defaults to 50 and
// caps at 200. Responses never exceed the cap."
func TestOperationsReadLimitDefaultsAndCaps(t *testing.T) {
	store, _ := openTestStore(t)
	mirrorTestBoundary(t, store, "m4", 2, "inc-m4", 3)
	for i := range 205 {
		readTestRecord(t, store, "m4", fmt.Sprintf("op-%03d", i), 2, "inc-m4")
	}
	page, err := store.ReadOperations(OperationsQuery{})
	if err != nil {
		t.Fatalf("ReadOperations(default limit): %v", err)
	}
	if len(page.Records) != DefaultOperationsLimit {
		t.Fatalf("default limit returned %d records, want %d", len(page.Records), DefaultOperationsLimit)
	}
	page, err = store.ReadOperations(OperationsQuery{Limit: 300})
	if err != nil {
		t.Fatalf("ReadOperations(limit 300): %v", err)
	}
	if len(page.Records) != MaxOperationsLimit {
		t.Fatalf("over-cap limit returned %d records, want the %d cap", len(page.Records), MaxOperationsLimit)
	}
	page, err = store.ReadOperations(OperationsQuery{Limit: 7})
	if err != nil {
		t.Fatalf("ReadOperations(limit 7): %v", err)
	}
	if len(page.Records) != 7 {
		t.Fatalf("limit 7 returned %d records", len(page.Records))
	}
	if _, err := store.ReadOperations(OperationsQuery{Limit: -1}); !errors.Is(err, ErrInvalidOperationsQuery) {
		t.Fatalf("negative limit error = %v, want ErrInvalidOperationsQuery", err)
	}
}

// TestOperationsReadRefusesInvalidParams pins the read's caller-side refusals:
// a state outside the closed set, an incarnationId without its generation, and
// a pair filter without the host name it pins.
func TestOperationsReadRefusesInvalidParams(t *testing.T) {
	store, _ := openTestStore(t)
	if _, err := store.ReadOperations(OperationsQuery{State: State("bogus")}); !errors.Is(err, ErrInvalidOperationsQuery) {
		t.Fatalf("unknown state = %v, want ErrInvalidOperationsQuery", err)
	}
	if _, err := store.ReadOperations(OperationsQuery{IncarnationID: "inc-m4"}); !errors.Is(err, ErrInvalidOperationsQuery) {
		t.Fatalf("incarnationId without generation = %v, want ErrInvalidOperationsQuery", err)
	}
	generation := uint64(2)
	if _, err := store.ReadOperations(OperationsQuery{Generation: &generation}); !errors.Is(err, ErrInvalidOperationsQuery) {
		t.Fatalf("generation without host = %v, want ErrInvalidOperationsQuery", err)
	}
}

// TestOperationsReadHostPinnedPageEchoesThePair pins §8/§10's host-pinned
// shape: generation/incarnationId present exactly on host-pinned reads, and the
// effective pair is the one actually listed — the request's pair when it names
// one (superseded pairs included), the current pair otherwise.
func TestOperationsReadHostPinnedPageEchoesThePair(t *testing.T) {
	store, _ := openTestStore(t)
	mirrorTestBoundary(t, store, "m4", 2, "inc-m4", 3)
	readTestRecord(t, store, "m4", "op-current", 2, "inc-m4")
	old := readTestRecord(t, store, "m4", "op-old", 1, "inc-old")
	// A second host's record must never leak into a host-pinned read.
	mirrorTestBoundary(t, store, "m9", 5, "inc-m9", 1)
	readTestRecord(t, store, "m9", "op-m9", 5, "inc-m9")

	page, err := store.ReadOperations(OperationsQuery{Host: "m4"})
	if err != nil {
		t.Fatalf("ReadOperations(m4): %v", err)
	}
	if page.Generation == nil || *page.Generation != 2 || page.IncarnationID != "inc-m4" {
		t.Fatalf("page pair = %v/%q, want the current 2/inc-m4", page.Generation, page.IncarnationID)
	}
	for _, record := range page.Records {
		if record.Host != "m4" {
			t.Fatalf("host-pinned read leaked host %q", record.Host)
		}
	}

	generation := uint64(1)
	page, err = store.ReadOperations(OperationsQuery{Host: "m4", Generation: &generation, IncarnationID: "inc-old"})
	if err != nil {
		t.Fatalf("ReadOperations(m4, 1/inc-old): %v", err)
	}
	if page.Generation == nil || *page.Generation != 1 || page.IncarnationID != "inc-old" {
		t.Fatalf("page pair = %v/%q, want the listed 1/inc-old", page.Generation, page.IncarnationID)
	}
	if len(page.Records) != 1 || page.Records[0].ID != old.ID {
		t.Fatalf("superseded pair listed %v, want only %q", recordIDs(page.Records), old.ID)
	}

	// §12 Operations incarnation scope: a generation plus incarnationId pair
	// addresses the colliding same-generation incarnation, and the response
	// echoes the listed pair.
	colliding := readTestRecord(t, store, "m4", "op-colliding", 1, "inc-other")
	page, err = store.ReadOperations(OperationsQuery{Host: "m4", Generation: &generation, IncarnationID: "inc-other"})
	if err != nil {
		t.Fatalf("ReadOperations(m4, 1/inc-other): %v", err)
	}
	if len(page.Records) != 1 || page.Records[0].ID != colliding.ID {
		t.Fatalf("colliding incarnation listed %v, want only %q", recordIDs(page.Records), colliding.ID)
	}
	if page.IncarnationID != "inc-other" {
		t.Fatalf("page incarnation = %q, want the listed inc-other", page.IncarnationID)
	}
}

// TestOperationsReadFiltersByOperationIDStateAndDetailID pins §10's filters:
// operationId matches the client-supplied clientOperationId (never the
// controller-assigned id), state selects the exact durable state, and id is the
// detail filter for the controller-assigned record id.
func TestOperationsReadFiltersByOperationIDStateAndDetailID(t *testing.T) {
	store, _ := openTestStore(t)
	mirrorTestBoundary(t, store, "m4", 2, "inc-m4", 3)
	first := readTestRecord(t, store, "m4", "op-alpha", 2, "inc-m4")
	second := readTestRecord(t, store, "m4", "op-beta", 2, "inc-m4")
	if _, err := store.TransitionToState(second.ID, StateFailed, &Result{OK: false, Message: "boom"}, ""); err != nil {
		t.Fatalf("TransitionToState: %v", err)
	}

	page, err := store.ReadOperations(OperationsQuery{ClientOperationID: "op-alpha"})
	if err != nil || len(page.Records) != 1 || page.Records[0].ID != first.ID {
		t.Fatalf("operationId filter = %v, %v; want only %q", recordIDs(page.Records), err, first.ID)
	}
	page, err = store.ReadOperations(OperationsQuery{State: StateFailed})
	if err != nil || len(page.Records) != 1 || page.Records[0].ID != second.ID {
		t.Fatalf("state filter = %v, %v; want only %q", recordIDs(page.Records), err, second.ID)
	}
	page, err = store.ReadOperations(OperationsQuery{ID: second.ID})
	if err != nil || len(page.Records) != 1 || page.Records[0].ID != second.ID {
		t.Fatalf("id filter = %v, %v; want only %q", recordIDs(page.Records), err, second.ID)
	}
	if page, err = store.ReadOperations(OperationsQuery{ID: first.ID, State: StateFailed}); err != nil || len(page.Records) != 0 {
		t.Fatalf("combined filters = %v, %v; want no records", recordIDs(page.Records), err)
	}
}

// TestOperationsReadPinnedDetailEchoesTheListedRecordPair pins §8's "effective
// generation and incarnationId actually listed" for the `id` detail filter: a
// host-pinned lookup that names no pair echoes the row it returned, never the
// host's current pair.
func TestOperationsReadPinnedDetailEchoesTheListedRecordPair(t *testing.T) {
	store, _ := openTestStore(t)
	mirrorTestBoundary(t, store, "m4", 2, "inc-m4", 3)
	old := readTestRecord(t, store, "m4", "op-old-1", 1, "inc-old")
	readTestRecord(t, store, "m4", "op-old-2", 1, "inc-old")
	readTestRecord(t, store, "m4", "op-current", 2, "inc-m4")

	page, err := store.ReadOperations(OperationsQuery{Host: "m4", ID: old.ID, Limit: 1})
	if err != nil {
		t.Fatalf("ReadOperations(detail): %v", err)
	}
	if len(page.Records) != 1 || page.Records[0].ID != old.ID {
		t.Fatalf("detail page ids = %v, want %q", recordIDs(page.Records), old.ID)
	}
	if page.Generation == nil || *page.Generation != 1 || page.IncarnationID != "inc-old" {
		t.Fatalf("detail page pair = %v/%q, want the listed row's 1/inc-old", page.Generation, page.IncarnationID)
	}
}

// TestOperationsReadRefusesASupersededGenerationWithoutIncarnation pins §10's
// "incarnationId ... required alongside generation whenever the caller names a
// superseded pair": a generation-only filter for a generation that is not the
// host's current one is invalid params, never the silent selection of whichever
// incarnation happened to be newest. The current generation still resolves
// without it.
func TestOperationsReadRefusesASupersededGenerationWithoutIncarnation(t *testing.T) {
	store, _ := openTestStore(t)
	mirrorTestBoundary(t, store, "m4", 2, "inc-m4", 3)
	readTestRecord(t, store, "m4", "op-old-a", 1, "inc-old-a")
	readTestRecord(t, store, "m4", "op-old-b", 1, "inc-old-b")
	current := readTestRecord(t, store, "m4", "op-current", 2, "inc-m4")

	superseded := uint64(1)
	if _, err := store.ReadOperations(OperationsQuery{Host: "m4", Generation: &superseded}); !errors.Is(err, ErrInvalidOperationsQuery) {
		t.Fatalf("superseded generation-only read = %v, want ErrInvalidOperationsQuery", err)
	}
	stillCurrent := uint64(2)
	page, err := store.ReadOperations(OperationsQuery{Host: "m4", Generation: &stillCurrent})
	if err != nil {
		t.Fatalf("current generation-only read: %v", err)
	}
	if len(page.Records) != 1 || page.Records[0].ID != current.ID {
		t.Fatalf("current generation-only read ids = %v, want %q", recordIDs(page.Records), current.ID)
	}
	if page.IncarnationID != "inc-m4" {
		t.Fatalf("current generation-only read pair = %v/%q, want the current incarnation", page.Generation, page.IncarnationID)
	}
}

// TestOperationsReadUnfilteredListsTheCurrentWindow pins §10's "generation ...
// omitted: the current generation" for unfiltered reads: each host contributes
// its current pair's records, and history stays reachable through the
// host-pinned pair filter and the id detail filter.
func TestOperationsReadUnfilteredListsTheCurrentWindow(t *testing.T) {
	store, _ := openTestStore(t)
	mirrorTestBoundary(t, store, "m4", 2, "inc-m4", 3)
	old := readTestRecord(t, store, "m4", "op-old", 1, "inc-old")
	current := readTestRecord(t, store, "m4", "op-current", 2, "inc-m4")

	page, err := store.ReadOperations(OperationsQuery{})
	if err != nil {
		t.Fatalf("ReadOperations: %v", err)
	}
	if len(page.Records) != 1 || page.Records[0].ID != current.ID {
		t.Fatalf("unfiltered page ids = %v, want only the current pair's %q", recordIDs(page.Records), current.ID)
	}
	if page.Generation != nil {
		t.Fatalf("unfiltered read echoed generation %d, want no top-level pair", *page.Generation)
	}
	// History stays readable directly.
	generation := uint64(1)
	history, err := store.ReadOperations(OperationsQuery{Host: "m4", Generation: &generation, IncarnationID: "inc-old"})
	if err != nil || len(history.Records) != 1 || history.Records[0].ID != old.ID {
		t.Fatalf("pinned history read = %v, %v; want %q", recordIDs(history.Records), err, old.ID)
	}
	detail, err := store.ReadOperations(OperationsQuery{ID: old.ID})
	if err != nil || len(detail.Records) != 1 || detail.Records[0].ID != old.ID {
		t.Fatalf("detail read = %v, %v; want %q", recordIDs(detail.Records), err, old.ID)
	}
}

// TestOperationsReadIsReadOnlyOnTheStoreFile pins that a read never rewrites
// the store: the records are only read.
func TestOperationsReadIsReadOnlyOnTheStoreFile(t *testing.T) {
	store, path := openTestStore(t)
	mirrorTestBoundary(t, store, "m4", 2, "inc-m4", 3)
	readTestRecord(t, store, "m4", "op-1", 2, "inc-m4")
	readTestRecord(t, store, "m4", "op-2", 2, "inc-m4")
	before := mustReadFile(t, path)

	if _, err := store.ReadOperations(OperationsQuery{Limit: 1}); err != nil {
		t.Fatalf("ReadOperations: %v", err)
	}
	if _, err := store.ReadOperations(OperationsQuery{}); err != nil {
		t.Fatalf("ReadOperations(unfiltered): %v", err)
	}
	if after := mustReadFile(t, path); !bytes.Equal(before, after) {
		t.Fatal("reads rewrote the store file")
	}
}

// TestOperationsReadGroundsARecordHostWithNoMirroredBoundary pins the one state
// the store's own writers never produce but the custody import does: a host
// holding records but no boundary triple. The read grounds the host's pair in
// its own newest record, so the closed name stays addressable and listable.
func TestOperationsReadGroundsARecordHostWithNoMirroredBoundary(t *testing.T) {
	store, _ := openTestStore(t)
	readTestRecord(t, store, "m4", "op-1", 2, "inc-m4")
	page, err := store.ReadOperations(OperationsQuery{Host: "m4"})
	if err != nil {
		t.Fatalf("host-pinned err = %v, want the record's own pinned pair", err)
	}
	if len(page.Records) != 1 || page.Records[0].ID == "" {
		t.Fatalf("host-pinned page = %+v, want the record listed", page.Records)
	}
	if page.Generation == nil || *page.Generation != 2 || page.IncarnationID != "inc-m4" {
		t.Fatalf("host-pinned page pair = %v/%q, want the record's own pair", page.Generation, page.IncarnationID)
	}
	if _, err := store.ReadOperations(OperationsQuery{ID: page.Records[0].ID}); err != nil {
		t.Fatalf("id detail err = %v, want the record addressable by id", err)
	}
	unfiltered, err := store.ReadOperations(OperationsQuery{})
	if err != nil {
		t.Fatalf("unfiltered err = %v", err)
	}
	if len(unfiltered.Records) != 1 || unfiltered.Records[0].Host != "m4" {
		t.Fatalf("unfiltered page = %+v, want the record listed", unfiltered.Records)
	}
}

// TestOperationsReadSerializesUnderTheStoreMutex pins §4's one store mutex: a
// read racing writes observes complete records and never trips the race
// detector.
func TestOperationsReadSerializesUnderTheStoreMutex(t *testing.T) {
	store, _ := openTestStore(t)
	mirrorTestBoundary(t, store, "m4", 2, "inc-m4", 3)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 20 {
				if _, err := store.ReadOperations(OperationsQuery{Limit: 5}); err != nil {
					t.Errorf("ReadOperations: %v", err)
					return
				}
			}
		})
	}
	for i := range 20 {
		wg.Go(func() {
			if _, err := store.Create(OperationCreateRequest{
				ClientOperationID: fmt.Sprintf("op-%02d", i),
				Host:              "m4",
				Kind:              KindDeploy,
				Pair:              OperationPair{Generation: 2, IncarnationID: "inc-m4"},
				BootID:            "test-boot",
			}); err != nil {
				t.Errorf("Create: %v", err)
			}
		})
	}
	wg.Wait()
	page, err := store.ReadOperations(OperationsQuery{Limit: 200})
	if err != nil {
		t.Fatalf("final read: %v", err)
	}
	if len(page.Records) != 20 {
		t.Fatalf("store holds %d records, want 20", len(page.Records))
	}
}

// TestReadOperationsLatestReturnsNewestRecord pins the `latest` read: in-flight
// operations supersede settled history, and among settled records the journal's
// terminal sequence selects the latest settled outcome (for example, a parent
// Restart that fails after a higher-ID attach-first install succeeds), while
// the standard listing keeps ascending ID order.
func TestReadOperationsLatestReturnsNewestRecord(t *testing.T) {
	t.Run("highest id among in-flight records", func(t *testing.T) {
		store, _ := openTestStore(t)
		mirrorTestBoundary(t, store, "m5max", 2, "inc-m5max", 3)
		readTestRecord(t, store, "m5max", "op-1", 2, "inc-m5max")
		readTestRecord(t, store, "m5max", "op-2", 2, "inc-m5max")
		third := readTestRecord(t, store, "m5max", "op-3", 2, "inc-m5max")

		page, err := store.ReadOperations(OperationsQuery{Host: "m5max", Latest: true})
		if err != nil {
			t.Fatalf("ReadOperations(latest): %v", err)
		}
		if len(page.Records) != 1 || page.Records[0].ID != third.ID {
			t.Fatalf("latest listing = %v, want only %q", recordIDs(page.Records), third.ID)
		}
	})

	t.Run("parent restart settling after higher-id install wins over the install", func(t *testing.T) {
		store, _ := openTestStore(t)
		mirrorTestBoundary(t, store, "m5max", 2, "inc-m5max", 3)
		parentRestart, err := store.Create(OperationCreateRequest{
			ClientOperationID: "restart-1",
			Host:              "m5max",
			Kind:              KindRestart,
			Pair:              OperationPair{Generation: 2, IncarnationID: "inc-m5max"},
			BootID:            "test-boot",
		})
		if err != nil {
			t.Fatalf("Create(restart): %v", err)
		}
		if _, err := store.Transition(parentRestart.Record.ID, StateRunning, nil); err != nil {
			t.Fatalf("Transition(restart running): %v", err)
		}
		// Attach-first provisioning records a higher-ID deploy that completes first.
		childInstall := readTestRecord(t, store, "m5max", "ensure-install-1", 2, "inc-m5max")
		if _, err := store.Transition(childInstall.ID, StateComplete, func(r *Record) {
			r.Result = &Result{OK: true, Message: "installed"}
		}); err != nil {
			t.Fatalf("Transition(install complete): %v", err)
		}

		// While the parent restart is still running, latest keeps the in-flight record.
		livePage, err := store.ReadOperations(OperationsQuery{Host: "m5max", Latest: true})
		if err != nil {
			t.Fatalf("ReadOperations(latest live): %v", err)
		}
		if len(livePage.Records) != 1 || livePage.Records[0].ID != parentRestart.Record.ID {
			t.Fatalf("live latest = %v, want in-flight parent restart %q", recordIDs(livePage.Records), parentRestart.Record.ID)
		}

		// When the parent restart fails afterward, it receives a higher terminal
		// sequence than the completed install and must win latest reads.
		diag := &appwire.HostDiagnostic{
			Code:    appwire.HostDiagnosticCodeRestartFailed,
			Summary: "restarting the hub on host \"m5max\" failed",
			Detail:  "sshconn: hub restart failed: launch timed out",
		}
		if _, err := store.Transition(parentRestart.Record.ID, StateFailed, func(r *Record) {
			r.Result = &Result{OK: false, Message: diag.Summary, Diagnostic: diag}
		}); err != nil {
			t.Fatalf("Transition(restart failed): %v", err)
		}

		settledPage, err := store.ReadOperations(OperationsQuery{Host: "m5max", Latest: true})
		if err != nil {
			t.Fatalf("ReadOperations(latest settled): %v", err)
		}
		if len(settledPage.Records) != 1 || settledPage.Records[0].ID != parentRestart.Record.ID {
			t.Fatalf("settled latest = %v, want failed parent restart %q", recordIDs(settledPage.Records), parentRestart.Record.ID)
		}
		if settledPage.Records[0].Result == nil || settledPage.Records[0].Result.Diagnostic == nil ||
			settledPage.Records[0].Result.Diagnostic.Code != appwire.HostDiagnosticCodeRestartFailed {
			t.Fatalf("settled latest diagnostic = %+v, want restart-failed", settledPage.Records[0].Result)
		}

		// Standard listings preserve ascending ID order.
		standardPage, err := store.ReadOperations(OperationsQuery{Host: "m5max"})
		if err != nil {
			t.Fatalf("ReadOperations(standard): %v", err)
		}
		if got := recordIDs(standardPage.Records); len(got) != 2 || got[0] != parentRestart.Record.ID || got[1] != childInstall.ID {
			t.Fatalf("standard listing = %v, want ascending [%q %q]", got, parentRestart.Record.ID, childInstall.ID)
		}
	})

	t.Run("historical orphan-unverified does not outrank a failed operation", func(t *testing.T) {
		store, _ := openTestStore(t)
		mirrorTestBoundary(t, store, "m5max", 2, "inc-m5max", 3)
		orphan := readTestRecord(t, store, "m5max", "orphan-1", 2, "inc-m5max")
		if _, err := store.Transition(orphan.ID, StateOrphanUnverified, nil); err != nil {
			t.Fatalf("Transition(orphan-unverified): %v", err)
		}
		failed := readTestRecord(t, store, "m5max", "deploy-fail-1", 2, "inc-m5max")
		if _, err := store.Transition(failed.ID, StateFailed, func(r *Record) {
			r.Result = &Result{
				OK:      false,
				Message: "deploy failed",
				Diagnostic: &appwire.HostDiagnostic{
					Code:    appwire.HostDiagnosticCodeDeployFailed,
					Summary: "deploy failed",
					Detail:  "sshconn: deploy failed: push failed",
				},
			}
		}); err != nil {
			t.Fatalf("Transition(failed): %v", err)
		}

		page, err := store.ReadOperations(OperationsQuery{Host: "m5max", Latest: true})
		if err != nil {
			t.Fatalf("ReadOperations(latest): %v", err)
		}
		if len(page.Records) != 1 || page.Records[0].ID != failed.ID {
			t.Fatalf("latest = %v, want failed record %q over historical orphan %q", recordIDs(page.Records), failed.ID, orphan.ID)
		}

		// A genuinely in-flight operation still takes precedence over both.
		active := readTestRecord(t, store, "m5max", "deploy-live-1", 2, "inc-m5max")
		livePage, err := store.ReadOperations(OperationsQuery{Host: "m5max", Latest: true})
		if err != nil {
			t.Fatalf("ReadOperations(latest active): %v", err)
		}
		if len(livePage.Records) != 1 || livePage.Records[0].ID != active.ID {
			t.Fatalf("live latest = %v, want in-flight record %q", recordIDs(livePage.Records), active.ID)
		}
	})
}

// legacyTerminalRecordStoreJSON is a store file this build's writer would not
// emit: a terminal record whose result carries no diagnostic. It pins the
// additive-field compatibility rule — an older operations.json keeps decoding.
const legacyTerminalRecordStoreJSON = `{"version":1,"sequence":1,"allocatorHighWaterMark":1,"records":[` +
	`{"id":"00000000000000000001","clientOperationId":"op-legacy","host":"m5max","kind":"deploy",` +
	`"state":"failed","generation":2,"incarnationId":"inc-m5max",` +
	`"result":{"ok":false,"message":"legacy summary"},` +
	`"createdAt":"2026-11-01T00:00:00Z","updatedAt":"2026-11-01T00:00:01Z",` +
	`"hostRemoved":false,"sequence":1}]}`

// TestStoreRoundTripsDiagnosticAndLoadsLegacyRecords pins two halves of the
// additive diagnostic field: a record's structured diagnostic survives a
// reload intact, and a legacy record without the field decodes cleanly with no
// diagnostic.
func TestStoreRoundTripsDiagnosticAndLoadsLegacyRecords(t *testing.T) {
	t.Run("diagnostic round-trips", func(t *testing.T) {
		store, path := openTestStore(t)
		mirrorTestBoundary(t, store, "m5max", 2, "inc-m5max", 3)
		record := readTestRecord(t, store, "m5max", "op-diag", 2, "inc-m5max")
		diagnostic := &appwire.HostDiagnostic{
			Code:    appwire.HostDiagnosticCodeEvenerPathMismatch,
			Summary: "summary",
			Detail:  "raw",
		}
		if _, err := store.Transition(record.ID, StateFailed, func(r *Record) {
			r.Result = &Result{OK: false, Message: "summary", Diagnostic: diagnostic}
		}); err != nil {
			t.Fatalf("Transition(%s): %v", record.ID, err)
		}

		// The store owns every value it adopts: mutating the caller's
		// diagnostic must not reach the stored record.
		diagnostic.Detail = "tampered"
		stored, ok := store.Record(record.ID)
		if !ok || stored.Result == nil || stored.Result.Diagnostic == nil {
			t.Fatalf("stored record = %+v, want its diagnostic", stored)
		}
		if stored.Result.Diagnostic.Detail != "raw" {
			t.Fatalf("stored diagnostic aliases the caller's value: %+v", stored.Result.Diagnostic)
		}

		reloaded := reopenFresh(t, path)
		got, ok := reloaded.Record(record.ID)
		if !ok || got.Result == nil || got.Result.Diagnostic == nil {
			t.Fatalf("reloaded record = %+v, want its diagnostic", got)
		}
		if got.Result.Diagnostic.Code != appwire.HostDiagnosticCodeEvenerPathMismatch ||
			got.Result.Diagnostic.Summary != "summary" || got.Result.Diagnostic.Detail != "raw" {
			t.Fatalf("reloaded diagnostic = %+v", got.Result.Diagnostic)
		}
	})

	t.Run("invalid diagnostic detail UTF-8 rejected", func(t *testing.T) {
		store, _ := openTestStore(t)
		mirrorTestBoundary(t, store, "m5max", 2, "inc-m5max", 3)
		record := readTestRecord(t, store, "m5max", "op-bad-diag", 2, "inc-m5max")
		_, err := store.Transition(record.ID, StateFailed, func(r *Record) {
			r.Result = &Result{
				OK:      false,
				Message: "summary",
				Diagnostic: &appwire.HostDiagnostic{
					Code:    appwire.HostDiagnosticCodeEvenerPathMismatch,
					Summary: "summary",
					Detail:  string([]byte{0xff, 0xfe}),
				},
			}
		})
		if !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("Transition(invalid detail UTF-8) = %v, want ErrInvalidRecord", err)
		}
	})

	t.Run("legacy record without a diagnostic", func(t *testing.T) {
		path := StorePath(t.TempDir())
		writeRawStore(t, path, 0o600, legacyTerminalRecordStoreJSON)
		store, err := Open(path, RetentionPolicy{})
		if err != nil {
			t.Fatalf("Open(legacy store): %v", err)
		}
		records := store.Records()
		if len(records) != 1 || records[0].Result == nil {
			t.Fatalf("legacy records = %+v, want one terminal record", records)
		}
		if records[0].Result.Diagnostic != nil {
			t.Fatalf("legacy record decoded a diagnostic: %+v", records[0].Result.Diagnostic)
		}
	})

	t.Run("legacy record with retired diagnostic heal field loads cleanly", func(t *testing.T) {
		path := StorePath(t.TempDir())
		withHeal := strings.Replace(
			legacyTerminalRecordStoreJSON,
			`"result":{"ok":false,"message":"legacy summary"}`,
			`"result":{"ok":false,"message":"legacy summary","diagnostic":{"code":"evener-path-mismatch","summary":"mismatch","detail":"raw","heal":{"kind":"adopt-running-path","targetPath":"/opt/evener/bin/evener"}}}`,
			1,
		)
		if withHeal == legacyTerminalRecordStoreJSON {
			t.Fatal("test fixture replacement did not match legacyTerminalRecordStoreJSON")
		}
		writeRawStore(t, path, 0o600, withHeal)
		store, err := Open(path, RetentionPolicy{})
		if err != nil {
			t.Fatalf("Open(legacy heal store): %v", err)
		}
		records := store.Records()
		if len(records) != 1 || records[0].Result == nil || records[0].Result.Diagnostic == nil ||
			records[0].Result.Diagnostic.Code != appwire.HostDiagnosticCodeEvenerPathMismatch {
			t.Fatalf("records = %+v, want decoded diagnostic without quarantine", records)
		}
	})
}
