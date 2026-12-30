package apptranscript

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestMergeThreadItemsAuthorshipPrecedence(t *testing.T) {
	t.Parallel()
	known := &appwire.TranscriptAuthorship{Author: appwire.TranscriptAuthor{Kind: appwire.TranscriptAuthorAgent, SessionRef: "local:origin"}, Inherited: true}
	replacement := &appwire.TranscriptAuthorship{Author: appwire.TranscriptAuthor{Kind: appwire.TranscriptAuthorAgent, SessionRef: "local:other"}}
	unknown := &appwire.TranscriptAuthorship{Author: appwire.TranscriptAuthor{Kind: appwire.TranscriptAuthorUnknown}}
	for _, tc := range []struct {
		name                     string
		existing, incoming, want *appwire.TranscriptAuthorship
	}{
		{name: "omitted preserves known", existing: known, want: known},
		{name: "explicit author wins", existing: known, incoming: replacement, want: replacement},
		{name: "explicit unknown wins", existing: known, incoming: unknown, want: unknown},
		{name: "omitted preserves unknown", existing: unknown, want: unknown},
		{name: "absent stays absent"},
		{name: "incoming supplies author", incoming: replacement, want: replacement},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := appwire.ThreadItem{Type: "commandExecution", CallID: "call_tool", Authorship: tc.existing, Status: appwire.TurnStatusInProgress}
			incoming := appwire.ThreadItem{Type: "commandExecution", CallID: "call_tool", Authorship: tc.incoming, Status: appwire.TurnStatusCompleted}
			merged := MergeThreadItems(existing, incoming)
			if merged.Status != appwire.TurnStatusCompleted || !reflect.DeepEqual(merged.Authorship, tc.want) {
				t.Errorf("merged status=%s authorship=%+v, want completed with %+v", merged.Status, merged.Authorship, tc.want)
			}
		})
	}
}

// Output images: see appwire.MergeOutputImages; input images: see appwire.MergeInputImages.
func TestMergeCallsTheSharedOutputImageRule(t *testing.T) {
	existing := appwire.ThreadItem{
		ID:           "item_1",
		OutputImages: []appwire.OutputImage{{Name: "shot.png", SHA: "abc"}},
	}

	removed := MergeThreadItems(existing, appwire.ThreadItem{ID: "item_1", OutputImages: []appwire.OutputImage{}})
	if removed.OutputImages == nil || len(removed.OutputImages) != 0 {
		t.Fatalf("merged OutputImages=%+v, want the later item's explicit empty list", removed.OutputImages)
	}

	unsaid := MergeThreadItems(existing, appwire.ThreadItem{ID: "item_1"})
	if len(unsaid.OutputImages) != 1 {
		t.Fatalf("merged OutputImages=%+v, want the earlier item's own kept", unsaid.OutputImages)
	}

	// Input images: see appwire.MergeInputImages (omitempty, nothing removes them).
	withInput := appwire.ThreadItem{ID: "item_1", Images: []appwire.InputItem{{Type: "image", Name: "in.png"}}}
	merged := MergeThreadItems(withInput, appwire.ThreadItem{ID: "item_1", Images: []appwire.InputItem{}})
	if len(merged.Images) != 1 {
		t.Fatalf("merged Images=%+v, want the earlier item's own kept", merged.Images)
	}
}
