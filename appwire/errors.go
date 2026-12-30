package appwire

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
)

const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
	CodeConflict       = -32013
	CodeUnavailable    = -32014
)

type ErrorInfo string

const (
	ErrorInvalidParams ErrorInfo = "invalidParams"
	// ErrorInvalidHostField marks a host mutation's validation refusal, whose
	// data names the input that failed (HostFieldErrorData.Field, spelled the
	// way HostEntry's json tags spell it). It shares CodeInvalidParams with
	// plain validation refusals, so a client that wants to place a message on
	// an input must match this discriminant, never the code.
	ErrorInvalidHostField    ErrorInfo = "invalidHostField"
	ErrorResourceNotFound    ErrorInfo = "resourceNotFound"
	ErrorMethodNotFound      ErrorInfo = "methodNotFound"
	ErrorProviderUnavailable ErrorInfo = "providerUnavailable"
	ErrorSessionUnavailable  ErrorInfo = "sessionUnavailable"
	ErrorConflict            ErrorInfo = "conflict"
	// ErrorTurnNotRunning refuses a turn/interrupt because no turn runs that it
	// could end. It shares CodeConflict with the other refusals of an interrupt.
	ErrorTurnNotRunning ErrorInfo = "turnNotRunning"
	// ErrorAskFenceMismatch refuses an answer or page against a changed ask set.
	ErrorAskFenceMismatch ErrorInfo = "ask-fence-mismatch"
	// ErrorAskFenceUnsupportedOnDaemon refuses fenced work before forwarding it
	// to a daemon that cannot enforce the expected pair.
	ErrorAskFenceUnsupportedOnDaemon ErrorInfo = "ask-fence-unsupported-on-daemon"
	ErrorActionUnavailable           ErrorInfo = "actionUnavailable"
	ErrorHubLaunch                   ErrorInfo = "hubLaunch"
	ErrorQueuedDrainPartial          ErrorInfo = "queuedDrainPartial"
	ErrorMutationOutcomeUnknown      ErrorInfo = "mutationOutcomeUnknown"
	ErrorTranscriptItemCursorStale   ErrorInfo = "transcriptItemCursorStale"
	ErrorTranscriptItemChanged       ErrorInfo = "item-changed"
	ErrorFetchUnavailableRemote      ErrorInfo = "fetch-unavailable-remote"
	ErrorWindowUnsupportedOnDaemon   ErrorInfo = "window-unsupported-on-daemon"
	ErrorItemUnreachableOnCompat     ErrorInfo = "item-unreachable-on-compat"
	// ErrorOutlineUnsupported refuses an outline view the peer did not
	// negotiate through FeatureSet.HistoryOutlineV1. The method exists, so it
	// never shares CodeMethodNotFound with an unknown method.
	ErrorOutlineUnsupported         ErrorInfo = "outlineUnsupported"
	ErrorTranscriptTurnNotFound     ErrorInfo = "transcriptTurnNotFound"
	ErrorSessionActivityCursorStale ErrorInfo = "sessionActivityCursorStale"
	ErrorJobOutputPruned            ErrorInfo = "jobOutputPruned"
	ErrorInternal                   ErrorInfo = "internal"
	// ErrorTranscriptHistoryFailed marks a read of a thread whose history
	// entered its failed state: its projection or rebuild failed for a reason
	// outside the entries (I/O, a corrupt index) three times in a row, and a
	// rebuild the read attempted failed too. The message names the last entry
	// the history had recorded when it failed. An entry that does not decode
	// is not a failure: the index shows it as one unreadable-entry item. Its
	// data is HistoryReadErrorData.
	ErrorTranscriptHistoryFailed ErrorInfo = "transcriptHistoryFailed"
	// ErrorTranscriptIndexRebuilding marks a history read whose transcript
	// index needs a rebuild the hub has taken ownership of in the
	// background: one repair runs off the read path, and the read that
	// follows its commit succeeds. Its data is HistoryReadErrorData.
	ErrorTranscriptIndexRebuilding ErrorInfo = "transcriptIndexRebuilding"
	// ErrorTranscriptIndexLocked marks a history read that met the
	// transcript index's lock in ordinary contention — a writer
	// mid-extension or a foreign rebuild — with no hub repair in flight:
	// the hub has registered nothing, and retrying is the right response.
	// Its data is HistoryReadErrorData once the wire stamps the read
	// identity, ErrorData before.
	ErrorTranscriptIndexLocked ErrorInfo = "transcriptIndexLocked"
	// ErrorUpgradeRequired marks initialize refusing a client that announced
	// an older AppWire protocol than the server speaks; the message names both
	// versions.
	ErrorUpgradeRequired ErrorInfo = "upgradeRequired"
	// ErrorPathOutsideSession marks a file read whose path, or a symlink along
	// it, leads outside the session's working directory. It shares
	// CodeInvalidParams; the controller's /doc/file proxy maps it to 403, the
	// status the local route answers.
	ErrorPathOutsideSession ErrorInfo = "pathOutsideSession"
	// ErrorKeybindingsPostRename marks a keybindings patch that APPLIED (the
	// rename published the new revision) before a follow-up durable step
	// failed; the error's data carries the applied canonical state.
	ErrorKeybindingsPostRename ErrorInfo = "keybindingsPostRename"
	// ErrorInstanceRenamePersisted marks a provider-instance rename that
	// APPLIED (providers.toml carries the new name) before the follow-up
	// credential move or reload failed; the message names what was left behind.
	// The rename is on disk, so clients must report it as the standing write it
	// was and steer to the new name rather than report a failed save - the old
	// name is gone and re-issuing the rename can only fail on a missing
	// instance.
	ErrorInstanceRenamePersisted ErrorInfo = "instanceRenamePersisted"
	// ErrorInstanceRemoveApplied marks a provider-instance removal whose
	// credential deletion APPLIED (the instance's stored key or OAuth record is
	// gone, or its config entry is) before a later step failed; the message
	// names what was left behind. The removal stands, so clients reconcile it
	// - dropping the confirmation and any state retained for the name - rather
	// than report a failed remove whose retry targets a missing instance.
	ErrorInstanceRemoveApplied ErrorInfo = "instanceRemoveApplied"
	// ErrorEndpointConflict marks the hub's refusal of an asserted destination:
	// the name no longer resolves to the endpoint the client showed the user (an
	// edit or removal assertion, a credential write or test, or a sign-in flow's
	// captured endpoint). It shares CodeConflict with genuine conflicts (a name
	// collision, an expired flow), so clients must match this discriminant, never
	// the code - otherwise a create collision reads as a moved endpoint.
	ErrorEndpointConflict ErrorInfo = "endpointConflict"
	// ErrorTranscriptDisplayPostApply marks a transcript-display patch that
	// APPLIED (the rename published the new revision) before a follow-up
	// durable step failed; the error's data carries the applied canonical
	// state. Same rule as ErrorKeybindingsPostRename, for the other store.
	ErrorTranscriptDisplayPostApply ErrorInfo = "transcriptDisplayPostApply"
	// ErrorMarketplaceUnregisteredCloneRemains marks a marketplace removal
	// that APPLIED (the unregister save landed; Applied carries the updated
	// marketplace list) before its clone's removal from disk failed. A
	// client should reconcile from Applied instead of treating the removal
	// as rejected - same rule as ErrorKeybindingsPostRename, for a delete
	// instead of a patch, and a retry finds ErrMarketplaceNotFound rather
	// than repeating this error.
	ErrorMarketplaceUnregisteredCloneRemains ErrorInfo = "marketplaceUnregisteredCloneRemains"
	// ErrorMarketplaceRemoveApplied marks a marketplace removal that APPLIED
	// (the unregister save landed and its clone cleanup, if any, completed)
	// but whose response could not carry the updated list, because the fresh
	// read that builds it failed. Same rule as
	// ErrorMarketplaceUnregisteredCloneRemains: a consumer reconciling a
	// removal treats this as the removal standing, never retries it (a retry
	// finds ErrMarketplaceNotFound), and never reads the missing list as
	// "every marketplace gone". Distinct from the litter discriminant so a
	// consumer can tell no-litter from litter - nothing was left on disk here,
	// so this one carries no leftover-files warning. The consumer half of that
	// rule is deliberately deferred to the marketplace reconciliation
	// successors (#1954 SDK, #1960 web); until one binds this discriminant, a
	// client has no binding for it and still surfaces the removal as a failed
	// mutation.
	ErrorMarketplaceRemoveApplied ErrorInfo = "marketplaceRemoveApplied"
	// ErrorStaleEntry marks a deploy-pipeline refusal whose subject drifted out
	// from under the request: the resolved host entry, the resolved deploy
	// target, the registry's (generation, incarnation id) pair, the host's own
	// hub.toml entry fingerprint, the re-probed running revision or health, the
	// token-bound facts age, or a concurrent terminal operation on the host
	// (deploy pipeline 08b §11). It shares CodeConflict with genuine conflicts,
	// so a client must match this discriminant and its Binding, never the code.
	ErrorStaleEntry ErrorInfo = "stale-entry"
	// ErrorHostBusyOperation marks a deploy-pipeline refusal because the host's
	// per-host gate is held by a deploy/restart operation — including an
	// Ensure-triggered deploy, which holds its own operation-store record
	// (deploy pipeline 08b §5). The data names the controller-assigned record id
	// the UI's open/wait-able reference resolves through; the UI shows
	// open/wait, never a bare retry.
	ErrorHostBusyOperation ErrorInfo = "host-busy-operation"
	// ErrorHostBusyTransient marks the same busy class with no operation
	// reference: `plan`'s validation-plus-mint window. The UI retries with
	// backoff and shows no open/wait affordance.
	ErrorHostBusyTransient ErrorInfo = "host-busy-transient"
	// ErrorTokenMissing marks a deploy presenting a token the store holds no
	// row for: nothing was minted, or the row is gone (consumed, superseded,
	// revoked, or reaped). A consumed token presented again reads as this — a
	// consumed row is deleted, and gone rows never validate (deploy pipeline
	// 08b §§3, 6 step 4, 11).
	ErrorTokenMissing ErrorInfo = "token-missing"
	// ErrorTokenMismatched marks a presented value that is not a confirmation
	// token of this store at all: outside the wire's token shape, or a live
	// token bound to another host (deploy pipeline 08b §11).
	ErrorTokenMismatched ErrorInfo = "token-mismatched"
	// ErrorTokenSuperseded marks a value that was a token for the host but is
	// no longer the host's current one: a later mint replaced the nonce, and
	// the supersede-on-mint write deleted the row (deploy pipeline 08b §§3,
	// 11). Shares CodeConflict with the other token refusals.
	ErrorTokenSuperseded ErrorInfo = "token-superseded"
	// ErrorTokenExpired marks a token whose deadline the store has observed
	// passing, or a corrupt row whose own capture timestamp postdates the
	// durable wall-clock mark (deploy pipeline 08b §§3, 6 step 4, 11).
	ErrorTokenExpired ErrorInfo = "token-expired"
	// ErrorTargetBusy marks a RequireIdle turn/start refusal when the target
	// session already holds an active turn, draining interrupt, pending ask,
	// awaiting answer, escalation, ACP permission, resting queue, or parked
	// steering/whiteboard mutation. Shares CodeConflict with other conflicts.
	ErrorTargetBusy ErrorInfo = "targetBusy"
	// ErrorConflictingOperationID marks a client operation ID already used up
	// by a current-generation record of a different host or kind, or by a
	// current-generation `host-removed` record (deploy pipeline 08b §§4, 11).
	ErrorConflictingOperationID ErrorInfo = "conflicting-operation-id"
	// ErrorConflictingMutationID marks a mutationId already used up by a
	// current-generation receipt of a different host name or mutation kind
	// (registry spec 08 §5, §11; the operation store's cross-name rule applied
	// to host mutations). It rides the same AppWire error envelope as
	// conflicting-operation-id, so a client matches this discriminant, never
	// the code.
	ErrorConflictingMutationID ErrorInfo = "conflicting-mutation-id"
	// ErrorHostDetached marks a deploy refused because the host's channel is
	// gone — at the gated probe, or at a revalidation under the same gate.
	// Token unconsumed, no record; the client Connects and re-plans (deploy
	// pipeline 08b §§6, 11). Unavailable class.
	ErrorHostDetached ErrorInfo = "host-detached"
	// ErrorProbeFailed marks a deploy step-(3) running re-probe whose read
	// failed, timed out, or was unauthenticated. Token unconsumed, no record
	// (deploy pipeline 08b §§6 step 3, 11). Unavailable class. Distinct from
	// plan's `probe-failed` no-token reason, which is never an envelope.
	ErrorProbeFailed ErrorInfo = "probe-failed"
	// ErrorRemnantOpen marks a deploy/restart/Ensure refusal because an open
	// teardown remnant fences the name (deploy pipeline 08b §6 step 2, §11;
	// remnant semantics are the registry spec's §6). Conflict class, with the
	// blocking remnant's id in the data.
	ErrorRemnantOpen ErrorInfo = "remnant-open"
	// ErrorTombstoneCapacity marks a tombstone persist that fits only by
	// evicting a remnant-gated tombstone (registry spec 08 §12, §15). Conflict
	// class, with the exceeded bound and the blocking remnant-gated names in
	// the data: the operator resolves a remnant through teardown-retry first,
	// then retries the removal.
	ErrorTombstoneCapacity ErrorInfo = "tombstone-capacity"
	// ErrorTeardownUnknownKey marks `evener/host/teardown-retry` naming a
	// remnant id the store does not carry — never minted, or purged by the
	// cleared/recovery marker retention (registry spec 08 §6/§11). Not-found
	// class, with the unknown id in the data. A cleared remnant whose resolved
	// record still survives is NOT this arm: it returns `already-cleared`.
	ErrorTeardownUnknownKey ErrorInfo = "teardown-unknown-key"
	// ErrorConcurrentEdit marks a hub.toml commit whose final fingerprint check
	// found the file moved between the validation read and the check, after
	// bounded retries (registry spec 08 §6/§11): no window's edit is erased and
	// nothing committed. Conflict class, with both fingerprints in the data.
	// The live-external reconcile validation (§15) rides the same discriminator
	// with `{source, hostCount}` data on its own path.
	ErrorConcurrentEdit ErrorInfo = "concurrent-edit"
	// ErrorConnectionBackpressure marks the hub's in-band refusal of a
	// retry-safe mutation that arrived while the connection's inbound request
	// queue was at or beyond its high-water depth: the mutation was never
	// queued and never started, and the hub's journal holds nothing for it.
	// It shares CodeUnavailable with ordinary unavailability, so a client that
	// wants to distinguish backpressure matches this discriminant, never the
	// code. Its data is the standard ErrorData carrying the transient mutation
	// envelope (notAccepted plus retryDisposition automatic) and a cause
	// naming why.
	ErrorConnectionBackpressure ErrorInfo = "connectionBackpressure"
	// ErrorUpdateInProgress marks `evener/hub/restart` refused because another
	// update or restart is already running on the remote hub.
	ErrorUpdateInProgress ErrorInfo = "update-in-progress"
	// ErrorInPlaceRestartUnsupported marks `evener/hub/restart` refused because
	// this build or launch environment cannot exec its replacement in place.
	ErrorInPlaceRestartUnsupported ErrorInfo = "in-place-restart-unsupported"
	// ErrorRestartConfigInvalid marks `evener/hub/restart` refused because the
	// staged binary could not validate the hub config selector in the process's
	// own working directory and environment before exec.
	ErrorRestartConfigInvalid ErrorInfo = "restart-config-invalid"
)

