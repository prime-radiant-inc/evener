package appitempaging

import (
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestBoundHistoryItemsKeepsItemsWithinBudget(t *testing.T) {
	candidates := []TranscriptItemCandidate{
		{Item: appwire.ThreadItem{Type: "assistant", ID: "first", Text: "hello"}, Position: appwire.ThreadItemPosition{Entry: 1, Item: 0}},
		{Item: appwire.ThreadItem{Type: "assistant", ID: "second", Text: "world"}, Position: appwire.ThreadItemPosition{Entry: 1, Item: 1}},
	}
	items, remaining, err := BoundHistoryItems(candidates)
	if err != nil {
		t.Fatalf("BoundHistoryItems: %v", err)
	}
	if len(items) != 2 || len(remaining) != 0 {
		t.Fatalf("items=%d remaining=%d, want 2 and 0", len(items), len(remaining))
	}
}

func TestBoundHistoryItemsKeepsFirstItemOverBudget(t *testing.T) {
	oversized := strings.Repeat("x", HistoryItemsFetchBytes+1)
	candidates := []TranscriptItemCandidate{
		{Item: appwire.ThreadItem{Type: "assistant", ID: "first", Text: oversized}, Position: appwire.ThreadItemPosition{Entry: 1, Item: 0}},
		{Item: appwire.ThreadItem{Type: "assistant", ID: "second", Text: "small"}, Position: appwire.ThreadItemPosition{Entry: 1, Item: 1}},
	}
	items, remaining, err := BoundHistoryItems(candidates)
	if err != nil {
		t.Fatalf("BoundHistoryItems: %v", err)
	}
	if len(items) != 1 || items[0].ID != "first" {
		t.Fatalf("items=%v, want only the first item", items)
	}
	if len(remaining) != 1 || remaining[0] != candidates[1].Position {
		t.Fatalf("remaining=%v, want only the second position", remaining)
	}
}
