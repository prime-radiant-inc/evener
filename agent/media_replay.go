package agent

import (
	"maps"
	"strings"
)

// mediaReplay owns the session's per-call and per-model media replay
// decisions: rejected and tentative tool-result documents, evicted and
// described tool-result images, models that rejected native image input, and
// rejected user-image history. It carries no lock of its own: Session.mu
// guards every field, and each method requires the caller to hold it.
type mediaReplay struct {
	// rejectedToolResultDocuments holds tool-call IDs whose document payload a
	// provider rejected. Request assembly omits those bytes for the rest of the
	// session while the transcript keeps them.
	rejectedToolResultDocuments map[string]struct{}
	// pendingToolResultDocuments holds tool-call IDs a speculative document
	// recovery stripped before the provider named a document. A successful
	// retry promotes them to rejectedToolResultDocuments; a failed retry rolls
	// them back so an unrelated invalid request cannot suppress a document the
	// provider accepted.
	pendingToolResultDocuments map[string]struct{}
	// evictedToolResultImages holds tool-call IDs whose image payload Evener
	// evicted to fit a provider's per-request image cap. Request assembly omits
	// those bytes silently while keeping the result text and transcript intact.
	evictedToolResultImages map[string]struct{}
	// A byte budget and the last successful reduction belong to the endpoint
	// that reported it. A fallback may still accept every image.
	imageBudgets map[nativeImageUnsupportedKey]imageByteBudget
	// Only images sent in the measured request can lower its token count
	// when a later projection replaces them. Published slices are immutable.
	measuredToolImages []string
	// nativeImageUnsupported latches (provider, model) pairs after a 4xx
	// unsupported-image rejection; describedToolResultImages tracks tool-call
	// IDs already steered by the vision side-channel.
	nativeImageUnsupported    map[nativeImageUnsupportedKey]bool
	describedToolResultImages map[string]struct{}
	// rejectedUserImages records models whose user attachments were rejected
	// for history replay. A rejected user attachment never marks tool images.
	rejectedUserImages map[nativeImageUnsupportedKey]bool
}

type nativeImageUnsupportedKey struct {
	Provider string
	Model    string
}

// suppressDocuments records tool-call IDs whose document payload the provider
// rejected. The caller holds Session.mu.
func (m *mediaReplay) suppressDocuments(ids []string) {
	if len(ids) == 0 {
		return
	}
	if m.rejectedToolResultDocuments == nil {
		m.rejectedToolResultDocuments = map[string]struct{}{}
	}
	for _, id := range ids {
		m.rejectedToolResultDocuments[id] = struct{}{}
	}
}

// speculateDocuments records IDs whose document bytes a speculative retry
// omits. The strip becomes permanent only if the retry resolves the error. The
// caller holds Session.mu.
func (m *mediaReplay) speculateDocuments(ids []string) {
	if len(ids) == 0 {
		return
	}
	if m.pendingToolResultDocuments == nil {
		m.pendingToolResultDocuments = map[string]struct{}{}
	}
	for _, id := range ids {
		m.pendingToolResultDocuments[id] = struct{}{}
	}
}

// rollbackSpeculatedDocuments drops a speculative strip that did not resolve
// the error, so later requests carry the payload again. The caller holds
// Session.mu.
func (m *mediaReplay) rollbackSpeculatedDocuments() {
	m.pendingToolResultDocuments = nil
}

// commitSpeculatedDocuments promotes a speculative strip whose retry
// succeeded: the rejection was in fact about the documents. The caller holds
// Session.mu.
func (m *mediaReplay) commitSpeculatedDocuments() {
	if len(m.pendingToolResultDocuments) == 0 {
		return
	}
	if m.rejectedToolResultDocuments == nil {
		m.rejectedToolResultDocuments = map[string]struct{}{}
	}
	maps.Copy(m.rejectedToolResultDocuments, m.pendingToolResultDocuments)
	m.pendingToolResultDocuments = nil
}