// StaleEntryBinding names which binding a stale-entry refusal fired on, exactly
// as deploy pipeline 08b §11 spells each value.
type StaleEntryBinding string

const (
	StaleEntryBindingEntry                StaleEntryBinding = "entry"
	StaleEntryBindingTarget               StaleEntryBinding = "target"
	StaleEntryBindingGeneration           StaleEntryBinding = "generation"
	StaleEntryBindingHubTOMLFingerprint   StaleEntryBinding = "hub.toml-fingerprint"
	StaleEntryBindingRunningVersion       StaleEntryBinding = "running-version"
	StaleEntryBindingRunningHealth        StaleEntryBinding = "running-health"
	StaleEntryBindingFactsAge             StaleEntryBinding = "facts-age"
	StaleEntryBindingConcurrentTerminalOp StaleEntryBinding = "concurrent-terminal-op"
	StaleEntryBindingPrunedGeneration     StaleEntryBinding = "pruned-generation"
)

// StaleEntryErrorData is a stale-entry refusal's data: the standard ErrorData
// plus the binding that drifted, so a client re-plans or re-lists on the value
// it reads instead of parsing prose.
type StaleEntryErrorData struct {
	ErrorData
	Binding StaleEntryBinding `json:"binding"`
}

// StaleEntry is the refusal a deploy-pipeline path emits when a binding drifted.
// binding is the half that moved; message is the hub's own prose, unchanged.
func StaleEntry(binding StaleEntryBinding, message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data: StaleEntryErrorData{
			ErrorData: ErrorData{EvenerErrorInfo: ErrorStaleEntry},
			Binding:   binding,
		},
	}
}

