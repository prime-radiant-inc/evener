package llm

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"

	"golang.org/x/image/draw"
)

// gifFrameCount counts the image descriptors in data from block structure
// alone, without decoding any pixel data. It reports ok only for a complete
// file: a header, at least one frame, every block within data, and a trailer.
func gifFrameCount(data []byte) (int, bool) {
	if len(data) < 13 {
		return 0, false
	}
	if string(data[:6]) != "GIF87a" && string(data[:6]) != "GIF89a" {
		return 0, false
	}
	// The logical screen descriptor's packed byte sits at offset 10: bit 7
	// flags a global color table sized 3 << (n+1) for its low three bits.
	off := 13
	if data[10]&0x80 != 0 {
		off += 3 << ((data[10] & 0x07) + 1)
	}
	frames := 0
	for off < len(data) {
		switch data[off] {
		case 0x3B: // trailer
			return frames, frames > 0
		case 0x21: // extension: introducer, label, then sub-blocks
			if off+2 > len(data) {
				return 0, false
			}
			next, ok := skipGIFSubBlocks(data, off+2)
			if !ok {
				return 0, false
			}
			off = next
		case 0x2C: // image descriptor: 9 bytes, optional local color table, LZW size, sub-blocks
			if len(data)-off < 10 {
				return 0, false
			}
			packed := data[off+9]
			off += 10
			if packed&0x80 != 0 {
				off += 3 << ((packed & 0x07) + 1)
			}
			if off >= len(data) {
				return 0, false
			}
			off++ // LZW minimum code size
			next, ok := skipGIFSubBlocks(data, off)
			if !ok {
				return 0, false
			}
			off = next
			frames++
		default:
			return 0, false
		}
	}
	return 0, false
}

// skipGIFSubBlocks advances past length-prefixed sub-blocks, reporting whether
// they stay within data.
func skipGIFSubBlocks(data []byte, off int) (int, bool) {
	for {
		if off >= len(data) {
			return off, false
		}
		n := int(data[off])
		off++
		if n == 0 {
			return off, true
		}
		if n > len(data)-off {
			return off, false
		}
		off += n
	}
}

// Bounds read_file applies to an image before it enters model history. They are
// package-level vars rather than consts so tests can exercise the byte ladder
// without multi-megabyte fixtures.
var (
	// MaxModelImageDimension is the largest edge, in pixels, an image may have
	// when it is handed to a model. Anything larger is downscaled
	// proportionally.
	MaxModelImageDimension = 2000

	// MaxModelImageBytes bounds an image's encoded size. Base64 inflates the
	// payload by a third, so 4.5 MB keeps the wire form under 6 MiB.
	MaxModelImageBytes = 4_500_000
)

// PreparedImage is image bytes that are safe to hand a model, with the
// dimensions before and after preparation. Scaled reports that the pixel
// dimensions changed: Data was downscaled, so callers that display coordinates
// derived from the new bytes need the original dimensions to map back. A
// re-encode that keeps the same dimensions (BMP converted to PNG, an over-cap
// JPEG recompressed) reports Scaled false because coordinates are unchanged.
// FlattenedFrames is the frame count of an animated GIF that was over the byte
// cap and so was reduced to its first frame; it is zero otherwise.
type PreparedImage struct {
	Data            []byte
	MediaType       string
	OriginalWidth   int
	OriginalHeight  int
	Width           int
	Height          int
	Scaled          bool
	FlattenedFrames int
}

