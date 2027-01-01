package admission

import (
	"math"
	"reflect"
	"strconv"
	"testing"
	"unicode/utf16"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func composeUTF16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func TestCombineClientMutationInputs(t *testing.T) {
	t.Parallel()
	t.Run("entries only", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{{Type: "text", Text: "msg1"}}},
			{Input: []appwire.InputItem{{Type: "text", Text: "msg2"}}},
		}
		result, _ := combineClientMutationInputsWithFiles(entries, nil, nil)
		if len(result) != 1 {
			t.Fatalf("expected 1 combined text item, got %d items", len(result))
		}
		if result[0].Type != "text" {
			t.Fatalf("type = %q", result[0].Type)
		}
		if result[0].Text != "msg1\n\nmsg2" {
			t.Fatalf("text = %q, want 'msg1\\n\\nmsg2'", result[0].Text)
		}
	})
	t.Run("extra only", func(t *testing.T) {
		extra := []appwire.InputItem{{Type: "text", Text: "extra msg"}}
		result, _ := combineClientMutationInputsWithFiles(nil, extra, nil)
		if len(result) != 1 {
			t.Fatalf("expected 1 item, got %d", len(result))
		}
		if result[0].Text != "extra msg" {
			t.Fatalf("text = %q", result[0].Text)
		}
	})
	t.Run("entries and extra", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{{Type: "text", Text: "queued"}}},
		}
		extra := []appwire.InputItem{{Type: "text", Text: "steered"}}
		result, _ := combineClientMutationInputsWithFiles(entries, extra, nil)
		if len(result) != 1 {
			t.Fatalf("expected 1 combined item, got %d", len(result))
		}
		if result[0].Text != "queued\n\nsteered" {
			t.Fatalf("text = %q, want 'queued\\n\\nsteered'", result[0].Text)
		}
	})
	t.Run("with images", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{
				{Type: "text", Text: "msg"},
				{Type: "image", MediaType: "image/png", Data: []byte("img1"), Name: "a.png"},
			}},
		}
		extra := []appwire.InputItem{
			{Type: "image", MediaType: "image/jpeg", Data: []byte("img2"), Name: "b.jpg"},
		}
		result, _ := combineClientMutationInputsWithFiles(entries, extra, nil)
		// Should have 1 text + 2 images
		if len(result) != 3 {
			t.Fatalf("expected 3 items (1 text + 2 images), got %d", len(result))
		}
		if result[0].Type != "text" {
			t.Fatalf("first item should be text")
		}
		if result[1].Type != "image" || result[2].Type != "image" {
			t.Fatalf("expected images at positions 1 and 2")
		}
	})
	t.Run("whitespace-only text skipped", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{{Type: "text", Text: "   "}}},
			{Input: []appwire.InputItem{{Type: "text", Text: "real msg"}}},
		}
		result, _ := combineClientMutationInputsWithFiles(entries, nil, nil)
		if len(result) != 1 {
			t.Fatalf("expected 1 item, got %d", len(result))
		}
		if result[0].Text != "real msg" {
			t.Fatalf("text = %q, want 'real msg'", result[0].Text)
		}
	})
	t.Run("empty all", func(t *testing.T) {
		result, files := combineClientMutationInputsWithFiles(nil, nil, nil)
		if len(result) != 0 {
			t.Fatalf("expected 0 items, got %d", len(result))
		}
		if len(files) != 0 {
			t.Fatalf("expected no files, got %d", len(files))
		}
	})
}

