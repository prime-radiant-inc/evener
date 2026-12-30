package llm

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/draw"
	"image/png"

	// Registered for image.Decode side effects so raster validation accepts
	// GIF and JPEG.
	_ "image/gif"
	_ "image/jpeg"
	"mime"
	"os"
	"path/filepath"
	"strings"

	// Registered for image.Decode side effects so raster validation accepts
	// these common non-standard-library formats.
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
	"primeradiant.com/evener/llm/registry"
)

// IsLocalPath reports whether s, after trimming surrounding whitespace, looks
// like a local filesystem path: absolute ("/"), relative ("./" or "../"), or
// home-relative ("~/").
func IsLocalPath(s string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.HasPrefix(s, "~"+string(os.PathSeparator))
}

// ExpandTilde replaces a leading "~/" in path with the current user's home
// directory. The path is trimmed of surrounding whitespace first. If path does
// not begin with "~/", or the home directory cannot be determined, path is
// returned unchanged.
func ExpandTilde(path string) string {
	path = strings.TrimSpace(path)
	if !strings.HasPrefix(path, "~"+string(os.PathSeparator)) {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return path
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~"+string(os.PathSeparator)))
}

// InferMimeTypeFromPath returns the MIME type inferred from path's file
// extension, with any charset parameter stripped. It returns an empty string if
// path has no extension or no MIME type is known for it.
func InferMimeTypeFromPath(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	if ext == "" {
		return ""
	}
	mt := mime.TypeByExtension(ext)
	// Drop charset if present (e.g. text/plain; charset=utf-8).
	if i := strings.Index(mt, ";"); i >= 0 {
		mt = strings.TrimSpace(mt[:i])
	}
	return strings.TrimSpace(mt)
}

// ReadLocalImageSource reads the file named by a local-path image source and
// returns its bytes with the part's claimed media type, trimmed, inferring the
// type from the path when no claim survives trimming. It adds no default: a
// blank type means the wire decides (Anthropic falls back to png; Google and
// the Responses route derive the type from bytes or reject the part). The
// providers' image builders share this resolution arm; each still validates
// the bytes and type through its own wire's normalizer.
func ReadLocalImageSource(url, claimedMediaType string) (data []byte, mediaType string, err error) {
	path := ExpandTilde(url)
	data, err = os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	mediaType = strings.TrimSpace(claimedMediaType)
	if mediaType == "" {
		mediaType = InferMimeTypeFromPath(path)
	}
	return data, mediaType, nil
}

// LocalImagePathMarker is the text a provider that cannot inline local files
// names a local-path image with, so the model knows the image is there. The
// chat wire renders the marker in place of the part, and the token budget
// bills it as text.
func LocalImagePathMarker(path string) string {
	return "[image: " + strings.TrimSpace(path) + "]"
}

// ChatRendersImageAsMarker reports whether the chat wire renders this image
// part as a text marker instead of an image: the part carries no inline bytes
// and names a local file, which the chat route neither reads nor could the
// endpoint fetch. Transport gates and budgets treat such parts as the text
// they become.
func ChatRendersImageAsMarker(img *ImageData) bool {
	return img != nil && len(img.Data) == 0 && IsLocalPath(img.URL)
}

// IsImageFile returns true if the file path has a raster image extension.
func IsImageFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return true
	}
	return false
}

// RasterMediaType decodes supported raster bytes within the decode budget and
// returns the media type established by those bytes. Header-only or otherwise
// malformed images are rejected before they can enter model history. A GIF's
// block structure is checked whole and its first frame decoded;
// PrepareImageForModel has already decoded every frame of an animated GIF
// that read_file passes on.
func RasterMediaType(data []byte) (string, error) {
	header, err := checkDecodeBudget(data)
	if err != nil {
		return "", err
	}
	if _, err := decodeFirstFrame(data, header); err != nil {
		return "", err
	}
	switch format := header.format; format {
	case "png", "gif", "webp", "bmp", "tiff":
		return "image/" + format, nil
	case "jpeg":
		return "image/jpeg", nil
	default:
		return "", fmt.Errorf("unsupported raster format %q", format)
	}
}

// ImageBlockMediaType returns the canonical media type an Anthropic or OpenAI
// image content block accepts on the wire for v, or "" when v is not one of
// them. v may be an image.Decode format name ("png") or a media type
// ("image/png"); case and surrounding whitespace are ignored. The two builders
// use it to decide which bytes they may carry verbatim and which they must
// re-encode.
func ImageBlockMediaType(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "png", "image/png":
		return "image/png"
	case "jpeg", "image/jpeg":
		return "image/jpeg"
	case "gif", "image/gif":
		return "image/gif"
	case "webp", "image/webp":
		return "image/webp"
	default:
		return ""
	}
}

