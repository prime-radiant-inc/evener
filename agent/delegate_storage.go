package agent

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
)

// delegateStorageRetryMaxDelay bounds how long healed storage goes unnoticed.
// A look at damaged storage decodes a whole journal or transcript, so it is
// longer than the ceiling of the in-memory retry rails.
const delegateStorageRetryMaxDelay = time.Minute

// delegateStorageError attributes a failure to the one delegate whose files
// caused it, so a tree operation can go on without that delegate.
type delegateStorageError struct {
	delegateID string
	err        error
}

func (e *delegateStorageError) Error() string { return e.err.Error() }
func (e *delegateStorageError) Unwrap() error { return e.err }

// delegateStorageFailure attributes err to delegateID. An empty delegateID is
// the root, whose own storage failures are never set aside.
func delegateStorageFailure(delegateID string, err error) error {
	if err == nil || delegateID == "" {
		return err
	}
	return &delegateStorageError{delegateID: delegateID, err: err}
}

// delegateUnavailableError refuses work that needs a delegate whose files
// cannot be read right now. Nothing about the delegate has changed.
type delegateUnavailableError struct {
	delegateID string
	reason     string
}

func (e *delegateUnavailableError) Error() string {
	return fmt.Sprintf("delegate %s is unavailable because its saved files cannot be read: %s. Nothing was sent. You will be told when it is back.", e.delegateID, e.reason)
}

// delegateUnavailability is why a delegate is set aside and which sessions were
// told, by session ID. It is process-local: the files themselves are the
// durable authority, and every bootstrap looks at them again.
type delegateUnavailability struct {
	reason string
	told   map[string]*Session
}

// noteStorageUnavailable sets delegateID aside with err as the reason. It
// reports false when the delegate was already set aside, so a caller that
// repeats its work after a new entry always ends.
func (c *delegateTreeController) noteStorageUnavailable(delegateID string, err error) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.durable[delegateID] == nil {
		return false
	}
	if c.unavailable[delegateID] != nil {
		return false
	}
	if c.unavailable == nil {
		c.unavailable = make(map[string]*delegateUnavailability)
	}
	reason := sanitizeWarningText(err.Error())
	c.unavailable[delegateID] = &delegateUnavailability{reason: reason, told: make(map[string]*Session)}
	slog.Warn("delegate storage unavailable", "session", c.rootSessionID, "delegate", delegateID, "error", reason)
	return true
}

// noteStorageFailure sets aside the delegate err is attributed to. It reports
// false for an error no delegate newly answers for.
func (c *delegateTreeController) noteStorageFailure(err error) bool {
	failure, ok := errors.AsType[*delegateStorageError](err)
	return ok && c.noteStorageUnavailable(failure.delegateID, failure.err)
}

// stillUnavailable keeps the reason of a delegate that is set aside current, so
// that a refusal names the failure that holds now.
func (c *delegateTreeController) stillUnavailable(delegateID string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	reason := sanitizeWarningText(err.Error())
	if entry := c.unavailable[delegateID]; entry != nil && entry.reason != reason {
		entry.reason = reason
		slog.Warn("delegate storage still unavailable", "session", c.rootSessionID, "delegate", delegateID, "error", reason)
	}
}

// delegateAtWork reports whether the delegate has a runtime or a run.
func (c *delegateTreeController) delegateAtWork(delegateID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	live := c.live[delegateID]
	return live != nil && (live.runtime != nil || live.binding != nil)
}

func (c *delegateTreeController) storageUnavailable(delegateID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.unavailable[delegateID] != nil
}

// unavailableDelegateIDs is a copy of the set, for work done without the lock.
func (c *delegateTreeController) unavailableDelegateIDs() map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.unavailableDelegateIDsLocked()
}

func (c *delegateTreeController) unavailableDelegateIDsLocked() map[string]bool {
	ids := make(map[string]bool, len(c.unavailable))
	for id := range c.unavailable {
		ids[id] = true
	}
	return ids
}

