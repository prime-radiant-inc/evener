package model

import (
	"cmp"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// RejectsUserImages needs a refusal on user images alone. A mixed request
// gets tool-result recovery first, and refusing one format says nothing
// about other attachments in history.
func RejectsUserImages(err error, req *llm.Request) bool {
	if !IsUnsupportedImageRejection(err) || !slices.ContainsFunc(req.Messages, MessageHasUserImage) || hasToolResultImage(*req) {
		return false
	}
	text := sanitizedProviderErrorText(err)
	return !strings.Contains(text, "image format") && !strings.Contains(text, "image_format")
}

// A 413 alone can describe a document, a single large file or the whole
// request. Only an explicit aggregate image budget justifies omitting images.
var imageByteBudgetPattern = regexp.MustCompile(`(?i)\bimages normalize to (\d+) bytes, over this endpoint's (\d+)-byte request budget\b`)

func ImageByteRejection(err error) (used, limit int, ok bool) {
	providerErr, ok := errors.AsType[llm.Error](err)
	if !ok || providerErr.StatusCode() != http.StatusRequestEntityTooLarge {
		return 0, 0, false
	}
	match := imageByteBudgetPattern.FindStringSubmatch(providerErr.Error())
	if match == nil {
		return 0, 0, false
	}
	used, usedErr := strconv.Atoi(match[1])
	limit, limitErr := strconv.Atoi(match[2])
	return used, limit, usedErr == nil && limitErr == nil && used > limit && limit > 0
}

func MessageHasUserImage(m llm.Message) bool {
	return m.Role == llm.RoleUser && slices.ContainsFunc(m.Content, func(p llm.ContentPart) bool {
		return p.Kind == llm.ContentImage && p.Image != nil
	})
}

// DocumentRejectionEvidence reports whether a provider rejection names the
// document payload — the only evidence that justifies suppressing it for the
// rest of the session (#4465). It reads the provider's own rejection, not
// Evener's configuration hint (which mentions the provider's documentation) or
// the provider identity label.
func DocumentRejectionEvidence(err error) bool {
	text := sanitizedProviderErrorText(err)
	return strings.Contains(text, "document") || strings.Contains(text, "pdf")
}

// sanitizedProviderErrorText returns the lowercased provider rejection text
// and error code with Evener's hint and provider identity removed, so a
// provider name or hint cannot match media-rejection keywords.
func sanitizedProviderErrorText(err error) string {
	text := err.Error()
	if hint := llm.ErrorHint(err); hint != "" {
		text = strings.Replace(text, " (hint: "+hint+")", "", 1)
	}
	if providerErr, ok := errors.AsType[llm.Error](err); ok {
		if name := providerErr.Provider(); name != "" {
			text = strings.ReplaceAll(text, name, "")
		}
		if code := strings.TrimSpace(providerErr.ErrorCode()); code != "" {
			text += " " + code
		}
	}
	return strings.ToLower(text)
}

// IsUnsupportedImageRejection reports a typed 4xx provider error saying the
// model/endpoint does not support image or multimodal input. It excludes
// 429/5xx/401/403/404/413, context-length and content-filter errors, image
// normalization errors, and unrelated 400s.
func IsUnsupportedImageRejection(err error) bool {
	if llm.Kind(err) != llm.KindInvalidRequest || llm.IsImageNormalizationError(err) {
		return false
	}
	haystack := sanitizedProviderErrorText(err)
	// A per-request image-count cap is not a capability statement: the model
	// does see images, it just cannot take this many at once (#8569).
	if _, limited := imageCountLimitText(haystack); limited {
		return false
	}
	containsAny := func(needles []string) bool {
		return slices.ContainsFunc(needles, func(s string) bool { return strings.Contains(haystack, s) })
	}
	return containsAny([]string{"image", "vision", "multimodal"}) && containsAny([]string{
		"not support", "unsupported", "doesn't support",
		"only supported", "no endpoint", "unknown variant",
		"invalid content type", "invalid type", "unexpected type",
		"cannot process", "can't process", "cannot accept", "can't accept",
		"not a vision", "no vision", "without vision", "text-only", "text only",
		"not allowed", "not permitted", "not enabled", "not available", "not accepted", "not compatible",
	})
}

// imageCountLimitPattern matches a stated per-request image cap, either
// "max 16 images"/"at most 16 images"/"limit of 16 images" or
// "maximum number of images: 16"/"max_images=16". Every branch requires an
// explicit limit keyword so unrelated errors like "invalid image: 400" never
// match.
var imageCountLimitPattern = regexp.MustCompile(`(?:(?:max(?:imum)?|limit|at most|up to|(?:no|not support) more than)(?:\s+(?:number|count|of|allowed|per|request|is))*\s*[:=]?\s*(\d+)\s+images?|(?:max(?:imum)?|limit)(?:[\s_]+(?:number|count|of|allowed|per|request))*[\s_]+images?\s*(?:is\s*)?[:=]\s*(\d+))`)

// imageCountLimitPhrases name a per-request image cap without a number.
var imageCountLimitPhrases = []string{
	"too many images",
	"too_many_images",
	"maximum number of images",
	"image limit exceeded",
	"exceeded the image limit",
	"exceeds the image limit",
}

// imageCountLimitText reports whether provider error text rejects a request for
// carrying more images than the endpoint accepts, returning a stated cap.
func imageCountLimitText(text string) (maxImages int, ok bool) {
	if !strings.Contains(text, "image") {
		return 0, false
	}
	if m := imageCountLimitPattern.FindStringSubmatch(text); m != nil {
		if n, err := strconv.Atoi(cmp.Or(m[1], m[2])); err == nil && n > 0 {
			maxImages = n
		}
		return maxImages, true
	}
	return 0, slices.ContainsFunc(imageCountLimitPhrases, func(p string) bool { return strings.Contains(text, p) })
}

// imageCountLimit reports a provider 4xx rejecting a request for carrying too
// many images, and the stated per-request cap when there is one.
func imageCountLimit(err error) (int, bool) {
	if llm.Kind(err) != llm.KindInvalidRequest || llm.IsImageNormalizationError(err) {
		return 0, false
	}
	return imageCountLimitText(sanitizedProviderErrorText(err))
}

// isImageCountLimitRejection reports a provider 4xx rejecting too many images.
func isImageCountLimitRejection(err error) bool {
	_, ok := imageCountLimit(err)
	return ok
}

type RejectedToolResultImage struct {
	Path   string
	Result tool.ExecResult
}

func ToolResultImagesInRequest(req llm.Request) []RejectedToolResultImage {
	var out []RejectedToolResultImage
	var seen map[string]bool
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 || !llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
				continue
			}
			id := p.ToolResult.ToolCallID
			if id != "" {
				if seen[id] {
					continue
				}
				if seen == nil {
					seen = map[string]bool{}
				}
				seen[id] = true
			}
			out = append(out, RejectedToolResultImage{Result: tool.ExecResult{
				CallID: id, ToolName: p.ToolResult.Name, ImageData: p.ToolResult.ImageData,
				ImageMediaType: p.ToolResult.ImageMediaType,
			}})
		}
	}
	if len(out) == 0 || len(seen) == 0 {
		return out
	}
	type readImageArgs struct {
		FilePath     string `json:"file_path"`
		VisionPrompt string `json:"vision_prompt"`
	}
	metaByID := make(map[string]readImageArgs, len(seen))
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind != llm.ContentToolCall || p.ToolCall == nil || !seen[p.ToolCall.ID] {
				continue
			}
			var args readImageArgs
			if json.Unmarshal(p.ToolCall.Arguments, &args) == nil {
				metaByID[p.ToolCall.ID] = args
			}
		}
	}
	for i := range out {
		if meta, ok := metaByID[out[i].Result.CallID]; ok {
			out[i].Path = meta.FilePath
			out[i].Result.ImagePrompt = meta.VisionPrompt
		}
	}
	return out
}

