package filetool

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"strings"
	"testing"

	"golang.org/x/image/bmp"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
)

// readFileMediaImage is a deterministic two-tone image of the given size, the
// raster behind the media fixtures.
func readFileMediaImage(width, height int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			if (x+y)%2 == 0 {
				img.SetRGBA(x, y, color.RGBA{R: 0x30, G: 0x90, B: 0xC0, A: 0xFF})
			} else {
				img.SetRGBA(x, y, color.RGBA{R: 0xA0, G: 0x20, B: 0x40, A: 0xFF})
			}
		}
	}
	return img
}

// A small BMP is re-encoded to PNG at the same pixel dimensions, so read_file
// must not claim coordinates moved: it emits no "multiply coordinates by 1.00"
// note for an image that was only format-converted.
func TestReadFileSmallBMPReencodeHasNoCoordinateNote(t *testing.T) {
	t.Parallel()
	var bitmap bytes.Buffer
	if err := bmp.Encode(&bitmap, readFileMediaImage(100, 100)); err != nil {
		t.Fatalf("encode BMP fixture: %v", err)
	}
	payload := "[image: small.bmp]\n" + base64.StdEncoding.EncodeToString(bitmap.Bytes())
	tracked := 0
	tracker := Tracker{
		TrackRead:              func(string) { tracked++ },
		ReadBeforeWriteWarning: func(string) string { return "" },
	}
	v, err := ReadWith(context.Background(), map[string]any{"file_path": "small.bmp"}, tracker,
		func(string, *int, *int) (string, execenv.ReadFileMeta, error) {
			return payload, execenv.ReadFileMeta{}, nil
		})
	if err != nil {
		t.Fatalf("read_file(small.bmp): %v", err)
	}
	if tracked != 1 {
		t.Fatalf("read_file tracked %d reads, want 1", tracked)
	}
	img, ok := v.(tool.ImageResult)
	if !ok {
		t.Fatalf("read_file(small.bmp) returned %T, want tool.ImageResult", v)
	}
	if img.MediaType != "image/png" {
		t.Fatalf("prepared media type = %q, want image/png", img.MediaType)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(img.Data))
	if err != nil {
		t.Fatalf("returned image bytes do not decode: %v", err)
	}
	if cfg.Width != 100 || cfg.Height != 100 {
		t.Fatalf("returned image decodes to %dx%d, want 100x100 (dimensions unchanged)", cfg.Width, cfg.Height)
	}
	if strings.Contains(img.Text, "multiply coordinates") || strings.Contains(img.Text, "1.00") {
		t.Fatalf("small BMP re-encode emitted a coordinate note: %q", img.Text)
	}
}

// pages on a text or image file is refused before the read is tracked, so a
// refused read never satisfies read-before-write; the same read without pages
// succeeds and tracks.
func TestReadFilePagesOnNonPDFIsRefusedBeforeTracking(t *testing.T) {
	t.Parallel()
	pngPayload := "[image: pic.png]\n" + base64.StdEncoding.EncodeToString(agenttest.PNG(t))
	for _, tc := range []struct{ name, path, payload string }{
		{name: "text", path: "notes.txt", payload: "1\tplain text\n"},
		{name: "image", path: "pic.png", payload: pngPayload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracked := 0
			tracker := Tracker{
				TrackRead:              func(string) { tracked++ },
				ReadBeforeWriteWarning: func(string) string { return "" },
			}
			read := func(string, *int, *int) (string, execenv.ReadFileMeta, error) {
				return tc.payload, execenv.ReadFileMeta{}, nil
			}
			v, err := ReadWith(context.Background(), map[string]any{
				"file_path": tc.path,
				"pages":     "1-2",
			}, tracker, read)
			if !errors.Is(err, ErrPagesOnNonPDF) {
				t.Fatalf("read_file(pages 1-2) on %s = (%T, %v), want ErrPagesOnNonPDF", tc.path, v, err)
			}
			if tracked != 0 {
				t.Fatalf("rejected pages call on %s tracked the read %d times; want 0 (read-before-write must not be satisfied)", tc.path, tracked)
			}

			// Control: the same payload without pages succeeds and tracks,
			// so the zero above is the rejection and not a dead guard.
			if _, err := ReadWith(context.Background(), map[string]any{
				"file_path": tc.path,
			}, tracker, read); err != nil {
				t.Fatalf("read_file(%s) without pages: %v", tc.path, err)
			}
			if tracked != 1 {
				t.Fatalf("control read of %s tracked %d times, want 1", tc.path, tracked)
			}
		})
	}
}
