package watch

import (
	"context"
	"errors"
	"fmt"
	"time"

	"primeradiant.com/evener/appwire"
)

// HubReadBudget bounds one state check or continuation read, not the watch's lifetime.
const HubReadBudget = 2 * time.Second

// HubWatchRetryDelay bounds how long a suspended watch waits before trying
// its binding again. The cost of an unnecessary retry is one state read
// against a healthy connection; the cost of waiting only for a rebind is an
// observation that never resumes.
const HubWatchRetryDelay = 2 * time.Second

const continuationFailureLimit = 5

// HubHistory holds the last snapshot observed on one subscription across rebinds.
type HubHistory struct {
	held  *appwire.SnapshotIdentity
	epoch uint64
}

// Observe re-anchors on rebuilds. Only cuts in the same history are ordered.
func (h *HubHistory) Observe(read *appwire.ThreadReadResponse) error {
	if read == nil || read.Snapshot == nil {
		return nil
	}
	cut := *read.Snapshot
	if h.held != nil && h.held.Incarnation == cut.Incarnation && h.epoch == read.Epoch && cut.Length < h.held.Length {
		return errors.New("answer continuation history identity changed")
	}
	h.held, h.epoch = &cut, read.Epoch
	return nil
}

// Continuation holds one verdict request across transient reads and index repairs.
type Continuation struct {
	ref, instance, generation string
	query                     appwire.AnswerContinuationQuery
	cut                       appwire.SnapshotIdentity
	epoch                     uint64
	attempts                  int
}

// Continuation takes a private cut. A repair may read ahead of queued stream
// snapshots, which must still be compared to the subscription's own watermark.
func (h HubHistory) Continuation(ref, instance, generation, ancestor, candidate string) (*Continuation, error) {
	if h.held == nil {
		return nil, errors.New("answer continuation has no history identity")
	}
	return &Continuation{
		ref:        ref,
		instance:   instance,
		generation: generation,
		query:      appwire.AnswerContinuationQuery{AncestorTurnID: ancestor, CandidateTurnID: candidate},
		cut:        *h.held,
		epoch:      h.epoch,
	}, nil
}

type invokeOperation func(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error)

// Read re-asks a stale verdict immediately. Only transient call failures ask the
// coordinator to suspend the watch and retry this lookup after its delay.
func (c *Continuation) Read(ctx context.Context, invoke invokeOperation) (matches, retry bool, err error) {
	for {
		c.attempts++
		query, cut := c.query, c.cut
		readCtx, cancel := context.WithTimeout(ctx, HubReadBudget)
		result, err := invoke(readCtx, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{
			Ref: c.ref, HeldSnapshot: &cut, AnswerContinuation: &query,
		}})
		if err == nil {
			err = readCtx.Err()
		}
		cancel()
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		if err == nil {
			matches, err := c.verdict(result.Read)
			return matches, false, err
		}
		if staleHubContinuationCut(err) {
			// Resync may already have passed while this lookup retried.
			// Re-anchor the candidate without waiting for another snapshot.
			err = c.refresh(ctx, invoke)
			if err == nil {
				continue
			}
		}
		return false, retryableHubContinuationRead(err) && c.attempts < continuationFailureLimit, err
	}
}

func (c *Continuation) verdict(read *appwire.ThreadHistoryReadResponse) (bool, error) {
	if read == nil {
		return false, errors.New("answer continuation response missing")
	}
	refOK := read.Thread.Evener.Ref == c.ref
	instanceOK := read.Thread.Evener.InstanceID == c.instance
	bootOK := read.BootGeneration == c.generation
	if !refOK || !instanceOK || !bootOK || read.Epoch != c.epoch || read.Snapshot == nil || read.Snapshot.Incarnation != c.cut.Incarnation || read.Snapshot.Length < c.cut.Length {
		return false, fmt.Errorf("answer continuation response identity mismatch: ref=%t instance=%t boot=%t epoch=%d/%d snapshot=%+v held=%+v", refOK, instanceOK, bootOK, read.Epoch, c.epoch, read.Snapshot, &c.cut)
	}
	verdict := read.AnswerContinuation
	if verdict == nil || verdict.AncestorTurnID != c.query.AncestorTurnID || verdict.CandidateTurnID != c.query.CandidateTurnID {
		return false, errors.New("answer continuation response omitted requested verdict")
	}
	return verdict.Matches, nil
}

func (c *Continuation) refresh(ctx context.Context, invoke invokeOperation) error {
	readCtx, cancel := context.WithTimeout(ctx, HubReadBudget)
	defer cancel()
	// A session-operation Read is a status read: it rejects IncludeTurns on
	// the real connection. The turns operation with no cursor serves the
	// latest page with the snapshot identity this recovery needs.
	request := appwire.SessionOperationRequest{Turns: &appwire.ThreadTurnsListParams{Ref: c.ref, ItemLimit: 1}}
	if err := request.Validate(); err != nil {
		return err
	}
	result, err := invoke(readCtx, request)
	if err == nil {
		err = readCtx.Err()
	}
	if err != nil {
		return err
	}
	page := result.Turns
	if page == nil || page.Snapshot == nil {
		return errors.New("fresh continuation cut missing")
	}
	if page.BootGeneration != "" && page.BootGeneration != c.generation {
		return errors.New("fresh continuation cut target replaced")
	}
	c.cut, c.epoch = *page.Snapshot, page.Epoch
	return nil
}

// The daemon maps an untyped index-lock error to InternalError. Retry that
// ambiguous read failure finitely, but do not retry typed permanent history or
// request errors. Response evidence is validated outside this retry boundary.
func retryableHubContinuationRead(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || appwire.IsTransportFailure(err) {
		return true
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		return false
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	switch data.EvenerErrorInfo {
	case appwire.ErrorTranscriptIndexLocked, appwire.ErrorTranscriptIndexRebuilding:
		return true
	case "", appwire.ErrorInternal, appwire.ErrorSessionUnavailable, appwire.ErrorActionUnavailable:
		return wire.Code == appwire.CodeInternalError || wire.Code == appwire.CodeUnavailable
	default:
		return false
	}
}

func staleHubContinuationCut(err error) bool {
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		return false
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	return data.EvenerErrorInfo == appwire.ErrorTranscriptItemCursorStale
}
