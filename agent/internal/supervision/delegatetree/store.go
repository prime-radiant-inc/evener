// Package delegatetree holds the session-free core of the delegate tree
// controller: journal-derived parentage indexing, shell work bookkeeping,
// artifact path checks, saved-metadata recovery, pure finish-path intent
// reduction, and cold shell-attention repair.
//
// Locking: this package owns no tree mutex of its own. Callers hold the
// owning controller's single mutex when calling index, work, and reducer
// helpers, and run I/O helpers outside that mutex. ShellEvidenceMemo retains
// its existing leaf mutex to memoize append-only shell journal reads.
package delegatetree

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// Sentinel errors shared by the delegate tree core and its agent facade.
var (
	ErrNotControllable       = errors.New("not_controllable: delegate")
	ErrStaleLease            = errors.New("stale_delegate_lease")
	ErrTargetBusy            = errors.New("target_busy")
	ErrSavedDelegateUnproven = errors.New("no delegate journal names this session")
)

// Lease identifies one delegate run generation.
type Lease struct {
	DelegateID string
	Generation uint64
}

// ValidateShellWorkCommit checks a pending shell-work reservation commit under
// the caller's lock and reports whether closing or a covering stop requires
// immediate cancellation.
func ValidateShellWorkCommit(present, tokenMatch, committed bool, shellJobID string, cancel context.CancelFunc, closing, stopCovered bool) (bool, error) {
	if !present || !tokenMatch || committed || shellJobID == "" || cancel == nil {
		return false, ErrStaleLease
	}
	return closing || stopCovered, nil
}

// DeriveChildrenIndex builds the parent->children edge set for state.
// Nil aggregates are skipped, and root-level delegates (empty
// ParentDelegateID) contribute no edge.
func DeriveChildrenIndex(state delegatestore.State) map[string]map[string]struct{} {
	children := make(map[string]map[string]struct{})
	for id, aggregate := range state {
		if aggregate == nil {
			continue
		}
		parent := aggregate.Descriptor.ParentDelegateID
		if parent == "" {
			continue
		}
		if children[parent] == nil {
			children[parent] = make(map[string]struct{})
		}
		children[parent][id] = struct{}{}
	}
	return children
}

// AddChildEdge records one delegate's parent edge in the children index under
// the caller's lock.
func AddChildEdge(index map[string]map[string]struct{}, delegateID, parentID string) map[string]map[string]struct{} {
	if parentID == "" {
		return index
	}
	if index == nil {
		index = make(map[string]map[string]struct{})
	}
	if index[parentID] == nil {
		index[parentID] = make(map[string]struct{})
	}
	index[parentID][delegateID] = struct{}{}
	return index
}

// WalkSubtree walks index starting at targetID, one hop per edge. enter
// reports whether the walk descends into a child, so callers can prune a
// branch. The seen set guards against corrupt parent loops.
func WalkSubtree(index map[string]map[string]struct{}, targetID string, enter func(parentID, childID string) bool) {
	seen := map[string]struct{}{targetID: {}}
	stack := []string{targetID}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for child := range index[id] {
			if _, ok := seen[child]; ok {
				continue
			}
			seen[child] = struct{}{}
			if enter(id, child) {
				stack = append(stack, child)
			}
		}
	}
}

// SubtreeMembers returns targetID and every transitive child below it.
func SubtreeMembers(index map[string]map[string]struct{}, targetID string) map[string]struct{} {
	members := map[string]struct{}{targetID: {}}
	WalkSubtree(index, targetID, func(_, childID string) bool {
		members[childID] = struct{}{}
		return true
	})
	return members
}

