package agent

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// A 413 alone can describe a document, a single large file or the whole
// request. Only an explicit aggregate image budget justifies omitting images.
var imageByteBudgetPattern = regexp.MustCompile(`(?i)\bimages normalize to (\d+) bytes, over this endpoint's (\d+)-byte request budget\b`)

func imageByteRejection(err error) (used, limit int, ok bool) {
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

// Local encoding can differ from the endpoint's normalization. Remember the
// successful cutoff for that image set as well as the advertised limit, without
// retaining the images themselves. Tool results have immutable call identities.
type imageByteBudget struct {
	limit int
	tools []toolImageSize
	users [][sha256.Size]byte
}

type toolImageSize struct {
	callID string
	bytes  int
}

type imageBatch struct {
	tools []toolImageSize
	users [][sha256.Size]byte
	total int
}

func measureImages(protocol string, messages []llm.Message) imageBatch {
	var batch imageBatch
	for _, m := range messages {
		for _, p := range m.Content {
			switch p.Kind {
			case llm.ContentImage:
				if img := p.Image; img != nil {
					batch.total += llm.ImageWireBytes(protocol, img.Data, img.MediaType)
					batch.users = append(batch.users, sha256.Sum256(img.Data))
				}
			case llm.ContentToolResult:
				if tr := p.ToolResult; tr != nil && len(tr.ImageData) > 0 && llm.IsImageMediaType(tr.ImageMediaType) {
					n := llm.ImageWireBytes(protocol, tr.ImageData, tr.ImageMediaType)
					batch.tools = append(batch.tools, toolImageSize{tr.ToolCallID, n})
					batch.total += n
				}
			}
		}
	}
	return batch
}

// The newest tool image and every user attachment are protected.
func (b imageBatch) dropCount(start, excess int) int {
	i := start
	for excess > 0 && i+1 < len(b.tools) {
		excess -= b.tools[i].bytes
		i++
	}
	return i
}

type toolImageOmission struct {
	original, projected *llm.ToolResultData
}

type omittedToolImages map[string]toolImageOmission

func omitOldestToolImages(messages []llm.Message, count int) ([]llm.Message, omittedToolImages) {
	if count == 0 {
		return messages, nil
	}
	omitted := make(omittedToolImages, count)
	out := slices.Clone(messages)
	for i, m := range messages {
		copied := false
		for j, p := range m.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 || !llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
				continue
			}
			if !copied {
				out[i].Content = slices.Clone(m.Content)
				copied = true
			}
			tr := *p.ToolResult
			tr.ImageData, tr.ImageMediaType = nil, ""
			appendToolResultNote(&tr, "[tool image omitted: provider image byte limit]")
			out[i].Content[j].ToolResult = &tr
			omitted[tr.ToolCallID] = toolImageOmission{original: p.ToolResult, projected: &tr}
			count--
			if count == 0 {
				return out, omitted
			}
		}
	}
	return out, omitted
}

// Price appended turns with the same results the model will see.
func (omitted omittedToolImages) forEstimate(history []schema.Turn) []schema.Turn {
	var out []schema.Turn
	for i := range history {
		parts := history[i].Message.Content
		copied := false
		for j, p := range parts {
			if p.ToolResult == nil {
				continue
			}
			change, ok := omitted[p.ToolResult.ToolCallID]
			if !ok {
				continue
			}
			if out == nil {
				out = slices.Clone(history)
			}
			if !copied {
				out[i].Message.Content = slices.Clone(parts)
				copied = true
			}
			out[i].Message.Content[j].ToolResult = change.projected
		}
	}
	if out == nil {
		return history
	}
	return out
}

// Price only images that changed from visible to omitted. Subtracting every
// omission would credit the same old images again on every follow-up.
func (omitted omittedToolImages) measuredSavings(target registry.Resolved, sent []string) int {
	estimator := llm.TokenPartEstimatorFor(target)
	var before, after llm.TokenParts
	for _, id := range sent {
		if change, ok := omitted[id]; ok {
			m := llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: change.original}}}
			before = before.Add(estimator.Parts(m))
			m.Content[0].ToolResult = change.projected
			after = after.Add(estimator.Parts(m))
		}
	}
	return before.Total() - after.Total()
}

func (s *Session) projectImageByteBudget(target registry.Resolved, messages []llm.Message) ([]llm.Message, omittedToolImages) {
	s.mu.Lock()
	budget, known := s.mediaReplay.imageBudgets[nativeImageUnsupportedKey{Provider: target.Instance, Model: target.ModelID}]
	s.mu.Unlock()
	if !known {
		return messages, nil
	}
	batch := measureImages(target.Protocol, messages)
	drop := batch.dropCount(0, batch.total-budget.limit)
	// While the accepted images are still present, appending images can
	// displace older ones but cannot make a rejected image fit again.
	start := slices.Index(batch.tools, budget.tools[0])
	end := start + len(budget.tools)
	if start >= 0 && end <= len(batch.tools) && slices.Equal(batch.tools[start:end], budget.tools) &&
		len(batch.users) >= len(budget.users) && slices.Equal(batch.users[:len(budget.users)], budget.users) {
		if end == len(batch.tools) && len(batch.users) == len(budget.users) {
			drop = start
		} else {
			drop = max(start, drop)
		}
	}
	return omitOldestToolImages(messages, drop)
}

func (s *Session) rememberImageBudget(target registry.Resolved, batch imageBatch, dropped, used, limit int) {
	key := nativeImageUnsupportedKey{Provider: target.Instance, Model: target.ModelID}
	s.mu.Lock()
	if s.mediaReplay.imageBudgets == nil {
		s.mediaReplay.imageBudgets = make(map[nativeImageUnsupportedKey]imageByteBudget)
	}
	s.mediaReplay.imageBudgets[key] = imageByteBudget{limit: limit, tools: batch.tools[dropped:], users: batch.users}
	s.mu.Unlock()
	s.emit(events.WarningData{
		Source: string(diagnostic.SourceProvider), Code: "image_byte_budget",
		Title:   "Older tool images omitted",
		Message: fmt.Sprintf("The provider reported %d image bytes against a %d-byte limit. Continued without %s.", used, limit, pluralizedUnit(dropped, "older tool image")),
		Hint:    "The transcript keeps the original images.",
	})
}
