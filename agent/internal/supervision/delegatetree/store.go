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
	"strings"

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

// DelegateRun satisfies children.Generation's lease constraint.
func (l Lease) DelegateRun() (string, uint64) { return l.DelegateID, l.Generation }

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
