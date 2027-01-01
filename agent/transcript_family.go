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

// DelegateFamilyEdge is one committed delegate descriptor from a root session's
// delegates journal. A failed initial construction can explain an absent
// child, but never removes its descriptor or ownership claim.
type DelegateFamilyEdge struct {
	DelegateID                string
	OwnerSessionID            string
	ChildSessionID            string
	ParentDelegateID          string
	VisibleSessionID          string
	TranscriptRef             string
	ACPHarness                string
	InitialConstructionFailed bool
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
// committed edges with Torn set. Unreadable journals, malformed committed
// batches and invalid transitions are errors.
func ReadDelegateFamilyJournal(ctx context.Context, stateDir, rootID string) (DelegateFamilyJournal, error) {
	return ScanDelegateFamilyJournal(ctx, stateDir, rootID, nil)
}

// ScanDelegateFamilyJournal lets background discovery pause even within a wide
// batch while keeping the same journal descriptor and private fold state.
// With a non-nil pause it can return a verified prefix of a growing journal.
// Use ReadDelegateFamilyJournal for the final ownership check.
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
	state, diagnostics, err := delegatestore.FoldFamilyFile(ctx, f, pause)
	if err != nil {
		return DelegateFamilyJournal{}, fmt.Errorf("delegate family journal %s: %w", path, err)
	}
	edges := make([]DelegateFamilyEdge, 0, len(state))
	for delegateID, aggregate := range state {
		if err := ctx.Err(); err != nil {
			return DelegateFamilyJournal{}, err
		}
		if aggregate == nil {
			return DelegateFamilyJournal{}, fmt.Errorf("delegate family journal %s has an empty delegate aggregate", path)
		}
		descriptor := aggregate.Descriptor
		outcome := aggregate.LatestOutcome
		packet := aggregate.LatestPacket
		edges = append(edges, DelegateFamilyEdge{
			DelegateID:       delegateID,
			OwnerSessionID:   descriptor.OwnerSessionID,
			ChildSessionID:   descriptor.ChildSessionID,
			ParentDelegateID: descriptor.ParentDelegateID,
			VisibleSessionID: descriptor.VisibleSessionID,
			TranscriptRef:    descriptor.TranscriptRef,
			ACPHarness:       descriptor.ACPHarness,
			InitialConstructionFailed: descriptor.ACPHarness == "" && aggregate.Generation == 1 &&
				aggregate.Trigger == delegatestore.TriggerInitial && aggregate.Phase == delegatestore.PhaseClosed &&
				aggregate.NotResumableReason == "construction_failed" && packet != nil && packet.Kind == delegatestore.PacketTerminalError &&
				outcome != nil && outcome.Status == delegatestore.OutcomeFailed && outcome.Reason == "construction_failed",
		})
	}
	slices.SortFunc(edges, func(a, b DelegateFamilyEdge) int {
		return cmp.Or(cmp.Compare(a.ChildSessionID, b.ChildSessionID), cmp.Compare(a.DelegateID, b.DelegateID))
	})
	return DelegateFamilyJournal{Edges: edges, Torn: diagnostics.TornTail}, nil
}