// HostBusyOperationErrorData is the operation-held busy refusal's data: the
// standard ErrorData plus the controller-assigned operation record id the
// caller's open/wait-able reference resolves through (`operations`' detail
// filter `id`). It is present exactly on the operation class.
type HostBusyOperationErrorData struct {
	ErrorData
	OperationID string `json:"operationId"`
}

// HostBusyOperation is the refusal a deploy-pipeline path emits while a
// deploy/restart operation holds the host's gate. operationID is the
// controller-assigned record id; message is the hub's own prose, unchanged.
func HostBusyOperation(operationID, message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data: HostBusyOperationErrorData{
			ErrorData:   ErrorData{EvenerErrorInfo: ErrorHostBusyOperation},
			OperationID: operationID,
		},
	}
}

// HostBusyTransient is the refusal a deploy-pipeline path emits while the
// host's gate is held by a holder with no operation record — `plan`'s
// validation-plus-mint window. It carries no operation reference, so a client
// retries with backoff instead of offering open/wait.
func HostBusyTransient(message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorHostBusyTransient},
	}
}

// tokenRefusal renders one of the four token refusals §11 pins in the conflict
// class. They carry no data beyond the discriminator: the client branches on
// the info value, and the hub's prose names what it saw.
func tokenRefusal(info ErrorInfo, message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: info},
	}
}

// TokenMissing is §11's `token-missing` refusal: no row for the host, or the
// row is gone.
func TokenMissing(message string) WireError { return tokenRefusal(ErrorTokenMissing, message) }

// TokenMismatched is §11's `token-mismatched` refusal.
func TokenMismatched(message string) WireError { return tokenRefusal(ErrorTokenMismatched, message) }

// TokenSuperseded is §11's `token-superseded` refusal.
func TokenSuperseded(message string) WireError { return tokenRefusal(ErrorTokenSuperseded, message) }

// TokenExpired is §11's `token-expired` refusal.
func TokenExpired(message string) WireError { return tokenRefusal(ErrorTokenExpired, message) }

// ConflictingOperationID is §11's `conflicting-operation-id` refusal: the
// client operation ID is already used up by a current-generation record of a
// different host or kind, or by a current-generation host-removed record.
func ConflictingOperationID(message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorConflictingOperationID},
	}
}

// ConflictingMutationID is §11's `conflicting-mutation-id` refusal: the
// client's mutationId is already used up by a current-generation receipt of a
// different host name or mutation kind. It carries the discriminator only —
// no data — exactly like its operation-id sibling.
func ConflictingMutationID(message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorConflictingMutationID},
	}
}

// The two bound values §15's `tombstone-capacity` data names: the global
// tombstone-count cap or the global serialized-bytes cap.
const (
	TombstoneCapacityBoundCount = "count"
	TombstoneCapacityBoundBytes = "bytes"
)

// TombstoneCapacityErrorData is §12's `tombstone-capacity` data: the bound the
// persist would exceed and the remnant-gated names blocking every eviction
// candidate.
type TombstoneCapacityErrorData struct {
	ErrorData
	Bound         string   `json:"bound"`
	BlockingNames []string `json:"blockingNames"`
}

// TombstoneCapacity is §12's `tombstone-capacity` refusal: a tombstone persist
// that would exceed a global bound even after evicting every evictable
// tombstone, because every remaining candidate but the incoming tombstone is
// remnant-gated (§15). Conflict class.
func TombstoneCapacity(bound string, blockingNames []string, message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data: TombstoneCapacityErrorData{
			ErrorData:     ErrorData{EvenerErrorInfo: ErrorTombstoneCapacity},
			Bound:         bound,
			BlockingNames: append([]string(nil), blockingNames...),
		},
	}
}

// HostDetached is §11's `host-detached` refusal: the host's channel is gone.
// Token unconsumed, no record; the client Connects and re-plans.
func HostDetached(message string) WireError {
	return WireError{
		Code:    CodeUnavailable,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorHostDetached},
	}
}

// The three probe-failure values §11's `probe-failed` data names.
const (
	ProbeFailureReadFailed      = "read-failed"
	ProbeFailureTimedOut        = "timed-out"
	ProbeFailureUnauthenticated = "unauthenticated"
)

// ProbeFailedErrorData is §11's `probe-failed` data: the host probed plus
// which of the three failures it was.
type ProbeFailedErrorData struct {
	ErrorData
	Host    string `json:"host"`
	Failure string `json:"failure"`
}

