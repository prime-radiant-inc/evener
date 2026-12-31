package agent

import "primeradiant.com/evener/agent/internal/delivery"

// canInstructTool reports whether canned instruction text this session injects
// — steering, reminders, job notifications, compaction checkpoints — may tell
// the agent to call the named tool. The answer is no unless this session's own
// registry serves it: an instruction naming a tool the session cannot call is
// one the model can only fail, and it has no way to tell that case apart from a
// tool it merely has not noticed yet (ruled 2026-08-06). Every builder of
// canned instruction text asks this first and words a tool-free fallback — or
// stays silent, when the text is nothing but a call recipe — for a false.
func (s *Session) canInstructTool(name string) bool {
	if s == nil || s.reg == nil {
		return false
	}
	return s.reg.Get(name) != nil
}

// canInstructDirectTool reports whether canned instruction text may tell the
// agent to call the named tool as a plain tool call. canInstructTool stays
// true on the code_mode_only surface, where the registry serves tools nested
// under run_code's tools.* bridge that the direct interface rejects, so a
// recipe worded as a direct call must gate on this and route through
// run_code when it returns false.
func (s *Session) canInstructDirectTool(name string) bool {
	if !s.canInstructTool(name) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isCodeModeOnlySurfaceLocked() {
		return true
	}
	return s.isCodeModeOnlyDirectToolLocked(name)
}

// transcriptReader reports how this session can read a retained transcript:
// directly when the direct interface admits read_transcript, nested through
// run_code's tools.* bridge when only the registry serves it, absent when
// the session does not serve the reader at all.
func (s *Session) transcriptReader() delivery.TranscriptReaderMode {
	if !s.canInstructTool("read_transcript") {
		return delivery.TranscriptReaderAbsent
	}
	if s.canInstructDirectTool("read_transcript") {
		return delivery.TranscriptReaderDirect
	}
	return delivery.TranscriptReaderNested
}
