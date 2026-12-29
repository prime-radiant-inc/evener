package agent

import "testing"

func TestMediaReplayDocumentOmissionRollbackAndPromotion(t *testing.T) {
	t.Parallel()
	var replay mediaReplay

	replay.suppressDocuments([]string{"call-rejected"})
	replay.speculateDocuments([]string{"call-pending"})
	suppressed := replay.suppressedDocuments()
	if _, ok := suppressed["call-rejected"]; !ok {
		t.Fatal("a named document rejection is not omitted")
	}
	if _, ok := suppressed["call-pending"]; !ok {
		t.Fatal("a tentative document omission is not omitted")
	}
	replay.suppressDocuments([]string{"call-later"})
	if _, ok := suppressed["call-later"]; ok {
		t.Fatal("a request snapshot changed after later suppression")
	}

	replay.rollbackSpeculatedDocuments()
	suppressed = replay.suppressedDocuments()
	if _, ok := suppressed["call-rejected"]; !ok {
		t.Fatal("rollback dropped a named document rejection")
	}
	if _, ok := suppressed["call-pending"]; ok {
		t.Fatal("rollback kept a tentative document omission")
	}

	replay.speculateDocuments([]string{"call-promoted"})
	replay.commitSpeculatedDocuments()
	replay.rollbackSpeculatedDocuments()
	suppressed = replay.suppressedDocuments()
	if _, ok := suppressed["call-promoted"]; !ok {
		t.Fatal("commit did not promote the tentative omission")
	}
}

func TestMediaReplayNativeImageRejectionIsModelSpecific(t *testing.T) {
	t.Parallel()
	var replay mediaReplay
	key, latched := replay.latchNativeImageUnsupported(" anthropic ", "claude-a ")
	if !latched || key != (nativeImageUnsupportedKey{Provider: "anthropic", Model: "claude-a"}) {
		t.Fatalf("latch = (%v, %v), want normalized key and newly latched", key, latched)
	}
	if _, again := replay.latchNativeImageUnsupported("anthropic", "claude-a"); again {
		t.Fatal("an already latched model reported a new latch")
	}
	if !replay.isNativeImageUnsupportedFor("anthropic", "claude-a") {
		t.Fatal("the rejected model was not latched")
	}
	if replay.isNativeImageUnsupportedFor("anthropic", "claude-b") ||
		replay.isNativeImageUnsupportedFor("other", "claude-a") ||
		replay.isNativeImageUnsupportedFor("", "") {
		t.Fatal("the rejection leaked to another model or provider")
	}
	if _, latched := replay.latchNativeImageUnsupported("", "claude-a"); latched {
		t.Fatal("an empty provider latched")
	}
	if _, latched := replay.latchNativeImageUnsupported("anthropic", " "); latched {
		t.Fatal("an empty model latched")
	}
}

func TestMediaReplayUserAndToolImageDecisionsStayDistinct(t *testing.T) {
	t.Parallel()
	var replay mediaReplay
	toolKey := nativeImageUnsupportedKey{Provider: "anthropic", Model: "claude-tool"}
	userKey := nativeImageUnsupportedKey{Provider: "anthropic", Model: "claude-user"}

	replay.latchNativeImageUnsupported(toolKey.Provider, toolKey.Model)
	if replay.userImagesRejected(toolKey) {
		t.Fatal("a tool-image rejection marked user images rejected")
	}
	replay.rejectUserImages(userKey)
	if !replay.userImagesRejected(userKey) {
		t.Fatal("the user-image rejection was not recorded")
	}
	if replay.userImagesRejected(toolKey) || replay.userImagesRejected(nativeImageUnsupportedKey{Provider: "anthropic", Model: "claude-other"}) {
		t.Fatal("the user-image rejection was not model-specific")
	}
	if replay.isNativeImageUnsupportedFor(userKey.Provider, userKey.Model) {
		t.Fatal("a user-image rejection latched tool images unsupported")
	}
}

func TestMediaReplayEvictedAndDescribedToolImagesStayDistinct(t *testing.T) {
	t.Parallel()
	var replay mediaReplay

	replay.evictImages([]string{"call-evicted"})
	replay.markToolResultImageDescribed("call-described")
	replay.markToolResultImageDescribed("")
	evicted := replay.evictedImages()
	if _, ok := evicted["call-evicted"]; !ok {
		t.Fatal("the evicted tool image was not recorded")
	}
	if _, ok := evicted["call-described"]; ok {
		t.Fatal("a described tool image was recorded as evicted")
	}
	replay.evictImages([]string{"call-later"})
	if _, ok := evicted["call-later"]; ok {
		t.Fatal("an eviction snapshot changed after a later eviction")
	}
	if replay.isToolResultImageDescribed("call-evicted") {
		t.Fatal("an evicted tool image was marked described")
	}
	if !replay.isToolResultImageDescribed("call-described") {
		t.Fatal("the described tool image was not recorded")
	}
	if replay.isToolResultImageDescribed("") {
		t.Fatal("an empty call ID was reported as described")
	}
	if suppressed := replay.suppressedDocuments(); len(suppressed) != 0 {
		t.Fatal("tool image decisions suppressed a document")
	}
}