// ProbeFailed is §11's `probe-failed` refusal (unavailable class): the deploy
// step-(3) running re-probe read failed, timed out, or was unauthenticated.
// Token unconsumed, no record.
func ProbeFailed(host, failure, message string) WireError {
	return WireError{
		Code:    CodeUnavailable,
		Message: message,
		Data: ProbeFailedErrorData{
			ErrorData: ErrorData{EvenerErrorInfo: ErrorProbeFailed},
			Host:      host,
			Failure:   failure,
		},
	}
}

// RemnantOpenErrorData is §11's `remnant-open` data: the id of the open
// teardown remnant blocking the name.
type RemnantOpenErrorData struct {
	ErrorData
	RemnantID string `json:"remnantId"`
}

// RemnantOpen is §11's `remnant-open` refusal (conflict class): an open
// teardown remnant fences the name, past the dedup check and before any probe
// or acquisition.
func RemnantOpen(remnantID, message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data: RemnantOpenErrorData{
			ErrorData: ErrorData{EvenerErrorInfo: ErrorRemnantOpen},
			RemnantID: remnantID,
		},
	}
}

type MutationOutcome string

const (
	MutationOutcomeNotAccepted   MutationOutcome = "notAccepted"
	MutationOutcomeUnknown       MutationOutcome = "unknown"
	MutationOutcomeTargetDeleted MutationOutcome = "targetDeleted"
)

type RetryDisposition string

const (
	RetryDispositionAutomatic RetryDisposition = "automatic"
	RetryDispositionBlocked   RetryDisposition = "blocked"
	RetryDispositionNone      RetryDisposition = "none"
)

type ErrorData struct {
	EvenerErrorInfo  ErrorInfo        `json:"evenerErrorInfo"`
	ClientMutationID string           `json:"clientMutationId,omitempty"`
	MutationOutcome  MutationOutcome  `json:"mutationOutcome,omitempty"`
	RetryDisposition RetryDisposition `json:"retryDisposition,omitempty"`
	Cause            string           `json:"cause,omitempty"`
}

// TranscriptTurnNotFoundErrorData names the unresolved turn and the complete
// turn frontier searched at one transcript snapshot.
type TranscriptTurnNotFoundErrorData struct {
	ErrorData
	TurnID       string `json:"turnId"`
	OldestTurnID string `json:"oldestTurnId,omitempty"`
	NewestTurnID string `json:"newestTurnId,omitempty"`
	TurnCount    int    `json:"turnCount"`
}

// ThreadStartPartialErrorData names a session that a failed thread/start
// already spawned. It retains the original refusal's classification and any
// additional data, so the caller can reconcile the created session rather
// than repeat a start whose outcome is known.
type ThreadStartPartialErrorData struct {
	ErrorData
	CreatedRef        string `json:"createdRef"`
	CreatedInstanceID string `json:"createdInstanceId"`
	extra             map[string]json.RawMessage
}

func (d ThreadStartPartialErrorData) MarshalJSON() ([]byte, error) {
	type fields ThreadStartPartialErrorData
	base, err := json.Marshal(fields(d))
	if err != nil {
		return nil, err
	}
	if len(d.extra) == 0 {
		return base, nil
	}
	var combined map[string]json.RawMessage
	if err := json.Unmarshal(base, &combined); err != nil {
		return nil, err
	}
	for key, value := range d.extra {
		if _, standard := combined[key]; !standard {
			combined[key] = value
		}
	}
	return json.Marshal(combined)
}

// WithThreadStartPartial keeps the original wire error intact while placing
// the spawned identity inside its Data: router dispatch discards a result
// returned beside an error. Automatic retry is unsafe after a real spawn.
func (e WireError) WithThreadStartPartial(ref, instanceID string) WireError {
	var raw map[string]json.RawMessage
	if encoded, err := json.Marshal(e.Data); err == nil {
		_ = json.Unmarshal(encoded, &raw)
	}
	var data ThreadStartPartialErrorData
	if encoded, err := json.Marshal(raw); err == nil {
		_ = json.Unmarshal(encoded, &data)
	}
	if data.RetryDisposition == RetryDispositionAutomatic {
		data.RetryDisposition = RetryDispositionBlocked
	}
	data.CreatedRef, data.CreatedInstanceID = ref, instanceID
	delete(raw, "evenerErrorInfo")
	delete(raw, "clientMutationId")
	delete(raw, "mutationOutcome")
	delete(raw, "retryDisposition")
	delete(raw, "cause")
	delete(raw, "createdRef")
	delete(raw, "createdInstanceId")
	data.extra = raw
	e.Data = data
	return e
}

// HostFieldErrorData is a host mutation's validation-refusal data (component 08
// slice 2): the standard ErrorData plus the input the refusal blames, spelled
// the way the wire names that input (HostEntry's json tags) so a dialog places
// the message without parsing prose. A refusal that blames the entry as a
// whole — a cycle — leaves Field empty and the client shows it form-level. Same
// composition as LifecycleErrorData: the embedded ErrorData keeps every
// consumer that only reads evenerErrorInfo working.
type HostFieldErrorData struct {
	ErrorData
	Field string `json:"field,omitempty"`
}

// InvalidHostField is the validation refusal for a host mutation that blames one
// input. field is HostEntry's wire spelling of that input; an empty field means
// the refusal blames the entry as a whole. message is the hub's own prose,
// unchanged.
func InvalidHostField(field, message string) WireError {
	return WireError{
		Code:    CodeInvalidParams,
		Message: message,
		Data: HostFieldErrorData{
			ErrorData: ErrorData{EvenerErrorInfo: ErrorInvalidHostField},
			Field:     field,
		},
	}
}

// UpdateInProgress is the conflict refusal a hub emits when another update or
// in-place restart already holds the update lock.
func UpdateInProgress(message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorUpdateInProgress},
	}
}

// InPlaceRestartUnsupported is the refusal a hub emits when this platform or
// launch path cannot exec a replacement binary in place.
func InPlaceRestartUnsupported(message string) WireError {
	return WireError{
		Code:    CodeInvalidRequest,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorInPlaceRestartUnsupported},
	}
}

// RestartConfigInvalid is the refusal a hub emits when the staged binary fails
// config validation for the launch arguments, cwd, and environment exec will
// inherit. The running hub stays attached and untouched.
func RestartConfigInvalid(message string) WireError {
	return WireError{
		Code:    CodeInvalidRequest,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorRestartConfigInvalid},
	}
}

type WireError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e WireError) Error() string {
	return e.Message
}

// TransportFailureError reports that Client.Request failed at the transport
// layer rather than by returning an error frame the peer sent: the connection's
// read loop is gone (or its notification buffer overflowed), so the client
// synthesized an InternalError-shaped failure for a request the peer never
// answered. The embedded WireError keeps the shape generic callers already
// match — errors.As still finds a CodeInternalError WireError — while the
// distinct type is the provenance an adapter uses to tell a lost response from
// an InternalError that arrived intact. Without it an adapter has only the
// message text, and reclassifies an application error such as "cannot parse
// transcript: unexpected EOF" as host unavailability, driving an automatic
// mutation retry for a failure that was never a transport loss.
type TransportFailureError struct {
	WireError
	// Cause is the failure that ended the client's read loop, such as the
	// transport's receive error or ErrNotificationOverflow, when known.
	Cause error
}

// Unwrap exposes the synthesized WireError so errors.As(err, &WireError) still
// matches exactly as it did before provenance was retained. Cause stays out of
// the chain: callers classify request errors with errors.Is against context,
// EOF and closed-connection sentinels, and a lost connection must not match
// those just because its read loop ended with one.
func (e TransportFailureError) Unwrap() error { return e.WireError }

