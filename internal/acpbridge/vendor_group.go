package acpbridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/identifier"
)

// vendorGroup is the durable claim a worker leaves for the harness process
// group it owns. When the worker dies without teardown (crash, OOM, a force
// stop), the reaper uses the claim to end that group instead of leaving vendor
// processes running in the workspace — the same recovery shape a session's
// durable background job records give native shell jobs (#4843).
type vendorGroup struct {
	ProcessGroupID int       `json:"process_group_id"`
	StartedAt      time.Time `json:"started_at"`
}

func vendorGroupPath(stateDir, sessionID string) (string, error) {
	dir, err := schema.SessionDir(stateDir, sessionID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "acp-vendor-group.json"), nil
}

// SaveVendorGroup records the harness process group a worker just spawned.
// The claim names the group leader and its start time, so a later reap never
// signals a recycled pid.
func SaveVendorGroup(stateDir, sessionID string, pgid int, startedAt time.Time) error {
	path, err := vendorGroupPath(stateDir, sessionID)
	if err != nil {
		return err
	}
	if err := fsatomic.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(vendorGroup{ProcessGroupID: pgid, StartedAt: startedAt})
	if err != nil {
		return err
	}
	return fsatomic.Write(path, data, 0600)
}

// RetireVendorGroup removes the claim once the worker confirmed the harness
// exited. The worker's close waits only on the leader, so the claim stays
// while any group member still lives or cannot be probed; the reap then ends
// the group and spends the claim on a later pass.
func RetireVendorGroup(stateDir, sessionID string) {
	path, v, ok, err := loadVendorGroup(stateDir, sessionID)
	if err != nil || !ok {
		return
	}
	if held, err := vendorGroupExitPending(v.ProcessGroupID, v.StartedAt); err == nil && !held {
		_ = os.Remove(path)
	}
}

// ReapVendorGroup ends the harness process group a departed worker left
// claimed, and reports whether it signaled a group. It never fails: recovery
// must not fail on cleanup, and a second pass finds the claim spent.
//
// A reap is decided the same way the native job-record reap decides, extended
// one step for the way a vendor group actually leaks: while a readable process
// holds the group id it is the group's leader, so the group is ours only while
// its start time still matches the claim; with no readable process at that
// pid, no new group can have formed under the id (a group's id is its
// leader's pid), so surviving members are the departed vendor's own
// descendants — the vendor exited on the worker's death and left them
// running — and a probe that returns EPERM before the signal leaves them alone:
// a group the caller may not signal is not the caller's to end.
func ReapVendorGroup(stateDir, sessionID string) int {
	path, v, ok, err := loadVendorGroup(stateDir, sessionID)
	if err != nil || !ok {
		return 0
	}
	held, err := vendorGroupExitPending(v.ProcessGroupID, v.StartedAt)
	if err != nil {
		return 0
	}
	if !held {
		_ = os.Remove(path)
		return 0
	}
	procgroup.Kill(v.ProcessGroupID)
	// Spend the claim only once the group has left the process table: an exit
	// we cannot confirm keeps it for a strict reap or a later pass.
	if waitVendorGroupExit(v.ProcessGroupID) == nil {
		_ = os.Remove(path)
	}
	return 1
}

// loadVendorGroup reads and validates one persisted vendor-group claim. A
// missing claim returns ok=false with a nil error; a corrupt or unreadable
// claim returns a non-nil error.
func loadVendorGroup(stateDir, sessionID string) (string, vendorGroup, bool, error) {
	path, err := vendorGroupPath(stateDir, sessionID)
	if err != nil {
		return "", vendorGroup{}, false, err
	}
	f, err := identifier.OpenRegularNoFollow(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return path, vendorGroup{}, false, nil
		}
		return "", vendorGroup{}, false, fmt.Errorf("read vendor claim for %s: %w", sessionID, err)
	}
	data, err := io.ReadAll(f)
	if err := errors.Join(err, f.Close()); err != nil {
		return "", vendorGroup{}, false, fmt.Errorf("read vendor claim for %s: %w", sessionID, err)
	}
	var v vendorGroup
	if err := json.Unmarshal(data, &v); err != nil {
		return "", vendorGroup{}, false, fmt.Errorf("decode vendor claim for %s: %w", sessionID, err)
	}
	if v.ProcessGroupID <= 0 || v.StartedAt.IsZero() {
		return "", vendorGroup{}, false, fmt.Errorf("vendor claim for %s names no process group", sessionID)
	}
	return path, v, true, nil
}

