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
	limit, kept int
	rejected    imageBatch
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

type omittedToolImages map[string]*llm.ToolResultData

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
			omitted[tr.ToolCallID] = &tr
			count--
			if count == 0 {
				return out, omitted
			}
		}
	}
	return out, omitted
}

// The provider's count already covers the measured prefix. Preserve its anchor
// and price newly appended turns with the same results the model will see.
func (omitted omittedToolImages) forEstimate(history []schema.Turn, measured int) []schema.Turn {
	if len(omitted) == 0 || measured >= len(history) {
		return history
	}
	var out []schema.Turn
	for i := measured; i < len(history); i++ {
		parts := history[i].Message.Content
		copied := false
		for j, p := range parts {
			if p.ToolResult == nil || omitted[p.ToolResult.ToolCallID] == nil {
				continue
			}
			if out == nil {
				out = slices.Clone(history)
			}
			if !copied {
				out[i].Message.Content = slices.Clone(parts)
				copied = true
			}
			out[i].Message.Content[j].ToolResult = omitted[p.ToolResult.ToolCallID]
		}
	}
	if out == nil {
		return history
	}
	return out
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
	// The rejection may itself have followed a locally estimated reduction.
	// Match the actual suffix sent, ignoring any text added on subsequent turns.
	start := len(batch.tools) - len(budget.rejected.tools)
	if start >= 0 && start <= drop && slices.Equal(batch.tools[start:], budget.rejected.tools) && slices.Equal(batch.users, budget.rejected.users) {
		drop = len(batch.tools) - budget.kept
	}
	return omitOldestToolImages(messages, drop)
}

func (s *Session) rememberImageBudget(target registry.Resolved, batch imageBatch, dropped, used, limit int) {
	key := nativeImageUnsupportedKey{Provider: target.Instance, Model: target.ModelID}
	s.mu.Lock()
	if s.mediaReplay.imageBudgets == nil {
		s.mediaReplay.imageBudgets = make(map[nativeImageUnsupportedKey]imageByteBudget)
	}
	s.mediaReplay.imageBudgets[key] = imageByteBudget{limit: limit, kept: len(batch.tools) - dropped, rejected: batch}
	s.mu.Unlock()
	s.emit(events.WarningData{
		Source: string(diagnostic.SourceProvider), Code: "image_byte_budget",
		Title:   "Older tool images omitted",
		Message: fmt.Sprintf("The provider reported %d image bytes against a %d-byte limit. Continued without %s.", used, limit, pluralizedUnit(dropped, "older tool image")),
		Hint:    "The transcript keeps the original images.",
	})
}