// IsTransportFailure reports whether err is a failure the client synthesized
// because its read loop is gone (see TransportFailureError), as opposed to an
// error frame the peer sent. Adapters check it instead of reconstructing
// transport provenance from message text.
func IsTransportFailure(err error) bool {
	_, ok := errors.AsType[TransportFailureError](err)
	return ok
}

func InvalidParams(message string) WireError {
	return WireError{
		Code:    CodeInvalidParams,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorInvalidParams},
	}
}

// TranscriptItemCursorStale reports an item-mode cursor that cannot be used
// for the current transcript incarnation. The cursor itself is intentionally
// never included in the message or error data.
func TranscriptItemCursorStale() WireError {
	return WireError{
		Code:    CodeInvalidParams,
		Message: "transcript item cursor is stale; refresh the thread",
		Data: ErrorData{
			EvenerErrorInfo:  ErrorTranscriptItemCursorStale,
			RetryDisposition: RetryDispositionAutomatic,
		},
	}
}

// OutlineUnsupported refuses an outline view a peer did not negotiate through
// FeatureSet.HistoryOutlineV1. The method exists, so it never shares
// CodeMethodNotFound with an unknown method.
func OutlineUnsupported() WireError {
	return WireError{
		Code:    CodeInvalidParams,
		Message: "this peer does not support outline transcript history; upgrade it or read the full view",
		Data: ErrorData{
			EvenerErrorInfo: ErrorOutlineUnsupported,
		},
	}
}

// IsOutlineUnsupported reports whether err names the outline-negotiation
// refusal, whether it is a local constructor, a wrapped error, or decoded wire
// data.
func IsOutlineUnsupported(err error) bool {
	wire, ok := errors.AsType[WireError](err)
	if !ok {
		return false
	}
	data, ok := DecodedErrorData(wire.Data)
	return ok && data.EvenerErrorInfo == ErrorOutlineUnsupported
}

type TranscriptItemChangedErrorData struct {
	ErrorData
	NewVersion uint64 `json:"newVersion"`
}

func TranscriptItemChanged(newVersion uint64) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: "transcript item changed; re-read the window",
		Data: TranscriptItemChangedErrorData{
			ErrorData:  ErrorData{EvenerErrorInfo: ErrorTranscriptItemChanged},
			NewVersion: newVersion,
		},
	}
}

func FetchUnavailableRemote() WireError {
	return WireError{
		Code:    CodeUnavailable,
		Message: "remote transcript item is unavailable; re-read the window",
		Data:    ErrorData{EvenerErrorInfo: ErrorFetchUnavailableRemote},
	}
}

func WindowUnsupportedOnDaemon() WireError {
	return WireError{
		Code:    CodeInvalidParams,
		Message: "this daemon does not support the requested transcript window; upgrade it or use a latest window",
		Data:    ErrorData{EvenerErrorInfo: ErrorWindowUnsupportedOnDaemon},
	}
}

func ItemUnreachableOnCompat() WireError {
	return WireError{
		Code:    CodeUnavailable,
		Message: "transcript item is beyond this daemon's compatibility reach; re-read the window",
		Data:    ErrorData{EvenerErrorInfo: ErrorItemUnreachableOnCompat},
	}
}

func TranscriptTurnNotFound(turnID, oldestTurnID, newestTurnID string, turnCount int) WireError {
	return WireError{
		Code:    CodeInvalidParams,
		Message: fmt.Sprintf("turn %q is outside the current transcript frontier", turnID),
		Data: TranscriptTurnNotFoundErrorData{
			ErrorData:    ErrorData{EvenerErrorInfo: ErrorTranscriptTurnNotFound},
			TurnID:       turnID,
			OldestTurnID: oldestTurnID,
			NewestTurnID: newestTurnID,
			TurnCount:    turnCount,
		},
	}
}

// SessionActivityCursorStale reports a cursor whose read source incarnation
// changed. Clients restart only the affected collection and retain useful rows.
func SessionActivityCursorStale() WireError {
	return WireError{
		Code:    CodeInvalidParams,
		Message: "session activity cursor is stale; refresh the collection",
		Data: ErrorData{
			EvenerErrorInfo:  ErrorSessionActivityCursorStale,
			RetryDisposition: RetryDispositionAutomatic,
		},
	}
}

// JobOutputPrunedErrorData names the coherent bounds that rejected a selector.
type JobOutputPrunedErrorData struct {
	EvenerErrorInfo    ErrorInfo `json:"evenerErrorInfo"`
	RetainedStartBytes int64     `json:"retainedStartBytes"`
	TotalBytes         int64     `json:"totalBytes"`
}

func JobOutputPruned(retainedStartBytes, totalBytes int64) WireError {
	return WireError{
		Code:    CodeUnavailable,
		Message: "job output is no longer retained",
		Data: JobOutputPrunedErrorData{
			EvenerErrorInfo:    ErrorJobOutputPruned,
			RetainedStartBytes: retainedStartBytes,
			TotalBytes:         totalBytes,
		},
	}
}

func PathOutsideSession(message string) WireError {
	return WireError{
		Code:    CodeInvalidParams,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorPathOutsideSession},
	}
}

func ResourceNotFound(message string) WireError {
	return WireError{
		Code:    CodeInvalidParams,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorResourceNotFound},
	}
}

func InvalidRequest(message string) WireError {
	return WireError{
		Code:    CodeInvalidRequest,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorInvalidParams},
	}
}

func MethodNotFound(method string) WireError {
	return WireError{
		Code:    CodeMethodNotFound,
		Message: "method not found: " + method,
		Data:    ErrorData{EvenerErrorInfo: ErrorMethodNotFound},
	}
}

func InternalError(message string) WireError {
	return WireError{
		Code:    CodeInternalError,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorInternal},
	}
}

// TranscriptHistoryFailed reports a read of a thread whose history failed,
// naming ordinal, the last entry it had recorded (see
// ErrorTranscriptHistoryFailed). The history read stamps it with
// WithHistoryReadIdentity.
func TranscriptHistoryFailed(ordinal uint64) WireError {
	return WireError{
		Code:    CodeInternalError,
		Message: fmt.Sprintf("thread history failed at entry %d", ordinal),
		Data:    ErrorData{EvenerErrorInfo: ErrorTranscriptHistoryFailed},
	}
}

// TranscriptIndexRebuilding reports a history read whose transcript index is
// being rebuilt in the background: retrying is the right response, and the
// read that follows the repair's commit succeeds. The history read stamps it
// with WithHistoryReadIdentity.
func TranscriptIndexRebuilding() WireError {
	return WireError{
		Code:    CodeInternalError,
		Message: "thread history is being rebuilt in the background",
		Data: ErrorData{
			EvenerErrorInfo:  ErrorTranscriptIndexRebuilding,
			RetryDisposition: RetryDispositionAutomatic,
		},
	}
}

// TranscriptIndexLocked reports a history read that met the transcript
// index's lock in ordinary contention — a writer mid-extension or a foreign
// rebuild — with no hub repair in flight: retrying is the right response, and
// the hub has registered nothing for it. The history read stamps it with
// WithHistoryReadIdentity.
func TranscriptIndexLocked() WireError {
	return WireError{
		Code:    CodeInternalError,
		Message: "thread history index is busy with a live writer",
		Data: ErrorData{
			EvenerErrorInfo:  ErrorTranscriptIndexLocked,
			RetryDisposition: RetryDispositionAutomatic,
		},
	}
}

