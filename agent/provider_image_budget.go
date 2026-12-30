package agent

import (
	"fmt"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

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
