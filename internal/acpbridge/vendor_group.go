package acpbridge

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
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
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(vendorGroup{ProcessGroupID: pgid, StartedAt: startedAt})
	if err != nil {
		return err
	}
	return fsatomic.Write(path, data, 0600)
}

// RetireVendorGroup removes the claim once the worker confirmed the harness
// exited. A claim that is already absent is retired; a removal that fails
// leaves a claim the reap's identity guard still refuses to act on.
func RetireVendorGroup(stateDir, sessionID string) {
	path, err := vendorGroupPath(stateDir, sessionID)
	if err != nil {
		return
	}
	_ = os.Remove(path)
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
// running — and a probe that returns EPERM leaves them alone: a group the
// caller may not signal is not the caller's to end.
func ReapVendorGroup(stateDir, sessionID string) int {
	path, err := vendorGroupPath(stateDir, sessionID)
	if err != nil {
		return 0
	}
	f, err := identifier.OpenRegularNoFollow(path)
	if err != nil {
		return 0
	}
	data, err := io.ReadAll(f)
	if err := errors.Join(err, f.Close()); err != nil {
		return 0
	}
	var v vendorGroup
	if json.Unmarshal(data, &v) != nil || v.ProcessGroupID <= 0 || v.StartedAt.IsZero() {
		return 0
	}
	if vendorGroupHeld(v.ProcessGroupID, v.StartedAt) {
		procgroup.Kill(v.ProcessGroupID)
		_ = os.Remove(path)
		return 1
	}
	return 0
}

// vendorGroupHeld reports whether the claimed group may be signaled.
func vendorGroupHeld(pgid int, startedAt time.Time) bool {
	if started, ok := procgroup.ProcessStartTime(pgid); ok {
		return started.Equal(startedAt)
	}
	return procgroup.GroupProbe(pgid) == nil
}
