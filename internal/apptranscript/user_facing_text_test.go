package apptranscript

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// The agent attaches machinery notes for the model to user-input and
// steering messages as extra text parts — e.g. the image-attachment
// persistence note, wrapped as "<system-notification>…</system-notification>"
// by the agent's systemNotification helper and flagged on the part
// (llm.ContentPart.Machinery). Those parts must reach the model, but the
// live stream keeps them out of the user bubble, so the reload projection
// must not paste them back into a reloaded bubble either. Filtering matches
// the flag alone — never the text shape — so a user pasting the exact block
// verbatim keeps their own words.

// notificationNote mirrors the shape the agent's systemNotification helper
// produces for the image persistence note: one text part that is exactly the
// faux-XML block.
const notificationNote = "<system-notification>attachment screenshot.png saved to /state/sessions/s1/attachments/abcdef0123456789-screenshot.png; the model can read it back later with read_file</system-notification>"

func flaggedNotificationPart() llm.ContentPart {
	return llm.MachineryText(notificationNote)
}

func imageOnlyPlusNoteContent() []llm.ContentPart {
	return []llm.ContentPart{
		{Kind: llm.ContentImage, Image: &llm.ImageData{MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}}},
		flaggedNotificationPart(),
	}
}

// TestProjectTurnUserInputTextOmitsSystemNotificationParts: a user turn with
// prose, an image, and a flagged machinery note part projects Text == the
// prose.
func TestProjectTurnUserInputTextOmitsSystemNotificationParts(t *testing.T) {
	turn := schema.Turn{
		Kind: schema.TurnUserInput,
		Message: llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "What is in this picture?"},
				{Kind: llm.ContentImage, Image: &llm.ImageData{MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}}},
				flaggedNotificationPart(),
			},
		},
	}
	items, _ := ProjectTurnParts("turn_1", 0, turn, NewToolCallRegistry(), nil, nil)
	if len(items) != 1 {
		t.Fatalf("items=%+v, want 1 userMessage item", items)
	}
	if items[0].Type != "userMessage" {
		t.Fatalf("item type=%q, want userMessage", items[0].Type)
	}
	if got, want := items[0].Text, "What is in this picture?"; got != want {
		t.Fatalf("user message text=%q, want %q (flagged machinery part must not surface)", got, want)
	}
}

// TestProjectTurnSteeringTextOmitsSystemNotificationParts: a steering turn
// with prose and a flagged machinery note part projects Text == the prose.
func TestProjectTurnSteeringTextOmitsSystemNotificationParts(t *testing.T) {
	turn := schema.Turn{
		Kind: schema.TurnSteering,
		Message: llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "Please continue with the screenshot."},
				flaggedNotificationPart(),
			},
		},
	}
	items, _ := ProjectTurnParts("turn_1", 0, turn, NewToolCallRegistry(), nil, nil)
	if len(items) != 1 {
		t.Fatalf("items=%+v, want 1 steering item", items)
	}
	if items[0].Type != "steering" {
		t.Fatalf("item type=%q, want steering", items[0].Type)
	}
	if got, want := items[0].Text, "Please continue with the screenshot."; got != want {
		t.Fatalf("steering text=%q, want %q (flagged machinery part must not surface)", got, want)
	}
}

// TestProjectTurnUserInputKeepsTextMentioningSystemNotificationTags: an
// unflagged user message that merely mentions the tags inline is the user's
// own words and must survive the projection untouched.
func TestProjectTurnUserInputKeepsTextMentioningSystemNotificationTags(t *testing.T) {
	prose := "the transcript may contain <system-notification>blocks</system-notification> mid-sentence"
	turn := schema.Turn{
		Kind:    schema.TurnUserInput,
		Message: llm.User(prose),
	}
	items, _ := ProjectTurnParts("turn_1", 0, turn, NewToolCallRegistry(), nil, nil)
	if len(items) != 1 {
		t.Fatalf("items=%+v, want 1 userMessage item", items)
	}
	if got, want := items[0].Text, prose; got != want {
		t.Fatalf("user message text=%q, want the inline mention preserved verbatim %q", got, want)
	}
}