// unavailableDelegateSessions are the sessions of the delegates that are set
// aside: awaited ones may record more, and closed ones never come back, so
// nothing asks for their files again.
func (c *delegateTreeController) unavailableDelegateSessions() (awaited, closed map[string]bool) {
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.unavailableDelegateSessionsLocked()
}

func (c *delegateTreeController) unavailableDelegateSessionsLocked() (awaited, closed map[string]bool) {
	awaited, closed = make(map[string]bool), make(map[string]bool)
	for id := range c.unavailable {
		if aggregate := c.durable[id]; aggregate == nil {
			continue
		} else if aggregate.Phase == delegatestore.PhaseClosed {
			closed[aggregate.Descriptor.ChildSessionID] = true
		} else {
			awaited[aggregate.Descriptor.ChildSessionID] = true
		}
	}
	return awaited, closed
}

// settleCopiesOfClosed ends the commands of the delegates at and below
// delegateID that were closed while they were set aside, in the journals of the
// sessions above them.
func (c *delegateTreeController) settleCopiesOfClosed(delegateID string) error {
	c.mu.Lock()
	root := c.rootRuntime
	var closed []delegatestore.Descriptor
	for id := range c.subtreeMembersLocked(delegateID) {
		if aggregate := c.durable[id]; c.unavailable[id] != nil && aggregate.Phase == delegatestore.PhaseClosed {
			closed = append(closed, cloneDelegateStartDescriptor(aggregate.Descriptor))
		}
	}
	c.mu.Unlock()
	if root == nil {
		return nil
	}
	var errs []error
	for _, descriptor := range closed {
		errs = append(errs, root.settleCopiesOf(descriptor))
	}
	return errors.Join(errs...)
}

// awaitedDelegatesLocked is the set of unavailable delegates that can take work
// again. A closed delegate cannot, so nothing waits for its files.
func (c *delegateTreeController) awaitedDelegatesLocked() map[string]struct{} {
	ids := make(map[string]struct{}, len(c.unavailable))
	for id := range c.unavailable {
		if aggregate := c.durable[id]; aggregate != nil && aggregate.Phase != delegatestore.PhaseClosed {
			ids[id] = struct{}{}
		}
	}
	return ids
}

func (c *delegateTreeController) awaitsStorage(delegateID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, awaited := c.awaitedDelegatesLocked()[delegateID]
	return awaited
}

// storageBlockLocked is the refusal for a delegate that cannot run because its
// own files, or those of a delegate above it, cannot be read. A delegate runs
// only under a resident parent.
func (c *delegateTreeController) storageBlockLocked(delegateID string) error {
	seen := make(map[string]bool)
	for id := delegateID; id != "" && !seen[id]; {
		seen[id] = true
		if entry := c.unavailable[id]; entry != nil {
			return &delegateUnavailableError{delegateID: id, reason: entry.reason}
		}
		aggregate := c.durable[id]
		if aggregate == nil {
			break
		}
		id = aggregate.Descriptor.ParentDelegateID
	}
	return nil
}

// delegateFilesError says why the files a delegate needs cannot be read or do
// not let it resume. The root asks it while it runs, when a missing file can be
// one that is just being put back, so a missing file is not readable yet: only a
// start decides anything from a file's absence.
func (s *Session) delegateFilesError(descriptor delegatestore.Descriptor) error {
	storePath := filepath.Join(jobsDir(s.stateDir, descriptor.ChildSessionID), "jobs.jsonl")
	info, err := os.Stat(storePath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("command journal %s is not a regular file", storePath)
	}
	if _, err := s.delegateController.shellEvidence.read(storePath); err != nil {
		return err
	}
	missing, err := missingDelegateRestoreInputReason(s.stateDir, descriptor, s.delegateRestoreStat, s.delegateRestoreReadFile)
	if err == nil && missing != "" {
		err = errors.New(missing)
	}
	return err
}

// delegateStorageNotice is one message for one agent about its delegates.
// subject opens every message about the same delegate.
type delegateStorageNotice struct {
	delegateID string
	subject    string
	text       string
}

