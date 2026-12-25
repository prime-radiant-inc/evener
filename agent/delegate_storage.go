package agent

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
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
	return fmt.Sprintf("delegate %s is temporarily unavailable because its saved files cannot be read: %s. Nothing was sent or changed. Evener keeps checking the files, restores the delegate when they are readable, and tells you when it is back.", e.delegateID, e.reason)
}

// delegateUnavailability is why a delegate is set aside and which sessions were
// told. It is process-local: the files themselves are the durable authority,
// and every bootstrap looks at them again.
type delegateUnavailability struct {
	reason string
	told   map[string]struct{}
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
	c.unavailable[delegateID] = &delegateUnavailability{reason: reason, told: make(map[string]struct{})}
	slog.Warn("delegate storage unavailable", "session", c.rootSessionID, "delegate", delegateID, "error", reason)
	return true
}

// noteStorageFailure sets aside the delegate err is attributed to. It reports
// false for an error no delegate newly answers for.
func (c *delegateTreeController) noteStorageFailure(err error) bool {
	failure, ok := errors.AsType[*delegateStorageError](err)
	return ok && c.noteStorageUnavailable(failure.delegateID, failure.err)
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

// probeDelegateStorage reads the files the bootstrap needs from one delegate:
// its command journal and its transcript. A file that does not exist is not a
// failure here: a delegate without commands has no journal, and a missing
// transcript closes the delegate through its own rule.
func (c *delegateTreeController) probeDelegateStorage(descriptor delegatestore.Descriptor) error {
	storePath := filepath.Join(jobsDir(c.stateDir, descriptor.ChildSessionID), "jobs.jsonl")
	info, err := os.Stat(storePath)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("stat command journal: %w", err)
	case !info.Mode().IsRegular():
		return fmt.Errorf("command journal %s is not a regular file", storePath)
	default:
		if _, err := c.shellEvidence.read(storePath); err != nil {
			return fmt.Errorf("read command journal: %w", err)
		}
	}
	path, sessionID, err := delegateTranscriptPathFromRef(c.stateDir, descriptor.TranscriptRef)
	if err != nil {
		// A malformed reference is durable state the restore-input check classifies.
		return nil //nolint:nilerr // see above
	}
	if _, err := readPendingDelegateAttention(path, sessionID); err != nil {
		return fmt.Errorf("read transcript: %w", err)
	}
	return nil
}

// setUnreadableDelegatesAside looks at every delegate's files before any
// bootstrap step uses them.
func (c *delegateTreeController) setUnreadableDelegatesAside() {
	c.mu.Lock()
	descriptors := make(map[string]delegatestore.Descriptor, len(c.durable))
	for id, aggregate := range c.durable {
		if aggregate != nil {
			descriptors[id] = cloneDelegateStartDescriptor(aggregate.Descriptor)
		}
	}
	c.mu.Unlock()
	for id, descriptor := range descriptors {
		if err := c.probeDelegateStorage(descriptor); err != nil {
			c.noteStorageUnavailable(id, err)
		}
	}
}

// delegateStorageNotice is one message for one agent about its delegates.
type delegateStorageNotice struct {
	delegateID string
	text       string
}

// takeUnavailableNotices lists the delegates below ownerDelegateID (all of them
// for the root) that sessionID has not been told about, and marks them told. A
// closed delegate takes no more work, so no agent is told about it.
func (c *delegateTreeController) takeUnavailableNotices(sessionID, ownerDelegateID string) []delegateStorageNotice {
	c.mu.Lock()
	defer c.mu.Unlock()
	var below map[string]struct{}
	if ownerDelegateID != "" {
		below = c.subtreeMembersLocked(ownerDelegateID)
	}
	var notices []delegateStorageNotice
	for id, entry := range c.unavailable {
		aggregate := c.durable[id]
		if aggregate == nil || aggregate.Phase == delegatestore.PhaseClosed || id == ownerDelegateID {
			continue
		}
		if _, member := below[id]; below != nil && !member {
			continue
		}
		if _, told := entry.told[sessionID]; told {
			continue
		}
		entry.told[sessionID] = struct{}{}
		notices = append(notices, delegateStorageNotice{delegateID: id, text: delegateUnavailableNotice(id, aggregate.Descriptor.Name, entry.reason)})
	}
	slices.SortFunc(notices, func(a, b delegateStorageNotice) int { return strings.Compare(a.delegateID, b.delegateID) })
	return notices
}

