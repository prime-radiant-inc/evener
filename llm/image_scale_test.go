package llm

import (
	"bytes"
	"compress/flate"
	"compress/lzw"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"math/rand"
	"runtime"
	"runtime/debug"
	"testing"

	"golang.org/x/image/bmp"
)

// imageScaleEncodePNG encodes img as PNG or fails the test.
func imageScaleEncodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode PNG fixture: %v", err)
	}
	return buf.Bytes()
}

// imageScalePatternedImage returns an image with two solid halves, so a
// downscale has a visible edge to preserve but compresses to a small PNG.
func imageScalePatternedImage(width, height int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			if x < width/2 {
				img.SetRGBA(x, y, color.RGBA{R: 0x20, G: 0x80, B: 0xC0, A: 0xFF})
			} else {
				img.SetRGBA(x, y, color.RGBA{R: 0xC0, G: 0x40, B: 0x20, A: 0xFF})
			}
		}
	}
	return img
}

// imageScaleNoisyGray returns deterministic gray noise: a PNG of it exceeds a
// small byte cap, while JPEG compresses it well enough to fit one.
func imageScaleNoisyGray(width, height int) *image.Gray {
	img := image.NewGray(image.Rect(0, 0, width, height))
	rnd := rand.New(rand.NewSource(1))
	for i := range img.Pix {
		img.Pix[i] = byte(rnd.Uint32())
	}
	return img
}

// imageScaleAnimatedGIF builds a multi-frame GIF whose frames carry different
// pixels, so it is genuinely animated.
func imageScaleAnimatedGIF(t *testing.T, size, frames int) []byte {
	t.Helper()
	palette := color.Palette{
		color.RGBA{A: 0xFF},
		color.RGBA{R: 0xFF, A: 0xFF},
		color.RGBA{G: 0xFF, A: 0xFF},
		color.RGBA{B: 0xFF, A: 0xFF},
	}
	anim := &gif.GIF{}
	for frame := range frames {
		paletted := image.NewPaletted(image.Rect(0, 0, size, size), palette)
		for i := range paletted.Pix {
			paletted.Pix[i] = uint8((i + frame) % len(palette))
		}
		anim.Image = append(anim.Image, paletted)
		anim.Delay = append(anim.Delay, 0)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("encode animated GIF fixture: %v", err)
	}
	return buf.Bytes()
}

// imageScaleAppendPNGChunk appends one PNG chunk, CRC included.
func imageScaleAppendPNGChunk(buf *bytes.Buffer, kind string, data []byte) {
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(data)))
	buf.Write(length[:])
	buf.WriteString(kind)
	buf.Write(data)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte(kind))
	_, _ = crc.Write(data)
	var sum [4]byte
	binary.BigEndian.PutUint32(sum[:], crc.Sum32())
	buf.Write(sum[:])
}

// imageScaleCraftGrayPNG hand-builds a valid 8-bit grayscale PNG of the given
// dimensions without allocating the decoded canvas. All pixels are zero, which
// deflate reduces to a small IDAT even at 10000x10000.
func imageScaleCraftGrayPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	idat := imageScaleZlibZeros(t, (1+width)*height) // each row is filter byte 0 followed by zero pixels

	var out bytes.Buffer
	out.Write([]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A})
	var ihdr bytes.Buffer
	var word [4]byte
	binary.BigEndian.PutUint32(word[:], uint32(width))
	ihdr.Write(word[:])
	binary.BigEndian.PutUint32(word[:], uint32(height))
	ihdr.Write(word[:])
	ihdr.Write([]byte{8, 0, 0, 0, 0}) // bit depth 8, grayscale, deflate, adaptive filter, no interlace
	imageScaleAppendPNGChunk(&out, "IHDR", ihdr.Bytes())
	imageScaleAppendPNGChunk(&out, "IDAT", idat)
	imageScaleAppendPNGChunk(&out, "IEND", nil)
	return out.Bytes()
}

