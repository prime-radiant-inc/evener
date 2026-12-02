package hostops

// Provision operation records (host provisioning PR 1): the `provision` kind,
// the bounded report a running operation carries, the boot pass leaving a
// flushed report intact, and the load rules that keep a pre-provision store
// readable while refusing an oversized report.

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
)

// provisionItems builds n items cycling the lifecycle actions in order, with
// IDs numbered so a test can tell which survivors it got.
func provisionItems(n int) []appwire.ProvisionItemResult {
	actions := []appwire.ProvisionResultAction{
		appwire.ProvisionResultAdded,
		appwire.ProvisionResultUpdated,
		appwire.ProvisionResultUnchanged,
		appwire.ProvisionResultSkipped,
	}
	items := make([]appwire.ProvisionItemResult, n)
	for i := range items {
		items[i] = appwire.ProvisionItemResult{
			ID:       fmt.Sprintf("item-%03d", i),
			Category: appwire.ProvisionCategoryProviders,
			Label:    fmt.Sprintf("item %03d %s", i, strings.Repeat("x", 120)),
			Action:   actions[i%len(actions)],
		}
	}
	return items
}

// TestStoreKindProvisionLifecycleAndBootInterrupt creates a provision record,
// flushes a report while it runs, then simulates a reboot: the boot pass moves
// the record to interrupted and the flushed report survives the reload byte for
// byte.
func TestStoreKindProvisionLifecycleAndBootInterrupt(t *testing.T) {
	store, path := openTestStore(t)
	outcome, err := store.Create(OperationCreateRequest{
		ClientOperationID: "op-prov-1",
		Host:              "h1",
		Kind:              KindProvision,
		Pair:              OperationPair{Generation: 7, IncarnationID: "inc-h1"},
		BootID:            "test-boot",
		SequenceBefore:    store.Sequence(),
	})
	if err != nil {
		t.Fatalf("Create(provision): %v", err)
	}
	report := &appwire.ProvisionReport{
		Added:        2,
		Updated:      1,
		Unchanged:    3,
		Skipped:      4,
		Failed:       1,
		ActionNeeded: 1,
		Items: []appwire.ProvisionItemResult{
			{ID: "a", Category: appwire.ProvisionCategoryProviders, Label: "a", Action: appwire.ProvisionResultAdded},
			{ID: "f", Category: appwire.ProvisionCategoryCredentials, Label: "f", Action: appwire.ProvisionResultFailed},
			{ID: "n", Category: appwire.ProvisionCategoryPlugins, Label: "n", Action: appwire.ProvisionResultActionNeeded},
		},
	}
	updated, err := store.Transition(outcome.Record.ID, StateRunning, func(r *Record) {
		r.Provision = report
	})
	if err != nil {
		t.Fatalf("Transition(running, report): %v", err)
	}
	if !reflect.DeepEqual(updated.Provision, report) {
		t.Fatalf("updated report = %+v, want %+v", updated.Provision, report)
	}

	// The store owns its report: rewriting a returned report's items must not
	// reach the stored record's slice.
	updated.Provision.Items[0].Label = "mutated through the returned record"
	stored, ok := store.Record(outcome.Record.ID)
	if !ok {
		t.Fatalf("record %q disappeared", outcome.Record.ID)
	}
	if stored.Provision.Items[0].Label != report.Items[0].Label {
		t.Fatalf("stored report aliases the caller's items: got %q", stored.Provision.Items[0].Label)
	}

	reopened := reopenFresh(t, path)
	beforeBoot, ok := reopened.Record(outcome.Record.ID)
	if !ok {
		t.Fatalf("record %q missing after reopen", outcome.Record.ID)
	}
	if beforeBoot.State != StateRunning {
		t.Fatalf("state after reopen = %q, want %q", beforeBoot.State, StateRunning)
	}
	if !reflect.DeepEqual(beforeBoot.Provision, report) {
		t.Fatalf("report after reopen = %+v, want %+v", beforeBoot.Provision, report)
	}

	moved, err := reopened.RecoverInterrupted()
	if err != nil || moved != 1 {
		t.Fatalf("RecoverInterrupted = %d/%v, want 1/nil", moved, err)
	}
	afterBoot, ok := reopened.Record(outcome.Record.ID)
	if !ok {
		t.Fatalf("record %q missing after boot", outcome.Record.ID)
	}
	if afterBoot.State != StateInterrupted {
		t.Fatalf("state after boot = %q, want %q", afterBoot.State, StateInterrupted)
	}
	if !reflect.DeepEqual(afterBoot.Provision, report) {
		t.Fatalf("report after boot = %+v, want %+v", afterBoot.Provision, report)
	}
}

