package attachments

import (
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/llm"
)

const (
	// attachmentStemMaxBytes caps the sanitized stem. The extension is kept
	// within its own cap below, so a long page title cannot push the name past
	// the filesystem's per-component limit.
	attachmentStemMaxBytes = 120
	// attachmentCollisionSHALen is how many hex digest characters the
	// collision fallback carries: enough to separate distinct content, short
	// enough to stay readable.
	attachmentCollisionSHALen = 8
	// attachmentExtMaxBytes caps the sanitized extension, so a stem at its own
	// cap plus the collision suffix plus the extension still fits the
	// filesystem's per-component limit (NAME_MAX, 255).
	attachmentExtMaxBytes = 255 - attachmentStemMaxBytes - (1 + attachmentCollisionSHALen)
	// attachmentFallbackName is the stem an empty or unusable original name
	// degrades to, with a media-typed extension when one is known.
	attachmentFallbackName = "attachment"
)

// attachmentCollisionName returns "<stem>-<sha8><ext>", preserving the
// attachment's extension (including a compound archive suffix).
func attachmentCollisionName(name, sha string) string {
	short := sha
	if len(short) > attachmentCollisionSHALen {
		short = short[:attachmentCollisionSHALen]
	}
	stem, ext := splitAttachmentExtension(name)
	return stem + "-" + short + ext
}

// inlineImageStoredName returns the filename an inline image is materialized
// under. The browser composer downsizes and re-encodes an oversized image
// before sending it, so the attachment's bytes and media type are
// authoritative while its name may still carry the type it was read from
// ("shot.png" for bytes now encoded as image/jpeg). The stored extension
// follows the encoded type, because a download's filename and Content-Type are
// derived from that extension. A name whose extension already names the same
// type is kept verbatim, and an omitted media type falls back to the bytes'
// own image type rather than to the stale extension. Generic file attachments
// never reach this: their bytes are not re-encoded, so they keep their original
// name and extension.
func inlineImageStoredName(origName, mediaType string, data []byte) string {
	want := attachmentParsedMediaType(mediaType)
	if want == "" || want == "application/octet-stream" {
		// Nothing declared that storage can key on: the bytes are the only
		// authority left, and extension-first detection would pin the stale
		// name's type instead of theirs.
		want = sniffedImageMediaType(data)
		if want == "" {
			return origName
		}
	}
	stem, ext := splitAttachmentExtension(attachmentBaseName(origName))
	if ext == "" && strings.HasPrefix(stem, ".") {
		// splitAttachmentExtension folds an all-extension name (".png") into
		// the stem; it still names the stored type and nothing else.
		stem, ext = "", stem
	}
	if ext != "" && llm.InferMimeTypeFromPath(ext) == want {
		return origName
	}
	wantExt := attachmentExtensionForMediaType(want)
	if wantExt == "" {
		return origName
	}
	if stem == "" {
		return attachmentFallbackName + wantExt
	}
	return stem + wantExt
}

// sniffedImageMediaType returns the media type the image bytes themselves
// name, or "" when the bytes do not carry a recognizable image magic number.
func sniffedImageMediaType(data []byte) string {
	media, _, err := mime.ParseMediaType(http.DetectContentType(data))
	if err != nil || !llm.IsImageMediaType(media) {
		return ""
	}
	return media
}

// attachmentParsedMediaType normalizes a declared media type to its bare,
// lower-cased type, dropping parameters; it returns "" when the value is empty
// or unparseable.
func attachmentParsedMediaType(mediaType string) string {
	media, _, err := mime.ParseMediaType(strings.ToLower(strings.TrimSpace(mediaType)))
	if err != nil {
		return ""
	}
	return media
}