// imageScaleZlibZeros returns the zlib stream of n zero bytes. It compresses
// one megabyte and repeats the result: a flushed deflate block ends on a byte
// boundary and refers to nothing before itself.
func imageScaleZlibZeros(t *testing.T, n int) []byte {
	t.Helper()
	zeros := make([]byte, 1<<20)
	var megabyte, rest bytes.Buffer
	fw, err := flate.NewWriter(&megabyte, flate.BestSpeed)
	if err != nil {
		t.Fatalf("deflate writer: %v", err)
	}
	_, writeErr := fw.Write(zeros)
	if err := errors.Join(writeErr, fw.Flush()); err != nil {
		t.Fatalf("deflate a megabyte: %v", err)
	}
	fw.Reset(&rest)
	_, writeErr = fw.Write(zeros[:n%len(zeros)])
	if err := errors.Join(writeErr, fw.Close()); err != nil {
		t.Fatalf("deflate the rest: %v", err)
	}
	stream := []byte{0x78, 0x01}
	stream = append(stream, bytes.Repeat(megabyte.Bytes(), n/len(zeros))...)
	stream = append(stream, rest.Bytes()...)
	// The Adler-32 of n zero bytes is 1 in the low half and n mod 65521 in the
	// high half.
	return binary.BigEndian.AppendUint32(stream, uint32(n%65521)<<16|1)
}

// A small PNG the wire already accepts is returned byte-for-byte. Re-encoding
// it would cost quality for no benefit.
func TestPrepareImageForModelFastPathUnchanged(t *testing.T) {
	t.Parallel()
	data := imageScaleEncodePNG(t, imageScalePatternedImage(400, 300))
	got, err := PrepareImageForModel(data)
	if err != nil {
		t.Fatalf("PrepareImageForModel: %v", err)
	}
	if !bytes.Equal(got.Data, data) {
		t.Fatalf("fast-path bytes changed: got %d bytes, want the original %d byte-identical", len(got.Data), len(data))
	}
	if got.MediaType != "image/png" {
		t.Fatalf("fast-path media type = %q, want image/png", got.MediaType)
	}
	if got.Scaled {
		t.Fatal("fast path reported Scaled = true, want false")
	}
	if got.Width != 400 || got.Height != 300 || got.OriginalWidth != 400 || got.OriginalHeight != 300 {
		t.Fatalf("fast-path dimensions = %dx%d (original %dx%d), want 400x300 for both", got.Width, got.Height, got.OriginalWidth, got.OriginalHeight)
	}
}

// A PNG wider than MaxModelImageDimension is downscaled proportionally, and
// the bytes that result are a decodable wire format within the byte cap.
func TestPrepareImageForModelDownscalesOversizedDimension(t *testing.T) {
	t.Parallel()
	data := imageScaleEncodePNG(t, imageScalePatternedImage(3000, 300))
	got, err := PrepareImageForModel(data)
	if err != nil {
		t.Fatalf("PrepareImageForModel: %v", err)
	}
	if !got.Scaled {
		t.Fatal("a 3000x300 image reported Scaled = false")
	}
	if got.OriginalWidth != 3000 || got.OriginalHeight != 300 {
		t.Fatalf("original dimensions = %dx%d, want 3000x300", got.OriginalWidth, got.OriginalHeight)
	}
	if got.Width != 2000 || got.Height != 200 {
		t.Fatalf("displayed dimensions = %dx%d, want 2000x200 (proportional)", got.Width, got.Height)
	}
	if len(got.Data) > MaxModelImageBytes {
		t.Fatalf("scaled bytes = %d, want <= %d", len(got.Data), MaxModelImageBytes)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(got.Data))
	if err != nil {
		t.Fatalf("scaled bytes do not decode: %v", err)
	}
	if cfg.Width != 2000 || cfg.Height != 200 {
		t.Fatalf("scaled bytes decode to %dx%d, want 2000x200", cfg.Width, cfg.Height)
	}
	if ImageBlockMediaType(got.MediaType) == "" {
		t.Fatalf("scaled media type = %q, not accepted by an image block", got.MediaType)
	}
}

// An image within the dimension limit but over the byte cap is re-encoded
// below the cap. Not parallel: it lowers the package-level cap on purpose.
func TestPrepareImageForModelCompressesOversizedBytes(t *testing.T) {
	const maxBytes = 100_000
	old := MaxModelImageBytes
	MaxModelImageBytes = maxBytes
	defer func() { MaxModelImageBytes = old }()

	data := imageScaleEncodePNG(t, imageScaleNoisyGray(1000, 1000))
	if len(data) <= maxBytes {
		t.Fatalf("fixture PNG is %d bytes, want > %d so the byte cap is the trigger", len(data), maxBytes)
	}
	got, err := PrepareImageForModel(data)
	if err != nil {
		t.Fatalf("PrepareImageForModel: %v", err)
	}
	// Scaled tracks pixel dimensions only: this fixture is re-encoded for the
	// byte cap and may or may not be shrunk, so the flag must agree with the
	// dimensions that came back.
	wantScaled := got.Width != got.OriginalWidth || got.Height != got.OriginalHeight
	if got.Scaled != wantScaled {
		t.Fatalf("Scaled = %v, want %v for %dx%d -> %dx%d", got.Scaled, wantScaled,
			got.OriginalWidth, got.OriginalHeight, got.Width, got.Height)
	}
	if len(got.Data) > maxBytes {
		t.Fatalf("compressed bytes = %d, want <= %d", len(got.Data), maxBytes)
	}
	if _, _, err := image.DecodeConfig(bytes.NewReader(got.Data)); err != nil {
		t.Fatalf("compressed bytes do not decode: %v", err)
	}
	if ImageBlockMediaType(got.MediaType) == "" {
		t.Fatalf("compressed media type = %q, not accepted by an image block", got.MediaType)
	}
}