// TestProjectTurnUserInputImageOnlyWithNoteProjectsEmptyText: an image-only
// paste carries no user prose, so once the flagged machinery note is skipped
// the bubble is just the image — not a stray notification block.
func TestProjectTurnUserInputImageOnlyWithNoteProjectsEmptyText(t *testing.T) {
	turn := schema.Turn{
		Kind: schema.TurnUserInput,
		Message: llm.Message{
			Role:    llm.RoleUser,
			Content: imageOnlyPlusNoteContent(),
		},
	}
	items, _ := ProjectTurnParts("turn_1", 0, turn, NewToolCallRegistry(), nil, nil)
	if len(items) != 1 {
		t.Fatalf("items=%+v, want 1 userMessage item", items)
	}
	if items[0].Text != "" {
		t.Fatalf("user message text=%q, want empty (image-only turn; note must not surface)", items[0].Text)
	}
}

// TestProjectTurnSteeringFlaggedMachineryOnlyKeepsFullText: a steering turn
// whose only content is one flagged machinery block is a real production
// shape — the cancelled-callback-watches notice routes exactly that text to
// a session — and the live stream projects its text as-is, so reload must
// keep the item, not strip it to nothing. The stripped-empty fallback keeps
// the full text.
func TestProjectTurnSteeringFlaggedMachineryOnlyKeepsFullText(t *testing.T) {
	turn := schema.Turn{
		Kind: schema.TurnSteering,
		Message: llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentPart{flaggedNotificationPart()},
		},
	}
	items, _ := ProjectTurnParts("turn_1", 0, turn, NewToolCallRegistry(), nil, nil)
	if len(items) != 1 {
		t.Fatalf("items=%+v, want 1 steering item", items)
	}
	if got, want := items[0].Text, notificationNote; got != want {
		t.Fatalf("steering text=%q, want the full machinery block %q (flagged machinery-only steering must not vanish on reload)", got, want)
	}
}

// TestUserFacingTextForTurnKeepsVerbatimMachineryPasteWithImage: THE verbatim-paste
// gap. A user pasting the exact machinery block as their whole message, with
// an image attached, must keep their text — the block shape alone must never
// decide visibility, because the user's paste has the same shape as the
// session's own notes.
func TestUserFacingTextForTurnKeepsVerbatimMachineryPasteWithImage(t *testing.T) {
	msg := llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentPart{
			{Kind: llm.ContentImage, Image: &llm.ImageData{MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}}},
			{Kind: llm.ContentText, Text: notificationNote},
		},
	}
	if got, want := UserFacingTextForTurn(msg, false), notificationNote; got != want {
		t.Fatalf("UserFacingTextForTurn on a verbatim paste = %q, want the user's own block %q", got, want)
	}
}

// TestUserFacingTextForTurnKeepsVerbatimMachineryPasteWithoutImage: the lone-paste
// variant — one unflagged block part and nothing else — must also survive.
func TestUserFacingTextForTurnKeepsVerbatimMachineryPasteWithoutImage(t *testing.T) {
	msg := llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentPart{{Kind: llm.ContentText, Text: notificationNote}},
	}
	if got, want := UserFacingTextForTurn(msg, false), notificationNote; got != want {
		t.Fatalf("UserFacingTextForTurn on a lone paste = %q, want the user's own block %q", got, want)
	}
}

// TestUserFacingTextForTurnStripsFlaggedPartRegardlessOfShape: the flag alone
// decides. A flagged part whose text is not block-shaped still strips from
// user-facing text; an unflagged part with the same text would stay.
func TestUserFacingTextForTurnStripsFlaggedPartRegardlessOfShape(t *testing.T) {
	msg := llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "user prose"},
			llm.MachineryText("internal session note"),
		},
	}
	if got, want := UserFacingTextForTurn(msg, false), "user prose"; got != want {
		t.Fatalf("UserFacingTextForTurn = %q, want %q (the flagged part must strip on the flag alone)", got, want)
	}
}

