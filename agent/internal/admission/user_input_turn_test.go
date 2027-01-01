package admission

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func requireOrder(t *testing.T, text string, tokens ...string) {
	t.Helper()
	at := 0
	for _, token := range tokens {
		next := strings.Index(text[at:], token)
		if next < 0 {
			t.Fatalf("text %q lacks %q after offset %d", text, token, at)
		}
		at += next + len(token)
	}
}

// TestBuildUserInputMessageFlagsPersistedAttachmentNote: the stored-path
// note appended to an image-bearing input is session machinery, while the
// user's prose and the image itself are not.
func TestBuildUserInputMessageFlagsPersistedAttachmentNote(t *testing.T) {
	t.Parallel()
	images := []InputImage{{
		MediaType: "image/png",
		Data:      []byte{0x89, 0x50, 0x4e, 0x47},
		Name:      "shot.png",
		Path:      "/state/sessions/s1/attachments/abcdef0123456789-shot.png",
	}}
	msg := BuildUserInputMessage("what is in this picture?", images, nil)
	if len(msg.Content) != 3 {
		t.Fatalf("parts=%+v, want prose, image, note", msg.Content)
	}
	if msg.Content[0].Machinery {
		t.Fatal("user prose must not carry the machinery flag")
	}
	if msg.Content[2].Kind != llm.ContentText || !strings.Contains(msg.Content[2].Text, "shot.png") {
		t.Fatalf("note part=%+v, want the stored-path notification", msg.Content[2])
	}
	if !msg.Content[2].Machinery {
		t.Fatalf("stored-path note part must be flagged as machinery: %+v", msg.Content[2])
	}
}

func TestBuildSelectedUserInputMessageSelectionMarker(t *testing.T) {
	t.Parallel()
	msg := BuildSelectedUserInputMessage("", nil, nil, []string{"scope:beta", "scope:alpha"})
	if len(msg.Content) != 1 || msg.Content[0].Kind != llm.ContentText {
		t.Fatalf("selection-only content = %+v, want one text part", msg.Content)
	}
	requireOrder(t, msg.Text(), "scope:beta", "scope:alpha")

	withProse := BuildSelectedUserInputMessage("PLAIN_PROSE_719", nil, nil, []string{"scope:beta"})
	if len(withProse.Content) != 1 || withProse.Content[0].Text != "PLAIN_PROSE_719" {
		t.Fatalf("prose content = %+v, want the unchanged prose", withProse.Content)
	}
	withoutSelection := BuildSelectedUserInputMessage("PLAIN_PROSE_719", nil, nil, nil)
	if len(withoutSelection.Content) != 1 || withoutSelection.Content[0].Text != "PLAIN_PROSE_719" {
		t.Fatalf("selection-free content = %+v, want the unchanged prose", withoutSelection.Content)
	}
}

func TestBuildUserInputTurnSelectionPreservesOrderAndRecordIdentity(t *testing.T) {
	t.Parallel()
	t.Run("skill selection only", func(t *testing.T) {
		t.Parallel()
		skillInput := &schema.SkillInputRecord{
			OriginalText:  "ORIGINAL_PROSE_719",
			Names:         []string{"scope:beta", "scope:alpha", "scope:beta"},
			AtomicGroupID: "group-719",
		}
		turn := BuildUserInputTurn("", nil, nil, skillInput, nil, nil)
		if turn.Kind != schema.TurnUserInput {
			t.Fatalf("kind = %q, want user input", turn.Kind)
		}
		if turn.SkillState == nil || turn.SkillState.Input != skillInput {
			t.Fatalf("skill state = %+v, want the exact selection record", turn.SkillState)
		}
		if turn.CommandInput != nil {
			t.Fatalf("command input = %+v, want none", turn.CommandInput)
		}
		if len(turn.Message.Content) == 0 {
			t.Fatal("selection-only input produced no content part")
		}
		requireOrder(t, turn.Message.Text(), skillInput.Names...)
	})
	t.Run("prose with command bodies", func(t *testing.T) {
		t.Parallel()
		commandInput := &schema.CommandInputRecord{
			OriginalText: "ORIGINAL_COMMAND_PROSE_719",
			Names:        []string{"pkg:first", "pkg:second"},
		}
		bodies := []string{"BODY_FIRST_719", "   ", "BODY_SECOND_719"}
		turn := BuildUserInputTurn(commandInput.OriginalText, nil, nil, nil, commandInput, bodies)
		if turn.CommandInput != commandInput {
			t.Fatalf("command input = %+v, want the exact selection record", turn.CommandInput)
		}
		if turn.SkillState != nil {
			t.Fatalf("skill state = %+v, want none", turn.SkillState)
		}
		if len(turn.Message.Content) != 3 {
			t.Fatalf("content parts = %+v, want the original prose and two nonblank bodies", turn.Message.Content)
		}
		if turn.Message.Content[0].Text != commandInput.OriginalText {
			t.Fatalf("first part = %q, want the original prose", turn.Message.Content[0].Text)
		}
		requireOrder(t, turn.Message.Text(), commandInput.OriginalText, "BODY_FIRST_719", "BODY_SECOND_719")
	})
	t.Run("command selection only", func(t *testing.T) {
		t.Parallel()
		commandInput := &schema.CommandInputRecord{Names: []string{"pkg:gamma", "pkg:alpha"}}
		turn := BuildUserInputTurn("", nil, nil, nil, commandInput, []string{"  "})
		if turn.CommandInput != commandInput {
			t.Fatalf("command input = %+v, want the exact selection record", turn.CommandInput)
		}
		if strings.TrimSpace(turn.Message.Text()) == "" {
			t.Fatalf("content parts = %+v, want a non-empty selection marker", turn.Message.Content)
		}
		requireOrder(t, turn.Message.Text(), commandInput.Names...)
	})
	t.Run("skill marker precedes command bodies", func(t *testing.T) {
		t.Parallel()
		skillInput := &schema.SkillInputRecord{Names: []string{"probe"}}
		commandInput := &schema.CommandInputRecord{Names: []string{"pkg:probe"}}
		turn := BuildUserInputTurn("", nil, nil, skillInput, commandInput, []string{"BODY_PAIR_719"})
		if turn.SkillState == nil || turn.SkillState.Input != skillInput {
			t.Fatalf("skill state = %+v, want the exact selection record", turn.SkillState)
		}
		if turn.CommandInput != commandInput {
			t.Fatalf("command input = %+v, want the exact selection record", turn.CommandInput)
		}
		if len(turn.Message.Content) != 2 {
			t.Fatalf("content parts = %+v, want the skill marker and one command body", turn.Message.Content)
		}
		requireOrder(t, turn.Message.Text(), "probe", "BODY_PAIR_719")
	})
	t.Run("empty names selection still records skill state", func(t *testing.T) {
		t.Parallel()
		skillInput := &schema.SkillInputRecord{}
		turn := BuildUserInputTurn("PLAIN_PROSE_719", nil, nil, skillInput, nil, nil)
		if turn.SkillState == nil || turn.SkillState.Input != skillInput {
			t.Fatalf("skill state = %+v, want the exact selection record", turn.SkillState)
		}
		if len(turn.Message.Content) != 1 || turn.Message.Content[0].Text != "PLAIN_PROSE_719" {
			t.Fatalf("content = %+v, want the unchanged prose", turn.Message.Content)
		}
	})
}

