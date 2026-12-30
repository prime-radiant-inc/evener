package replay

import (
	"strings"

	"primeradiant.com/evener/llm"
)

// StripToolResultMedia returns msg with a tool result's media bytes removed
// when the scope says the request must omit them (#4465); the result's text
// stays. It returns msg unchanged when nothing drops.
func (rs Scope) StripToolResultMedia(msg llm.Message) llm.Message {
	if rs.DropsToolResult == nil && rs.EvictsToolResultImage == nil {
		return msg
	}
	changed := false
	parts := make([]llm.ContentPart, len(msg.Content))
	for i, p := range msg.Content {
		parts[i] = p
		if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 {
			continue
		}
		droppedDocument := rs.DropsToolResult != nil && rs.DropsToolResult(p.ToolResult)
		evictedImage := rs.EvictsToolResultImage != nil && rs.EvictsToolResultImage(p.ToolResult)
		if !droppedDocument && !evictedImage {
			continue
		}
		tr := *p.ToolResult
		tr.ImageData, tr.ImageMediaType = nil, ""
		if rs.AnnotateDroppedToolResult && droppedDocument {
			annotateSuppressedToolResult(&tr)
		}
		parts[i].ToolResult = &tr
		changed = true
	}
	if !changed {
		return msg
	}
	msg.Content = parts
	return msg
}

// toolResultDocumentDeliveryFailure is the model-visible note left on a
// request copy whose document payload was suppressed after a provider
// rejection (#4465).
const toolResultDocumentDeliveryFailure = "[document omitted: the provider rejected this document payload, so its content was not delivered]"

// annotateSuppressedToolResult marks a request copy of a rejected tool-result
// document as a delivery failure the model can see. The transcript keeps the
// original, successful payload (#4465).
func annotateSuppressedToolResult(tr *llm.ToolResultData) {
	tr.IsError = true
	if content, ok := tr.Content.(string); ok && strings.TrimSpace(content) != "" {
		tr.Content = strings.TrimRight(content, "\n") + "\n\n" + toolResultDocumentDeliveryFailure
		return
	}
	tr.Content = toolResultDocumentDeliveryFailure
}
