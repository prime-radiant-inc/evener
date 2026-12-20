package acpdelegate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// RefusalError is a typed delegation refusal: the code and reason line a tool
// answers in its {code, message} envelope. Every admission rejection is one, so
// the caller carries the code onto the wire without parsing error text.
type RefusalError struct {
	Code    string
	Message string
}

func (r *RefusalError) Error() string { return r.Code + ": " + r.Message }

// Refusal codes, in the order admission checks them.
const (
	RefusalConflict             = "conflict"
	RefusalNativeHarnessRefused = "native_harness_refused"
	RefusalNotAllowlisted       = "not_allowlisted"
	RefusalNotInstalled         = "not_installed"
	RefusalLaunchBlocked        = "launch_blocked"
	RefusalAdmissionRefused     = "admission_refused"
	RefusalLifetimeLimit        = "lifetime_limit"
	RefusalConcurrencyLimit     = "concurrency_limit"
	RefusalFollowupLimit        = "followup_limit"
	RefusalChildClosed          = "child_closed"
	RefusalNotResumable         = "not_resumable"
	RefusalUnknownRun           = "unknown_run"
	RefusalAfterRunStale        = "after_run_stale"
	RefusalAfterRunNotSettled   = "after_run_not_settled"
	RefusalParentInterrupted    = "parent_interrupted"
	RefusalShuttingDown         = "shutting_down"
)

// Per-parent dynamic ceilings. A parent spends at most four children over its
// lifetime and keeps at most two of them inside a run at once.
const (
	delegateLifetimeLimit    = 4
	delegateConcurrencyLimit = 2
	delegateFollowupLimit    = 2
)

// nativeHarnessIDs name the Evener runtime itself. Evener is never a hosted
// child: a native child needs the hub provider handoff this delivery does not
// build.
var nativeHarnessIDs = []string{"evener"}

const operationDelegateStart = "delegate_start"
const operationDelegateSend = "delegate_send"

// admissionKey is one keyed operation's identity: the operation and the
// caller's request id. A request id may be reused across operations, never
// within one.
type admissionKey struct {
	operation string
	key       string
}

// admitStartLocked runs the deterministic start-admission checks in their pinned
// order: native harness, allowlist, then the driver's environment checks (not
// installed, launch blocked, admission refused). The caller holds the mutex.
func (c *Controller) admitStartLocked(ctx context.Context, req StartRequest) error {
	if slices.Contains(nativeHarnessIDs, req.Harness) {
		return &RefusalError{
			Code:    RefusalNativeHarnessRefused,
			Message: fmt.Sprintf("harness %q is the Evener runtime, not a hosted child harness", req.Harness),
		}
	}
	if _, allowed := c.allowlist[req.Harness]; !allowed {
		return &RefusalError{
			Code:    RefusalNotAllowlisted,
			Message: fmt.Sprintf("harness %q is not in this session's delegation allowlist", req.Harness),
		}
	}
	check, err := c.driver.CheckAdmission(ctx, req.Harness)
	if err != nil {
		return fmt.Errorf("acpdelegate: check harness %q admission: %w", req.Harness, err)
	}
	switch check.State {
	case LaunchReady:
		return nil
	case LaunchNotInstalled:
		message := fmt.Sprintf("harness %q is not installed", req.Harness)
		if check.NextStep != "" {
			message += ": " + check.NextStep
		}
		return &RefusalError{Code: RefusalNotInstalled, Message: message}
	case LaunchBlocked:
		return &RefusalError{Code: RefusalLaunchBlocked, Message: fmt.Sprintf("harness %q is installed but its launch gate refuses it", req.Harness)}
	case LaunchRefused:
		return &RefusalError{Code: RefusalAdmissionRefused, Message: fmt.Sprintf("harness %q cannot be launched under the effective launch configuration", req.Harness)}
	default:
		return fmt.Errorf("acpdelegate: harness %q reported unknown launch state %q", req.Harness, check.State)
	}
}

// jsonDigest hashes the JSON form of one operation's canonical parameters.
func jsonDigest(v any) string {
	payload, _ := json.Marshal(v)
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// replayAdmissionLocked checks whether (op, requestID) was already admitted.
// A matching digest decodes and returns the recorded receipt; a different
// digest returns the typed conflict refusal.
func replayAdmissionLocked[T any](c *Controller, op, requestID, digest string) (T, bool, error) {
	var zero T
	admitted, ok := c.admissions[admissionKey{operation: op, key: requestID}]
	if !ok {
		return zero, false, nil
	}
	if admitted.Digest != digest {
		return zero, false, &RefusalError{
			Code:    RefusalConflict,
			Message: "request_id was already admitted with different parameters",
		}
	}
	var receipt T
	if err := json.Unmarshal(admitted.Receipt, &receipt); err != nil {
		return zero, false, fmt.Errorf("acpdelegate: decode admitted receipt: %w", err)
	}
	return receipt, true, nil
}

// startDigest is the canonical identity of a start request's parameters. It
// excludes the request id (the key) and the originating turn, so a retry of the
// same call in a later turn replays the original receipt.
func startDigest(req StartRequest) string {
	return jsonDigest(struct {
		Harness string `json:"harness"`
		Name    string `json:"name"`
		Brief   string `json:"brief"`
	}{Harness: req.Harness, Name: req.Name, Brief: req.Brief})
}

// sendDigest is the canonical identity of a follow-up request's parameters. It
// excludes the request id (the key) and the originating turn, so a retry of the
// same call in a later turn replays the original receipt.
func sendDigest(req SendRequest) string {
	return jsonDigest(struct {
		ChildID  string `json:"child_id"`
		AfterRun string `json:"after_run"`
		Brief    string `json:"brief"`
	}{ChildID: req.ChildID, AfterRun: req.AfterRun, Brief: req.Brief})
}

// checkAfterRun enforces the follow-up's run fence: after_run must name the
// child's latest generation, and that generation must have settled. A receipt
// naming any other child, a malformed receipt and a not-yet-started generation
// are unknown runs; an earlier generation of this child is stale. Only a
// settled, current generation lets the dynamic limits and resumability checks
// run.
func checkAfterRun(childID, afterRun string, child *childRecord, runs map[string]*runRecord) error {
	named, generation, ok := splitRunReceipt(afterRun)
	if !ok || named != childID {
		return &RefusalError{
			Code:    RefusalUnknownRun,
			Message: fmt.Sprintf("after_run %q names no run of child %q", afterRun, childID),
		}
	}
	switch {
	case generation < child.generation:
		return &RefusalError{
			Code:    RefusalAfterRunStale,
			Message: fmt.Sprintf("after_run %q is older than child %q's latest generation", afterRun, childID),
		}
	case generation > child.generation:
		return &RefusalError{
			Code:    RefusalUnknownRun,
			Message: fmt.Sprintf("after_run %q names a generation child %q has not started", afterRun, childID),
		}
	}
	if rec := runs[afterRun]; rec == nil || !rec.settled {
		return &RefusalError{
			Code:    RefusalAfterRunNotSettled,
			Message: fmt.Sprintf("after_run %q names a run that has not settled", afterRun),
		}
	}
	return nil
}

// splitRunReceipt decodes the opaque run receipt the controller answers: a
// child id and its generation separated by the last colon.
func splitRunReceipt(run string) (string, uint64, bool) {
	sep := strings.LastIndexByte(run, ':')
	if sep <= 0 || sep == len(run)-1 {
		return "", 0, false
	}
	generation, err := strconv.ParseUint(run[sep+1:], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return run[:sep], generation, true
}