// attachmentBaseName strips both path separators and returns the final
// element, so a client-supplied name never reaches the filesystem with a
// directory component.
func attachmentBaseName(origName string) string {
	return filepath.Base(strings.ReplaceAll(origName, `\`, "/"))
}

// sanitizeAttachmentFilename derives the stored filename for an attachment:
// the original basename — both separators stripped — restricted to
// filesystem-safe ASCII, capped in length, plus the extension the original
// name carried. A name with nothing usable falls back to "attachment" with a
// media-typed extension when one is known. The result never names a parent
// directory, never begins with a dot (so a planted ".staging-*" cannot be
// impersonated), and never ends in a bare dot or underscore.
func sanitizeAttachmentFilename(origName, mediaType string) string {
	stem, ext := splitAttachmentExtension(attachmentBaseName(origName))
	stem = sanitizeAttachmentComponent(stem)
	ext = sanitizeAttachmentExtension(ext)
	if stem == "" {
		stem = attachmentFallbackName
		if ext == "" {
			ext = attachmentExtensionForMediaType(mediaType)
		}
	}
	return truncateAttachmentStem(stem) + ext
}

// splitAttachmentExtension separates a filename's stem from its extension,
// keeping the compound archive suffixes a single filepath.Ext would split.
func splitAttachmentExtension(base string) (stem, ext string) {
	lower := strings.ToLower(base)
	for _, compound := range []string{".tar.gz", ".tar.bz2", ".tar.xz", ".tar.zst"} {
		if strings.HasSuffix(lower, compound) {
			cut := len(base) - len(compound)
			return base[:cut], base[cut:]
		}
	}
	ext = filepath.Ext(base)
	stem = strings.TrimSuffix(base, ext)
	if stem == "" {
		// A name that is all extension (".bashrc") keeps the whole name as its
		// stem so the result is a usable name rather than a bare dot.
		stem, ext = base, ""
	}
	return stem, ext
}

// sanitizeAttachmentComponent restricts s to filesystem-safe ASCII, replacing
// every other rune with "_", and trims the leading/trailing dots and
// underscores that would produce a hidden or empty name. Every emitted rune is
// one ASCII byte, so the cap is byte-accurate.
func sanitizeAttachmentComponent(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return strings.Trim(b.String(), "._")
}

// sanitizeAttachmentExtension keeps an extension's leading dot and restricts
// its body the same way as a stem, dropping the dot when nothing is left. The
// body is capped so a long pseudo-extension cannot push a promoted name past
// NAME_MAX; compound extensions like .tar.gz are well inside the cap.
func sanitizeAttachmentExtension(ext string) string {
	if !strings.HasPrefix(ext, ".") {
		return ""
	}
	body := sanitizeAttachmentComponent(strings.TrimPrefix(ext, "."))
	if len(body) > attachmentExtMaxBytes-1 {
		body = strings.TrimRight(body[:attachmentExtMaxBytes-1], "._")
	}
	if body == "" {
		return ""
	}
	return "." + body
}

// truncateAttachmentStem caps a sanitized stem at attachmentStemMaxBytes,
// trimming a trailing partial rune and the punctuation that would otherwise
// dangle before the extension.
func truncateAttachmentStem(stem string) string {
	if len(stem) <= attachmentStemMaxBytes {
		return stem
	}
	stem = stem[:attachmentStemMaxBytes]
	for !utf8.ValidString(stem) {
		stem = stem[:len(stem)-1]
	}
	return strings.TrimRight(stem, "._")
}

// attachmentExtensionForMediaType maps a MIME type to its canonical extension
// for a stored filename, or "" when the platform's MIME table knows none. The
// common image spellings are pinned because the platform table lists several
// for JPEG (".jfif", ".jpe", ".jpeg", ".jpg") and its first entry is not the
// name a person expects.
var canonicalAttachmentExtensions = map[string]string{
	"image/jpeg": ".jpg",
	"image/png":  ".png",
	"image/gif":  ".gif",
	"image/webp": ".webp",
}

func attachmentExtensionForMediaType(mediaType string) string {
	trimmed := strings.ToLower(strings.TrimSpace(mediaType))
	if trimmed == "" {
		return ""
	}
	if ext, ok := canonicalAttachmentExtensions[trimmed]; ok {
		return ext
	}
	exts, err := mime.ExtensionsByType(trimmed)
	if err != nil {
		return ""
	}
	for _, ext := range exts {
		if sanitized := sanitizeAttachmentExtension(ext); sanitized != "" {
			return sanitized
		}
	}
	return ""
}

// detectAttachmentMediaType fills in a best-effort MIME type when the caller
// supplied none: the original name's extension first, then the bytes' own
// sniffed type (http.DetectContentType reads at most the first 512 bytes), and
// application/octet-stream for opaque binaries.
func detectAttachmentMediaType(origName, mediaType string, data []byte) string {
	trimmed := strings.ToLower(strings.TrimSpace(mediaType))
	if trimmed != "" && trimmed != "application/octet-stream" {
		return trimmed
	}
	base := attachmentBaseName(origName)
	if ext := filepath.Ext(base); ext != "" {
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			return byExt
		}
	}
	if len(data) > 0 {
		return http.DetectContentType(data)
	}
	return "application/octet-stream"
}