func TestCombineClientMutationInputsRenumbersCollidingAttachmentMarkers(t *testing.T) {
	t.Parallel()
	t.Run("images", func(t *testing.T) {
		t.Parallel()
		firstText := "See (attached image 9: a.png)"
		secondText := "Also (attached image 9: b.png) /go"
		firstImage := appwire.InputItem{Type: "image", MediaType: "image/png", Data: []byte("a"), Name: "a.png", Metadata: map[string]string{"marker": "9", "source": "client"}}
		secondImage := appwire.InputItem{Type: "image", MediaType: "image/jpeg", Data: []byte("b"), Name: "b.png", Metadata: map[string]string{"marker": "9"}}
		goOffset := composeUTF16Len("Also (attached image 9: b.png) ")
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{{Type: "text", Text: firstText}, firstImage}},
			{
				Files: []schema.AttachedFile{{Name: "notes.txt", MediaType: "text/plain", Marker: 2}},
				Input: []appwire.InputItem{
					{Type: "text", Text: secondText, Mentions: []appwire.InputMention{{Kind: "command", Name: "go", Offset: goOffset}}},
					secondImage,
					{Type: "skill", Name: "probe"},
					{Type: "command", Name: "go"},
				},
			},
		}
		result, combinedFiles := combineClientMutationInputsWithFiles(entries, nil, nil)
		wantText := "See (attached image 9: a.png)\n\nAlso (attached image 10: b.png) /go"
		if len(result) != 6 {
			t.Fatalf("result = %+v, want 6 items", result)
		}
		if result[0].Type != "text" || result[0].Text != wantText {
			t.Fatalf("combined text = %q, want %q", result[0].Text, wantText)
		}
		if result[1].Type != "image" || result[1].Name != "a.png" || result[1].Metadata["marker"] != "9" || len(result[1].Metadata) != 1 {
			t.Errorf("first image = %+v, want marker-only metadata", result[1])
		}
		if result[2].Type != "image" || result[2].Name != "b.png" || result[2].Metadata["marker"] != "10" {
			t.Errorf("second image = %+v, want renumbered marker 10", result[2])
		}
		if result[3].Type != "skill" || result[3].Name != "probe" {
			t.Errorf("skill item = %+v", result[3])
		}
		if result[4].Type != "command" || result[4].Name != "go" {
			t.Errorf("command item = %+v", result[4])
		}
		if result[5].Type != "file" || result[5].Name != "notes.txt" || result[5].Metadata["marker"] != "2" {
			t.Errorf("file item = %+v", result[5])
		}
		if len(combinedFiles) != 1 || combinedFiles[0].Marker != 2 {
			t.Fatalf("combined files = %+v, want notes.txt with marker 2", combinedFiles)
		}
		mentions := result[0].Mentions
		if len(mentions) != 1 {
			t.Fatalf("mentions = %+v, want 1", mentions)
		}
		u16 := utf16.Encode([]rune(wantText))
		m := mentions[0]
		if m.Offset+3 > len(u16) || string(utf16.Decode(u16[m.Offset:m.Offset+3])) != "/go" {
			t.Errorf("mention offset %d does not point at /go in %q", m.Offset, wantText)
		}
		if want := composeUTF16Len(firstText) + 2 + goOffset + 1; m.Offset != want {
			t.Errorf("mention offset = %d, want %d", m.Offset, want)
		}
	})
}

func TestCombineClientMutationInputsMaxIntMarkerCollision(t *testing.T) {
	t.Parallel()
	maxInt := int(math.MaxInt)
	marker := strconv.Itoa(maxInt)
	overflowed := strconv.Itoa(maxInt + 1)
	entries := []mutationstore.QueueEntry{
		{Input: []appwire.InputItem{
			{Type: "text", Text: "first"},
			{Type: "image", MediaType: "image/png", Data: []byte("first"), Name: "a.png", Metadata: map[string]string{"marker": marker}},
		}},
		{Input: []appwire.InputItem{
			{Type: "text", Text: "second (attached image " + marker + ": b.png)"},
			{Type: "image", MediaType: "image/png", Data: []byte("second"), Name: "b.png", Metadata: map[string]string{"marker": marker}},
		}},
	}
	result, _ := combineClientMutationInputsWithFiles(entries, nil, nil)
	if len(result) != 3 {
		t.Fatalf("result = %+v, want one text item and two images", result)
	}
	if got := result[1].Metadata["marker"]; got != marker {
		t.Fatalf("first image marker = %q, want %q", got, marker)
	}
	if got, ok := result[2].Metadata["marker"]; ok {
		t.Fatalf("second image marker metadata = %q, want none for a non-positive allocated marker", got)
	}
	wantText := "first\n\nsecond (attached image " + overflowed + ": b.png)"
	if result[0].Text != wantText {
		t.Fatalf("combined text = %q, want %q", result[0].Text, wantText)
	}
}