func delegateNoticeSubject(delegateID, name string) string {
	if name = strings.TrimSpace(name); name != "" {
		return fmt.Sprintf("Delegate %s (%s)", delegateID, name)
	}
	return "Delegate " + delegateID
}

func delegateUnavailableNotice(delegateID, name, reason string) string {
	return systemReminder(fmt.Sprintf("%s is temporarily unavailable because its saved files cannot be read: %s. "+
		"It has not finished, and its identity, files, history and unfinished work are kept. "+
		"A command it started before the restart may still be running and changing the workspace. "+
		"Evener keeps checking the files, restores the delegate when they are readable, and tells you when it is back. "+
		"Your other work can continue. If a step needs this delegate's result, you can wait, investigate the files, or choose another way within the task.",
		delegateNoticeSubject(delegateID, name), reason))
}

func delegateNotResumableNotice(delegateID, name, reason string) string {
	return systemReminder(fmt.Sprintf("%s cannot be resumed: %s. Its saved files can be read again, and they show that it can take no more work.", delegateNoticeSubject(delegateID, name), reason))
}

func delegateAvailableNotice(delegateID, name string) string {
	return systemReminder(fmt.Sprintf("%s is available again. Its saved files are readable, and it kept its history and unfinished work.", delegateNoticeSubject(delegateID, name)))
}

// tellUnavailableDelegates queues, for this session's agent, which of its
// delegates are set aside and why. The message joins the next turn; it starts
// none. A message still queued from an earlier process is not repeated.
func (s *Session) tellUnavailableDelegates() {
	if s == nil || s.delegateController == nil {
		return
	}
	for _, notice := range s.delegateController.takeUnavailableNotices(s.id, s.owningDelegateID) {
		s.steerDelegateStorageNotice(notice)
	}
}

