package server

import (
	"strings"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appoverlay"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm/registry"
)

// Thread histories: each thread this daemon serves (the root and every
// in-process descendant) projects its history from its own transcript's
// recorded entries (server/thread_history.go) and publishes it as
// history/updated; its live unrecorded state is the history's overlay.

// descendantHistorySource is what the recorded-entry hook needs to ensure a
// descendant's history without taking s.mu: the hook runs under the child's
// transcript append lock, where only leaf locks may be taken. It is replaced
// whole, under s.mu, whenever one of its fields changes.
type descendantHistorySource struct {
	ownerThreadID  string
	sourceID       string
	bootGeneration string
	pathFunc       func(threadID string) string
}

// unwrittenRoot is a served root whose transcript did not exist when its
// identity was installed: its history starts once the session has created the
// file (startUnwrittenRootHistory).
type unwrittenRoot struct {
	threadID, ref, path, bootGeneration string
	epoch                               uint64
}

func newAppHistories() *threadHistories {
	return newThreadHistories(transcriptindex.DefaultCacheCapacity, appoverlay.DefaultBudgetBytes)
}

// Close stops every thread history's projection. The server publishes no
// history afterwards.
func (s *Server) Close() {
	s.appHistories.close()
}

// WireTranscriptHistory installs sess's recorded-entry hooks into this
// server's thread histories, as serve does for every session it makes
// current: the recorded entries of sess and of each descendant it spawns
// reach their thread's history. Install them before the session's identity is
// installed, so the history's recorded length
// (PreparedAppIdentity.WithRecordedLength, read after this call) leaves no
// entry unhooked. A session whose identity is replaced keeps its hooks; they
// find no history for it and publish nothing.
func (s *Server) WireTranscriptHistory(sess *agent.Session) {
	threadID := sess.ID()
	hooks, publication := s.transcriptPublicationHooks(threadID)
	sess.SetTranscriptRecordedFunc(hooks.Recorded)
	sess.SetTranscriptPublishedFunc(hooks.Published)
	sess.SetDescendantTranscriptPublicationFunc(func(childID string) agent.TranscriptPublicationHooks {
		if current, ok := s.appHistories.publications.Load(threadID); !ok || current != publication {
			return agent.TranscriptPublicationHooks{}
		}
		hooks, _ := s.transcriptPublicationHooks(childID)
		frontier := s.descendantFrontierHooks(threadID, childID)
		hooks.RegisterFrontier = frontier.RegisterFrontier
		hooks.PublishFrontier = frontier.PublishFrontier
		hooks.ReleaseFrontier = frontier.ReleaseFrontier
		return hooks
	})
}

// TranscriptHistoryHooks publishes a single owner's durable transcript to live readers.
func (s *Server) TranscriptHistoryHooks(threadID string) agent.TranscriptPublicationHooks {
	hooks, _ := s.transcriptPublicationHooks(threadID)
	return hooks
}

func (s *Server) transcriptPublicationHooks(threadID string) (agent.TranscriptPublicationHooks, *historyPublication) {
	publication := s.appHistories.publicationForProducer(threadID)
	return agent.TranscriptPublicationHooks{Recorded: func(rec transcript.Record) {
		if h := s.appHistories.get(threadID); h != nil && h.historyPublication == publication {
			h.recorded(rec)
		}
	}, Published: func(length int64, provenance *appwire.ConversationProvenanceState) {
		if length > 0 {
			s.startUnwrittenRootHistory(threadID, length)
		}
		publication.complete(length, provenance)
	}}, publication
}

// startUnwrittenRootHistory gives threadID its history over the transcript its
// session has just created, with length already recorded, if it is the served
// root and had none when it was installed. Like ensureDescendantHistory it takes
// no lock but the registry's and does no I/O.
func (s *Server) startUnwrittenRootHistory(threadID string, length int64) {
	root := s.appUnwrittenRoot.Load()
	if root == nil || root.threadID != threadID {
		return
	}
	publish, resync := s.historyPublishers(threadID, root.ref, root.bootGeneration)
	s.appHistories.ensureOwned(threadID, threadID, root.ref, root.path, length, root.epoch, root.bootGeneration, publish, resync, s.historyCost)
	s.appUnwrittenRoot.CompareAndSwap(root, nil)
}

// ensureDescendantHistory returns threadID's history, creating it over the
// descendant's transcript if ownerThreadID is the served root and the path
// resolver names one. It takes no lock but the registry's and does no I/O, so
// it is safe from a recorded-entry hook and inside a projection commit.
func (s *Server) ensureDescendantHistory(ownerThreadID, threadID string) *threadHistory {
	if h := s.appHistories.get(threadID); h != nil {
		if producer, ok := s.appHistories.publications.Load(threadID); !ok || producer == h.historyPublication {
			return h
		}
		// A cold restore has its own producer. The registry retains the old
		// history until that producer completes, then replaces it atomically.
	}
	source := s.appDescendantHistorySource.Load()
	if source == nil || source.ownerThreadID != ownerThreadID || source.pathFunc == nil {
		return nil
	}
	path := strings.TrimSpace(source.pathFunc(threadID))
	if path == "" {
		return nil
	}
	ref := appwire.Ref{SourceID: sourceIDForProjection(source.sourceID), ThreadID: threadID}.String()
	publish, resync := s.historyPublishers(threadID, ref, source.bootGeneration)
	return s.appHistories.ensureOwned(ownerThreadID, threadID, ref, path, 0, 0, source.bootGeneration, publish, resync, s.historyCost)
}