// HistoryReadErrorData is the data of a thread/read or thread/turns/list
// error: the error's own data plus the boot generation the read ran under,
// and its resync epoch when the read had reached the thread's history. It
// carries no snapshot identity and no items, so a client never adopts a
// generation or epoch from it, and never replaces anything with it.
type HistoryReadErrorData struct {
	ErrorData
	BootGeneration string  `json:"bootGeneration"`
	Epoch          *uint64 `json:"epoch,omitempty"`
	// AbsenceAttested says the stamping hub ESTABLISHED that no daemon serves
	// the thread: its roster answered that nobody owns it, or the ref names a
	// source it does not serve. It is the peer's own account of how it knows,
	// and it is what lets a forwarding layer tell a confirmed `daemonless`
	// from a legacy peer's unqualified one. A peer too old to attest omits it,
	// so absence from this field is "did not say", never "not absent".
	AbsenceAttested bool `json:"absenceAttested,omitempty"`
}

// WithHistoryReadIdentity stamps a history read's error with the boot
// generation and epoch it ran under. An error whose data is not ErrorData
// keeps its own data unchanged.
func WithHistoryReadIdentity(err WireError, bootGeneration string, epoch uint64) WireError {
	return withReadIdentity(err, bootGeneration, &epoch)
}

// WithReadBootGeneration stamps a read's error raised before the read reached
// a thread's history (invalid params, an unknown thread, an unavailable
// subscription) with the boot generation alone.
func WithReadBootGeneration(err WireError, bootGeneration string) WireError {
	return withReadIdentity(err, bootGeneration, nil)
}

// WithAttestedAbsence stamps a failed read with DaemonlessBootGeneration and
// records that the stamping hub ESTABLISHED the absence rather than guessing
// at it. Only the paths that actually ask the roster (or that name a source
// this hub does not serve) may use it.
//
// The attestation is what survives forwarding. A hub re-stamping a peer's
// failure cannot tell a confirmed `daemonless` from a legacy peer's blanket
// one by the token alone - they are the same string - so the peer says which
// it is. Without this a controller would have to demote both, turning a real
// exit into "unknown", and a client holding a wait on the exited daemon would
// keep showing it until the saved history became readable again.
func WithAttestedAbsence(err WireError, epoch uint64) WireError {
	stamped := withReadIdentity(err, DaemonlessBootGeneration, &epoch)
	if data, ok := stamped.Data.(HistoryReadErrorData); ok {
		data.AbsenceAttested = true
		stamped.Data = data
	}
	return stamped
}

// NormalizeForwardedHistoryError makes a FORWARDED history read's ownership
// evidence honest. A hub too old to carry the `unknown-owner`/live-identity
// split stamps DaemonlessBootGeneration on a failed saved-history read
// whether or not a daemon still runs the thread, and a forwarding layer passes
// that error through unchanged.
//
// The ambiguity is a property of the PEER, not of the wire, so it is resolved
// where the forwarding is known - here - rather than by changing the protocol
// or by teaching every client to distrust a token it cannot qualify. A legacy
// peer cannot name an owner it never established, so its `daemonless` becomes
// UnknownOwnerBootGeneration: the read failed, which is not a claim that nobody
// serves the thread.
//
// A genuine absence read from a legacy peer is therefore indistinguishable from
// an unresolved one, and it stays preserved on the client. That is the
// recoverable direction: an unchanged hold emits no update of its own, so
// clearing one on a token that may lie loses a live wait for its whole
// duration, while preserving one that really ended is corrected by the next
// successful read.
//
// The token is read from whichever shape the error's data arrived in. A
// FORWARDED error reached this process over the wire, so its Data is almost
// always the generic map the JSON decoder produced rather than the typed
// struct - asserting only to HistoryReadErrorData would miss the real payload
// and leave the browser with the legacy stamp. The map is rewritten in place
// with every other field preserved.
//
// An error that carries no history identity, or carries any other token, is
// returned unchanged.
//
// ATTESTED absence is the exception, and it is the one case where the peer's
// `daemonless` is its own finding rather than a blanket stamp: it records that
// the peer established no daemon serves the thread (see
// HistoryReadErrorData.AbsenceAttested). Demoting that would be this layer
// overriding evidence it does not have - the client would keep a wait on a
// daemon that has exited, and an unchanged hold emits no update of its own to
// correct it. So an attested stamp passes through, and only an UNQUALIFIED
// `daemonless` becomes `unknown-owner`.
func NormalizeForwardedHistoryError(err error) error {
	if err == nil {
		return nil
	}
	var wire WireError
	if !errors.As(err, &wire) {
		return err
	}
	switch data := wire.Data.(type) {
	case HistoryReadErrorData:
		if !demoteDaemonless(data.BootGeneration, data.AbsenceAttested) {
			return err
		}
		wire.Data = HistoryReadErrorData{
			ErrorData:      data.ErrorData,
			BootGeneration: UnknownOwnerBootGeneration,
			Epoch:          data.Epoch,
		}
		return wire
	case map[string]any:
		token, _ := data["bootGeneration"].(string)
		// The same distinction over the decoder's generic map: a peer that
		// attested its absence is preserved whole, every other field with it.
		attested, _ := data["absenceAttested"].(bool)
		if !demoteDaemonless(token, attested) {
			return err
		}
		updated := maps.Clone(data)
		updated["bootGeneration"] = UnknownOwnerBootGeneration
		wire.Data = updated
		return wire
	default:
		return err
	}
}

// demoteDaemonless reports whether a FORWARDED read failure's boot generation
// must become UnknownOwnerBootGeneration: it is the ambiguous `daemonless` a
// legacy peer stamps whether or not a daemon runs the thread, and the peer did
// not attest the absence it names.
func demoteDaemonless(bootGeneration string, attested bool) bool {
	return bootGeneration == DaemonlessBootGeneration && !attested
}

func withReadIdentity(err WireError, bootGeneration string, epoch *uint64) WireError {
	if data, ok := err.Data.(ErrorData); ok {
		err.Data = HistoryReadErrorData{ErrorData: data, BootGeneration: bootGeneration, Epoch: epoch}
	}
	return err
}

// UpgradeRequired refuses a client that announced clientVersion, an AppWire
// protocol older than serverVersion.
func UpgradeRequired(clientVersion, serverVersion string) WireError {
	return WireError{
		Code:    CodeInvalidRequest,
		Message: fmt.Sprintf("protocol version %q is older than this server's %q: upgrade required", clientVersion, serverVersion),
		Data:    ErrorData{EvenerErrorInfo: ErrorUpgradeRequired},
	}
}

func Conflict(message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorConflict},
	}
}

// TurnNotRunning refuses an interrupt of a session that runs no turn.
func TurnNotRunning() WireError {
	return WireError{
		Code:    CodeConflict,
		Message: "session is not processing",
		Data:    ErrorData{EvenerErrorInfo: ErrorTurnNotRunning},
	}
}

func TargetBusy(message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorTargetBusy},
	}
}