// fileOnlyTurnContent mirrors a file-only composer turn: no prose and no
// inline image, just the flagged manifest the model reads.
func fileOnlyTurnContent() []llm.ContentPart {
	return []llm.ContentPart{flaggedNotificationPart()}
}

func turnFiles() []schema.AttachedFile {
	return []schema.AttachedFile{{
		Name:      "report.csv",
		MediaType: "text/csv",
		Size:      12,
		SHA:       "0123456789abcdef",
		Path:      "/state/scratch/uploads/report.csv",
		Marker:    1,
	}}
}

// TestUserFacingTextForTurnFileOnlyIsEmpty: a file-only turn projects no user
// text even though its only content part is machinery, because the files are
// the bubble.
func TestUserFacingTextForTurnFileOnlyIsEmpty(t *testing.T) {
	msg := llm.Message{Role: llm.RoleUser, Content: fileOnlyTurnContent()}
	if got := UserFacingTextForTurn(msg, true); got != "" {
		t.Fatalf("file-only user text = %q, want empty", got)
	}
	// Without files the same machinery-only message keeps its text, which is
	// what a cancelled-watches notice needs.
	if got := UserFacingTextForTurn(msg, false); got == "" {
		t.Fatal("machinery-only text without files must keep its text")
	}
}

// TestProjectTurnUserInputCarriesFiles: a recorded user turn's attachments
// project onto ThreadItem.Files with their marker, and the item's text stays
// empty for a file-only turn.
func TestProjectTurnUserInputCarriesFiles(t *testing.T) {
	turn := schema.Turn{
		Kind:    schema.TurnUserInput,
		Message: llm.Message{Role: llm.RoleUser, Content: fileOnlyTurnContent()},
		Files:   turnFiles(),
	}
	items, _ := ProjectTurnParts("turn_1", 0, turn, NewToolCallRegistry(), nil, nil)
	if len(items) != 1 {
		t.Fatalf("items=%+v, want 1 userMessage item", items)
	}
	if items[0].Text != "" {
		t.Errorf("user item text = %q, want empty for a file-only turn", items[0].Text)
	}
	if len(items[0].Files) != 1 || items[0].Files[0].Name != "report.csv" || items[0].Files[0].Marker != 1 {
		t.Fatalf("user item files = %+v, want the recorded upload", items[0].Files)
	}
	if items[0].Files[0].Path != "/state/scratch/uploads/report.csv" {
		t.Errorf("user item file path = %q, want the recorded path", items[0].Files[0].Path)
	}
}

// TestProjectTurnSteeringCarriesFiles: a recorded steering turn's attachments
// project onto ThreadItem.Files too.
func TestProjectTurnSteeringCarriesFiles(t *testing.T) {
	turn := schema.Turn{
		Kind:    schema.TurnSteering,
		Message: llm.Message{Role: llm.RoleUser, Content: fileOnlyTurnContent()},
		Files:   turnFiles(),
	}
	items, _ := ProjectTurnParts("turn_1", 0, turn, NewToolCallRegistry(), nil, nil)
	if len(items) != 1 || items[0].Type != "steering" {
		t.Fatalf("items=%+v, want 1 steering item", items)
	}
	if items[0].Text != "" {
		t.Errorf("steering item text = %q, want empty for a file-only turn", items[0].Text)
	}
	if len(items[0].Files) != 1 || items[0].Files[0].Marker != 1 {
		t.Fatalf("steering item files = %+v, want the recorded upload", items[0].Files)
	}
}