// storeDescendantHistorySourceLocked republishes the descendant hook's view of
// the served root. Callers hold s.mu.
func (s *Server) storeDescendantHistorySourceLocked() {
	s.appDescendantHistorySource.Store(&descendantHistorySource{
		ownerThreadID:  s.appThreadID,
		sourceID:       s.appSourceID,
		bootGeneration: s.descendantBootGenerationLocked(),
		pathFunc:       s.appDescendantTranscriptPathFunc,
	})
}

// ensureHistory returns threadID's history, creating it over path at epoch
// and bootGeneration with recordedLength already covered.
func (s *Server) ensureHistory(threadID, ref, path string, recordedLength int64, epoch uint64, bootGeneration string) *threadHistory {
	publish, resync := s.historyPublishers(threadID, ref, bootGeneration)
	return s.appHistories.ensure(threadID, ref, path, recordedLength, epoch, bootGeneration, publish, resync, s.historyCost)
}

// historyPublishers are the publish and resync a history of threadID commits
// through, at bootGeneration.
func (s *Server) historyPublishers(threadID, ref, bootGeneration string) (func(appwire.HistoryUpdatedParams) error, func(uint64)) {
	loaded, _ := s.appHistories.publications.Load(threadID)
	publication, _ := loaded.(*historyPublication)
	publish := func(params appwire.HistoryUpdatedParams) error {
		s.commitHistoryNotification(threadID, bootGeneration, publication, appwire.NotifyHistoryUpdated, params)
		return nil
	}
	resync := func(epoch uint64) {
		s.commitHistoryNotification(threadID, bootGeneration, publication, appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{ThreadID: threadID, Ref: ref, BootGeneration: bootGeneration, Epoch: epoch})
	}
	return publish, resync
}

// bootGenerationFor is threadID's boot generation: qualified by the root for
// a served descendant, the served identity's for the root and for a thread
// this daemon does not know (the daemon's own generation).
func (s *Server) bootGenerationFor(threadID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if threadID != s.appThreadID && s.appDescendants[threadID] != nil {
		return s.descendantBootGenerationLocked()
	}
	return s.appBootGeneration
}

// readError stamps a thread/read or thread/turns/list error raised before the
// read reached threadID's history with the thread's boot generation.
func (s *Server) readError(err error, threadID string) error {
	return appwire.WithReadBootGeneration(appserver.WireError(err), s.bootGenerationFor(threadID))
}

// descendantBootGenerationLocked is the boot generation every descendant of
// the served root carries (appwire.DescendantBootGeneration); empty while
// the root has none. Callers hold s.mu.
func (s *Server) descendantBootGenerationLocked() string {
	if s.appBootGeneration == "" {
		return ""
	}
	return appwire.DescendantBootGeneration(s.appBootGeneration, s.appThreadID)
}

// commitHistoryNotification commits one notification from threadID's history
// projection, if the thread is still served: a history detached by an
// identity replacement may still be finishing a projection, and what it
// publishes describes a thread nobody reads any more, or a descendant the new
// tree serves under its own boot generation. A released delegate is still
// served, so whatever its closing history has left to say commits.
func (s *Server) commitHistoryNotification(threadID, bootGeneration string, publication *historyPublication, method string, params any) {
	s.appServer.CommitProjection(func() []appserver.SequencedNotification {
		s.mu.Lock()
		defer s.mu.Unlock()
		target, served := s.historyTargetLocked(threadID)
		if !served || threadID != s.appThreadID && bootGeneration != s.descendantBootGenerationLocked() {
			return nil
		}
		var notifications []appserver.SequencedNotification
		if publication != nil {
			next := publication.conversationProvenance()
			old := s.appEnvelope.ConversationProvenance
			if threadID == s.appThreadID && next != nil && (old == nil || old.InstanceID != next.InstanceID || old.Revision < next.Revision) {
				s.appEnvelope.ConversationProvenance = next
				notifications = append(notifications, s.appNotifier.Record(target, appwire.NotifyConversationProvenanceChanged, appwire.ConversationProvenanceChangedParams{ThreadID: threadID, Ref: target, Provenance: next}))
			}
		}
		return append(notifications, s.appNotifier.Record(target, method, params))
	})
}

// historyTargetLocked is threadID's notification target, and whether the
// thread is served. Callers hold s.mu.
func (s *Server) historyTargetLocked(threadID string) (string, bool) {
	if threadID == s.appThreadID {
		if s.appRef != "" {
			return s.appRef, true
		}
		return threadID, true
	}
	return threadID, s.appDescendants[threadID] != nil
}

// historyCost prices a turn's usage at the model its entries recorded,
// through the session's current provider instance.
func (s *Server) historyCost(model string) *registry.Cost {
	s.mu.RLock()
	profile := s.status.CommittedProfile
	s.mu.RUnlock()
	return s.costFor(profile + "/" + model)
}

// appHistoryForID is threadID's history, or nil when the thread has none (no
// transcript). A served descendant whose history was released when its
// session closed gets a fresh one over its transcript. It does no file I/O,
// so it is safe inside a read's cut.
func (s *Server) appHistoryForID(threadID string) *threadHistory {
	if h := s.appHistories.get(threadID); h != nil {
		return h
	}
	s.mu.RLock()
	owner := s.appThreadID
	descendant := threadID != owner && s.appDescendants[threadID] != nil
	s.mu.RUnlock()
	if !descendant {
		return nil
	}
	return s.ensureDescendantHistory(owner, threadID)
}
