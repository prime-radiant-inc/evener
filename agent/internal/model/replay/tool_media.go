package replay

import (
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// dropsToolResultMediaForResolved reports whether the outgoing target omits a
// tool-result payload of mediaType: the row cannot see it, or images were
// latched unsupported for it.
func dropsToolResultMediaForResolved(res registry.Resolved, mediaType string, dropImages bool) bool {
	return !llm.RowSeesToolResultMedia(res, mediaType) || (dropImages && llm.IsImageMediaType(mediaType))
}

// dropsUnencodableToolResultImage reports whether a raster payload the row
// would otherwise deliver cannot be wire-encoded for its protocol.
func dropsUnencodableToolResultImage(protocol string, data []byte, mediaType string) bool {
	return llm.IsImageMediaType(mediaType) && !llm.ToolResultImageEncodable(protocol, data, mediaType)
}

// NeedsToolResultMediaProjection reports whether messages carry a tool-result
// media payload the target cannot see or wire-encode. It allocates nothing, so
// a request with no dropping media pays only the scan.
func NeedsToolResultMediaProjection(res registry.Resolved, dropImages bool, messages []llm.Message) bool {
	for _, m := range messages {
		for _, p := range m.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 {
				continue
			}
			if dropsToolResultMediaForResolved(res, p.ToolResult.ImageMediaType, dropImages) ||
				dropsUnencodableToolResultImage(res.Protocol, p.ToolResult.ImageData, p.ToolResult.ImageMediaType) {
				return true
			}
		}
	}
	return false
}

// toolResultMediaScope returns the replay scope that strips tool-result media
// bytes the target cannot see or wire-encode. annotateLatched supplies the
// outbound note for an undescribed raster payload dropped for a target latched
// native-image-unsupported; nil leaves such drops unannotated.
func toolResultMediaScope(res registry.Resolved, dropImages bool, annotateLatched func(*llm.ToolResultData) string) Scope {
	return Scope{
		DropsToolResultMedia: func(mediaType string) bool {
			return dropsToolResultMediaForResolved(res, mediaType, dropImages)
		},
		DropsUnencodableToolResultImage: func(data []byte, mediaType string) bool {
			return dropsUnencodableToolResultImage(res.Protocol, data, mediaType)
		},
		AnnotateLatchedImageDrop: annotateLatched,
	}
}

// ProjectToolResultMediaForTarget returns messages with tool-result media
// bytes the target cannot see (or that were latched unsupported, or that
// cannot be wire-encoded) removed; the result's text stays. The input slice
// and messages are left untouched and returned as-is when nothing drops;
// otherwise the returned list copies only the messages that change.
func ProjectToolResultMediaForTarget(res registry.Resolved, dropImages bool, annotateLatched func(*llm.ToolResultData) string, messages []llm.Message) []llm.Message {
	if !NeedsToolResultMediaProjection(res, dropImages, messages) {
		return messages
	}
	scope := toolResultMediaScope(res, dropImages, annotateLatched)
	out := append([]llm.Message(nil), messages...)
	for i := range out {
		out[i] = scope.ProjectToolResultMedia(out[i])
	}
	return out
}
