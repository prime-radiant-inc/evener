package agent

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// errSavedDelegateUnproven reports a child whose root-owned delegate journal
// does not name it.
var errSavedDelegateUnproven = errors.New("no delegate journal names this session")

// SavedDelegateMeta describes a delegate whose own metadata file cannot be
// read, from the records other sessions and its transcript keep. The first line
// of the transcript only leads to the root, past parents that lack their
// metadata too; the root's delegate journal is the proof, and a child it does
// not name is refused.
//
// The result serves reads alone: it lacks every choice those records do not
// hold, the sandbox among them, and nothing may be restored, resumed or saved
// from it. Nothing is written.
func SavedDelegateMeta(ctx context.Context, stateDir, childSessionID string) (schema.SessionMeta, error) {
	header, err := readSavedTranscriptHeader(ctx, stateDir, childSessionID)
	if err != nil {
		return schema.SessionMeta{}, err
	}
	rootID, err := savedDelegateRoot(ctx, stateDir, header)
	if err != nil {
		return schema.SessionMeta{}, err
	}
	path := schema.SessionDelegateJournalPath(stateDir, rootID)
	journal, err := historicalDelegateFoldCache.Get(ctx, path, extendHistoricalDelegateFold)
	if err != nil {
		return schema.SessionMeta{}, err
	}
	descriptor, parentID, ok := journaledDelegate(journal.Value.state, rootID, childSessionID)
	if !ok {
		return schema.SessionMeta{}, errSavedDelegateUnproven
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

// savedDelegateRoot follows a delegate transcript's parent up to the session
// that owns the delegate journal. The nearest ancestor with readable metadata
// names that root; the root's own metadata must be readable.
func savedDelegateRoot(ctx context.Context, stateDir string, header transcript.Header) (string, error) {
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
			rootID := activityRootIDFromMeta(parentID, meta)
			if err := schema.ValidateSessionID(rootID); err != nil {
				return "", err
			}
			_, err := schema.LoadSessionMeta(stateDir, rootID)
			return rootID, err
		}
		var err error
		if header, err = readSavedTranscriptHeader(ctx, stateDir, parentID); err != nil {
			return "", err
		}
	}
}

// journaledDelegate finds the descriptor the root owns for childSessionID and
// the session its parent delegate runs as.
func journaledDelegate(state delegatestore.State, rootID, childSessionID string) (delegatestore.Descriptor, string, bool) {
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

// readSavedTranscriptHeader reads the first line of a session's transcript,
// which must name that session.
func readSavedTranscriptHeader(ctx context.Context, stateDir, sessionID string) (transcript.Header, error) {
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
