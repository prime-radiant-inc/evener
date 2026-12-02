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
	if _, err := store.Transition(outcome.Record.ID, StateRunning, nil); err != nil {
		t.Fatalf("Transition(running): %v", err)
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
	updated, err := store.UpdateProvisionReport(outcome.Record.ID, report, "provisioning item 3 of 12")
	if err != nil {
		t.Fatalf("UpdateProvisionReport: %v", err)
	}
	if !reflect.DeepEqual(updated.Provision, report) {
		t.Fatalf("updated report = %+v, want %+v", updated.Provision, report)
	}
	if len(updated.Progress) != 1 || updated.Progress[0].Message != "provisioning item 3 of 12" {
		t.Fatalf("progress = %+v, want the one appended line", updated.Progress)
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

// TestBoundProvisionReportTruncatesPrioritizingFailures pins the bound: a
// report over MaxProvisionReportBytes keeps every failed and action-needed
// item, drops lower-priority items, marks the truncation, and leaves the
// aggregate counts exact.
func TestBoundProvisionReportTruncatesPrioritizingFailures(t *testing.T) {
	items := provisionItems(500)
	items[0].Action = appwire.ProvisionResultFailed
	items[7].Action = appwire.ProvisionResultFailed
	items[11].Action = appwire.ProvisionResultActionNeeded
	report := &appwire.ProvisionReport{
		Added:        120,
		Updated:      100,
		Unchanged:    125,
		Skipped:      150,
		Failed:       2,
		ActionNeeded: 1,
		Items:        items,
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal the input report: %v", err)
	}
	if len(raw) <= MaxProvisionReportBytes {
		t.Fatalf("the fixture is %d bytes, want it over the %d-byte bound", len(raw), MaxProvisionReportBytes)
	}

	bounded := BoundProvisionReport(report)
	if bounded == nil {
		t.Fatal("BoundProvisionReport returned nil for a non-nil report")
	}
	if !bounded.ItemsTruncated {
		t.Fatal("ItemsTruncated = false, want true")
	}
	boundRaw, err := json.Marshal(bounded)
	if err != nil {
		t.Fatalf("marshal the bounded report: %v", err)
	}
	if len(boundRaw) > MaxProvisionReportBytes {
		t.Fatalf("bounded report is %d bytes, over the %d-byte bound", len(boundRaw), MaxProvisionReportBytes)
	}
	if len(bounded.Items) >= len(report.Items) {
		t.Fatalf("bounded report kept %d items of %d, want some dropped", len(bounded.Items), len(report.Items))
	}
	want := *report
	want.Items = nil
	want.ItemsTruncated = false
	got := *bounded
	got.Items = nil
	got.ItemsTruncated = false
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("aggregate counts changed: got %+v, want %+v", got, want)
	}

	retained := make(map[string]appwire.ProvisionResultAction, len(bounded.Items))
	for _, item := range bounded.Items {
		retained[item.ID] = item.Action
	}
	for _, kept := range []string{"item-000", "item-007", "item-011"} {
		if _, ok := retained[kept]; !ok {
			t.Fatalf("bounded report dropped %s (retained %d items)", kept, len(retained))
		}
	}
	// The input is the caller's: bounding must clone it.
	if len(report.Items) != len(items) || report.ItemsTruncated {
		t.Fatalf("BoundProvisionReport mutated its input: %d items, truncated %v", len(report.Items), report.ItemsTruncated)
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

// TestUpdateProvisionReportRefusesOrphanUnverified pins the same rule
// Store.Transition enforces: an orphan-unverified record resolves only to
// interrupted, so a running provision report may not rewrite it.
func TestUpdateProvisionReportRefusesOrphanUnverified(t *testing.T) {
	store, _ := openTestStore(t)
	outcome, err := store.Create(OperationCreateRequest{
		ClientOperationID: "op-prov-orphan",
		Host:              "h1",
		Kind:              KindProvision,
		Pair:              OperationPair{Generation: 7, IncarnationID: "inc-h1"},
		BootID:            "test-boot",
		SequenceBefore:    store.Sequence(),
	})
	if err != nil {
		t.Fatalf("Create(provision): %v", err)
	}
	if _, err := store.Transition(outcome.Record.ID, StateOrphanUnverified, nil); err != nil {
		t.Fatalf("Transition(orphan-unverified): %v", err)
	}
	_, err = store.UpdateProvisionReport(outcome.Record.ID, &appwire.ProvisionReport{Added: 1}, "")
	if !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("UpdateProvisionReport(orphan-unverified) = %v, want errors.Is(ErrInvalidTransition)", err)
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

// TestBoundProvisionReportDropsAnOversizedItemEntirely pins the bound's floor:
// when even the single highest-priority item exceeds MaxProvisionReportBytes,
// the bounded report keeps no items, marks the truncation, and stays under the
// bound.
func TestBoundProvisionReportDropsAnOversizedItemEntirely(t *testing.T) {
	report := &appwire.ProvisionReport{
		Failed: 1,
		Items: []appwire.ProvisionItemResult{{
			ID:       "oversized",
			Category: appwire.ProvisionCategoryProviders,
			Label:    strings.Repeat("x", MaxProvisionReportBytes+1),
			Action:   appwire.ProvisionResultFailed,
		}},
	}
	bounded := BoundProvisionReport(report)
	if !bounded.ItemsTruncated {
		t.Fatal("ItemsTruncated = false, want true")
	}
	if len(bounded.Items) != 0 {
		t.Fatalf("bounded report kept %d items, want none", len(bounded.Items))
	}
	if bounded.Failed != report.Failed {
		t.Fatalf("Failed = %d, want the exact count %d", bounded.Failed, report.Failed)
	}
	raw, err := json.Marshal(bounded)
	if err != nil {
		t.Fatalf("marshal the bounded report: %v", err)
	}
	if len(raw) > MaxProvisionReportBytes {
		t.Fatalf("bounded report is %d bytes, over the %d-byte bound", len(raw), MaxProvisionReportBytes)
	}
}
