package replay

import (
	"strings"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Scope carries the outgoing target identity that decides whether
// provider/model-scoped content — thinking/redacted_thinking and web_search raw
// blocks — from completed prior turns may replay after a mid-session model
// switch (spec N4), together with the image-ownership baseline that decides
// which user-message attachments project to an image-blind target (#7719). A
// zero Scope (empty Protocol) disables all filtering, so history
// expansion for a target that keeps its own builder guards (openai Responses,
// openai-chat) or for the Responses-continuation delta path is byte-identical
// to before this rule existed.
type Scope struct {
	Instance       string // outgoing instance (req.Provider)
	Model          string // outgoing requested model (req.Model)
	WireID         string // outgoing resolved wire model id (res.WireID)
	Protocol       string // outgoing wire protocol; empty ⇒ no filtering
	ResultToolName string // session's configured result tool name (empty defaults != "web_search")

	// Boundaries pairs the history indexes that track the in-flight turn:
	// InFlight is the first turn belonging to it (turns at or after it are
	// exempt from filtering: a same-protocol fallback round earlier in the
	// current turn keeps its thinking, per N4); image is one past its opening
	// user turn for outbound user-image ownership. A model switch picked during
	// a quota wait moves InFlight but not image (#7719).
	Boundaries Boundaries

	// ProtocolOf resolves a stored turn's instance to the protocol it speaks
	// today, for turns written before ResponseProtocol existed; "" means the
	// instance is no longer configured and the turn is not eligible (spec §7.5).
	ProtocolOf func(instance string) string
	// CanonicalModel canonicalizes a model id for the ResponseModel fallback
	// comparison. Nil ⇒ raw (trimmed) string comparison.
	CanonicalModel func(string) string
	// NotesSelfEchoFiltered marks a delta slice whose self-echo TurnNotesContext
	// turns were already filtered against the full history slice.
	NotesSelfEchoFiltered bool

	// DropsToolResult reports whether the outgoing request must omit this tool
	// result's media payload — a document the provider already rejected this
	// session (#4465). Nil keeps every payload.
	DropsToolResult func(*llm.ToolResultData) bool
	// EvictsToolResultImage reports whether the outgoing request must omit this
	// tool result's image bytes silently after a per-request image-cap eviction
	// (#8569). Nil keeps every payload.
	EvictsToolResultImage func(*llm.ToolResultData) bool
	// AnnotateDroppedToolResult marks a request copy of a dropped tool result
	// as a delivery failure the model can see; the transcript keeps the
	// original payload and its success state (#4465).
	AnnotateDroppedToolResult bool
	// DropsToolResultMedia reports whether the outgoing target cannot accept a
	// tool-result media payload of this type. Nil keeps every payload. Set from
	// the profile's advertised capabilities (profile.SeesToolResultMedia), so
	// request assembly never hands an image-blind model bytes it would reject
	// or ignore (#4217); the result's text still reaches it.
	DropsToolResultMedia func(mediaType string) bool
	// DropsUnencodableToolResultImage reports whether a raster payload that the
	// row would otherwise deliver cannot be wire-encoded (e.g. a >100 MP
	// TIFF). Such payloads are omitted on the outbound copy with a short note
	// while the transcript keeps the original bytes intact.
	DropsUnencodableToolResultImage func(data []byte, mediaType string) bool
	// AnnotateLatchedImageDrop returns an unavailable note to append on the
	// outbound copy when an undescribed raster payload is stripped for a route
	// latched native-image-unsupported (such as a latched fallback while the
	// primary is unavailable).
	AnnotateLatchedImageDrop func(tr *llm.ToolResultData) string
}

const toolResultUnencodableImageOmissionNote = "[tool image omitted: unable to encode image for model request]"

func appendToolResultNote(tr *llm.ToolResultData, note string) {
	if note == "" {
		return
	}
	if content, ok := tr.Content.(string); ok && strings.TrimSpace(content) != "" {
		tr.Content = strings.TrimRight(content, "\n") + "\n" + note
	} else if tr.Content == nil || tr.Content == "" {
		tr.Content = note
	}
}

// Active reports whether the scope enforces the N4 replay-provenance rules. An
// empty protocol means "expand without filtering".
func (rs Scope) Active() bool { return strings.TrimSpace(rs.Protocol) != "" }

// DropsMedia reports whether the outgoing target cannot accept a tool-result
// media payload of this type. A nil predicate keeps every payload.
func (rs Scope) DropsMedia(mediaType string) bool {
	return rs.DropsToolResultMedia != nil && rs.DropsToolResultMedia(mediaType)
}

func (rs Scope) DropsUnencodableImage(data []byte, mediaType string) bool {
	return rs.DropsUnencodableToolResultImage != nil && rs.DropsUnencodableToolResultImage(data, mediaType)
}

// ProjectToolResultMedia returns msg with tool-result media bytes the target
// cannot see or encode removed; the result's text stays (#4217). It returns
// msg unchanged when nothing drops.
func (rs Scope) ProjectToolResultMedia(msg llm.Message) llm.Message {
	if rs.DropsToolResultMedia == nil && rs.DropsUnencodableToolResultImage == nil {
		return msg
	}
	if !rs.DropsToolResultMediaFrom(msg) {
		return msg
	}
	parts := make([]llm.ContentPart, len(msg.Content))
	for i, p := range msg.Content {
		parts[i] = p
		if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 {
			continue
		}
		dropByCap := rs.DropsMedia(p.ToolResult.ImageMediaType)
		dropUnencodable := !dropByCap && rs.DropsUnencodableImage(p.ToolResult.ImageData, p.ToolResult.ImageMediaType)
		if !dropByCap && !dropUnencodable {
			continue
		}
		tr := *p.ToolResult
		var note string
		if dropUnencodable {
			note = toolResultUnencodableImageOmissionNote
		} else if rs.AnnotateLatchedImageDrop != nil {
			note = rs.AnnotateLatchedImageDrop(p.ToolResult)
		}
		tr.ImageData, tr.ImageMediaType = nil, ""
		appendToolResultNote(&tr, note)
		parts[i].ToolResult = &tr
	}
	msg.Content = parts
	return msg
}

// DropsToolResultMediaFrom reports whether projectToolResultMedia would change
// msg: it carries a tool-result media payload the target cannot see or encode.
// It is the same test the projection applies per part, so a caller deciding
// whether to copy a whole message list and the projection itself cannot disagree.
func (rs Scope) DropsToolResultMediaFrom(msg llm.Message) bool {
	if rs.DropsToolResultMedia == nil && rs.DropsUnencodableToolResultImage == nil {
		return false
	}
	for _, p := range msg.Content {
		if p.Kind == llm.ContentToolResult && p.ToolResult != nil && len(p.ToolResult.ImageData) > 0 &&
			(rs.DropsMedia(p.ToolResult.ImageMediaType) || rs.DropsUnencodableImage(p.ToolResult.ImageData, p.ToolResult.ImageMediaType)) {
			return true
		}
	}
	return false
}

// producerProtocol is the wire protocol that produced a stored turn: the one
// recorded on the turn, or — for a turn written before ResponseProtocol
// existed — the protocol its instance speaks today.
func (rs Scope) ProducerProtocol(t schema.Turn) string {
	if p := strings.TrimSpace(t.ResponseProtocol); p != "" {
		return p
	}
	if rs.ProtocolOf == nil {
		return ""
	}
	return rs.ProtocolOf(t.ResponseProvider)
}
