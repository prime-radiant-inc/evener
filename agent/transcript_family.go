package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/schema"
)

const (
	// Wide committed batches are reread into a single temporary buffer.
	transcriptFamilyMaxLineBytes = 64 << 20
	// About 12 MiB of fixed aggregate storage at 1,528 bytes each on amd64,
	// separate from the journal payload. Activity on a delegate reuses it.
	transcriptFamilyMaxJournalDelegates = 8192
)

// DelegateFamilyEdge is one committed delegate descriptor from a root session's
// delegates journal. It carries membership and lineage facts; run state is not
// part of family membership.
type DelegateFamilyEdge struct {
	DelegateID       string
	OwnerSessionID   string
	ChildSessionID   string
	ParentDelegateID string
	VisibleSessionID string
	TranscriptRef    string
	ACPHarness       string
}

// DelegateFamilyJournal is the committed portion of one root's delegates
// journal. Torn reports an unterminated trailing batch: the committed prefix
// is still decoded, but the file is incomplete and must not be treated as a
// complete membership record.
type DelegateFamilyJournal struct {
	Edges []DelegateFamilyEdge
	Torn  bool
}

// DelegateTranscriptRefChildID decodes a committed delegate descriptor's
// transcript ref and returns the child session ID it names. It applies the
// same linkage check as bootstrap restore: the ref must parse and name the
// descriptor's child session.
func DelegateTranscriptRefChildID(ref string) (string, bool) {
	_, childID, err := transcriptsearch.DecodeRef(ref)
	if err != nil {
		return "", false
	}
	return childID, true
}

// ReadDelegateFamilyJournal reads the committed delegate descriptors of rootID's
// journal without creating, repairing, truncating or appending to it. A missing
// journal is an empty complete journal. A torn trailing batch returns the
// committed edges with Torn set. Any unreadable, malformed, unfolderable or
// over-bound journal is an error.
func ReadDelegateFamilyJournal(ctx context.Context, stateDir, rootID string) (DelegateFamilyJournal, error) {
	return ScanDelegateFamilyJournal(ctx, stateDir, rootID, nil)
}

// ScanDelegateFamilyJournal lets background discovery pause between complete
// batches while keeping the same journal descriptor and private fold state.
func ScanDelegateFamilyJournal(ctx context.Context, stateDir, rootID string, pause func()) (DelegateFamilyJournal, error) {
	if err := schema.ValidateSessionID(rootID); err != nil {
		return DelegateFamilyJournal{}, err
	}
	if strings.TrimSpace(stateDir) == "" {
		return DelegateFamilyJournal{}, errors.New("delegate family journal requires a state directory")
	}
	if err := ctx.Err(); err != nil {
		return DelegateFamilyJournal{}, err
	}
	path := schema.SessionDelegateJournalPath(stateDir, rootID)
	f, err := execenv.OpenRegularBeneathRoot(path, stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return DelegateFamilyJournal{}, nil
	}
	if err != nil {
		return DelegateFamilyJournal{}, fmt.Errorf("delegate family journal %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	state, diagnostics, err := delegatestore.FoldFamilyFile(ctx, f, transcriptFamilyMaxLineBytes, transcriptFamilyMaxJournalDelegates, pause)
	if err != nil {
		return DelegateFamilyJournal{}, fmt.Errorf("delegate family journal %s: %w", path, err)
	}
	edges := make([]DelegateFamilyEdge, 0, len(state))
	for delegateID, aggregate := range state {
		if aggregate == nil {
			return DelegateFamilyJournal{}, fmt.Errorf("delegate family journal %s has an empty delegate aggregate", path)
		}
		descriptor := aggregate.Descriptor
		edges = append(edges, DelegateFamilyEdge{
			DelegateID:       delegateID,
			OwnerSessionID:   descriptor.OwnerSessionID,
			ChildSessionID:   descriptor.ChildSessionID,
			ParentDelegateID: descriptor.ParentDelegateID,
			VisibleSessionID: descriptor.VisibleSessionID,
			TranscriptRef:    descriptor.TranscriptRef,
			ACPHarness:       descriptor.ACPHarness,
		})
	}
	slices.SortFunc(edges, func(a, b DelegateFamilyEdge) int {
		return cmp.Or(cmp.Compare(a.ChildSessionID, b.ChildSessionID), cmp.Compare(a.DelegateID, b.DelegateID))
	})
	return DelegateFamilyJournal{Edges: edges, Torn: diagnostics.TornTail}, nil
}