func MutationNotAccepted(clientMutationID, message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data: ErrorData{
			EvenerErrorInfo:  ErrorConflict,
			ClientMutationID: clientMutationID,
			MutationOutcome:  MutationOutcomeNotAccepted,
			RetryDisposition: RetryDispositionNone,
			// Every caller refuses the mutation BEFORE the daemon's journal
			// can hold a record for it (server admission, a clear in
			// progress), so no journal can vouch for the wire. No cause is
			// stamped: clients split wire certainty on the POSITIVE
			// journaledRejection stamp that only the daemon's own journaled
			// rejections carry (JournaledRejectionCause), and treat an
			// absent cause as delivery-uncertain - the safe default, since
			// an outstanding attempt of the same wire can still apply.
		},
	}
}

// ClearBlockedReason says which unfinished work keeps a thread from being
// cleared, or is empty when none does. A daemon and a hub in front of it refuse
// the same Clear with the same words.
func ClearBlockedReason(turn, queued, approval bool) string {
	switch {
	case turn:
		return "thread has unresolved turn work"
	case queued:
		return "thread has unresolved queued work"
	case approval:
		return "thread has unresolved approval work"
	}
	return ""
}

// NotAccepted marks the refusal as a request that wasn't carried out and isn't
// to be retried as it is, since it would be refused the same way.
// clientMutationID names the refused mutation, or is empty when the request
// carried none. The code and message stay, and so does the data: the standard
// ErrorData, or a struct that embeds it (HostFieldErrorData,
// LifecycleErrorData and the like), is marked where it stands, keeping its
// evenerErrorInfo and every field of its own. Data of any other shape, or
// none, gives way to a bare ErrorData, so the outcome is always readable.
func (e WireError) NotAccepted(clientMutationID string) WireError {
	e.Data = markedNotAccepted(e.Data, clientMutationID)
	return e
}

var errorDataType = reflect.TypeFor[ErrorData]()

// ErrorDataOf is the standard data an error's Data is, or a struct of it embeds
// (HostFieldErrorData and the like), and whether it has one.
func ErrorDataOf(data any) (ErrorData, bool) {
	if plain, ok := data.(ErrorData); ok {
		return plain, true
	}
	value := reflect.ValueOf(data)
	if value.Kind() != reflect.Struct {
		return ErrorData{}, false
	}
	field, ok := embeddedErrorData(value)
	if !ok {
		return ErrorData{}, false
	}
	return field.Interface().(ErrorData), true
}

// DecodedErrorData is the standard data an error's Data carries in whichever
// shape it arrived: ErrorData itself, a struct embedding it, or the generic map
// a wire client decodes JSON into. Fields a map lacks or holds as another type
// read as empty.
func DecodedErrorData(data any) (ErrorData, bool) {
	if typed, ok := ErrorDataOf(data); ok {
		return typed, true
	}
	fields, ok := data.(map[string]any)
	if !ok {
		return ErrorData{}, false
	}
	text := func(key string) string {
		value, _ := fields[key].(string)
		return value
	}
	return ErrorData{
		EvenerErrorInfo:  ErrorInfo(text("evenerErrorInfo")),
		ClientMutationID: text("clientMutationId"),
		MutationOutcome:  MutationOutcome(text("mutationOutcome")),
		RetryDisposition: RetryDisposition(text("retryDisposition")),
		Cause:            text("cause"),
	}, true
}

// WithMutation stamps the mutation the error belongs to: its clientMutationId,
// and the outcome and retry disposition when they are not empty. Data stays in
// its shape, plain ErrorData or the generic map a wire client decodes, and
// every other field is kept; the original data is not modified. ok is false,
// with the error unchanged, for any other shape.
func (e WireError) WithMutation(clientMutationID string, outcome MutationOutcome, disposition RetryDisposition) (WireError, bool) {
	switch data := e.Data.(type) {
	case ErrorData:
		data.ClientMutationID = clientMutationID
		if outcome != "" {
			data.MutationOutcome = outcome
		}
		if disposition != "" {
			data.RetryDisposition = disposition
		}
		e.Data = data
	case map[string]any:
		updated := maps.Clone(data)
		updated["clientMutationId"] = clientMutationID
		if outcome != "" {
			updated["mutationOutcome"] = string(outcome)
		}
		if disposition != "" {
			updated["retryDisposition"] = string(disposition)
		}
		e.Data = updated
	default:
		return e, false
	}
	return e, true
}

// markedNotAccepted is a copy of data with its ErrorData marked: data itself
// when it is one, or the ErrorData a struct embeds. The error data types embed
// ErrorData by value, and Data holds them by value, so reaching the embedded
// one means copying the struct into something settable; reflection does that
// for every such type without each one opting in, so a new wrapper can't be
// missed. Data of any other shape gives way to a fresh ErrorData.
func markedNotAccepted(data any, clientMutationID string) any {
	mark := func(data *ErrorData) {
		data.ClientMutationID = clientMutationID
		data.MutationOutcome = MutationOutcomeNotAccepted
		data.RetryDisposition = RetryDispositionNone
	}
	if plain, ok := data.(ErrorData); ok {
		mark(&plain)
		return plain
	}
	if value := reflect.ValueOf(data); value.Kind() == reflect.Struct {
		copied := reflect.New(value.Type()).Elem()
		copied.Set(value)
		if field, ok := embeddedErrorData(copied); ok {
			mark(field.Addr().Interface().(*ErrorData))
			return copied.Interface()
		}
	}
	var fresh ErrorData
	mark(&fresh)
	return fresh
}

// embeddedErrorData is the ErrorData field a struct value embeds itself,
// settable when the struct is. FieldByName also finds one promoted from a
// deeper embed (a longer Index), which isn't this data's, so that doesn't count.
func embeddedErrorData(value reflect.Value) (reflect.Value, bool) {
	field, ok := value.Type().FieldByName("ErrorData")
	if !ok || !field.Anonymous || field.Type != errorDataType || len(field.Index) != 1 {
		return reflect.Value{}, false
	}
	return value.Field(field.Index[0]), true
}

func MutationUnknown(clientMutationID, message string) WireError {
	return WireError{
		Code:    CodeInternalError,
		Message: message,
		Data: ErrorData{
			EvenerErrorInfo:  ErrorMutationOutcomeUnknown,
			ClientMutationID: clientMutationID,
			MutationOutcome:  MutationOutcomeUnknown,
			RetryDisposition: RetryDispositionBlocked,
			Cause:            "persistenceUnavailable",
		},
	}
}

// BackpressureCauseQueueSaturated marks a request refused before admission at
// either the retry-safe mutation high-water mark or the full queue's hard cap.
const BackpressureCauseQueueSaturated = "queueSaturated"

// JournaledRejectionCause marks a rejection the daemon recorded in its own
// journal - the only refusal authoritative enough for a client to treat the
// wire as certainly dead. Every other nameable refusal happened before any
// journal could vouch for the wire, so clients default those to
// delivery-uncertain. rejectClientMutation, the choke point that creates
// journaled rejections, is the only writer of this cause.
const JournaledRejectionCause = "journaledRejection"

// BackpressureRefusal is the hub's in-band refusal of a retry-safe mutation
// that arrived on a connection whose inbound request queue was at or beyond
// its high-water depth: the mutation was never queued and never started, so
// an identical retry is safe — the ClientMutationID dedup on admission
// already guards a double-apply. The envelope is the transient one the
// shared dispatcher classifies (notAccepted plus automatic); message states
// what happened on the hub and promises nothing about what the client will
// do, because the direct-send fallback does not retry
// automatically.
func BackpressureRefusal(clientMutationID, message string) WireError {
	return backpressureRefusal(clientMutationID, message, RetryDispositionAutomatic)
}