// takeUnavailableNotices lists the delegates below listener (all of them for
// the root) that it has not been told about, and marks them told. A closed
// delegate takes no more work, so no agent is told about it.
func (c *delegateTreeController) takeUnavailableNotices(listener *Session) []delegateStorageNotice {
	c.mu.Lock()
	defer c.mu.Unlock()
	below := c.membersBelowLocked(listener)
	var notices []delegateStorageNotice
	for id := range c.awaitedDelegatesLocked() {
		if _, member := below[id]; !member {
			continue
		}
		entry := c.unavailable[id]
		if entry.told[listener.id] == nil {
			notices = append(notices, delegateUnavailableNotice(id, c.durable[id].Descriptor.Name, entry.reason))
		}
		entry.told[listener.id] = listener
	}
	sortDelegateStorageNotices(notices)
	return notices
}

// isDelegateStorageNotice reports whether entry is a message about a delegate's
// files. Such a message is no input: it asks for no turn, and the next process
// tells what its agent did not read.
func isDelegateStorageNotice(entry steeringMessage) bool {
	return entry.Kind == events.SteeringKindNotification && strings.HasPrefix(entry.Text, "<system-reminder>"+delegateNoticeSubject)
}

func sortDelegateStorageNotices(notices []delegateStorageNotice) {
	slices.SortFunc(notices, func(a, b delegateStorageNotice) int { return strings.Compare(a.delegateID, b.delegateID) })
}

// membersBelowLocked is the set of delegates below listener, all of them for the
// root.
func (c *delegateTreeController) membersBelowLocked(listener *Session) map[string]struct{} {
	if listener.owningDelegateID != "" {
		below := maps.Clone(c.subtreeMembersLocked(listener.owningDelegateID))
		delete(below, listener.owningDelegateID)
		return below
	}
	below := make(map[string]struct{}, len(c.durable))
	for id := range c.durable {
		below[id] = struct{}{}
	}
	return below
}

// delegateNoticeSubject opens every message about a delegate's files.
const delegateNoticeSubject = "Delegate "

func delegateNotice(delegateID, name, text string) delegateStorageNotice {
	subject := delegateNoticeSubject + delegateID
	if name = strings.TrimSpace(name); name != "" {
		subject = fmt.Sprintf("%s%s (%s)", delegateNoticeSubject, delegateID, name)
	}
	return delegateStorageNotice{delegateID: delegateID, subject: subject, text: systemReminder(subject + text)}
}

func delegateUnavailableNotice(delegateID, name, reason string) delegateStorageNotice {
	return delegateNotice(delegateID, name, fmt.Sprintf(" is unavailable because its saved files cannot be read (%s), so go on without it until you are told that it is back.", reason))
}

func delegateAvailableNotice(delegateID, name string) delegateStorageNotice {
	return delegateNotice(delegateID, name, " is available again with its history and unfinished work, and you can message it.")
}

// tellDelegateStorage queues, for this session's agent, which of its delegates
// are set aside and why, and which of those it still believes to be away are
// not. The messages join the next turn; they start none. The agent waits for a
// delegate it was told is away, so the return of one in this process wakes the
// root, which may take a turn for it (recoverUnavailableDelegate).
func (s *Session) tellDelegateStorage() {
	if s == nil || s.delegateController == nil {
		return
	}
	for _, notice := range s.delegateController.takeUnavailableNotices(s) {
		s.steerDelegateStorageNotice(notice)
	}
	heard := s.heardDelegateStorage()
	if len(heard) == 0 {
		return
	}
	for _, notice := range s.delegateController.availableNotices(s) {
		if notice.lastIn(heard) != "" {
			s.steerDelegateStorageNotice(notice)
		}
	}
}