// A PNG over the byte cap can be recompressed to JPEG at its original pixel
// dimensions. That is a byte re-encode, not a downscale, so Scaled stays false.
// Not parallel: it lowers the package-level cap to the fixture's own size.
func TestPrepareImageForModelByteReencodeKeepsScaledFalse(t *testing.T) {
	data := imageScaleEncodePNG(t, imageScaleNoisyGray(400, 400))
	old := MaxModelImageBytes
	// The same image re-encoded as PNG cannot fit this cap, so the byte ladder
	// must fall through to JPEG without resizing.
	MaxModelImageBytes = len(data) - 1
	defer func() { MaxModelImageBytes = old }()

	got, err := PrepareImageForModel(data)
	if err != nil {
		t.Fatalf("PrepareImageForModel: %v", err)
	}
	if got.Width != 400 || got.Height != 400 {
		t.Fatalf("byte re-encode resized to %dx%d, want the original 400x400", got.Width, got.Height)
	}
	if got.Scaled {
		t.Fatal("a same-dimension PNG->JPEG re-encode reported Scaled = true")
	}
	if got.MediaType != "image/jpeg" {
		t.Fatalf("byte re-encode media type = %q, want image/jpeg", got.MediaType)
	}
	if len(got.Data) > MaxModelImageBytes {
		t.Fatalf("re-encoded bytes = %d, want <= %d", len(got.Data), MaxModelImageBytes)
	}
}

// BMP is decodable but not accepted on the wire, so even a small BMP is
// converted to a wire format.
func TestPrepareImageForModelConvertsBMPToWireFormat(t *testing.T) {
	t.Parallel()
	var bitmap bytes.Buffer
	if err := bmp.Encode(&bitmap, imageScalePatternedImage(100, 100)); err != nil {
		t.Fatalf("encode BMP fixture: %v", err)
	}
	got, err := PrepareImageForModel(bitmap.Bytes())
	if err != nil {
		t.Fatalf("PrepareImageForModel: %v", err)
	}
	if ImageBlockMediaType(got.MediaType) == "" {
		t.Fatalf("converted media type = %q, not accepted by an image block", got.MediaType)
	}
	if got.MediaType != "image/png" {
		t.Fatalf("converted media type = %q, want image/png", got.MediaType)
	}
	if got.Scaled {
		t.Fatalf("a 100x100 BMP re-encoded at the same dimensions reported Scaled = true")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(got.Data))
	if err != nil {
		t.Fatalf("converted bytes do not decode: %v", err)
	}
	if cfg.Width != 100 || cfg.Height != 100 {
		t.Fatalf("converted bytes decode to %dx%d, want 100x100", cfg.Width, cfg.Height)
	}
}

// An animated GIF keeps all its frames when it fits the byte cap. Over the
// cap, downscaling cannot keep the animation, so it is flattened to its first
// frame and FlattenedFrames reports the frame count. Not parallel: the
// over-cap case lowers the package-level cap on purpose.
func TestPrepareImageForModelAnimatedGIF(t *testing.T) {
	data := imageScaleAnimatedGIF(t, 64, 10)
	got, err := PrepareImageForModel(data)
	if err != nil {
		t.Fatalf("PrepareImageForModel: %v", err)
	}
	if !bytes.Equal(got.Data, data) {
		t.Fatalf("animated GIF bytes changed: got %d bytes, want the original %d", len(got.Data), len(data))
	}
	if got.Scaled || got.FlattenedFrames != 0 {
		t.Fatalf("animated GIF under the cap reported Scaled = %v, FlattenedFrames = %d; want false, 0", got.Scaled, got.FlattenedFrames)
	}
	if got.MediaType != "image/gif" {
		t.Fatalf("animated GIF media type = %q, want image/gif", got.MediaType)
	}
	decoded, err := gif.DecodeAll(bytes.NewReader(got.Data))
	if err != nil {
		t.Fatalf("returned GIF does not decode: %v", err)
	}
	if len(decoded.Image) != 10 {
		t.Fatalf("returned GIF has %d frames, want all 10", len(decoded.Image))
	}

	old := MaxModelImageBytes
	MaxModelImageBytes = len(data) - 1
	defer func() { MaxModelImageBytes = old }()
	got, err = PrepareImageForModel(data)
	if err != nil {
		t.Fatalf("animated GIF over the byte cap: %v; want it flattened to its first frame", err)
	}
	imageScaleAssertFlattened(t, got, 10, 64, 64)
}

