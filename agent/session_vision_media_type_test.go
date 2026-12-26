package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// A result that names no media type is described as a PNG image, not as a
// document.
func TestDescribeImageDefaultsAnUnnamedMediaTypeToPNG(t *testing.T) {
	var sent llm.Request
	sess := s3cov_visionSession(t, SessionConfig{}, func(req llm.Request) llm.Response {
		sent = req
		return llm.Response{Message: llm.Assistant("described")}
	})
	if got := sess.describeImage(context.Background(), tool.ExecResult{ImageData: []byte("image")}); got != "described" {
		t.Fatalf("description = %q", got)
	}
	var image *llm.ImageData
	for _, m := range sent.Messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentImage {
				image = p.Image
			}
			if p.Kind == llm.ContentDocument {
				t.Fatal("an unnamed media type was sent as a document")
			}
		}
	}
	if image == nil || image.MediaType != "image/png" {
		t.Fatalf("image part = %#v, want an image/png part", image)
	}
}
