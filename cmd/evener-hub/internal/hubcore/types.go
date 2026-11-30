package hubcore

// Per-request limits for attachments. Match the browser-side and wire caps so
// every ingress accepts the same attachment payload surface: eight attachment
// items, 8 MiB per image, 20 MiB per file and cumulatively across files, and
// 64 MiB across all attachments.
const (
	SendMaxAttachments          = 8
	SendMaxImageItems           = 8
	SendMaxImageBytes           = 8 * 1024 * 1024  // per-image
	SendMaxFileBytes            = 20 * 1024 * 1024 // per-file
	SendMaxTotalFileBytes       = 20 * 1024 * 1024 // cumulative across files
	SendMaxTotalAttachmentBytes = 64 * 1024 * 1024
)