// imageScaleAssertFlattened checks that got is one still frame of the given
// size within the byte cap, reporting frames as the original frame count.
func imageScaleAssertFlattened(t *testing.T, got PreparedImage, frames, width, height int) {
	t.Helper()
	if got.FlattenedFrames != frames {
		t.Fatalf("FlattenedFrames = %d, want %d", got.FlattenedFrames, frames)
	}
	if len(got.Data) > MaxModelImageBytes {
		t.Fatalf("flattened bytes = %d, want <= %d", len(got.Data), MaxModelImageBytes)
	}
	if ImageBlockMediaType(got.MediaType) == "" || got.MediaType == "image/gif" {
		t.Fatalf("flattened media type = %q, want a still-image block type", got.MediaType)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(got.Data))
	if err != nil {
		t.Fatalf("flattened bytes do not decode: %v", err)
	}
	if cfg.Width != width || cfg.Height != height || got.Width != width || got.Height != height {
		t.Fatalf("flattened image is %dx%d (reported %dx%d), want %dx%d", cfg.Width, cfg.Height, got.Width, got.Height, width, height)
	}
}

// Canvases over the decode budget are refused by every image helper from the
// header alone. The fixtures are fully valid images, so a helper that skipped
// the budget would decode them and succeed.
func TestImageHelpersRefuseCanvasOverDecodeBudget(t *testing.T) {
	t.Parallel()
	// Prove the hand-built writers produce fully decodable images before
	// relying on them for the oversized headers.
	for name, small := range map[string][]byte{
		"png": imageScaleCraftGrayPNG(t, 2, 2),
		"gif": imageScaleCraftZeroGIF(t, 2, 2, 2),
	} {
		if _, format, err := image.Decode(bytes.NewReader(small)); err != nil || format != name {
			t.Fatalf("2x2 %s fixture does not fully decode: format %q err %v", name, format, err)
		}
	}
	if anim, err := gif.DecodeAll(bytes.NewReader(imageScaleCraftZeroGIF(t, 2, 2, 2))); err != nil || len(anim.Image) != 2 {
		t.Fatalf("2x2 two-frame GIF fixture does not fully decode: %v", err)
	}
	if anim, err := gif.DecodeAll(bytes.NewReader(imageScaleCraftZeroGIFOnScreen(t, 300, 200, 2))); err != nil || len(anim.Image) != 2 || anim.Config.Width != 300 || anim.Config.Height != 200 {
		t.Fatalf("two-frame GIF fixture on a 300x200 screen does not fully decode: %v", err)
	}

	bombs := map[string][]byte{
		"png":          imageScaleCraftGrayPNG(t, 10001, 10000),
		"gif":          imageScaleCraftZeroGIFOnScreen(t, 10001, 10000, 1),
		"animated gif": imageScaleCraftZeroGIFOnScreen(t, 10001, 10000, 2),
	}
	for name, bomb := range bombs {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(bomb))
		if err != nil || cfg.Width != 10001 || cfg.Height != 10000 {
			t.Fatalf("%s fixture header = %dx%d, %v; want 10001x10000", name, cfg.Width, cfg.Height, err)
		}
		if _, err := RasterMediaType(bomb); err == nil {
			t.Errorf("RasterMediaType accepted a 10001x10000 %s", name)
		}
		if _, _, err := NormalizeImageBlock(bomb); err == nil {
			t.Errorf("NormalizeImageBlock accepted a 10001x10000 %s", name)
		}
		if _, _, err := NormalizeOpenAIImageInput(bomb, "image/"+name); err == nil {
			t.Errorf("NormalizeOpenAIImageInput accepted a 10001x10000 %s", name)
		}
		if _, err := PrepareImageForModel(bomb); err == nil {
			t.Errorf("PrepareImageForModel accepted a 10001x10000 %s", name)
		}
	}
}

