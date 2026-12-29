package agent

import "primeradiant.com/evener/agent/schema"

// hydrateResidentTurns copies the resident turns a structural predicate matches
// and hydrates the copies outside the session lock. A reader that needs payloads
// captures the turns it will read instead of reading the transcript under s.mu.
func (s *Session) hydrateResidentTurns(match func(schema.Turn) bool) []schema.Turn {
	s.mu.Lock()
	var matched []schema.Turn
	for _, turn := range s.history {
		if match(turn) {
			matched = append(matched, turn)
		}
	}
	s.mu.Unlock()
	return s.hydration.HydrateTurnsBestEffort(s.TranscriptPath(), s.stateDir, matched)
}

// hydrateResidentTurn is hydrateResidentTurns for a reader that needs one turn:
// the first resident match, or the newest when newest is set.
func (s *Session) hydrateResidentTurn(newest bool, match func(schema.Turn) bool) (schema.Turn, bool) {
	s.mu.Lock()
	index := -1
	for offset := range len(s.history) {
		i := offset
		if newest {
			i = len(s.history) - 1 - offset
		}
		if match(s.history[i]) {
			index = i
			break
		}
	}
	if index < 0 {
		s.mu.Unlock()
		return schema.Turn{}, false
	}
	turn := s.history[index]
	s.mu.Unlock()
	return s.hydration.HydrateTurnsBestEffort(s.TranscriptPath(), s.stateDir, []schema.Turn{turn})[0], true
}