// TestMergeThreadItemsKeepsFilesWhenIncomingEmpty pins the merge rule: an
// empty incoming file list says nothing about the earlier item's attachments.
func TestMergeThreadItemsKeepsFilesWhenIncomingEmpty(t *testing.T) {
	existing := appwire.ThreadItem{Files: FilesFromTurn(turnFiles())}
	merged := MergeThreadItems(existing, appwire.ThreadItem{Text: "later"})
	if len(merged.Files) != 1 || merged.Files[0].Name != "report.csv" {
		t.Fatalf("merged files = %+v, want the earlier attachment kept", merged.Files)
	}
	incoming := appwire.ThreadItem{Files: []appwire.AttachedFile{{Name: "newer.csv"}}}
	merged = MergeThreadItems(existing, incoming)
	if len(merged.Files) != 1 || merged.Files[0].Name != "newer.csv" {
		t.Fatalf("merged files = %+v, want the later attachment", merged.Files)
	}
}

func TestProjectTurnTextOmitsSystemNotificationParts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     schema.TurnKind
		content  []llm.ContentPart
		wantType string
		wantText string
	}{
		{
			name: "user_input",
			kind: schema.TurnUserInput,
			content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "What is in this picture?"},
				{Kind: llm.ContentImage, Image: &llm.ImageData{MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}}},
				flaggedNotificationPart(),
			},
			wantType: "userMessage",
			wantText: "What is in this picture?",
		},
		{
			name: "steering",
			kind: schema.TurnSteering,
			content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "Please continue with the screenshot."},
				flaggedNotificationPart(),
			},
			wantType: "steering",
			wantText: "Please continue with the screenshot.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := schema.Turn{
				Kind:    tc.kind,
				Message: llm.Message{Role: llm.RoleUser, Content: tc.content},
			}
			items, _ := ProjectTurnParts("turn_1", 0, turn, NewToolCallRegistry(), nil, nil)
			if len(items) != 1 {
				t.Fatalf("items=%+v, want 1 %s item", items, tc.wantType)
			}
			if items[0].Type != tc.wantType {
				t.Fatalf("item type=%q, want %q", items[0].Type, tc.wantType)
			}
			if items[0].Text != tc.wantText {
				t.Fatalf("%s text=%q, want %q (flagged machinery part must not surface)", tc.wantType, items[0].Text, tc.wantText)
			}
		})
	}
}

func TestUserFacingTextForTurnKeepsVerbatimMachineryPaste(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content []llm.ContentPart
	}{
		{
			name: "with_image",
			content: []llm.ContentPart{
				{Kind: llm.ContentImage, Image: &llm.ImageData{MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}}},
				{Kind: llm.ContentText, Text: notificationNote},
			},
		},
		{
			name:    "without_image",
			content: []llm.ContentPart{{Kind: llm.ContentText, Text: notificationNote}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := llm.Message{Role: llm.RoleUser, Content: tc.content}
			if got := UserFacingTextForTurn(msg, false); got != notificationNote {
				t.Fatalf("UserFacingTextForTurn on a verbatim paste = %q, want the user's own block %q", got, notificationNote)
			}
		})
	}
}

func TestProjectTurnCarriesFiles(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     schema.TurnKind
		wantType string
	}{
		{name: "user_input", kind: schema.TurnUserInput, wantType: "userMessage"},
		{name: "steering", kind: schema.TurnSteering, wantType: "steering"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := schema.Turn{
				Kind:    tc.kind,
				Message: llm.Message{Role: llm.RoleUser, Content: fileOnlyTurnContent()},
				Files:   turnFiles(),
			}
			items, _ := ProjectTurnParts("turn_1", 0, turn, NewToolCallRegistry(), nil, nil)
			if len(items) != 1 || items[0].Type != tc.wantType {
				t.Fatalf("items=%+v, want 1 %s item", items, tc.wantType)
			}
			if items[0].Text != "" {
				t.Errorf("%s item text = %q, want empty for a file-only turn", tc.wantType, items[0].Text)
			}
			if len(items[0].Files) != 1 || items[0].Files[0].Name != "report.csv" || items[0].Files[0].Marker != 1 {
				t.Fatalf("%s item files = %+v, want the recorded upload", tc.wantType, items[0].Files)
			}
			if items[0].Files[0].Path != "/state/scratch/uploads/report.csv" {
				t.Errorf("%s item file path = %q, want the recorded path", tc.wantType, items[0].Files[0].Path)
			}
		})
	}
}