// Real screenshot sizes fit the decode budget in every helper: 5K and 6K
// Retina displays, and long full-page captures of a Retina browser window.
// Helpers that accept the format return the bytes untouched. Every helper's
// only canvas bound is checkDecodeBudget, so PrepareImageForModel downscales
// only the 6K screenshot: downscaling the 92 MP capture would cost seconds of
// CPU to prove the same bound the normalizers already prove.
func TestImageHelpersAcceptRealScreenshotSizes(t *testing.T) {
	t.Parallel()
	for _, size := range []struct {
		width, height int
		prepare       bool
	}{
		{6016, 3384, true},   // 6K Retina screenshot; a 5K one is smaller on both edges
		{2880, 32000, false}, // long Retina full-page capture
	} {
		data := imageScaleCraftGrayPNG(t, size.width, size.height)
		if got, err := RasterMediaType(data); err != nil || got != "image/png" {
			t.Errorf("%dx%d: RasterMediaType = %q, %v; want image/png", size.width, size.height, got, err)
		}
		if got, _, err := NormalizeImageBlock(data); err != nil || !bytes.Equal(got, data) {
			t.Errorf("%dx%d: NormalizeImageBlock changed or refused the bytes: %v", size.width, size.height, err)
		}
		if got, _, err := NormalizeOpenAIImageInput(data, "image/png"); err != nil || !bytes.Equal(got, data) {
			t.Errorf("%dx%d: NormalizeOpenAIImageInput changed or refused the bytes: %v", size.width, size.height, err)
		}
		if !size.prepare {
			continue
		}
		prepared, err := PrepareImageForModel(data)
		if err != nil {
			t.Errorf("%dx%d: PrepareImageForModel: %v", size.width, size.height, err)
			continue
		}
		if prepared.OriginalWidth != size.width || prepared.OriginalHeight != size.height || max(prepared.Width, prepared.Height) > MaxModelImageDimension {
			t.Errorf("%dx%d: prepared as %dx%d from %dx%d", size.width, size.height, prepared.Width, prepared.Height, prepared.OriginalWidth, prepared.OriginalHeight)
		}
	}
}

// Helpers decode a GIF one frame at a time, so memory holds one frame rather
// than all of them: fifty 1000x1000 frames would hold 50 MB if decoded
// together. The heap's footprint (HeapSys, which does not shrink) measures the
// peak, with the collector set to run after every few megabytes of garbage.
// Not parallel: it measures process-wide memory.
func TestImageHelpersHoldOneGIFFrameAtATime(t *testing.T) {
	data := imageScaleCraftZeroGIF(t, 1000, 1000, 50)
	defer debug.SetGCPercent(debug.SetGCPercent(5))
	heapGrowth := func(f func()) int64 {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		return int64(after.HeapSys) - int64(before.HeapSys)
	}
	const budget = 10 << 20
	if n := heapGrowth(func() {
		if got, err := RasterMediaType(data); err != nil || got != "image/gif" {
			t.Fatalf("RasterMediaType = %q, %v; want image/gif", got, err)
		}
	}); n > budget {
		t.Errorf("RasterMediaType grew the heap by %d bytes, want <= %d", n, budget)
	}
	if n := heapGrowth(func() {
		got, mediaType, err := NormalizeOpenAIImageInput(data, "image/gif")
		if err != nil || mediaType != "image/png" {
			t.Fatalf("NormalizeOpenAIImageInput = %q, %v; want the first frame as image/png", mediaType, err)
		}
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(got)); err != nil || cfg.Width != 1000 || cfg.Height != 1000 {
			t.Fatalf("flattened frame = %dx%d, %v; want 1000x1000", cfg.Width, cfg.Height, err)
		}
	}); n > budget {
		t.Errorf("NormalizeOpenAIImageInput grew the heap by %d bytes, want <= %d", n, budget)
	}
	if n := heapGrowth(func() {
		got, err := PrepareImageForModel(data)
		if err != nil || !bytes.Equal(got.Data, data) {
			t.Fatalf("PrepareImageForModel changed or refused an animated GIF under the cap: %v", err)
		}
	}); n > budget {
		t.Errorf("PrepareImageForModel grew the heap by %d bytes, want <= %d", n, budget)
	}
}

