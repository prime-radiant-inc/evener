package replay

import (
	"slices"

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

// ProjectToolResultMediaForTarget removes media the target cannot see or
// encode from the outbound copy. Only a latched image drop needs a session
// annotation. An unchanged request keeps its original slice.
func ProjectToolResultMediaForTarget(res registry.Resolved, dropImages bool, annotateLatched func(*llm.ToolResultData) string, messages []llm.Message) []llm.Message {
	scope := Scope{
		DropsToolResultMedia: func(mediaType string) bool {
			return dropsToolResultMediaForResolved(res, mediaType, dropImages)
		},
		DropsUnencodableToolResultImage: func(data []byte, mediaType string) bool {
			return dropsUnencodableToolResultImage(res.Protocol, data, mediaType)
		},
		AnnotateLatchedImageDrop: annotateLatched,
	}
	// Checking encodability can decode an entire image. Skip the prefix
	// already checked when projecting the rest of the request.
	first := slices.IndexFunc(messages, scope.DropsToolResultMediaFrom)
	if first < 0 {
		return messages
	}
	out := slices.Clone(messages)
	for i := first; i < len(out); i++ {
		out[i] = scope.ProjectToolResultMedia(out[i])
	}
	return out
}