// vendorGroupExitTimeout bounds how long a reap waits for a group to leave the
// process table.
const vendorGroupExitTimeout = 5 * time.Second

// ReapVendorGroupStrict ends the claimed harness process group and reports a
// claim it cannot read, a group it may not signal, or an exit it cannot
// confirm. It is the preflight of a destructive cleanup, so unlike
// ReapVendorGroup it fails instead of treating an unreadable claim as nothing
// to do: a caller about to unlink a session's files must know that no vendor
// process survives it. A group it may not signal is never signaled, but refusing
// it takes the whole exit bound, because on macOS a dead group that is not
// collected yet looks the same.
func ReapVendorGroupStrict(stateDir, sessionID string) error {
	path, v, ok, err := loadVendorGroup(stateDir, sessionID)
	if err != nil || !ok {
		return err
	}
	held, err := vendorGroupExitPending(v.ProcessGroupID, v.StartedAt)
	if errors.Is(err, syscall.EPERM) && waitVendorGroupExit(v.ProcessGroupID) == nil {
		// Not foreign: already dead, and collected while this waited.
		held, err = false, nil
	}
	if err != nil {
		return fmt.Errorf("probe vendor group %d for %s: %w", v.ProcessGroupID, sessionID, err)
	}
	if held {
		procgroup.Kill(v.ProcessGroupID)
		if err := waitVendorGroupExit(v.ProcessGroupID); err != nil {
			return fmt.Errorf("vendor group %d for %s: %w", v.ProcessGroupID, sessionID, err)
		}
	}
	_ = os.Remove(path)
	return nil
}

// vendorGroupProbe is a seam for probe errors a non-root test cannot create.
var vendorGroupProbe = procgroup.GroupProbe

// vendorGroupExitPending reports whether the claimed group may still hold a
// process. A claim whose recorded start time no longer matches the pid names a
// group that already exited (the pid was recycled); a probe the caller may not
// signal is reported as an error rather than mistaken for a live group.
func vendorGroupExitPending(pgid int, startedAt time.Time) (bool, error) {
	if started, ok := procgroup.ProcessStartTime(pgid); ok {
		return started.Equal(startedAt), nil
	}
	switch err := vendorGroupProbe(pgid); {
	case err == nil:
		return true, nil
	case errors.Is(err, syscall.ESRCH):
		return false, nil
	default:
		return false, fmt.Errorf("process group %d is not this process's to signal: %w", pgid, err)
	}
}

// waitVendorGroupExit blocks until the group has left the process table. It
// sends no signal. A group that survives the bound is reported, not assumed gone.
//
// EPERM does not end the wait: macOS also answers it for a group whose
// processes are all dead but not yet collected by their parent. A group the
// caller may not signal keeps answering it, so the bound reports it.
func waitVendorGroupExit(pgid int) error {
	deadline := time.Now().Add(vendorGroupExitTimeout)
	var refused error
	for {
		switch err := vendorGroupProbe(pgid); {
		case errors.Is(err, syscall.ESRCH):
			return nil
		case errors.Is(err, syscall.EPERM):
			refused = err
		case err != nil:
			return fmt.Errorf("probe after signal: %w", err)
		}
		if !time.Now().Before(deadline) {
			if refused != nil {
				return fmt.Errorf("process group did not exit: probe after signal: %w", refused)
			}
			return errors.New("process group did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