// availableNotices lists the delegates below listener (all of them for the
// root) that can take a message now, as far as their files are concerned.
func (c *delegateTreeController) availableNotices(listener *Session) []delegateStorageNotice {
	c.mu.Lock()
	defer c.mu.Unlock()
	var notices []delegateStorageNotice
	for id := range c.membersBelowLocked(listener) {
		if aggregate := c.durable[id]; aggregate.Phase != delegatestore.PhaseClosed && c.storageBlockLocked(id) == nil {
			notices = append(notices, delegateAvailableNotice(id, aggregate.Descriptor.Name))
		}
	}
	sortDelegateStorageNotices(notices)
	return notices
}

// heardDelegateStorage is every notice about a delegate's files that the agent
// has read or has queued, the latest last, in this process or an earlier one.
func (s *Session) heardDelegateStorage() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var heard []string
	add := func(text string) {
		if strings.Contains(text, delegateNoticeSubject) {
			heard = append(heard, text)
		}
	}
	for _, turn := range s.history {
		if turn.Kind == schema.TurnSteering {
			add(turn.Message.Text())
		}
	}
	for _, entry := range s.steeringQueue {
		if entry.Kind == events.SteeringKindNotification {
			add(entry.Text)
		}
	}
	return heard
}

// lastIn is the latest of heard that is about the notice's delegate, or empty.
func (n delegateStorageNotice) lastIn(heard []string) string {
	for _, text := range slices.Backward(heard) {
		if strings.Contains(text, n.subject+" is ") {
			return text
		}
	}
	return ""
}

// steerDelegateStorageNotice queues notice, unless it is what the agent last
// heard about the delegate.
func (s *Session) steerDelegateStorageNotice(notice delegateStorageNotice) {
	if strings.Contains(notice.lastIn(s.heardDelegateStorage()), notice.text) {
		return
	}
	if err := s.steerKind(notice.text, events.SteeringKindNotification); err != nil {
		slog.Warn("delegate storage notice not queued", "session", s.id, "delegate", notice.delegateID, "error", err.Error())
	}
}

// scheduleDelegateStorageRetry arms the next look at the files of the
// unavailable delegates. The root owns it, so it runs for as long as the tree
// is open, whether or not any agent works.
func (s *Session) scheduleDelegateStorageRetry() {
	if s == nil || s.delegateController == nil {
		return
	}
	c := s.delegateController
	c.mu.Lock()
	root := c.rootRuntime
	if root == nil || c.closing || len(c.awaitedDelegatesLocked()) == 0 || c.storageRetry.active {
		c.mu.Unlock()
		return
	}
	delay, generation := c.storageRetry.arm()
	c.mu.Unlock()
	root.sclock().AfterFunc(delay, func() {
		c.mu.Lock()
		current := !c.closing && c.storageRetry.fire(generation)
		c.mu.Unlock()
		if !current {
			return
		}
		root.recoverUnavailableDelegates()
		c.mu.Lock()
		c.storageRetry.settle(len(c.awaitedDelegatesLocked()) != 0, delay, delegateStorageRetryMaxDelay)
		c.mu.Unlock()
		root.scheduleDelegateStorageRetry()
	})
}

// recoverUnavailableDelegates brings back every unavailable delegate whose
// files can be read again, parents before their children.
func (s *Session) recoverUnavailableDelegates() {
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	defer s.sendersWG.Done()
	c := s.delegateController
	c.mu.Lock()
	ids := c.memberIDsLeafFirstLocked(c.awaitedDelegatesLocked())
	c.mu.Unlock()
	returned := false
	for _, id := range slices.Backward(ids) {
		s.recoverUnavailableDelegate(id)
		returned = returned || !c.storageUnavailable(id)
	}
	if !returned {
		return
	}
	// A return reads the files of the delegates below, which can be damaged too.
	for _, listener := range c.watchSourceSessions() {
		listener.tellDelegateStorage()
	}
}