// TestStoreTransitionRejectsInvalidProvisionReport pins the write rule: the
// one path that attaches a running report, Store.Transition, validates it like
// every other record field, so a negative aggregate count is refused and the
// stored record keeps no report.
func TestStoreTransitionRejectsInvalidProvisionReport(t *testing.T) {
	store, _ := openTestStore(t)
	outcome, err := store.Create(OperationCreateRequest{
		ClientOperationID: "op-prov-invalid",
		Host:              "h1",
		Kind:              KindProvision,
		Pair:              OperationPair{Generation: 7, IncarnationID: "inc-h1"},
		BootID:            "test-boot",
		SequenceBefore:    store.Sequence(),
	})
	if err != nil {
		t.Fatalf("Create(provision): %v", err)
	}
	_, err = store.Transition(outcome.Record.ID, StateRunning, func(r *Record) {
		r.Provision = &appwire.ProvisionReport{Added: -1}
	})
	if !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("Transition(negative provision count) = %v, want errors.Is(ErrInvalidRecord)", err)
	}
	stored, ok := store.Record(outcome.Record.ID)
	if !ok {
		t.Fatalf("record %q disappeared after the refusal", outcome.Record.ID)
	}
	if stored.State != StatePending {
		t.Fatalf("state after the refusal = %q, want %q", stored.State, StatePending)
	}
	if stored.Provision != nil {
		t.Fatalf("refused report reached the store: %+v", stored.Provision)
	}
}

// TestStoreLoadsPreProvisionSnapshot opens a store file written before the
// `provision` field existed: the omitted field decodes as nil and the rest of
// the record loads unchanged.
func TestStoreLoadsPreProvisionSnapshot(t *testing.T) {
	const body = `{"version":1,"sequence":0,"allocatorHighWaterMark":1,"records":[` +
		`{"id":"00000000000000000001","clientOperationId":"client-h1","host":"h1","kind":"deploy",` +
		`"state":"pending","generation":7,"incarnationId":"inc-h1",` +
		`"createdAt":"2026-12-01T00:00:00Z","updatedAt":"2026-12-01T00:00:00Z","hostRemoved":false}]}`
	path := StorePath(t.TempDir())
	writeRawStore(t, path, 0o600, body)

	store, err := Open(path, RetentionPolicy{})
	if err != nil {
		t.Fatalf("Open(pre-provision store): %v", err)
	}
	records := store.Records()
	if len(records) != 1 {
		t.Fatalf("loaded %d records, want 1", len(records))
	}
	if records[0].Kind != KindDeploy {
		t.Fatalf("kind = %q, want %q", records[0].Kind, KindDeploy)
	}
	if records[0].Provision != nil {
		t.Fatalf("a pre-provision record loaded a report: %+v", records[0].Provision)
	}
}

// TestStoreRejectsOversizedProvisionReportOnLoad pins the load rule: a record
// whose provision report marshals over MaxProvisionReportBytes is schema-invalid
// and the store refuses it.
func TestStoreRejectsOversizedProvisionReportOnLoad(t *testing.T) {
	items := provisionItems(500)
	for i := range items {
		items[i].Action = appwire.ProvisionResultFailed
	}
	report := appwire.ProvisionReport{Failed: len(items), Items: items}
	rawReport, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal the oversized report: %v", err)
	}
	if len(rawReport) <= MaxProvisionReportBytes {
		t.Fatalf("the fixture report is %d bytes, want it over the %d-byte bound", len(rawReport), MaxProvisionReportBytes)
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	body := fmt.Sprintf(`{"version":1,"sequence":0,"allocatorHighWaterMark":1,"records":[`+
		`{"id":"00000000000000000001","clientOperationId":"client-h1","host":"h1","kind":"provision",`+
		`"state":"pending","generation":7,"incarnationId":"inc-h1",`+
		`"createdAt":%q,"updatedAt":%q,"hostRemoved":false,"provision":%s}]}`,
		stamp, stamp, rawReport)
	path := StorePath(t.TempDir())
	writeRawStore(t, path, 0o600, body)

	_, err = loadFS(afero.NewOsFs(), path)
	if !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("load of an oversized provision report = %v, want errors.Is(ErrInvalidRecord)", err)
	}
	if !errors.Is(err, ErrStoreCorrupt) {
		t.Fatalf("load refusal = %v, want it classified as ErrStoreCorrupt", err)
	}
}

