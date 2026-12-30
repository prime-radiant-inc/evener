package agent

// flushLiveJobOutput publishes the output metadata of a job this process is
// still running. Path readers clamp to the published window, so the publish is
// what makes bytes appended since the last barrier visible to them. The job ID
// encodes its owner, and watchHolderSessions names every live session in this
// process (the root, delegates, and their descendants), so one lookup covers a
// reader in this session, a delegate, or an ancestor. A saved or out-of-process
// job has no live holder and keeps the sidecar it has.
func (s *Session) flushLiveJobOutput(jobID string) error {
	holder := s.jobOwnerSession(jobID)
	if holder == nil || holder.jobManager == nil {
		return nil
	}
	holder.jobManager.mu.Lock()
	run := holder.jobManager.running[jobID]
	holder.jobManager.mu.Unlock()
	if run == nil || run.output == nil {
		return nil
	}
	return run.output.Flush()
}

// jobOwnerSession finds the live session a job ID's encoded owner names, when
// that session is in this process's session tree. It covers reads in either
// direction: a delegate reading its root's job, or a session reading another
// live delegate's job. An unencoded ID or an owner outside the live tree names
// no running store.
func (s *Session) jobOwnerSession(jobID string) *Session {
	encoded := encodedJobOwner(jobID)
	if encoded == "" {
		return nil
	}
	for _, holder := range s.watchHolderSessions() {
		if holder.id == encoded {
			return holder
		}
	}
	return nil
}