// imageScaleCraftZeroGIF hand-builds a valid GIF of the given frame count,
// every frame covering the whole canvas with color 0, without allocating the
// decoded canvas. LZW reduces long zero runs to a few KB per megapixel, and
// every frame shares one compressed body.
func imageScaleCraftZeroGIF(t *testing.T, width, height, frames int) []byte {
	t.Helper()
	var out bytes.Buffer
	out.WriteString("GIF89a")
	_ = binary.Write(&out, binary.LittleEndian, [2]uint16{uint16(width), uint16(height)})
	out.Write([]byte{0x80, 0, 0})                // global color table of 2 entries
	out.Write([]byte{0, 0, 0, 0xFF, 0xFF, 0xFF}) // black, white
	var frame bytes.Buffer
	frame.WriteByte(0x2C)
	_ = binary.Write(&frame, binary.LittleEndian, [4]uint16{0, 0, uint16(width), uint16(height)})
	frame.Write([]byte{0x00, 0x02}) // no local color table; LZW minimum code size 2
	var compressed bytes.Buffer
	zw := lzw.NewWriter(&compressed, lzw.LSB, 2)
	zeros := make([]byte, 1<<16)
	for remaining := width * height; remaining > 0; remaining -= len(zeros) {
		if _, err := zw.Write(zeros[:min(remaining, len(zeros))]); err != nil {
			t.Fatalf("lzw write: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("lzw close: %v", err)
	}
	for block := compressed.Bytes(); len(block) > 0; {
		n := min(len(block), 255)
		frame.WriteByte(byte(n))
		frame.Write(block[:n])
		block = block[n:]
	}
	frame.WriteByte(0x00)
	for range frames {
		out.Write(frame.Bytes())
	}
	out.WriteByte(0x3B)
	return out.Bytes()
}

// imageScaleCraftZeroGIFOnScreen builds a valid GIF of 2x2 zero frames on a
// logical screen of width x height. A frame may cover part of the screen, so
// the GIF decodes in full while its header declares the whole screen, and the
// fixture costs nothing to build however large that screen is.
func imageScaleCraftZeroGIFOnScreen(t *testing.T, width, height, frames int) []byte {
	t.Helper()
	data := imageScaleCraftZeroGIF(t, 2, 2, frames)
	binary.LittleEndian.PutUint16(data[6:8], uint16(width))
	binary.LittleEndian.PutUint16(data[8:10], uint16(height))
	return data
}

// imageScaleLoopedAnimatedGIF builds a multi-frame GIF with a loop-count
// extension, so a structural walk must skip extension sub-blocks to reach the
// image descriptors.
func imageScaleLoopedAnimatedGIF(t *testing.T, size, frames int) []byte {
	t.Helper()
	data := imageScaleAnimatedGIF(t, size, frames)
	// A decoded GIF carries LoopCount -1 for "no loop"; gif.EncodeAll writes
	// the NETSCAPE2.0 loop extension for any count >= 0 on a multi-frame GIF,
	// so re-encode through a GIF that sets one.
	decoded, err := gif.DecodeAll(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode animated GIF fixture: %v", err)
	}
	decoded.LoopCount = 3
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, decoded); err != nil {
		t.Fatalf("encode looped animated GIF fixture: %v", err)
	}
	looped := buf.Bytes()
	if !bytes.Contains(looped, []byte("NETSCAPE2.0")) {
		t.Fatal("looped animated GIF fixture is missing the NETSCAPE2.0 extension")
	}
	return looped
}

// imageScaleAppendCorruptFrame appends a structurally intact but undecodable
// frame to a valid GIF: a structural walk counts it, while no decoder can
// decode the file. The frame is checked on a small GIF, so that a large one is
// not decoded to build its fixture.
func imageScaleAppendCorruptFrame(t *testing.T, data []byte) []byte {
	t.Helper()
	if data[len(data)-1] != 0x3B {
		t.Fatal("GIF fixture does not end with a trailer byte")
	}
	// The trailer becomes an 8x8 image descriptor whose LZW data is garbage,
	// then a new trailer.
	appendTo := func(data []byte) []byte {
		return append(bytes.Clone(data[:len(data)-1]),
			0x2C, 0x00, 0x00, 0x00, 0x00, 0x08, 0x00, 0x08, 0x00, 0x00,
			0x08, 0x04, 'j', 'u', 'n', 'k', 0x00, 0x3B)
	}
	small := imageScaleCraftZeroGIF(t, 8, 8, 1)
	if _, err := gif.DecodeAll(bytes.NewReader(small)); err != nil {
		t.Fatalf("GIF without the corrupt frame must decode: %v", err)
	}
	if _, err := gif.DecodeAll(bytes.NewReader(appendTo(small))); err == nil {
		t.Fatal("fixture with a corrupt frame must not fully decode")
	}
	return appendTo(data)
}

// imageScaleCorruptThirdFrameGIF is a valid two-frame 8x8 GIF followed by an
// undecodable third frame.
func imageScaleCorruptThirdFrameGIF(t *testing.T) []byte {
	t.Helper()
	return imageScaleAppendCorruptFrame(t, imageScaleAnimatedGIF(t, 8, 2))
}

// gifFrameStats walks a GIF's blocks without decoding pixels: real GIFs
// (plain, loop-extended, and ending at a block boundary without a trailer)
// report their frame count and summed frame area, and a file whose blocks are
// cut short or unknown is refused.
func TestGIFFrameStats(t *testing.T) {
	t.Parallel()
	bareHeader := append([]byte("GIF89a"), 0x00, 0x08, 0x00, 0x08, 0x00, 0x00, 0x00) // header + screen descriptor, no color table
	unknownBlock := append(bytes.Clone(bareHeader), 0x55)
	twoFrames := imageScaleAnimatedGIF(t, 8, 2)

	tests := []struct {
		name   string
		data   []byte
		frames int
		area   int64
		ok     bool
	}{
		{"single frame", imageScaleAnimatedGIF(t, 8, 1), 1, 64, true},
		{"two frames", twoFrames, 2, 128, true},
		{"looped two frames", imageScaleLoopedAnimatedGIF(t, 8, 2), 2, 128, true},
		{"no trailer", twoFrames[:len(twoFrames)-1], 2, 128, true},
		{"large frames", imageScaleCraftZeroGIF(t, 3000, 2000, 3), 3, 18_000_000, true},
		{"truncated frame", twoFrames[:len(twoFrames)-5], 0, 0, false},
		{"no frames", append(bytes.Clone(bareHeader), 0x3B), 0, 0, false},
		{"header only", bareHeader, 0, 0, false},
		{"unknown block", unknownBlock, 0, 0, false},
		{"truncated header", bareHeader[:8], 0, 0, false},
		{"empty", nil, 0, 0, false},
	}
	for _, test := range tests {
		stats, err := gifFrameStats(test.data, nil)
		if stats.count != test.frames || stats.area != test.area || (err == nil) != test.ok {
			t.Errorf("%s: gifFrameStats = %d frames, area %d, %v; want %d frames, area %d, ok %v",
				test.name, stats.count, stats.area, err, test.frames, test.area, test.ok)
		}
	}
}

// decodeGIFFrames decodes every frame one at a time and refuses a frame that
// holds undecodable pixel data inside well-formed blocks.
func TestDecodeGIFFrames(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		data []byte
		ok   bool
	}{
		"two frames":          {imageScaleAnimatedGIF(t, 8, 2), true},
		"corrupt third frame": {imageScaleCorruptThirdFrameGIF(t), false},
	} {
		if err := decodeGIFFrames(test.data); (err == nil) != test.ok {
			t.Errorf("%s: decodeGIFFrames = %v, want ok %v", name, err, test.ok)
		}
	}
}

