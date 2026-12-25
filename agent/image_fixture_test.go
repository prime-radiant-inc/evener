package agent

import (
	"bytes"
	"encoding/base64"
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

func validPNGFixture(t *testing.T) []byte {
	t.Helper()
	return validImageFixture(t, "PNG", png.Encode)
}

func validJPEGFixture(t *testing.T) []byte {
	t.Helper()
	return validImageFixture(t, "JPEG", func(w io.Writer, img image.Image) error {
		return jpeg.Encode(w, img, nil)
	})
}

func validWebPFixture(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString("UklGRjAAAABXRUJQVlA4ICQAAABwAQCdASoBAAEAAgA0JYwCdAGIQAD++ZNsGW2xURhNJHYAAAA=")
	if err != nil {
		t.Fatalf("decode WebP fixture: %v", err)
	}
	return data
}

// validPDFFixture builds the smallest PDF a parser will actually open: a
// catalog, a page tree, and one page, followed by a cross-reference table whose
// byte offsets are RECORDED AS THE OBJECTS ARE WRITTEN rather than typed in.
//
// That last part is the whole point. A hand-pasted PDF blob whose xref offsets
// are wrong still contains every marker a grep looks for -- %PDF, xref,
// trailer, startxref, %%EOF -- and a previous attempt at this fixture shipped
// exactly that (three of its four offsets pointed at nothing). Offsets computed
// from buf.Len() are correct by construction.
func validPDFFixture(t *testing.T) []byte {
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
	// Every xref entry is exactly 20 bytes: 10-digit offset, space, 5-digit
	// generation, space, type, space, newline. Object 0 is the head of the
	// free list at generation 65535, as the format requires.
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objects)+1)
	buf.WriteString("0000000000 65535 f \n")
	for _, offset := range offsets {
		fmt.Fprintf(&buf, "%010d %05d n \n", offset, 0)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	return buf.Bytes()
}
