package agent

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/sysmsg"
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

func (s *Session) projectImageByteBudget(target registry.Resolved, messages []llm.Message) ([]llm.Message, replay.OmittedToolImages) {
	s.mu.Lock()
	budget, known := s.mediaReplay.ImageBudget(target)
	s.mu.Unlock()
	if !known {
		return messages, nil
	}
	return budget.Project(target.Protocol, messages)
}

func (s *Session) rememberImageBudget(target registry.Resolved, batch replay.ImageBatch, dropped, used, limit int) {
	s.mu.Lock()
	s.mediaReplay.RememberImageBudget(target, batch, dropped, limit)
	s.mu.Unlock()
	s.emit(events.WarningData{
		Source: string(diagnostic.SourceProvider), Code: "image_byte_budget",
		Title:   "Older tool images omitted",
		Message: fmt.Sprintf("The provider reported %d image bytes against a %d-byte limit. Continued without %s.", used, limit, sysmsg.PluralizedUnit(dropped, "older tool image")),
		Hint:    "The transcript keeps the original images.",
	})
}
