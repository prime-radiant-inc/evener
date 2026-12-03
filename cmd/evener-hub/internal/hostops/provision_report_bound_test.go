package hostops

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
)

// provisionItem makes one valid item of the given action.
func provisionItem(id string, action appwire.ProvisionResultAction, reason string) appwire.ProvisionItemResult {
	item := appwire.ProvisionItemResult{
		ID:       id,
		Category: appwire.ProvisionCategoryProviders,
		Label:    id,
		Action:   action,
		Reason:   reason,
	}
	if action == appwire.ProvisionResultActionNeeded {
		item.Category = appwire.ProvisionCategoryCredentials
		item.InstanceName = id
	}
	return item
}

// TestBoundProvisionReport_CountsExactWithoutTruncation pins that a report
// under the bound is returned whole and that every aggregate count is derived
// from the items rather than copied from the caller.
func TestBoundProvisionReport_CountsExactWithoutTruncation(t *testing.T) {
	report := appwire.ProvisionReport{
		Added:   99,
		Updated: 99,
		Items: []appwire.ProvisionItemResult{
			provisionItem("provider:a", appwire.ProvisionResultAdded, ""),
			provisionItem("provider:b", appwire.ProvisionResultUpdated, ""),
			provisionItem("cred:c", appwire.ProvisionResultActionNeeded, ""),
			provisionItem("plugin:d", appwire.ProvisionResultSkipped, ""),
			provisionItem("skill:e", appwire.ProvisionResultFailed, "boom"),
			provisionItem("skill:f", appwire.ProvisionResultUnchanged, ""),
		},
	}
	got := BoundProvisionReport(report)
	if got.ItemsTruncated {
		t.Fatal("a report under the bound was marked truncated")
	}
	if len(got.Items) != len(report.Items) {
		t.Fatalf("bound report kept %d items, want all %d", len(got.Items), len(report.Items))
	}
	if got.Added != 1 || got.Updated != 1 || got.ActionNeeded != 1 || got.Skipped != 1 || got.Failed != 1 || got.Unchanged != 1 {
		t.Fatalf("counts = added %d updated %d action-needed %d skipped %d failed %d unchanged %d, want one each",
			got.Added, got.Updated, got.ActionNeeded, got.Skipped, got.Failed, got.Unchanged)
	}
	if err := validateProvisionReport("test", &got); err != nil {
		t.Fatalf("bounded report does not validate: %v", err)
	}
}

// TestBoundProvisionReport_RanksAndTruncatesOverBound pins the over-bound
// behavior: aggregate counts still describe every item, the kept prefix is
// ordered failed > action-needed > skipped > added/updated > unchanged with
// input order preserved inside a priority, the item list fits the byte bound,
// and the result validates.
func TestBoundProvisionReport_RanksAndTruncatesOverBound(t *testing.T) {
	long := strings.Repeat("x", 300)
	var items []appwire.ProvisionItemResult
	var wantFailed, wantActionNeeded, wantSkipped int
	for i := range 400 {
		var action appwire.ProvisionResultAction
		switch i % 3 {
		case 0:
			action = appwire.ProvisionResultFailed
			wantFailed++
		case 1:
			action = appwire.ProvisionResultActionNeeded
			wantActionNeeded++
		default:
			action = appwire.ProvisionResultSkipped
			wantSkipped++
		}
		items = append(items, provisionItem(fmt.Sprintf("item-%03d", i), action, long))
	}
	report := appwire.ProvisionReport{Items: items}

	got := BoundProvisionReport(report)
	if !got.ItemsTruncated {
		t.Fatal("an over-bound report was not marked truncated")
	}
	if len(got.Items) == 0 || len(got.Items) >= len(items) {
		t.Fatalf("truncated report kept %d of %d items, want a non-empty proper prefix", len(got.Items), len(items))
	}
	if got.Failed != wantFailed || got.ActionNeeded != wantActionNeeded || got.Skipped != wantSkipped {
		t.Fatalf("counts = failed %d action-needed %d skipped %d, want %d/%d/%d over all items",
			got.Failed, got.ActionNeeded, got.Skipped, wantFailed, wantActionNeeded, wantSkipped)
	}
	if size := provisionReportSize(&got); size > MaxProvisionReportBytes {
		t.Fatalf("bounded report is %d bytes, over the %d-byte bound", size, MaxProvisionReportBytes)
	}
	if err := validateProvisionReport("test", &got); err != nil {
		t.Fatalf("bounded report does not validate: %v", err)
	}

	// The kept prefix must be priority ordered, and inside one priority the
	// input order must survive.
	rank := map[appwire.ProvisionResultAction]int{
		appwire.ProvisionResultFailed:       0,
		appwire.ProvisionResultActionNeeded: 1,
		appwire.ProvisionResultSkipped:      2,
		appwire.ProvisionResultAdded:        3,
		appwire.ProvisionResultUpdated:      3,
		appwire.ProvisionResultUnchanged:    4,
	}
	lastRank := -1
	for i, item := range got.Items {
		itemRank := rank[item.Action]
		if itemRank < lastRank {
			t.Fatalf("item %d (%s) ranks after a lower-priority item", i, item.Action)
		}
		lastRank = itemRank
		if i > 0 && rank[got.Items[i-1].Action] == itemRank && got.Items[i-1].ID > item.ID {
			t.Fatalf("items %q and %q of one priority lost input order", got.Items[i-1].ID, item.ID)
		}
	}
}

// TestBoundProvisionReport_MakesInvalidUTF8Safe pins the store's encoding
// invariant: a report that would fail validation because of invalid bytes is
// repaired rather than written.
func TestBoundProvisionReport_MakesInvalidUTF8Safe(t *testing.T) {
	report := appwire.ProvisionReport{Items: []appwire.ProvisionItemResult{{
		ID:       "provider:a",
		Category: appwire.ProvisionCategoryProviders,
		Label:    "a",
		Action:   appwire.ProvisionResultFailed,
		Reason:   string([]byte{0xff, 0xfe, 'b', 'o', 'o', 'm'}),
	}}}
	got := BoundProvisionReport(report)
	for _, item := range got.Items {
		for field, value := range map[string]string{"id": item.ID, "label": item.Label, "reason": item.Reason, "instance": item.InstanceName} {
			if !utf8.ValidString(value) {
				t.Fatalf("bounded item %s is still invalid UTF-8", field)
			}
		}
	}
	if err := validateProvisionReport("test", &got); err != nil {
		t.Fatalf("repaired report does not validate: %v", err)
	}
}
