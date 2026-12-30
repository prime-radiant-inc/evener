package agenttest

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"testing"
)

func validImageFixture(t *testing.T, format string, encode func(io.Writer, image.Image) error) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 0x10, G: 0x20, B: 0x30, A: 0xff})
	var data bytes.Buffer
	if err := encode(&data, img); err != nil {
		t.Fatalf("encode %s fixture: %v", format, err)
	}
	return data.Bytes()
}

// PNG returns a one-pixel PNG.
func PNG(t *testing.T) []byte {
	t.Helper()
	return validImageFixture(t, "PNG", png.Encode)
}

// JPEG returns a one-pixel JPEG.
func JPEG(t *testing.T) []byte {
	t.Helper()
	return validImageFixture(t, "JPEG", func(w io.Writer, img image.Image) error {
		return jpeg.Encode(w, img, nil)
	})
}

// PDF builds the smallest PDF a parser will open: a catalog, a
// page tree and one page, with the cross-reference offsets recorded as the
// objects are written so they are correct by construction.
func PDF(t *testing.T) []byte {
	t.Helper()
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 72 72] /Resources << >> >>",
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for i, body := range objects {
		offsets[i] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefOffset := buf.Len()
	// Each entry takes exactly 20 bytes. Object 0 heads the free list.
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objects)+1)
	buf.WriteString("0000000000 65535 f \n")
	for _, offset := range offsets {
		fmt.Fprintf(&buf, "%010d %05d n \n", offset, 0)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	return buf.Bytes()
}