// suppressedDocuments returns an immutable snapshot of rejected and tentative
// tool-result document call IDs for one request. The caller holds Session.mu.
func (m *mediaReplay) suppressedDocuments() map[string]struct{} {
	total := len(m.rejectedToolResultDocuments) + len(m.pendingToolResultDocuments)
	if total == 0 {
		return nil
	}
	out := make(map[string]struct{}, total)
	maps.Copy(out, m.rejectedToolResultDocuments)
	maps.Copy(out, m.pendingToolResultDocuments)
	return out
}

// evictImages records tool-call IDs whose image bytes Evener evicted to fit a
// provider's per-request image cap. Request assembly omits those bytes
// silently while keeping the result text and transcript intact. The caller
// holds Session.mu.
func (m *mediaReplay) evictImages(ids []string) {
	if len(ids) == 0 {
		return
	}
	if m.evictedToolResultImages == nil {
		m.evictedToolResultImages = map[string]struct{}{}
	}
	for _, id := range ids {
		m.evictedToolResultImages[id] = struct{}{}
	}
}

// evictedImages returns an immutable snapshot of evicted tool-result image
// call IDs for one request. The caller holds Session.mu.
func (m *mediaReplay) evictedImages() map[string]struct{} {
	if len(m.evictedToolResultImages) == 0 {
		return nil
	}
	return maps.Clone(m.evictedToolResultImages)
}

// latchNativeImageUnsupported records that a provider/model pair rejected
// native image input. It reports the normalized key and whether this call
// newly latched it. The caller holds Session.mu.
func (m *mediaReplay) latchNativeImageUnsupported(providerName, modelID string) (nativeImageUnsupportedKey, bool) {
	key := nativeImageUnsupportedKey{Provider: strings.TrimSpace(providerName), Model: strings.TrimSpace(modelID)}
	if key.Provider == "" || key.Model == "" {
		return key, false
	}
	if m.nativeImageUnsupported == nil {
		m.nativeImageUnsupported = map[nativeImageUnsupportedKey]bool{}
	}
	if m.nativeImageUnsupported[key] {
		return key, false
	}
	m.nativeImageUnsupported[key] = true
	return key, true
}

// isNativeImageUnsupportedFor reports whether provider/model rejected native
// image input. The caller holds Session.mu.
func (m *mediaReplay) isNativeImageUnsupportedFor(providerName, modelID string) bool {
	return m.nativeImageUnsupported[nativeImageUnsupportedKey{
		Provider: strings.TrimSpace(providerName), Model: strings.TrimSpace(modelID),
	}]
}

// markToolResultImageDescribed records that the vision side-channel already
// steered this tool-call ID. The caller holds Session.mu.
func (m *mediaReplay) markToolResultImageDescribed(callID string) {
	if callID == "" {
		return
	}
	if m.describedToolResultImages == nil {
		m.describedToolResultImages = map[string]struct{}{}
	}
	m.describedToolResultImages[callID] = struct{}{}
}

// isToolResultImageDescribed reports whether the vision side-channel already
// steered this tool-call ID. The caller holds Session.mu.
func (m *mediaReplay) isToolResultImageDescribed(callID string) bool {
	if callID == "" {
		return false
	}
	_, ok := m.describedToolResultImages[callID]
	return ok
}

// rejectUserImages records that a provider/model pair rejects user-image
// history replay. The caller holds Session.mu.
func (m *mediaReplay) rejectUserImages(key nativeImageUnsupportedKey) {
	if m.rejectedUserImages == nil {
		m.rejectedUserImages = make(map[nativeImageUnsupportedKey]bool)
	}
	m.rejectedUserImages[key] = true
}

// userImagesRejected reports whether a provider/model pair rejects user-image
// history replay. The caller holds Session.mu.
func (m *mediaReplay) userImagesRejected(key nativeImageUnsupportedKey) bool {
	return m.rejectedUserImages[key]
}