// hasToolResultImage reports whether req carries at least one tool-result
// raster image payload, short-circuiting on the first match.
func hasToolResultImage(req llm.Request) bool {
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil &&
				len(p.ToolResult.ImageData) > 0 && llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
				return true
			}
		}
	}
	return false
}

// RequestImageSummary counts every image req carries (user ContentImage parts
// and tool-result raster payloads) and collects deduplicated non-empty
// tool-result image call IDs in chronological request order in a single pass.
func RequestImageSummary(req llm.Request) (total int, toolIDs []string) {
	var seen map[string]struct{}
	for _, m := range req.Messages {
		for _, p := range m.Content {
			switch p.Kind {
			case llm.ContentImage:
				if p.Image != nil {
					total++
				}
			case llm.ContentToolResult:
				if p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 || !llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
					continue
				}
				total++
				id := p.ToolResult.ToolCallID
				if id == "" {
					continue
				}
				if _, dup := seen[id]; dup {
					continue
				}
				if seen == nil {
					seen = map[string]struct{}{}
				}
				seen[id] = struct{}{}
				toolIDs = append(toolIDs, id)
			}
		}
	}
	return total, toolIDs
}

// IsDocumentPayloadSizeRejection reports a request-size rejection (HTTP 413 or
// its error code). Compaction cannot recover one caused by the newest tool
// results, because compaction preserves that tail (#4465).
func IsDocumentPayloadSizeRejection(err error) bool {
	providerErr, ok := errors.AsType[llm.Error](err)
	if !ok {
		return false
	}
	if providerErr.StatusCode() == 413 {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(providerErr.ErrorCode())) {
	case "request_too_large", "payload_too_large", "too_large":
		return true
	}
	return false
}

// toolResultDocumentCallIDs returns the tool-call IDs of the tool-result
// document payloads a request carries.
func toolResultDocumentCallIDs(req llm.Request) []string {
	var ids []string
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 {
				continue
			}
			if !llm.IsDocumentMediaType(p.ToolResult.ImageMediaType) {
				continue
			}
			ids = append(ids, p.ToolResult.ToolCallID)
		}
	}
	return ids
}
