package admission

import (
	"math"
	"reflect"
	"slices"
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
	t.Run("files", func(t *testing.T) {
		t.Parallel()
		firstText := "Check (attached file 9: report.csv) via /one"
		secondText := "Compare (attached file 9: report.csv) and (attached file 9) via /two"
		extraText := "Draft (attached file 9: report.csv) /draft"
		oneOffset := composeUTF16Len("Check (attached file 9: report.csv) via ")
		twoOffset := composeUTF16Len("Compare (attached file 9: report.csv) and (attached file 9) via ")
		draftOffset := composeUTF16Len("Draft (attached file 9: report.csv) ")
		entries := []mutationstore.QueueEntry{
			{
				Files: []schema.AttachedFile{{Name: "report.csv", MediaType: "text/csv", Size: 6, SHA: "sha-one", Path: "/uploads/one.csv", Marker: 9}},
				Input: []appwire.InputItem{
					{Type: "text", Text: firstText, Mentions: []appwire.InputMention{{Kind: "command", Name: "one", Offset: oneOffset}}},
				},
			},
			{
				Files: []schema.AttachedFile{{Name: "report.csv", MediaType: "text/csv", Size: 7, SHA: "sha-two", Path: "/uploads/two.csv", Marker: 9}},
				Input: []appwire.InputItem{
					{Type: "text", Text: secondText, Mentions: []appwire.InputMention{{Kind: "command", Name: "two", Offset: twoOffset}}},
				},
			},
		}
		extra := []appwire.InputItem{
			{Type: "text", Text: extraText, Mentions: []appwire.InputMention{{Kind: "command", Name: "draft", Offset: draftOffset}}},
			{Type: "file", Name: "draft.csv", MediaType: "text/csv", Data: []byte("draft bytes"), Path: "/local/draft.csv", Metadata: map[string]string{"marker": "9", "source": "draft"}},
		}
		extraFiles := []schema.AttachedFile{{Name: "draft.csv", MediaType: "text/csv", Size: 11, SHA: "sha-draft", Path: "/uploads/draft.csv", Marker: 9}}

		result, combinedFiles := combineClientMutationInputsWithFiles(entries, extra, extraFiles)

		wantText := "Check (attached file 9: report.csv) via /one\n\nCompare (attached file 10: report.csv) and (attached file 10) via /two\n\nDraft (attached file 11: report.csv) /draft"
		if len(result) != 4 || result[0].Type != "text" || result[0].Text != wantText {
			t.Fatalf("result = %+v, want text %q", result, wantText)
		}
		wantMarkers := []string{"9", "10", "11"}
		for i, marker := range wantMarkers {
			item := result[1+i]
			if item.Type != "file" || item.Metadata["marker"] != marker {
				t.Errorf("file item %d = %+v, want marker %q", i, item, marker)
			}
		}
		if result[3].Name != "draft.csv" || result[3].Path != "" || len(result[3].Data) != 0 || result[3].Metadata["source"] != "draft" {
			t.Errorf("extra file item = %+v, want sanitized draft descriptor with its source metadata", result[3])
		}
		wantFiles := []schema.AttachedFile{
			{Name: "report.csv", MediaType: "text/csv", Size: 6, SHA: "sha-one", Path: "/uploads/one.csv", Marker: 9},
			{Name: "report.csv", MediaType: "text/csv", Size: 7, SHA: "sha-two", Path: "/uploads/two.csv", Marker: 10},
			{Name: "draft.csv", MediaType: "text/csv", Size: 11, SHA: "sha-draft", Path: "/uploads/draft.csv", Marker: 11},
		}
		if !reflect.DeepEqual(combinedFiles, wantFiles) {
			t.Fatalf("combined files = %+v, want %+v", combinedFiles, wantFiles)
		}
		if entries[1].Files[0].Marker != 9 {
			t.Fatalf("input attachment mutated by renumbering: %+v", entries[1].Files[0])
		}
		mentions := result[0].Mentions
		if len(mentions) != 3 {
			t.Fatalf("mentions = %+v, want 3", mentions)
		}
		u16 := utf16.Encode([]rune(wantText))
		for i, want := range []struct{ name, slice string }{{"one", "/one"}, {"two", "/two"}, {"draft", "/draft"}} {
			m := mentions[i]
			if m.Name != want.name {
				t.Errorf("mention %d name = %q, want %q", i, m.Name, want.name)
			}
			length := composeUTF16Len(want.slice)
			if m.Offset < 0 || m.Offset+length > len(u16) || string(utf16.Decode(u16[m.Offset:m.Offset+length])) != want.slice {
				t.Errorf("mention %d offset %d does not point at %q in %q", i, m.Offset, want.slice, wantText)
			}
		}
		if mentions[0].Offset != oneOffset {
			t.Errorf("unshifted mention offset = %d, want %d", mentions[0].Offset, oneOffset)
		}
		if want := composeUTF16Len(firstText) + 2 + twoOffset + 2; mentions[1].Offset != want {
			t.Errorf("renumbered mention offset = %d, want %d", mentions[1].Offset, want)
		}
		wantDraft := composeUTF16Len(firstText) + 2 + composeUTF16Len("Compare (attached file 10: report.csv) and (attached file 10) via /two") + 2 + draftOffset + 1
		if mentions[2].Offset != wantDraft {
			t.Errorf("draft mention offset = %d, want %d", mentions[2].Offset, wantDraft)
		}
	})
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

func TestCombineClientMutationInputsPreservesSelectionsAndMentions(t *testing.T) {
	t.Parallel()
	entries := []mutationstore.QueueEntry{
		{
			Input: []appwire.InputItem{
				{Type: "text", Text: "/same ", Mentions: []appwire.InputMention{{Kind: "command", Name: "same", Offset: 0}}},
				{Type: "text", Text: "😀 /same", Mentions: []appwire.InputMention{{Kind: "skill", Name: "same", Offset: 3}}},
				{Type: "image", MediaType: "image/png", Data: []byte{1}, Name: "first.png"},
				{Type: "skill", Name: "one"},
				{Type: "skill", Name: "two"},
				{Type: "command", Name: "same"},
			},
		},
		{
			Input: []appwire.InputItem{
				{Type: "text", Text: "   ", Mentions: []appwire.InputMention{{Kind: "skill", Name: "ghost", Offset: 0}}},
				{Type: "image", MediaType: "image/jpeg", Data: []byte{2}, Name: "second.jpg"},
				{Type: "skill", Name: "three"},
				{Type: "command", Name: "other"},
			},
		},
	}
	extra := []appwire.InputItem{
		{Type: "text", Text: " /tail", Mentions: []appwire.InputMention{{Kind: "skill", Name: "tail", Offset: 1}}},
		{Type: "skill", Name: "four"},
		{Type: "command", Name: "last"},
	}
	result, files := combineClientMutationInputsWithFiles(entries, extra, nil)
	if len(files) != 0 {
		t.Fatalf("files = %+v, want none", files)
	}
	const wantText = "/same 😀 /same\n\n /tail"
	if len(result) != 10 || result[0].Type != "text" || result[0].Text != wantText {
		t.Fatalf("result = %+v, want a text item %q and 9 images/selections", result, wantText)
	}
	wantMentions := []appwire.InputMention{
		{Kind: "command", Name: "same", Offset: 0},
		{Kind: "skill", Name: "same", Offset: 9},
		{Kind: "skill", Name: "tail", Offset: 17},
	}
	if !reflect.DeepEqual(result[0].Mentions, wantMentions) {
		t.Fatalf("mentions = %+v, want %+v", result[0].Mentions, wantMentions)
	}
	if result[1].Type != "image" || result[1].Name != "first.png" || result[2].Type != "image" || result[2].Name != "second.jpg" {
		t.Errorf("images = %+v, %+v, want first.png then second.jpg", result[1], result[2])
	}
	var skills, commands []string
	for _, item := range result[3:] {
		switch item.Type {
		case "skill":
			skills = append(skills, item.Name)
		case "command":
			commands = append(commands, item.Name)
		default:
			t.Errorf("unexpected item %+v after images", item)
		}
	}
	if !slices.Equal(skills, []string{"one", "two", "three", "four"}) {
		t.Errorf("skills = %v, want FIFO order across entries and extra", skills)
	}
	if !slices.Equal(commands, []string{"same", "other", "last"}) {
		t.Errorf("commands = %v, want FIFO order across entries and extra", commands)
	}
}

func TestPendingFileInputMetadataPairsDurableAttachments(t *testing.T) {
	t.Parallel()
	input := []appwire.InputItem{
		{Type: "text", Text: "hi"},
		{Type: "file", Name: "first.csv", Metadata: map[string]string{"marker": "1", "source": "client"}},
		{Type: "file", Name: "second.csv", Path: "/client/second.csv"},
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
	wantFirstMeta := map[string]string{"marker": "1", "source": "client", "size": "12", "sha": "sha-1"}
	if !reflect.DeepEqual(input[1].Metadata, wantFirstMeta) {
		t.Errorf("first file metadata = %+v, want %+v", input[1].Metadata, wantFirstMeta)
	}
	if input[2].Path != "/client/second.csv" {
		t.Errorf("second file path = %q, want the item's existing path kept", input[2].Path)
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
		{map[string]string{"marker": "x"}, 0},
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
