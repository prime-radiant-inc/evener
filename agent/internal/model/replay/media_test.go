package replay

import "testing"

func TestMediaReplayDocumentOmissionRollbackAndPromotion(t *testing.T) {
	t.Parallel()
	var replay Media

	replay.SuppressDocuments([]string{"call-rejected"})
	replay.SpeculateDocuments([]string{"call-pending"})
	suppressed := replay.SuppressedDocuments()
	if _, ok := suppressed["call-rejected"]; !ok {
		t.Fatal("a named document rejection is not omitted")
	}
	if _, ok := suppressed["call-pending"]; !ok {
		t.Fatal("a tentative document omission is not omitted")
	}
	replay.SuppressDocuments([]string{"call-later"})
	if _, ok := suppressed["call-later"]; ok {
		t.Fatal("a request snapshot changed after later suppression")
	}

	replay.RollbackSpeculatedDocuments()
	suppressed = replay.SuppressedDocuments()
	if _, ok := suppressed["call-rejected"]; !ok {
		t.Fatal("rollback dropped a named document rejection")
	}
	if _, ok := suppressed["call-pending"]; ok {
		t.Fatal("rollback kept a tentative document omission")
	}

	replay.SpeculateDocuments([]string{"call-promoted"})
	replay.CommitSpeculatedDocuments()
	replay.RollbackSpeculatedDocuments()
	suppressed = replay.SuppressedDocuments()
	if _, ok := suppressed["call-promoted"]; !ok {
		t.Fatal("commit did not promote the tentative omission")
	}
}

func TestMediaReplayNativeImageRejectionIsModelSpecific(t *testing.T) {
	t.Parallel()
	var replay Media
	key, latched := replay.LatchNativeImageUnsupported(" anthropic ", "claude-a ")
	if !latched || key != (NativeImageUnsupportedKey{Provider: "anthropic", Model: "claude-a"}) {
		t.Fatalf("latch = (%v, %v), want normalized key and newly latched", key, latched)
	}
	if _, again := replay.LatchNativeImageUnsupported("anthropic", "claude-a"); again {
		t.Fatal("an already latched model reported a new latch")
	}
	if !replay.IsNativeImageUnsupportedFor("anthropic", "claude-a") {
		t.Fatal("the rejected model was not latched")
	}
	if replay.IsNativeImageUnsupportedFor("anthropic", "claude-b") ||
		replay.IsNativeImageUnsupportedFor("other", "claude-a") ||
		replay.IsNativeImageUnsupportedFor("", "") {
		t.Fatal("the rejection leaked to another model or provider")
	}
	if _, latched := replay.LatchNativeImageUnsupported("", "claude-a"); latched {
		t.Fatal("an empty provider latched")
	}
	if _, latched := replay.LatchNativeImageUnsupported("anthropic", " "); latched {
		t.Fatal("an empty model latched")
	}
}

func TestMediaReplayUserAndToolImageDecisionsStayDistinct(t *testing.T) {
	t.Parallel()
	var replay Media
	toolKey := NativeImageUnsupportedKey{Provider: "anthropic", Model: "claude-tool"}
	userKey := NativeImageUnsupportedKey{Provider: "anthropic", Model: "claude-user"}

	replay.LatchNativeImageUnsupported(toolKey.Provider, toolKey.Model)
	if replay.UserImagesRejected(toolKey) {
		t.Fatal("a tool-image rejection marked user images rejected")
	}
	replay.RejectUserImages(userKey)
	if !replay.UserImagesRejected(userKey) {
		t.Fatal("the user-image rejection was not recorded")
	}
	if replay.UserImagesRejected(toolKey) || replay.UserImagesRejected(NativeImageUnsupportedKey{Provider: "anthropic", Model: "claude-other"}) {
		t.Fatal("the user-image rejection was not model-specific")
	}
	if replay.IsNativeImageUnsupportedFor(userKey.Provider, userKey.Model) {
		t.Fatal("a user-image rejection latched tool images unsupported")
	}
}

func TestMediaReplayEvictedAndDescribedToolImagesStayDistinct(t *testing.T) {
	t.Parallel()
	var replay Media

	replay.EvictImages([]string{"call-evicted"})
	replay.MarkToolResultImageDescribed("call-described")
	replay.MarkToolResultImageDescribed("")
	evicted := replay.EvictedImages()
	if _, ok := evicted["call-evicted"]; !ok {
		t.Fatal("the evicted tool image was not recorded")
	}
	if _, ok := evicted["call-described"]; ok {
		t.Fatal("a described tool image was recorded as evicted")
	}
	replay.EvictImages([]string{"call-later"})
	if _, ok := evicted["call-later"]; ok {
		t.Fatal("an eviction snapshot changed after a later eviction")
	}
	if replay.IsToolResultImageDescribed("call-evicted") {
		t.Fatal("an evicted tool image was marked described")
	}
	if !replay.IsToolResultImageDescribed("call-described") {
		t.Fatal("the described tool image was not recorded")
	}
	if replay.IsToolResultImageDescribed("") {
		t.Fatal("an empty call ID was reported as described")
	}
	if suppressed := replay.SuppressedDocuments(); len(suppressed) != 0 {
		t.Fatal("tool image decisions suppressed a document")
	}
}