// An animated GIF reaches the model untouched only when every frame decodes.
// Over the byte cap it is flattened to its first frame, so frames after the
// first are dropped rather than decoded.
func TestPrepareImageForModelRejectsGIFWithCorruptLateFrame(t *testing.T) {
	// Not parallel: lowers the package-level cap on purpose.
	corruptThird := imageScaleCorruptThirdFrameGIF(t)
	if _, err := PrepareImageForModel(corruptThird); err == nil {
		t.Error("PrepareImageForModel accepted an under-cap GIF with a corrupt late frame")
	}

	old := MaxModelImageBytes
	MaxModelImageBytes = len(corruptThird) - 1
	defer func() { MaxModelImageBytes = old }()
	got, err := PrepareImageForModel(corruptThird)
	if err != nil {
		t.Fatalf("over-cap GIF with a corrupt late frame: %v; want it flattened to its first frame", err)
	}
	imageScaleAssertFlattened(t, got, 3, 8, 8)
}

// An animated GIF whose frames sum past the decode budget is flattened to its
// first frame even within the byte cap, and its later frames are never
// decoded: a corrupt frame past the budget does not refuse the read.
func TestPrepareImageForModelFlattensGIFOverFrameBudget(t *testing.T) {
	t.Parallel()
	frames := maxDecodedImagePixels/1_000_000 + 1
	data := imageScaleAppendCorruptFrame(t, imageScaleCraftZeroGIF(t, 1000, 1000, frames))
	if len(data) > MaxModelImageBytes {
		t.Fatalf("fixture is %d bytes, want <= %d so the frame budget is the trigger", len(data), MaxModelImageBytes)
	}
	got, err := PrepareImageForModel(data)
	if err != nil {
		t.Fatalf("PrepareImageForModel: %v; want the GIF flattened to its first frame", err)
	}
	imageScaleAssertFlattened(t, got, frames+1, 1000, 1000)
}