func (s *Session) steerDelegateStorageNotice(notice delegateStorageNotice) {
	s.mu.Lock()
	queued := slices.ContainsFunc(s.steeringQueue, func(entry steeringMessage) bool {
		return entry.Kind == events.SteeringKindNotification && entry.Text == notice.text
	})
	s.mu.Unlock()
	if queued {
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
	if root == nil || c.closing || len(c.unavailable) == 0 || c.storageRetry.active {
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
		c.storageRetry.settle(len(c.unavailable) != 0, delay, delegateStorageRetryMaxDelay)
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
	release, err := s.beginRetirementMutation("delegate_restore")
	if err != nil {
		return
	}
	defer release()
	c := s.delegateController
	c.mu.Lock()
	ids := c.memberIDsLeafFirstLocked(func() map[string]struct{} {
		members := make(map[string]struct{}, len(c.unavailable))
		for id := range c.unavailable {
			members[id] = struct{}{}
		}
		return members
	}())
	c.mu.Unlock()
	for _, id := range slices.Backward(ids) {
		s.recoverUnavailableDelegate(id)
	}
}

// recoverUnavailableDelegate does for one delegate, once its files can be read,
// what the bootstrap left undone, and tells the agents that were told it was
// away. The rest of the tree is live by now, so work that reaches a resident
// receiver goes through the delegate's own restored runtime.
func (s *Session) recoverUnavailableDelegate(delegateID string) {
	c := s.delegateController
	c.mu.Lock()
	entry, aggregate := c.unavailable[delegateID], c.durable[delegateID]
	if entry == nil || aggregate == nil || c.closing || c.stop != nil || c.storageBlockLocked(aggregate.Descriptor.ParentDelegateID) != nil {
		c.mu.Unlock()
		return
	}
	descriptor := cloneDelegateStartDescriptor(aggregate.Descriptor)
	closed := aggregate.Phase == delegatestore.PhaseClosed
	c.mu.Unlock()
	if err := c.probeDelegateStorage(descriptor); err != nil {
		return
	}
	missing := ""
	if !closed {
		var err error
		if missing, err = missingDelegateRestoreInputReason(c.stateDir, descriptor, s.delegateRestoreStat, s.delegateRestoreReadFile); err != nil {
			return
		}
	}
	if err := s.repairRecoveredDelegateShells(delegateID, descriptor); err != nil {
		return
	}

	c.mu.Lock()
	delete(c.unavailable, delegateID)
	c.evidenceVersion++
	c.mu.Unlock()
	if missing != "" {
		// Its files can be read and show that it cannot resume, which is the
		// same finding a bootstrap closes it for.
		plans, err := c.closeMissingRestoreInputs(map[string]string{delegateID: missing})
		if err != nil {
			c.noteStorageUnavailable(delegateID, err)
			return
		}
		c.emitDelegateUpdates(plans)
		closed = true
		s.tellRecoveredDelegate(entry, delegateID, delegateNotResumableNotice(delegateID, descriptor.Name, missing))
	}
	if closed {
		s.transferRecoveredDelegateAttention(delegateID, descriptor)
		return
	}
	if err := s.resumeRecoveredDelegate(delegateID); err != nil {
		if again, ok := errors.AsType[*delegateStorageError](err); ok {
			err = again.err
		}
		// A start that got ahead of this one already has the delegate back.
		if c.residentDelegateRuntime(delegateID) == nil && (isTransientStartFailure(err) || delegateRestoreOperationalIOError(err)) {
			c.mu.Lock()
			if c.unavailable[delegateID] == nil {
				c.unavailable[delegateID] = entry
			}
			c.mu.Unlock()
			return
		}
		s.emit(warningDataFromError("resume a delegate whose files can be read again", err))
	}
	if c.storageUnavailable(delegateID) {
		return
	}
	s.tellRecoveredDelegate(entry, delegateID, delegateAvailableNotice(delegateID, descriptor.Name))
	s.scheduleDelegateAttentionRetry()
	s.notify()
}

// repairRecoveredDelegateShells settles the commands the delegate's lost
// runtime left open, while the delegate is still set aside and nothing else can
// touch its journal.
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

// resumeRecoveredDelegate returns the delegate, and the delegates that could
// not run without it, to the work they owe.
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
	if err := s.admitOwedDelegateAttentionStartsFor(returned); err != nil {
		return err
	}
	c.mu.Lock()
	var deliveries []delegateDeliveryPlan
	if c.unavailable[delegateID] == nil {
		deliveries = c.replayDeliveriesForOwnerLocked(delegateID)
	}
	c.mu.Unlock()
	if err := s.executeDelegateMutationPlans(delegateMutationPlans{deliveries: deliveries}); err != nil {
		return err
	}
	// The delegate's own restore delivers the watch frames and command
	// completions its journal still holds.
	if c.residentDelegateRuntime(delegateID) != nil {
		return nil
	}
	_, _, err := s.restoreColdDelegateAttentionRuntime(delegateID)
	return err
}

// transferRecoveredDelegateAttention hands the root what a closed delegate
// still owes, since the delegate itself takes no more turns.
func (s *Session) transferRecoveredDelegateAttention(delegateID string, descriptor delegatestore.Descriptor) {
	c := s.delegateController
	path, sessionID, err := delegateTranscriptPathFromRef(c.stateDir, descriptor.TranscriptRef)
	if err != nil {
		return
	}
	pending, err := readPendingDelegateAttention(path, sessionID)
	if err == nil {
		pending = slices.DeleteFunc(pending, func(id string) bool { return c.delegateAttentionResolved(delegateID, id) })
		err = s.escalateOneUnreachableDelegateAttention(delegateFencedAttentionEscalation{
			delegateID:    delegateID,
			transcriptRef: descriptor.TranscriptRef,
			attentionIDs:  pending,
		}, readDelegateAttentionFold)
	}
	if err != nil {
		c.noteStorageUnavailable(delegateID, err)
	}
}

// tellRecoveredDelegate gives the outcome to every resident session that was
// told the delegate was away.
func (s *Session) tellRecoveredDelegate(entry *delegateUnavailability, delegateID, text string) {
	for _, listener := range s.delegateStorageListeners(entry) {
		listener.steerDelegateStorageNotice(delegateStorageNotice{delegateID: delegateID, text: text})
	}
}

// delegateStorageListeners lists the resident sessions that were told about
// entry.
func (s *Session) delegateStorageListeners(entry *delegateUnavailability) []*Session {
	c := s.delegateController
	c.mu.Lock()
	defer c.mu.Unlock()
	var listeners []*Session
	if _, told := entry.told[s.id]; told {
		listeners = append(listeners, s)
	}
	for _, live := range c.live {
		if live == nil || live.runtime == nil {
			continue
		}
		if _, told := entry.told[live.runtime.id]; told {
			listeners = append(listeners, live.runtime)
		}
	}
	return listeners
}