func TestBuildUserInputTurnPreservesImagesAndFilesOrder(t *testing.T) {
	t.Parallel()
	images := []InputImage{
		{MediaType: "image/png", Data: []byte("IMG_FIRST_719"), Name: "first.png", Marker: 1, Path: "/uploads/first.png"},
		{MediaType: "image/jpeg", Data: []byte("IMG_SECOND_719"), Name: "second.jpg", Marker: 2, Path: "/uploads/second.jpg"},
	}
	files := []schema.AttachedFile{
		{Name: "notes.csv", MediaType: "text/csv", Size: 12, Marker: 3, Path: "/uploads/notes.csv"},
	}
	turn := BuildUserInputTurn("SEE_ATTACHMENTS_719", images, files, nil, nil, nil)
	if len(turn.Message.Content) != 4 {
		t.Fatalf("content parts = %+v, want prose, two images and the attachment note", turn.Message.Content)
	}
	if turn.Message.Content[0].Text != "SEE_ATTACHMENTS_719" {
		t.Fatalf("first part = %q, want the user prose", turn.Message.Content[0].Text)
	}
	for i, image := range images {
		part := turn.Message.Content[i+1]
		if part.Kind != llm.ContentImage || part.Image == nil || part.Image.MediaType != image.MediaType {
			t.Fatalf("image part %d = %+v, want %q", i, part, image.MediaType)
		}
		if !slices.Equal(part.Image.Data, image.Data) {
			t.Fatalf("image part %d data = %q, want %q", i, part.Image.Data, image.Data)
		}
		if &part.Image.Data[0] != &image.Data[0] {
			t.Fatalf("image part %d copied the bytes instead of sharing the input storage", i)
		}
	}
	note := turn.Message.Content[3]
	if note.Kind != llm.ContentText || !note.Machinery {
		t.Fatalf("attachment note part = %+v, want flagged machinery text", note)
	}
	requireOrder(t, note.Text, "first.png", "second.jpg", "notes.csv")
	for _, path := range []string{"/uploads/first.png", "/uploads/second.jpg", "/uploads/notes.csv"} {
		if !strings.Contains(note.Text, path) {
			t.Fatalf("attachment note = %q lacks path %q", note.Text, path)
		}
	}
}

func TestValidateScratchAttachments(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	regular := filepath.Join(dir, "upload.txt")
	if err := os.WriteFile(regular, []byte("bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "gone.txt")
	if err := ValidateScratchAttachments(nil); err != nil {
		t.Fatalf("no attachments: %v", err)
	}
	if err := ValidateScratchAttachments([]schema.AttachedFile{{Name: "no-path"}}); err != nil {
		t.Fatalf("pathless attachment: %v", err)
	}
	if err := ValidateScratchAttachments([]schema.AttachedFile{{Name: "upload.txt", Path: regular}}); err != nil {
		t.Fatalf("regular upload: %v", err)
	}

	err := ValidateScratchAttachments([]schema.AttachedFile{{Name: "gone.txt", Path: missing}})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing upload error = %v, want a not-exist error", err)
	}
	err = ValidateScratchAttachments([]schema.AttachedFile{{Name: "directory", Path: dir}})
	if err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory upload error = %v, want a non-regular refusal", err)
	}
	err = ValidateScratchAttachments([]schema.AttachedFile{{Name: "gone.txt", Path: missing}, {Name: "directory", Path: dir}})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing-first order error = %v, want the first attachment reported", err)
	}
	err = ValidateScratchAttachments([]schema.AttachedFile{{Name: "directory", Path: dir}, {Name: "gone.txt", Path: missing}})
	if err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory-first order error = %v, want the first attachment reported", err)
	}
}