// Normalizing a GIF for the wire decodes only its first frame, which is all a
// re-encoded GIF carries: a corrupt later frame neither refuses the image nor
// costs a decode. read_file validates every frame before an animated GIF
// enters history.
func TestImageNormalizersDecodeOnlyTheFirstGIFFrame(t *testing.T) {
	t.Parallel()
	data := imageScaleCorruptThirdFrameGIF(t)
	if got, err := RasterMediaType(data); err != nil || got != "image/gif" {
		t.Errorf("RasterMediaType = %q, %v; want image/gif", got, err)
	}
	if got, mediaType, err := NormalizeImageBlock(data); err != nil || mediaType != "image/gif" || !bytes.Equal(got, data) {
		t.Errorf("NormalizeImageBlock = %q, %v; want the GIF unchanged", mediaType, err)
	}
	for name, normalize := range map[string]func() ([]byte, string, error){
		"NormalizeOpenAIImageInput": func() ([]byte, string, error) { return NormalizeOpenAIImageInput(data, "image/gif") },
		"NormalizeImage":            func() ([]byte, string, error) { return NormalizeImage(data, GoogleInlineImageMediaType) },
	} {
		got, mediaType, err := normalize()
		if err != nil || mediaType != "image/png" {
			t.Errorf("%s = %q, %v; want the first frame as image/png", name, mediaType, err)
			continue
		}
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(got)); err != nil || cfg.Width != 8 || cfg.Height != 8 {
			t.Errorf("%s returned %dx%d, %v; want the 8x8 first frame", name, cfg.Width, cfg.Height, err)
		}
	}
}

// A GIF frame may cover only part of the logical screen. Flattening places the
// first frame where it sits on the full canvas, so the still image has the
// GIF's reported size and the frame is not stretched.
func TestPrepareImageForModelFlattensOffsetFirstFrameOntoCanvas(t *testing.T) {
	// Not parallel: lowers the package-level cap on purpose.
	palette := color.Palette{color.RGBA{A: 0xFF}, color.RGBA{R: 0xFF, A: 0xFF}}
	first := image.NewPaletted(image.Rect(16, 16, 48, 48), palette)
	for i := range first.Pix {
		first.Pix[i] = 1
	}
	// A noisy second frame makes the GIF larger than its flat first frame
	// re-encoded, so a cap just under the GIF's size is the trigger.
	second := image.NewPaletted(image.Rect(0, 0, 64, 64), palette)
	rnd := rand.New(rand.NewSource(1))
	for i := range second.Pix {
		second.Pix[i] = uint8(rnd.Intn(2))
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{
		Image:  []*image.Paletted{first, second},
		Delay:  []int{0, 0},
		Config: image.Config{ColorModel: palette, Width: 64, Height: 64},
	}); err != nil {
		t.Fatalf("encode offset-frame GIF fixture: %v", err)
	}
	data := buf.Bytes()
	old := MaxModelImageBytes
	MaxModelImageBytes = len(data) - 1
	defer func() { MaxModelImageBytes = old }()
	got, err := PrepareImageForModel(data)
	if err != nil {
		t.Fatalf("PrepareImageForModel: %v", err)
	}
	imageScaleAssertFlattened(t, got, 2, 64, 64)
	still, _, err := image.Decode(bytes.NewReader(got.Data))
	if err != nil {
		t.Fatalf("decode flattened image: %v", err)
	}
	if r, _, _, a := still.At(32, 32).RGBA(); r != 0xFFFF || a != 0xFFFF {
		t.Errorf("pixel inside the first frame = %v, want opaque red", still.At(32, 32))
	}
	if r, _, _, _ := still.At(4, 4).RGBA(); r != 0 {
		t.Errorf("pixel outside the first frame = %v, want no frame color", still.At(4, 4))
	}
}

// An over-cap single-frame GIF takes the ordinary oversized-image path and is
// never reported as a flattened animation.
func TestPrepareImageForModelOverCapSingleFrameGIFIsNotFlattened(t *testing.T) {
	// Not parallel: lowers the package-level cap on purpose.
	data := imageScaleAnimatedGIF(t, 64, 1)
	old := MaxModelImageBytes
	MaxModelImageBytes = len(data) - 1
	defer func() { MaxModelImageBytes = old }()
	got, err := PrepareImageForModel(data)
	if err != nil {
		t.Fatalf("PrepareImageForModel: %v", err)
	}
	if got.FlattenedFrames != 0 {
		t.Fatalf("single-frame GIF reported FlattenedFrames = %d, want 0", got.FlattenedFrames)
	}
	if len(got.Data) > MaxModelImageBytes {
		t.Fatalf("re-encoded bytes = %d, want <= %d", len(got.Data), MaxModelImageBytes)
	}
}