// provisionCompactionRecord is the provision operation a compaction test
// compacts: it pins a report with an action-needed item naming the instance the
// UI would launch.
func provisionCompactionReport() *appwire.ProvisionReport {
	return &appwire.ProvisionReport{
		Added:        2,
		Updated:      1,
		ActionNeeded: 1,
		Items: []appwire.ProvisionItemResult{{
			ID:           "cred:oai-jrv",
			Category:     appwire.ProvisionCategoryCredentials,
			Label:        "oai-jrv",
			Action:       appwire.ProvisionResultActionNeeded,
			InstanceName: "oai-jrv",
		}},
	}
}

// provisionReplay checks one compacted record replay carries the provision
// report verbatim.
func provisionReplay(t *testing.T, label string, record Record, wantID string, want *appwire.ProvisionReport) {
	t.Helper()
	if !record.Compacted {
		t.Fatalf("%s: compacted = false, want a tombstone replay", label)
	}
	if record.ID != wantID {
		t.Fatalf("%s: id = %q, want %q", label, record.ID, wantID)
	}
	if record.Provision == nil {
		t.Fatalf("%s: got Provision == nil, want the retained report", label)
	}
	if !reflect.DeepEqual(record.Provision, want) {
		t.Fatalf("%s: provision = %+v, want %+v", label, record.Provision, want)
	}
	if got := record.Provision.Items[0].InstanceName; got != "oai-jrv" {
		t.Fatalf("%s: action-needed instance name = %q, want %q", label, got, "oai-jrv")
	}
}

