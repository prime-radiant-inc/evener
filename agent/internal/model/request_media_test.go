package model

import (
	"fmt"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func toolImageMessage() llm.Message {
	return llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID:     "img-1",
			ImageData:      []byte("png-bytes"),
			ImageMediaType: "image/png",
		},
	}}}
}

// TestImageCountLimitDetection pins the rejection classifier: it recognizes the
// cap phrasings providers use, parses a stated cap, and never reads a
// capability rejection into a count limit.
func TestImageCountLimitDetection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		message string
		wantMax int
		want    bool
	}{
		{name: "unnumbered", message: "too many images", want: true},
		{name: "observed gateway", message: "lunaroute error (status=400): chat.completions(stream) failed: too many images: max 16 images per request, got 18", wantMax: 16, want: true},
		{name: "at most", message: "at most 8 images per request", wantMax: 8, want: true},
		{name: "more than", message: "model does not support more than 1 image per request", wantMax: 1, want: true},
		{name: "maximum of", message: "maximum of 4 images", wantMax: 4, want: true},
		{name: "limit of", message: "limit of 10 images", wantMax: 10, want: true},
		{name: "maximum number of", message: "request exceeds the maximum number of images", want: true},
		{name: "after noun", message: "maximum number of images: 16", wantMax: 16, want: true},
		{name: "max_images snake", message: "max_images=16 exceeded", wantMax: 16, want: true},
		{name: "too_many_images code", message: "code too_many_images", want: true},
		{name: "invalid image number", message: "invalid image: 400"},
		{name: "decode image bytes", message: "failed to decode image: 12345 bytes"},
		{name: "invalid parameter", message: "invalid parameter: temperature"},
		{name: "image normalization", message: "image normalization failed"},
		{name: "minimum", message: "request requires more than 1 image"},
		{name: "image too large", message: "image exceeds maximum dimensions"},
		{name: "context length", message: "maximum context length exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := llm.ErrorFromHTTPStatus("anthropic", 400, tc.message, nil, nil)
			maxImages, ok := imageCountLimit(err)
			if ok != tc.want || maxImages != tc.wantMax {
				t.Fatalf("imageCountLimit(%q) = (%d, %v), want (%d, %v)", tc.message, maxImages, ok, tc.wantMax, tc.want)
			}
			if IsUnsupportedImageRejection(err) {
				t.Fatalf("IsUnsupportedImageRejection(%q) = true; a cap or unrelated error is not a vision-capability rejection", tc.message)
			}
		})
	}
}

// TestRecoverToolResultImageCapDoesNotRetry pins that retryable classes, auth
// failures, unrelated invalid requests, and requests with no evictable
// tool-result image never trigger the eviction retry.
func TestRecoverToolResultImageCapDoesNotRetry(t *testing.T) {
	t.Parallel()
	req := llm.Request{Messages: []llm.Message{toolImageMessage()}}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "rate limit", err: llm.ErrorFromHTTPStatus("gw", 429, "too many images: max 16 images per request", nil, nil)},
		{name: "server", err: llm.ErrorFromHTTPStatus("gw", 500, "too many images: max 16 images per request", nil, nil)},
		{name: "auth", err: llm.ErrorFromHTTPStatus("gw", 401, "too many images: max 16 images per request", nil, nil)},
		{name: "unrelated 400", err: llm.ErrorFromHTTPStatus("gw", 400, "invalid parameter: temperature", nil, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if len((&Recovery{}).ClaimImageCapRetry(tc.err, req)) != 0 {
				t.Fatalf("ClaimImageCapRetry(%v) retried; want false", tc.err)
			}
		})
	}

	userOnly := llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("png-bytes"), MediaType: "image/png"}},
	}}}}
	capErr := llm.ErrorFromHTTPStatus("gw", 400, "too many images: max 16 images per request", nil, nil)
	if len((&Recovery{}).ClaimImageCapRetry(capErr, userOnly)) != 0 {
		t.Fatal("ClaimImageCapRetry retried user-only images; there is nothing evictable")
	}
}

// TestNativeVisionTryOnce_NonImageErrorsDoNotTripLatch ensures 429, 5xx,
// 401/403, context-length overflow, non-image 400s, and image-normalization
// 400s never trip the native-image-unsupported latch.
func TestNativeVisionTryOnce_NonImageErrorsDoNotTripLatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
	}{
		{"429 rate limit", llm.ErrorFromHTTPStatus("gw", 429, "rate limit exceeded", nil, nil)},
		{"500 server", llm.ErrorFromHTTPStatus("gw", 500, "internal server error", nil, nil)},
		{"503 server", llm.ErrorFromHTTPStatus("gw", 503, "service unavailable", nil, nil)},
		{"401 auth", llm.ErrorFromHTTPStatus("gw", 401, "invalid api key", nil, nil)},
		{"403 access denied", llm.ErrorFromHTTPStatus("gw", 403, "forbidden: image_url", nil, nil)},
		{"413 context length", llm.ErrorFromHTTPStatus("gw", 413, "payload too large", nil, nil)},
		{"400 context length", llm.ErrorFromHTTPStatus("gw", 400, "maximum context length exceeded with image", nil, nil)},
		{"400 non-image param", llm.ErrorFromHTTPStatus("gw", 400, "invalid parameter: temperature", nil, nil)},
		{"400 image normalization", llm.ErrorFromHTTPStatus("gw", 400, "image normalization failed", nil, nil)},
		{"400 image too large", llm.ErrorFromHTTPStatus("gw", 400, "image exceeds maximum dimensions", nil, nil)},
		{"400 provider named vision", llm.ErrorFromHTTPStatus("vision", 400, "unsupported parameter: top_k", nil, nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if IsUnsupportedImageRejection(tc.err) {
				t.Fatalf("IsUnsupportedImageRejection(%v) = true, want false", tc.err)
			}
		})
	}
}

func TestImageByteBudgetRecognition(t *testing.T) {
	t.Parallel()
	body := []byte(`{"error":{"message":"images normalize to 31563895 bytes, over this endpoint's 31457280-byte request budget"}}`)
	wrapped := fmt.Errorf("send: %w", llm.ClassifyHTTPError("messages.create", 413, nil, body, registry.Resolved{Instance: "anthropic"}))
	if used, limit, ok := ImageByteRejection(wrapped); !ok || used != 31563895 || limit != 31457280 {
		t.Fatalf("budget = %d/%d, recognized = %t", used, limit, ok)
	}
	for _, err := range []error{
		llm.ErrorFromHTTPStatus("test", 413, "images normalize to 100 bytes, over this endpoint's 101-byte request budget", nil, nil),
		llm.ErrorFromHTTPStatus("test", 413, "images normalize to 100 bytes, over this endpoint's 0-byte request budget", nil, nil),
		llm.ErrorFromHTTPStatus("test", 413, "payload too large", nil, nil),
		llm.ErrorFromHTTPStatus("test", 400, wrapped.Error(), nil, nil),
		llm.ErrorFromHTTPStatus("test", 413, "image too large: 10000 bytes", nil, nil),
		llm.ErrorFromHTTPStatus("test", 413, "request exceeds 10000-byte request budget", nil, nil),
	} {
		if _, _, ok := ImageByteRejection(err); ok {
			t.Errorf("unexpected image budget for %v", err)
		}
	}
}