// NormalizeImageBlock returns image bytes and a media type an Anthropic or
// OpenAI image content block accepts on the wire. It is NormalizeImage bound to
// ImageBlockMediaType; see that function for the full contract.
//
// Both builders enforce this set because the providers do: an image block
// carrying image/bmp or image/tiff is rejected and fails the whole turn
// (#4464). Converting rather than refusing keeps a BMP or TIFF readable on
// every route, matching the Responses builder's existing contract.
func NormalizeImageBlock(data []byte) ([]byte, string, error) {
	return NormalizeImage(data, ImageBlockMediaType)
}

// maxDecodedImagePixels bounds the canvas every image helper here may decode.
// Encoded bytes alone do not bound it: a small, highly compressed PNG or GIF
// can declare billions of pixels. 100 MP decodes to ~400 MB of transient
// RGBA, or ~800 MB for a 16-bit PNG or TIFF, and sits far above real images:
// 24 MP photos, 6K Retina screenshots and long Retina full-page captures such
// as 2880x32000 all fit.
const maxDecodedImagePixels = 100_000_000

// imageHeader is what checkDecodeBudget learns without decoding pixels.
type imageHeader struct {
	config image.Config
	format string
	// gif is a GIF's block structure, and zero for every other format.
	gif gifFrames
}

// checkDecodeBudget reads data's header and refuses a canvas over
// maxDecodedImagePixels, then walks a GIF's blocks without decoding them and
// refuses a GIF whose structure is incomplete. Every helper here calls it
// before decoding pixels. Each decodes one canvas at most, except that
// PrepareImageForModel decodes every GIF frame, one at a time, only when their
// summed area fits the same budget, so the budget bounds every decode.
func checkDecodeBudget(data []byte) (imageHeader, error) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return imageHeader{}, err
	}
	if config.Width <= 0 || config.Height <= 0 || config.Width > maxDecodedImagePixels/config.Height {
		return imageHeader{}, fmt.Errorf("decoded image %dx%d exceeds the %d-pixel budget", config.Width, config.Height, maxDecodedImagePixels)
	}
	header := imageHeader{config: config, format: format}
	if format == "gif" {
		header.gif, err = gifFrameStats(data, nil)
		if err != nil {
			return imageHeader{}, err
		}
	}
	return header, nil
}

// decodeFirstFrame decodes data's pixels; for a GIF, only its first frame. A
// GIF frame may cover part of the logical screen, so one that does is drawn
// at its place on a transparent canvas of the screen's size.
func decodeFirstFrame(data []byte, header imageHeader) (image.Image, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	canvas := image.Rect(0, 0, header.config.Width, header.config.Height)
	if header.format != "gif" || img.Bounds() == canvas {
		return img, nil
	}
	screen := image.NewRGBA(canvas)
	draw.Draw(screen, img.Bounds(), img, img.Bounds().Min, draw.Src)
	return screen, nil
}

// NormalizeImage returns image bytes and a canonical media type accepted by
// accept. When accept names the bytes' decoded format, the bytes are returned
// unchanged with that media type; any other decodable raster is re-encoded as
// PNG. A canvas over the decode budget, or bytes that are not a decodable
// raster, return an error before the full decode. Protocols whose accepted set
// differs from the Anthropic/OpenAI image block pass their own accept function.
func NormalizeImage(data []byte, accept func(format string) string) ([]byte, string, error) {
	header, err := checkDecodeBudget(data)
	if err != nil {
		return nil, "", err
	}
	img, err := decodeFirstFrame(data, header)
	if err != nil {
		return nil, "", err
	}
	format := header.format
	if mt := accept(format); mt != "" {
		return data, mt, nil
	}
	var normalized bytes.Buffer
	if err := png.Encode(&normalized, img); err != nil {
		return nil, "", fmt.Errorf("re-encode %s image as PNG: %w", format, err)
	}
	return normalized.Bytes(), "image/png", nil
}

// NormalizeImageForWire returns image bytes and a media type accepted by
// accept. A claimed media type accept already names passes through unchanged:
// the wire accepts it, and the local decoder cannot read every raster the wire
// accepts. Any other decodable raster is re-encoded as PNG. Undecodable bytes
// return a ConfigurationError carrying refusalMessage, so every protocol's
// builder refuses the same way.
func NormalizeImageForWire(data []byte, claimedMediaType string, accept func(format string) string, refusalMessage string) ([]byte, string, error) {
	if mt := accept(claimedMediaType); mt != "" {
		return data, mt, nil
	}
	normalized, normalizedType, err := NormalizeImage(data, accept)
	if err != nil {
		return nil, "", &ConfigurationError{Message: refusalMessage, Cause: err}
	}
	return normalized, normalizedType, nil
}

// GoogleInlineImageMediaType maps a Go image format name or MIME type to the
// canonical MIME type accepted by Google's inline image input.
func GoogleInlineImageMediaType(v string) string {
	switch mt := ImageBlockMediaType(v); mt {
	case "image/png", "image/jpeg", "image/webp":
		return mt
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "heic", "image/heic":
		return "image/heic"
	case "heif", "image/heif":
		return "image/heif"
	default:
		return ""
	}
}