// PrepareImageForModel returns image bytes an Anthropic or OpenAI image block
// accepts on the wire, within MaxModelImageDimension and MaxModelImageBytes.
// Images that already fit pass through byte-identical with Scaled false. Larger
// images are downscaled with CatmullRom and re-encoded as PNG or JPEG until
// they fit. A canvas over the decode budget and bytes that are not a decodable
// raster return an error.
//
// Animated GIFs within the byte cap are returned untouched, so the model sees
// every frame. Over the cap, downscaling cannot keep the animation, so the GIF
// continues as its first frame and FlattenedFrames says so.
func PrepareImageForModel(data []byte) (PreparedImage, error) {
	header, err := checkDecodeBudget(data)
	if err != nil {
		return PreparedImage{}, err
	}
	cfg, format := header.config, header.format
	flattenedFrames := 0
	if header.frames > 1 {
		if len(data) <= MaxModelImageBytes {
			return PreparedImage{
				Data:           data,
				MediaType:      ImageBlockMediaType("gif"),
				OriginalWidth:  cfg.Width,
				OriginalHeight: cfg.Height,
				Width:          cfg.Width,
				Height:         cfg.Height,
			}, nil
		}
		flattenedFrames = header.frames
	}

	wireType := ImageBlockMediaType(format)
	if max(cfg.Width, cfg.Height) <= MaxModelImageDimension && len(data) <= MaxModelImageBytes && wireType != "" {
		return PreparedImage{
			Data:           data,
			MediaType:      wireType,
			OriginalWidth:  cfg.Width,
			OriginalHeight: cfg.Height,
			Width:          cfg.Width,
			Height:         cfg.Height,
		}, nil
	}

	decoded, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return PreparedImage{}, err
	}
	width, height := scaledImageDimensions(cfg.Width, cfg.Height, MaxModelImageDimension)
	display := decoded
	if width != cfg.Width || height != cfg.Height {
		display = resizeImage(decoded, width, height)
	}
	prepared := func(encoded []byte, mediaType string, width, height int) PreparedImage {
		return PreparedImage{
			Data:           encoded,
			MediaType:      mediaType,
			OriginalWidth:  cfg.Width,
			OriginalHeight: cfg.Height,
			Width:          width,
			Height:         height,
			// Only a dimension change moves coordinates; a format or byte
			// re-encode at the original size does not.
			Scaled:          width != cfg.Width || height != cfg.Height,
			FlattenedFrames: flattenedFrames,
		}
	}

	// Screenshots, GIF frames and images with alpha keep their edges,
	// palette and transparency in PNG, which costs few bytes for flat content.
	switch format {
	case "png", "gif", "webp", "bmp", "tiff":
		var encoded bytes.Buffer
		if err := png.Encode(&encoded, display); err != nil {
			return PreparedImage{}, fmt.Errorf("re-encode %s image as PNG: %w", format, err)
		}
		if encoded.Len() <= MaxModelImageBytes {
			return prepared(encoded.Bytes(), ImageBlockMediaType("png"), width, height), nil
		}
	}

	for _, quality := range []int{85, 75, 65} {
		if encoded, ok := encodeJPEGWithinCap(display, quality); ok {
			return prepared(encoded, ImageBlockMediaType("jpeg"), width, height), nil
		}
	}
	for range 3 {
		width = max(1, width*3/4)
		height = max(1, height*3/4)
		display = resizeImage(decoded, width, height)
		if encoded, ok := encodeJPEGWithinCap(display, 75); ok {
			return prepared(encoded, ImageBlockMediaType("jpeg"), width, height), nil
		}
	}
	return PreparedImage{}, fmt.Errorf("image %dx%d cannot be encoded within the %d-byte image cap", cfg.Width, cfg.Height, MaxModelImageBytes)
}

// scaledImageDimensions returns the largest proportional size whose longer edge
// is at most maxDimension, never below 1x1.
func scaledImageDimensions(width, height, maxDimension int) (int, int) {
	if width <= maxDimension && height <= maxDimension {
		return width, height
	}
	if width >= height {
		return maxDimension, max(1, height*maxDimension/width)
	}
	return max(1, width*maxDimension/height), maxDimension
}

// resizeImage scales src to width x height with CatmullRom, which keeps UI text
// crisp when shrinking.
func resizeImage(src image.Image, width, height int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	return dst
}

// encodeJPEGWithinCap encodes img at quality and reports whether the result fits
// MaxModelImageBytes.
func encodeJPEGWithinCap(img image.Image, quality int) ([]byte, bool) {
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, false
	}
	if encoded.Len() > MaxModelImageBytes {
		return nil, false
	}
	return encoded.Bytes(), true
}