// AdvertiseArtifactsDir returns dir only while it still names an existing
// directory, and "" otherwise. Lstat plus IsDir rejects a regular file or
// symlink, which is not a directory a delegate could write reports into.
func AdvertiseArtifactsDir(dir string) string {
	if dir == "" {
		return ""
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

// SavedDelegateMeta describes a delegate whose own metadata file cannot be
// read, from the records other sessions and its transcript keep. The first
// line of the transcript only leads to the root; the root's delegate journal
// is the proof, and a child it does not name is refused. Nothing is written.
func SavedDelegateMeta(ctx context.Context, stateDir, childSessionID string, foldCache *delegatestore.FoldCache, scan delegatestore.Scan) (schema.SessionMeta, error) {
	header, err := ReadSavedTranscriptHeader(ctx, stateDir, childSessionID)
	if err != nil {
		return schema.SessionMeta{}, err
	}
	rootID, err := SavedDelegateRoot(ctx, stateDir, header)
	if err != nil {
		return schema.SessionMeta{}, err
	}
	path := schema.SessionDelegateJournalPath(stateDir, rootID)
	journal, err := foldCache.Load(ctx, path, scan)
	if err != nil {
		return schema.SessionMeta{}, err
	}
	descriptor, parentID, ok := JournaledDelegate(journal.State, rootID, childSessionID)
	if !ok {
		return schema.SessionMeta{}, ErrSavedDelegateUnproven
	}
	return schema.SessionMeta{
		ID:                   childSessionID,
		IsSubagent:           true,
		ParentSessionID:      parentID,
		JobTreeRootSessionID: rootID,
		CreatedAt:            header.CreatedAt,
		Name:                 descriptor.Name,
		OriginalPrompt:       descriptor.Task,
		ProfileID:            cmp.Or(header.ProfileID, descriptor.ResolvedProfileID),
		Model:                cmp.Or(header.Model, descriptor.ResolvedModel),
		ACPHarness:           descriptor.ACPHarness,
		Config:               schema.ConfigSnapshot{ReasoningEffort: descriptor.Config.ReasoningEffort},
		EnvInfo:              schema.EnvironmentInfo{WorkingDir: cmp.Or(header.WorkingDir, descriptor.WorkingDir)},
	}, nil
}

// SavedDelegateRoot follows a delegate transcript's parent up to the session
// that owns the delegate journal. The nearest ancestor with readable metadata
// names that root; the root's own metadata must be readable.
func SavedDelegateRoot(ctx context.Context, stateDir string, header transcript.Header) (string, error) {
	seen := map[string]bool{header.SessionID: true}
	for {
		parentID := header.ParentSessionID
		if err := schema.ValidateSessionID(parentID); err != nil {
			return "", err
		}
		if seen[parentID] {
			return "", fmt.Errorf("session %s is its own ancestor", parentID)
		}
		seen[parentID] = true
		if meta, err := schema.LoadSessionMeta(stateDir, parentID); err == nil {
			rootID := strings.TrimSpace(meta.JobTreeRootSessionID)
			if rootID == "" {
				rootID = strings.TrimSpace(parentID)
			}
			if err := schema.ValidateSessionID(rootID); err != nil {
				return "", err
			}
			_, err := schema.LoadSessionMeta(stateDir, rootID)
			return rootID, err
		}
		var err error
		if header, err = ReadSavedTranscriptHeader(ctx, stateDir, parentID); err != nil {
			return "", err
		}
	}
}

// JournaledDelegate finds the descriptor the root owns for childSessionID and
// the session its parent delegate runs as.
func JournaledDelegate(state delegatestore.State, rootID, childSessionID string) (delegatestore.Descriptor, string, bool) {
	for _, aggregate := range state {
		if aggregate == nil || aggregate.Descriptor.OwnerSessionID != rootID || aggregate.Descriptor.ChildSessionID != childSessionID {
			continue
		}
		descriptor := aggregate.Descriptor
		if descriptor.ParentDelegateID == "" {
			return descriptor, rootID, true
		}
		parent := state[descriptor.ParentDelegateID]
		if parent == nil || parent.Descriptor.OwnerSessionID != rootID || schema.ValidateSessionID(parent.Descriptor.ChildSessionID) != nil {
			return delegatestore.Descriptor{}, "", false
		}
		return descriptor, parent.Descriptor.ChildSessionID, true
	}
	return delegatestore.Descriptor{}, "", false
}

// ReadSavedTranscriptHeader reads the first line of a session's transcript,
// which must name that session.
func ReadSavedTranscriptHeader(ctx context.Context, stateDir, sessionID string) (transcript.Header, error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return transcript.Header{}, err
	}
	f, err := transcriptview.OpenTranscriptFile(schema.SessionTranscriptPath(stateDir, sessionID), stateDir)
	if err != nil {
		return transcript.Header{}, err
	}
	defer func() { _ = f.Close() }()
	header, err := transcript.ReadHeader(ctx, bufio.NewReader(f), transcript.DefaultMaxLineBytes)
	if err != nil {
		return transcript.Header{}, err
	}
	if header.SessionID != sessionID {
		return transcript.Header{}, &transcript.SessionIDMismatchError{HeaderSessionID: header.SessionID, RequestedSessionID: sessionID}
	}
	return header, nil
}

// Lifecycle is a delegate's coarse run state on the tree snapshot.
type Lifecycle string

const (
	LifecycleRunning Lifecycle = "running"
	LifecycleIdle    Lifecycle = "idle"
)

// BusyReason says why a send was refused as ErrTargetBusy.
type BusyReason string

const (
	// BusyFinalizing: the delegate's finished generation has not released its
	// finalization within the send's wait ceiling. Clears when the finalize
	// tail releases, which no notification is guaranteed to announce.
	BusyFinalizing BusyReason = "finalizing"
	// BusyStopping: a stop is pending or in progress on the delegate; it ends
	// idle (retry succeeds) or closed (not_resumable).
	BusyStopping BusyReason = "stopping"
	// BusyConcurrentSend: another send, drive or run holds the delegate's next
	// generation.
	BusyConcurrentSend BusyReason = "concurrent_send"
	// BusyReclaiming: the delegate's idle runtime is being released.
	BusyReclaiming BusyReason = "reclaiming"
	// BusyLaneHandoff: a lane handoff covers the delegate.
	BusyLaneHandoff BusyReason = "lane_handoff"
	// BusyClosing: the controller is closing, so this session takes no further
	// sends. Permanent for this session.
	BusyClosing BusyReason = "closing"
	// BusyNotResumable: the delegate was closed or lost its resumability
	// (turn budget exhausted, worktree disposed). Permanent.
	BusyNotResumable BusyReason = "not_resumable"
)

// FinalizationRetryAfter is the retry hint for a send that outwaited a
// finalization: the delegate's finalize tail is slow, so an immediate retry
// fails the same way.
const FinalizationRetryAfter = 5 * time.Second

// BusyRetryAfter is the retry hint for refusals whose cause clears within
// moments.
const BusyRetryAfter = 2 * time.Second

// BusyGuidance is what the caller should do next, matching what the system
// does after the refusal. Guidance never depends on a notification: none is
// guaranteed to announce that a refusal cleared.
type BusyGuidance int

const (
	// BusyRetryShortly: the cause clears on its own; retry after RetryAfter.
	BusyRetryShortly BusyGuidance = iota
	// BusyDoNotRetry: the cause is permanent; retrying cannot succeed.
	BusyDoNotRetry
)

// BusyError is ErrTargetBusy with the reason the model needs to act on it.
// RetryAfter is set exactly when Guidance is BusyRetryShortly.
type BusyError struct {
	Reason     BusyReason
	RetryAfter time.Duration
}

// BusyBecause is the refusal for reason with its default retry hint.
func BusyBecause(reason BusyReason) error {
	e := BusyError{Reason: reason}
	switch {
	case e.Guidance() == BusyDoNotRetry:
	case reason == BusyFinalizing:
		e.RetryAfter = FinalizationRetryAfter
	default:
		e.RetryAfter = BusyRetryAfter
	}
	return e
}

func (e BusyError) Guidance() BusyGuidance {
	switch e.Reason {
	case BusyClosing, BusyNotResumable:
		return BusyDoNotRetry
	default:
		return BusyRetryShortly
	}
}

func (e BusyError) Is(target error) bool { return target == ErrTargetBusy }

func (e BusyError) Error() string {
	msg := fmt.Sprintf("%s: reason=%s", ErrTargetBusy.Error(), e.Reason)
	switch e.Reason {
	case BusyNotResumable:
		return msg + ". Nothing was sent. This delegate can take no more input; start a new delegate or report what you have."
	case BusyClosing:
		return msg + ". Nothing was sent. This session is shutting down and takes no further sends; do not retry."
	case BusyFinalizing:
		msg += fmt.Sprintf(" retry_after_ms=%d", e.RetryAfter.Milliseconds())
		return msg + ". Nothing was sent. Retry after the retry_after_ms delay; a report from the delegate may also arrive, but do not rely on one."
	default:
		msg += fmt.Sprintf(" retry_after_ms=%d", e.RetryAfter.Milliseconds())
		return msg + ". Nothing was sent. Retry after the retry_after_ms delay; nothing will announce that it cleared."
	}
}

// CompareLeafFirst orders delegates deepest-first, then by ID. The teardown
// claim, bootstrap admission, and reclamation waves all share it so a change
// to leaf-first semantics cannot diverge between them.
func CompareLeafFirst(depthA int, idA string, depthB int, idB string) int {
	if c := cmp.Compare(depthB, depthA); c != 0 {
		return c
	}
	return cmp.Compare(idA, idB)
}

// Depth returns the ancestor hop count of delegateID in state.
func Depth(state delegatestore.State, delegateID string) int {
	depth := 0
	for delegateID != "" {
		aggregate := state[delegateID]
		if aggregate == nil {
			break
		}
		depth++
		delegateID = aggregate.Descriptor.ParentDelegateID
	}
	return depth
}

// MemberIDsLeafFirst returns members ordered deepest-first, then by ID.
func MemberIDsLeafFirst(state delegatestore.State, members map[string]struct{}) []string {
	ids := make([]string, 0, len(members))
	depths := make(map[string]int, len(members))
	for id := range members {
		ids = append(ids, id)
		depths[id] = Depth(state, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return CompareLeafFirst(depths[a], a, depths[b], b)
	})
	return ids
}

// ClassifyStopAdmission reports targetID's prior lifecycle and whether any
// member in members has an open run ("cancelled_by_request" vs "already_idle").
func ClassifyStopAdmission(state delegatestore.State, targetID string, members map[string]struct{}) (Lifecycle, string) {
	previousLifecycle := LifecycleIdle
	if aggregate := state[targetID]; aggregate != nil && aggregate.CurrentRunOpen {
		previousLifecycle = LifecycleRunning
	}
	for id := range members {
		if aggregate := state[id]; aggregate != nil && aggregate.CurrentRunOpen {
			return previousLifecycle, "cancelled_by_request"
		}
	}
	return previousLifecycle, "already_idle"
}