// recoverUnavailableDelegate does for one delegate, once its files can be read,
// what the bootstrap left undone, and tells the agents that were told it was
// away. The rest of the tree is live by now, so work that reaches a resident
// receiver goes through the delegate's own restored runtime. The look at the
// files is no work, so only the return itself holds the retirement of the process.
// Only files keep a delegate away. Whatever else fails is what any delegate can
// meet, so it is warned of and the attention drive goes on with it.
func (s *Session) recoverUnavailableDelegate(delegateID string) {
	c := s.delegateController
	c.mu.Lock()
	entry, aggregate := c.unavailable[delegateID], c.durable[delegateID]
	if entry == nil || aggregate == nil || c.closing || c.stop != nil || c.storageBlockLocked(aggregate.Descriptor.ParentDelegateID) != nil {
		c.mu.Unlock()
		return
	}
	descriptor := cloneDelegateStartDescriptor(aggregate.Descriptor)
	c.mu.Unlock()
	if err := s.delegateFilesError(descriptor); err != nil {
		c.stillUnavailable(delegateID, err)
		return
	}
	release, err := s.beginRetirementMutation("delegate_restore")
	if err != nil {
		return
	}
	defer release()
	err = s.repairRecoveredDelegateShells(delegateID, descriptor)
	if err == nil {
		err = c.handOverShellCompletions(delegateID, descriptor)
	}
	if err != nil {
		c.stillUnavailable(delegateID, err)
		return
	}
	c.mu.Lock()
	delete(c.unavailable, delegateID)
	c.evidenceVersion++
	c.mu.Unlock()
	err = s.settleCopiesOf(descriptor)
	unreadable := err
	if err == nil {
		err = s.resumeRecoveredDelegate(delegateID)
		if err != nil {
			unreadable = s.delegateFilesError(descriptor)
		}
	}
	// A message can have started the delegate meanwhile, and then it is back.
	if unreadable != nil && !c.delegateAtWork(delegateID) {
		c.noteStorageUnavailable(delegateID, unreadable)
	}
	c.mu.Lock()
	if again := c.unavailable[delegateID]; again != nil {
		// The return failed half way, so the same agents still wait for it.
		again.told = entry.told
		c.mu.Unlock()
		return
	}
	listeners := slices.Collect(maps.Values(entry.told))
	c.mu.Unlock()
	if err != nil {
		s.emit(warningDataFromError("resume a delegate whose files can be read again", err))
	}
	for _, listener := range listeners {
		listener.steerDelegateStorageNotice(delegateAvailableNotice(delegateID, descriptor.Name))
	}
	s.scheduleDelegateAttentionRetry()
	c.wakeOwedWatchSources()
	s.notify()
}

// repairRecoveredDelegateShells settles the commands the delegate's lost
// runtime left open. No runtime of the delegate may have its journal open.
func (s *Session) repairRecoveredDelegateShells(delegateID string, descriptor delegatestore.Descriptor) error {
	c := s.delegateController
	evidence, err := c.shellEvidence.read(filepath.Join(jobsDir(c.stateDir, descriptor.ChildSessionID), "jobs.jsonl"))
	if err != nil {
		return err
	}
	c.mu.Lock()
	plan := c.shellRepairPlanLocked(delegateID, evidence)
	c.mu.Unlock()
	if plan == nil {
		return nil
	}
	return executeDelegateShellRepair(*plan, c.now())
}

// settleCopiesOf gives the ends of the delegate's commands to the copies that
// the sessions above it hold.
func (s *Session) settleCopiesOf(descriptor delegatestore.Descriptor) error {
	c := s.delegateController
	for id := descriptor.ParentDelegateID; ; {
		above := s
		var parent delegatestore.Descriptor
		aside := false
		if id != "" {
			c.mu.Lock()
			aggregate := c.durable[id]
			if aggregate == nil {
				c.mu.Unlock()
				return nil
			}
			parent = cloneDelegateStartDescriptor(aggregate.Descriptor)
			// One that is set aside settles its copies when it returns.
			aside = c.unavailable[id] != nil
			c.mu.Unlock()
			above = c.residentDelegateRuntime(id)
		}
		var err error
		if aside {
			id = parent.ParentDelegateID
			continue
		}
		if above == nil {
			err = s.repairRecoveredDelegateShells(id, parent)
		} else if above.jobManager != nil {
			err = above.jobManager.adoptEndsOf(descriptor.ChildSessionID)
		}
		if err != nil || id == "" {
			return err
		}
		id = parent.ParentDelegateID
	}
}