// HardCapRefusal reports that a full connection queue did not accept a request.
// Its caller must not infer automatic retry safety from that fact alone.
func HardCapRefusal(clientMutationID, message string) WireError {
	return backpressureRefusal(clientMutationID, message, RetryDispositionNone)
}

func backpressureRefusal(clientMutationID, message string, retry RetryDisposition) WireError {
	wire := WireError{
		Code:    CodeUnavailable,
		Message: message,
		Data: ErrorData{
			EvenerErrorInfo: ErrorConnectionBackpressure,
			Cause:           BackpressureCauseQueueSaturated,
		},
	}.NotAccepted(clientMutationID)
	data := wire.Data.(ErrorData)
	data.RetryDisposition = retry
	wire.Data = data
	return wire
}

// RetrySafeMutationMethods is the wire contract the hub and the shared
// TypeScript dispatcher both hold for which mutation requests are safe to
// resend unchanged: each carries a clientMutationId, and the ClientMutationID
// dedup on admission makes a raced resend a replay no-op. The hub refuses
// only these in band for backpressure; the TypeScript generator emits the
// same list as RETRY_SAFE_MUTATION_METHODS for the dispatcher. thread/start
// is deliberately absent: it can refuse after the session has spawned
// (#3184), so a resend is not always safe.
var RetrySafeMutationMethods = []string{
	MethodTurnStart,
	MethodTurnSteer,
	MethodTurnInterrupt,
	MethodTurnQueue,
	MethodTurnDrainAsSteer,
	MethodTurnPromoteQueuedAsSteer,
	MethodTurnCancelQueued,
	MethodThreadClear,
	MethodNotesHumanSet,
	MethodUrlsRemove,
}

// RetrySafeMutationMethod reports whether name is a retry-safe mutation
// method: one whose request the hub may refuse in band for backpressure, and
// one a client may resend unchanged.
func RetrySafeMutationMethod(name string) bool {
	return slices.Contains(RetrySafeMutationMethods, name)
}

func Unavailable(message string) WireError {
	return WireError{
		Code:    CodeUnavailable,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorActionUnavailable},
	}
}

// HarnessMissingErrorData names the program a harness launch needed and the
// vendor source that installs it.
type HarnessMissingErrorData struct {
	ErrorData
	Program string `json:"program,omitempty"`
	Install string `json:"install,omitempty"`
	// Diagnostic is the failed launch's diagnostic at the Detail tier; absent
	// from an older hub and when the failure built none.
	Diagnostic *HarnessDiagnostic `json:"diagnostic,omitempty"`
	// DiagnosticText is the diagnostic rendered for reading and copying;
	// present exactly when Diagnostic is.
	DiagnosticText string `json:"diagnosticText,omitempty"`
}

func HarnessUnavailable(message, program, install string) WireError {
	return WireError{
		Code:    CodeUnavailable,
		Message: message,
		Data: HarnessMissingErrorData{
			ErrorData: ErrorData{EvenerErrorInfo: ErrorActionUnavailable},
			Program:   program,
			Install:   install,
		},
	}
}

func SessionUnavailable(message string) WireError {
	return WireError{
		Code:    CodeUnavailable,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorSessionUnavailable},
	}
}

// RetryableSessionUnavailable reports a transport loss or a connection
// replaced under a request, not a verdict on the session. Automatic retry is
// safe: the caller re-reads once the replacement connection is live.
func RetryableSessionUnavailable(message string) WireError {
	return WireError{
		Code:    CodeUnavailable,
		Message: message,
		Data: ErrorData{
			EvenerErrorInfo:  ErrorSessionUnavailable,
			RetryDisposition: RetryDispositionAutomatic,
		},
	}
}

func HubLaunchError(message string) WireError {
	return WireError{
		Code:    CodeUnavailable,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorHubLaunch},
	}
}

func QueuedDrainPartial(message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorQueuedDrainPartial},
	}
}

// InstanceRenamePersisted reports a provider-instance rename that stood but
// could not carry the instance's credentials cleanly: the config carries the
// new name while a stored key or OAuth record was left behind. The message
// names what was left; the instance itself is renamed.
func InstanceRenamePersisted(message string) WireError {
	return WireError{
		Code:    CodeInternalError,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorInstanceRenamePersisted},
	}
}

// InstanceRemoveApplied reports a provider-instance removal that stood but
// could not put back what it deleted: the config entry is gone, or a credential
// it removed stayed deleted, so the instance no longer resolves. The message
// names what was left; the removal itself is not a failure the caller can
// retry.
func InstanceRemoveApplied(message string) WireError {
	return WireError{
		Code:    CodeInternalError,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorInstanceRemoveApplied},
	}
}

// EndpointConflict reports a refusal of an asserted destination: the name does
// not resolve where the client asserted it does. Distinct from Conflict so a
// client can tell a moved endpoint from a genuine conflict such as a name
// collision, which must keep its own message and the form the user typed.
func EndpointConflict(message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data:    ErrorData{EvenerErrorInfo: ErrorEndpointConflict},
	}
}

// TeardownUnknownKeyErrorData is §11's `teardown-unknown-key` data: the id the
// call named, so a client can render which handle went stale.
type TeardownUnknownKeyErrorData struct {
	ErrorData
	RemnantID string `json:"remnantId"`
}

// TeardownUnknownKey is §11's `teardown-unknown-key` refusal (not-found class):
// the named remnant id is unknown or purged. It fires exactly when the named
// remnant id is unknown or purged — "a cleared-remnant marker still present
// returns the `already-cleared` arm instead". The not-found class rides
// CodeInvalidParams, the code every other not-found refusal in this envelope
// carries (ResourceNotFound's), because the wire defines no separate code for
// it: a client matches the discriminant, never the code.
func TeardownUnknownKey(remnantID, message string) WireError {
	return WireError{
		Code:    CodeInvalidParams,
		Message: message,
		Data: TeardownUnknownKeyErrorData{
			ErrorData: ErrorData{EvenerErrorInfo: ErrorTeardownUnknownKey},
			RemnantID: remnantID,
		},
	}
}

// ConcurrentEditErrorData is §11's `concurrent-edit` data on the commit path:
// the fingerprint the commit staged against and the fingerprint it observed at
// the final check.
type ConcurrentEditErrorData struct {
	ErrorData
	StagedFingerprint   string `json:"stagedFingerprint"`
	ObservedFingerprint string `json:"observedFingerprint"`
}

// ConcurrentEdit is §11's `concurrent-edit` refusal (conflict class): the
// commit's final check found the hub.toml fingerprint moved after bounded
// retries. The mutation commits nothing, and no window's edit is erased.
func ConcurrentEdit(stagedFingerprint, observedFingerprint, message string) WireError {
	return WireError{
		Code:    CodeConflict,
		Message: message,
		Data: ConcurrentEditErrorData{
			ErrorData:           ErrorData{EvenerErrorInfo: ErrorConcurrentEdit},
			StagedFingerprint:   stagedFingerprint,
			ObservedFingerprint: observedFingerprint,
		},
	}
}