// NormalizeOpenAIImageInput re-encodes data so its media type is one OpenAI's
// Responses image input accepts on the wire (image/png, image/jpeg, image/gif,
// image/webp); a BMP or TIFF becomes PNG, and an animated GIF is flattened to
// its first frame. claimedMediaType appears only in error text.
func NormalizeOpenAIImageInput(data []byte, claimedMediaType string) ([]byte, string, error) {
	header, err := checkDecodeBudget(data)
	if err != nil {
		return nil, "", fmt.Errorf("invalid OpenAI image input %q: %w", claimedMediaType, err)
	}
	if header.gif.count > 1 {
		first, err := decodeFirstFrame(data, header)
		if err != nil {
			return nil, "", fmt.Errorf("decode OpenAI GIF input %q: %w", claimedMediaType, err)
		}
		var normalized bytes.Buffer
		if err := png.Encode(&normalized, first); err != nil {
			return nil, "", fmt.Errorf("encode OpenAI image input as PNG: %w", err)
		}
		return normalized.Bytes(), "image/png", nil
	}
	normalized, mediaType, err := NormalizeImageBlock(data)
	if err != nil {
		return nil, "", fmt.Errorf("invalid OpenAI image input %q: %w", claimedMediaType, err)
	}
	return normalized, mediaType, nil
}

// normalizeImageForProtocol normalizes an image payload for protocol's wire.
// The Responses path passes undecodable bytes with an accepted claimed media
// type through unchanged, matching what the wire accepts.
func normalizeImageForProtocol(protocol string, data []byte, claimedMediaType string) ([]byte, string, error) {
	switch protocol {
	case registry.ProtocolOpenAIResponses:
		if mt := ImageBlockMediaType(claimedMediaType); mt != "" {
			if _, _, err := image.DecodeConfig(bytes.NewReader(data)); err != nil {
				return data, mt, nil
			}
		}
		return NormalizeOpenAIImageInput(data, claimedMediaType)
	case registry.ProtocolGoogle:
		return NormalizeImageForWire(data, claimedMediaType, GoogleInlineImageMediaType, "unencodable google image")
	default:
		return NormalizeImageForWire(data, claimedMediaType, ImageBlockMediaType, "unencodable image")
	}
}

// ToolResultImageEncodable reports whether a tool-result raster payload can be
// wire-encoded for protocol without failing local image normalization.
func ToolResultImageEncodable(protocol string, data []byte, claimedMediaType string) bool {
	if len(data) == 0 {
		return false
	}
	_, _, err := normalizeImageForProtocol(protocol, data, claimedMediaType)
	return err == nil
}

// ImageWireBytes returns the normalized byte length of an image payload for
// protocol, before base64 encoding. It uses the same normalization paths the
// protocol's wire request builder uses and falls back to the source length when
// normalization fails.
func ImageWireBytes(protocol string, data []byte, claimedMediaType string) int {
	if protocol == registry.ProtocolOpenAIResponses {
		// Responses validates pixels even for images it sends unchanged.
		// Sizing needs only the header unless the wire converts the image.
		header, err := checkDecodeBudget(data)
		if err != nil || (header.gif.count <= 1 && ImageBlockMediaType(header.format) != "") {
			return len(data)
		}
	}
	normalized, _, err := normalizeImageForProtocol(protocol, data, claimedMediaType)
	if err != nil {
		return len(data)
	}
	return len(normalized)
}

// DataURI encodes data as a base64 data URI with the given MIME type. If
// mimeType is empty after trimming whitespace, "application/octet-stream" is
// used.
func DataURI(mimeType string, data []byte) string {
	mimeType = canonicalDataURIMediaType(mimeType)
	// One allocation for the whole result: grow the builder to the exact final
	// size, stream the payload straight into it, and let String share the
	// buffer instead of copying it. Multi-MB document and image payloads make
	// the old EncodeToString + Sprintf path's four full-size buffers hurt.
	const marker = ";base64,"
	var b strings.Builder
	b.Grow(len("data:") + len(mimeType) + len(marker) + base64.StdEncoding.EncodedLen(len(data)))
	b.WriteString("data:")
	b.WriteString(mimeType)
	b.WriteString(marker)
	enc := base64.NewEncoder(base64.StdEncoding, &b)
	_, _ = enc.Write(data)
	_ = enc.Close()
	return b.String()
}

// DocumentFileData returns the payload a document part rides the wire as
// when it carries bytes: the bytes as a data URI, with a blank media type
// defaulting to application/pdf as every document-capable builder does.
// Bytes win when a URL is also set, matching the image helper, so a caller
// that supplies both never silently switches sources. A document with no
// bytes returns "" — whether a source URL can ride the wire is per protocol
// (Anthropic wraps it in a url source, Google in fileData, Responses passes
// it as file_url, and Chat Completions has no URL file mechanism).
func DocumentFileData(doc *DocumentData) string {
	if doc == nil || len(doc.Data) == 0 {
		return ""
	}
	mimeType := strings.TrimSpace(doc.MediaType)
	if mimeType == "" {
		mimeType = "application/pdf"
	}
	return DataURI(mimeType, doc.Data)
}