// resumeRecoveredDelegate returns the delegate, and the delegates that could
// not run without it, to the work they owe. It opens none of them: the attention
// drive opens those that owe a turn, and the others rest, as after any start.
func (s *Session) resumeRecoveredDelegate(delegateID string) error {
	c := s.delegateController
	c.mu.Lock()
	returned := make(map[string]struct{})
	for id := range c.subtreeMembersLocked(delegateID) {
		if c.storageBlockLocked(id) == nil {
			returned[id] = struct{}{}
		}
	}
	c.mu.Unlock()
	failed := s.admitOwedDelegateAttentionStartsFor(returned)
	if failed != nil {
		// The start that failed was not the only thing the delegates owe.
		failed = errors.Join(failed, c.reconcileDelegateAttentionFromTranscriptsPreserving(nil, returned))
	}
	c.mu.Lock()
	if c.unavailable[delegateID] != nil {
		c.mu.Unlock()
		return failed
	}
	deliveries := c.replayDeliveriesForOwnerLocked(delegateID)
	c.mu.Unlock()
	failed = errors.Join(failed, s.executeDelegateMutationPlans(delegateMutationPlans{deliveries: deliveries}))
	if err := c.deliverColdWatchSends(); err != nil {
		s.emit(warningDataFromError("deliver watch news to or of a delegate whose files can be read again", err))
	}
	return failed
}

// delegateStopHistory knows, from the events of the delegate journal, which
// delegates have not run since a stop completed over them, and when it did. A
// stop completes over an unavailable delegate without seeing what it owes, so
// what is found there later is measured against this.
type delegateStopHistory struct {
	parents     map[string]string
	requestedAt time.Time
	completedAt map[string]time.Time
	// inProcess holds the delegates whose stop was requested in this process.
	// The journal does not tell a user's stop from the end of a session, so
	// for an earlier one only news of that time is known to come after a stop.
	inProcess map[string]bool
	// resumed holds the delegates that began a run in this process after a
	// stop, until that run has asked for the news the stop kept at its source.
	resumed       map[string]bool
	running       bool
	requestedHere bool
}

func newDelegateStopHistory() delegateStopHistory {
	return delegateStopHistory{parents: make(map[string]string), completedAt: make(map[string]time.Time), inProcess: make(map[string]bool), resumed: make(map[string]bool)}
}

func (h *delegateStopHistory) apply(event delegatestore.Event) {
	switch {
	case event.Created != nil:
		h.parents[event.DelegateID] = event.Created.Descriptor.ParentDelegateID
	case event.SubtreeStopRequested != nil:
		h.requestedAt = event.TS
		h.requestedHere = h.running
	case event.SubtreeStopCompleted != nil:
		at := event.TS
		if at.IsZero() {
			at = h.requestedAt
		}
		for id := range h.parents {
			for above, steps := id, 0; above != "" && steps <= len(h.parents); above, steps = h.parents[above], steps+1 {
				if above == event.DelegateID {
					h.completedAt[id] = at
					h.inProcess[id] = h.requestedHere
					break
				}
			}
		}
	case event.RunStarted != nil:
		if _, stopped := h.completedAt[event.DelegateID]; stopped && h.running {
			h.resumed[event.DelegateID] = true
		}
		delete(h.completedAt, event.DelegateID)
		delete(h.inProcess, event.DelegateID)
	}
}

// covers reports whether a stop that completed over delegateID settled what the
// delegate got at that time. What has no time may have come after the stop.
func (h *delegateStopHistory) covers(delegateID string, at time.Time) bool {
	stopped, ok := h.completedAt[delegateID]
	return ok && !at.IsZero() && !at.After(stopped)
}