func TestPendingFileInputMetadataPairsDurableAttachments(t *testing.T) {
	t.Parallel()
	input := []appwire.InputItem{
		{Type: "text", Text: "hi"},
		{Type: "file", Name: "first.csv", Metadata: map[string]string{"marker": "1"}},
		{Type: "file", Name: "second.csv"},
		{Type: "file", Name: "third.csv"},
	}
	files := []schema.AttachedFile{
		{Name: "first.csv", Size: 12, SHA: "sha-1", Path: "/uploads/first.csv", Marker: 1},
		{Name: "second.csv", Size: 0},
	}
	PendingFileInputMetadata(input, files)
	if input[0].Type != "text" || input[0].Text != "hi" || input[0].Path != "" || input[0].Metadata != nil {
		t.Errorf("non-file item changed: %+v", input[0])
	}
	if input[1].Path != "/uploads/first.csv" {
		t.Errorf("first file path = %q, want /uploads/first.csv", input[1].Path)
	}
	wantFirstMeta := map[string]string{"marker": "1", "size": "12", "sha": "sha-1"}
	if !reflect.DeepEqual(input[1].Metadata, wantFirstMeta) {
		t.Errorf("first file metadata = %+v, want %+v", input[1].Metadata, wantFirstMeta)
	}
	if input[2].Path != "" {
		t.Errorf("second file path = %q, want empty when the durable attachment has no path", input[2].Path)
	}
	wantSecondMeta := map[string]string{"size": "0"}
	if !reflect.DeepEqual(input[2].Metadata, wantSecondMeta) {
		t.Errorf("second file metadata = %+v, want %+v", input[2].Metadata, wantSecondMeta)
	}
	if input[3].Path != "" || input[3].Metadata != nil {
		t.Errorf("file item past the durable attachments changed: %+v", input[3])
	}
}

func TestClientMutationFileInputItemsDescribesAttachments(t *testing.T) {
	t.Parallel()
	if items := ClientMutationFileInputItems(nil); items != nil {
		t.Fatalf("no files = %+v, want nil", items)
	}
	items := ClientMutationFileInputItems([]schema.AttachedFile{
		{Name: "plain.txt", MediaType: "text/plain", Path: "/uploads/plain.txt", SHA: "sha", Size: 9},
		{Name: "pic.png", MediaType: "image/png", Marker: 5, Path: "/uploads/pic.png", SHA: "sha2", Size: 8},
	})
	want := []appwire.InputItem{
		{Type: "file", Name: "plain.txt", MediaType: "text/plain"},
		{Type: "file", Name: "pic.png", MediaType: "image/png", Metadata: map[string]string{"marker": "5"}},
	}
	if !reflect.DeepEqual(items, want) {
		t.Fatalf("file items = %+v, want %+v", items, want)
	}
	for i, tc := range []struct {
		metadata map[string]string
		want     int
	}{
		{map[string]string{"marker": "7"}, 7},
		{nil, 0},
	} {
		if got := AttachmentMarker(tc.metadata); got != tc.want {
			t.Errorf("case %d: AttachmentMarker(%+v) = %d, want %d", i, tc.metadata, got, tc.want)
		}
	}
}

func TestUserInputFilesFromAttachments(t *testing.T) {
	t.Parallel()
	if got := UserInputFilesFromAttachments(nil); got != nil {
		t.Fatalf("no files = %+v, want nil", got)
	}
	got := UserInputFilesFromAttachments([]schema.AttachedFile{
		{Name: "a.csv", MediaType: "text/csv", Size: 12, SHA: "sha", Path: "/uploads/a.csv", Marker: 2},
	})
	want := []events.UserInputFile{
		{Name: "a.csv", MediaType: "text/csv", Size: 12, SHA: "sha", Path: "/uploads/a.csv", Marker: 2},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("user input files = %+v, want %+v", got, want)
	}
}