// TestStoreCompactionTombstonePreservesProvisionReport pins the replay contract
// for a provision operation: compaction leaves a tombstone carrying the
// report, and both the dedup replay and the exact-id read return it live and
// after reload, without aliasing store memory.
func TestStoreCompactionTombstonePreservesProvisionReport(t *testing.T) {
	store, path := openRetentionStore(t, RetentionPolicy{TerminalPerHost: 1})
	pair := OperationPair{Generation: 7, IncarnationID: "inc-h1"}
	outcome, err := store.Create(OperationCreateRequest{
		ClientOperationID: "op-prov-compact",
		Host:              "h1",
		Kind:              KindProvision,
		Pair:              pair,
		BootID:            "test-boot",
		SequenceBefore:    store.Sequence(),
	})
	if err != nil {
		t.Fatalf("Create(provision): %v", err)
	}
	report := provisionCompactionReport()
	if _, err := store.Transition(outcome.Record.ID, StateRunning, func(r *Record) {
		r.Provision = report
	}); err != nil {
		t.Fatalf("Transition(running, report): %v", err)
	}
	if _, err := store.Transition(outcome.Record.ID, StateComplete, func(r *Record) {
		r.Result = &Result{OK: true, Message: "done"}
	}); err != nil {
		t.Fatalf("Transition(complete): %v", err)
	}

	// A second terminal operation on the same host crosses the one-terminal
	// bound, compacting the provision record into its tombstone.
	second := createOp(t, store, "h1", "op-after-provision")
	finish(t, store, second.ID)
	if _, ok := store.Record(outcome.Record.ID); ok {
		t.Fatalf("the provision record %s survived compaction", outcome.Record.ID)
	}
	tombstones := store.Tombstones()
	if len(tombstones) != 1 {
		t.Fatalf("tombstones = %d, want 1", len(tombstones))
	}
	if tombstones[0].ID != outcome.Record.ID {
		t.Fatalf("tombstone id = %q, want %q", tombstones[0].ID, outcome.Record.ID)
	}
	if !reflect.DeepEqual(tombstones[0].Provision, report) {
		t.Fatalf("tombstone report = %+v, want %+v", tombstones[0].Provision, report)
	}

	readLive := func(t *testing.T, store *Store, label string) {
		t.Helper()
		replayed, hit, err := store.LookupOperation(OperationDedupQuery{
			ClientOperationID: "op-prov-compact",
			Host:              "h1",
			Kind:              KindProvision,
			Current:           pair,
		})
		if err != nil || !hit {
			t.Fatalf("%s: LookupOperation(tombstoned provision) = hit %v, err %v", label, hit, err)
		}
		provisionReplay(t, label+" dedup replay", replayed, outcome.Record.ID, report)

		page, err := store.ReadOperations(OperationsQuery{ID: outcome.Record.ID, Host: "h1"})
		if err != nil {
			t.Fatalf("%s: ReadOperations(id): %v", label, err)
		}
		if len(page.Records) != 1 {
			t.Fatalf("%s: exact-id read returned %d records, want 1", label, len(page.Records))
		}
		provisionReplay(t, label+" exact-id read", page.Records[0], outcome.Record.ID, report)
	}
	readLive(t, store, "live store")

	// The replay and the tombstone list are the caller's: mutating their
	// reports must not reach store memory.
	replayed, hit, err := store.LookupOperation(OperationDedupQuery{
		ClientOperationID: "op-prov-compact",
		Host:              "h1",
		Kind:              KindProvision,
		Current:           pair,
	})
	if err != nil || !hit || replayed.Provision == nil {
		t.Fatalf("LookupOperation before mutation = hit %v report %v err %v", hit, replayed.Provision, err)
	}
	replayed.Provision.Items[0].InstanceName = "mutated replay"
	tombstones = store.Tombstones()
	tombstones[0].Provision.Items[0].InstanceName = "mutated tombstone"
	readLive(t, store, "after caller mutation")

	readLive(t, reopenFresh(t, path), "reloaded store")
}

// provisionTombstoneStore plants one tombstone in an otherwise loadable store.
// kind and provision are spliced verbatim so a row can bend exactly one field.
func provisionTombstoneStore(kind, provision string) string {
	return `{"version":1,"sequence":2,"allocatorHighWaterMark":2,"compactSeq":1,"records":[` +
		`{"id":"00000000000000000001","clientOperationId":"op-h1","host":"h1","kind":"restart","state":"orphan-unverified",` +
		`"generation":3,"incarnationId":"inc-h1","createdAt":"2026-09-26T00:00:00Z","updatedAt":"2026-09-26T00:00:00Z","hostRemoved":false},` +
		`{"id":"00000000000000000002","clientOperationId":"op-h2","host":"h2","kind":"deploy","state":"complete",` +
		`"generation":7,"incarnationId":"inc-h2","createdAt":"2026-09-26T00:00:00Z","updatedAt":"2026-09-26T00:00:00Z",` +
		`"hostRemoved":false,"result":{"ok":true,"message":"done"},"sequence":2}],` +
		`"tombstones":[{"id":"00000000000000000003","clientOperationId":"op-h3","host":"h3","kind":"` + kind + `","state":"complete",` +
		`"generation":4,"incarnationId":"inc-h3","createdAt":"2026-09-26T00:00:00Z","updatedAt":"2026-09-26T00:00:00Z",` +
		`"compactedAt":"2026-09-26T00:00:00Z","compactedSeq":1,"result":{"ok":true,"message":"done"}` + provision + `}]}`
}

// TestValidateTombstoneRejectsInvalidProvisionReport pins the load rule for a
// tombstone's report: the same helper validateProvisionReport guards records,
// so a negative count, an oversized report and a non-provision tombstone
// carrying one are refused, while a report-free tombstone stays readable.
func TestValidateTombstoneRejectsInvalidProvisionReport(t *testing.T) {
	oversizedItems := provisionItems(500)
	for i := range oversizedItems {
		oversizedItems[i].Action = appwire.ProvisionResultFailed
	}
	oversized, err := json.Marshal(appwire.ProvisionReport{Failed: len(oversizedItems), Items: oversizedItems})
	if err != nil {
		t.Fatalf("marshal the oversized report: %v", err)
	}
	if len(oversized) <= MaxProvisionReportBytes {
		t.Fatalf("the fixture report is %d bytes, want it over the %d-byte bound", len(oversized), MaxProvisionReportBytes)
	}
	const valid = `,"provision":{"added":2,"actionNeeded":1,"items":[{"id":"cred:oai-jrv","category":"credentials","label":"oai-jrv","action":"action-needed","instanceName":"oai-jrv"}]}`
	cases := []struct {
		name      string
		kind      string
		provision string
		wantErr   bool
	}{
		{name: "a provision tombstone carrying its report", kind: "provision", provision: valid},
		{name: "a tombstone without a report", kind: "deploy"},
		{name: "a negative aggregate count", kind: "provision", provision: `,"provision":{"added":-1}`, wantErr: true},
		{name: "an oversized report", kind: "provision", provision: `,"provision":` + string(oversized), wantErr: true},
		{name: "a non-provision kind carrying a report", kind: "deploy", provision: valid, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := StorePath(t.TempDir())
			writeRawStore(t, path, 0o600, provisionTombstoneStore(tc.kind, tc.provision))
			_, err := Open(path, RetentionPolicy{})
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidRecord) {
					t.Fatalf("Open = %v, want errors.Is(ErrInvalidRecord)", err)
				}
				if !errors.Is(err, ErrStoreCorrupt) {
					t.Fatalf("Open refusal = %v, want it classified as ErrStoreCorrupt", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Open(valid provision tombstone): %v", err)
			}
		})
	}
}

// TestValidateRecordRejectsNegativeProvisionCounts pins the schema rule: every
// aggregate count is non-negative, so neither a write nor a load admits a
// report whose counts cannot describe work.
func TestValidateRecordRejectsNegativeProvisionCounts(t *testing.T) {
	store, _ := openTestStore(t)
	base := createTestRecord(t, store, "h1")
	for _, tc := range []struct {
		name string
		set  func(*appwire.ProvisionReport)
	}{
		{"added", func(r *appwire.ProvisionReport) { r.Added = -1 }},
		{"updated", func(r *appwire.ProvisionReport) { r.Updated = -1 }},
		{"unchanged", func(r *appwire.ProvisionReport) { r.Unchanged = -1 }},
		{"skipped", func(r *appwire.ProvisionReport) { r.Skipped = -1 }},
		{"failed", func(r *appwire.ProvisionReport) { r.Failed = -1 }},
		{"action-needed", func(r *appwire.ProvisionReport) { r.ActionNeeded = -1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := base
			record.Kind = KindProvision
			report := &appwire.ProvisionReport{}
			tc.set(report)
			record.Provision = report
			if err := validateRecord(record); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("validateRecord(negative %s count) = %v, want errors.Is(ErrInvalidRecord)", tc.name, err)
			}
		})
	}

	// The load path applies the same rule to a file the store did not write.
	stamp := time.Now().UTC().Format(time.RFC3339)
	body := fmt.Sprintf(`{"version":1,"sequence":0,"allocatorHighWaterMark":1,"records":[`+
		`{"id":"00000000000000000001","clientOperationId":"client-h1","host":"h1","kind":"provision",`+
		`"state":"pending","generation":7,"incarnationId":"inc-h1",`+
		`"createdAt":%q,"updatedAt":%q,"hostRemoved":false,"provision":{"added":-1}}]}`, stamp, stamp)
	path := StorePath(t.TempDir())
	writeRawStore(t, path, 0o600, body)
	_, err := loadFS(afero.NewOsFs(), path)
	if !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("load of a negative provision count = %v, want errors.Is(ErrInvalidRecord)", err)
	}
	if !errors.Is(err, ErrStoreCorrupt) {
		t.Fatalf("load refusal = %v, want it classified as ErrStoreCorrupt", err)
	}
}
