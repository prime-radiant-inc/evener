//go:build linux || darwin

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
)

var errTranscriptOwner = errors.New("cannot exclude a transcript owner")

// The resolver supplies a complete family in state directory and ID order.
// Take every admission before trying a resume token or an owner reservation.
func tryTranscriptReservations(ctx context.Context, web *WebServer, members []hubcore.PastEntry) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(members) == 0 || web == nil || web.recoveryStoreErr != nil || web.deletionStoreErr != nil ||
		web.cfg.ResumeLocks == nil || web.cfg.DeletionStore == nil || web.cfg.Roster == nil {
		return nil, errTranscriptOwner
	}
	ids := make(map[string]bool, len(members))
	for _, member := range members {
		row := member.Row()
		ids[row.ID] = true
		ids[row.Ref().ThreadID] = true
	}
	// The run directory retains a lock inode per PID. Walk it before taking
	// admission, then check for a rename or removal under the family claims.
	runDir := web.cfg.RunDir
	before, err := os.Lstat(runDir)
	if err != nil || !before.IsDir() {
		return nil, errTranscriptOwner
	}
	if err := checkTranscriptRendezvous(ctx, runDir, ids); err != nil {
		return nil, err
	}
	var held []func()
	unlock := func() {
		for _, drop := range slices.Backward(held) {
			drop()
		}
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	for _, member := range members {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		drop, err := schema.TryPublishTranscript(member.StateDir, member.Row().ID)
		if err != nil {
			return nil, err
		}
		held = append(held, drop)
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		drop, ok := web.cfg.ResumeLocks.TryReserveInactive(id)
		if !ok {
			return nil, errTranscriptOwner
		}
		held = append(held, drop)
	}
	if !web.cfg.DeletionStore.TryUndeleted(ids) {
		return nil, errTranscriptOwner
	}
	for _, member := range members {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file, err := reserveTranscriptOwner(member)
		if err != nil {
			return nil, err
		}
		if file != nil {
			held = append(held, func() {
				// A fork can retain the open file description until exec.
				_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
				_ = file.Close()
			})
		}
	}
	snapshot, ok := web.cfg.Roster.TryOwnershipSnapshot()
	if !ok || snapshot.OwnershipError != nil {
		return nil, errTranscriptOwner
	}
	for _, live := range snapshot.Confirmed {
		if live.Entry.SessionID == "" {
			live.Entry.SessionID = live.SessionID
		}
		if !live.Crashed && (ids[live.SessionID] || transcriptClaim(live.Entry, ids) ||
			slices.ContainsFunc(live.RunningSubagentIDs, func(id string) bool { return ids[id] })) {
			return nil, errTranscriptOwner
		}
	}
	for _, pending := range snapshot.Unconfirmed {
		if transcriptClaim(pending, ids) {
			return nil, errTranscriptOwner
		}
	}
	after, err := os.Lstat(runDir)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		return nil, errTranscriptOwner
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return unlock, nil
}

// Never mint a livelock or ask the logger to open a file: that could repair
// or create it. Reserve every existing log, even for ACP and saved forks.
func reserveTranscriptOwner(member hubcore.PastEntry) (*os.File, error) {
	row, dir := member.Row(), member.StateDir
	marker := filepath.Join(schema.SessionsDir(dir), row.ID+schema.SessionMetaTombstoneSuffix)
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		return nil, errTranscriptOwner
	}
	live, err := os.Lstat(schema.SessionLivelockPath(dir, row.ID))
	if err == nil && !live.Mode().IsRegular() {
		return nil, errTranscriptOwner
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	held, exists, err := schema.SessionLivelockHeld(dir, row.ID)
	if err != nil || held || exists != (live != nil) || (!exists && row.ACPHarness != "") {
		return nil, errTranscriptOwner
	}
	path := schema.SessionAPILogPath(dir, row.ID)
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if row.ACPHarness != "" {
			return nil, nil
		}
		// Saving a native fork writes neither owner file. A resume holds
		// transcript admission even if its API log is later unlinked.
		if exists || row.IsSubagent || row.ParentSessionID == "" {
			return nil, errTranscriptOwner
		}
		meta, err := transcriptFamilyLoadMeta(dir, row.ID)
		if err != nil || meta.ACPHarness != "" || meta.IsSubagent ||
			meta.ParentSessionID != row.ParentSessionID || meta.DivergenceTurn < 1 {
			return nil, errTranscriptOwner
		}
		return nil, nil
	}
	if err != nil || !before.Mode().IsRegular() {
		return nil, errTranscriptOwner
	}
	file, err := identifier.OpenRegularNoFollow(path)
	if err != nil {
		return nil, err
	}
	if err := lockTranscriptOwner(file, before); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func lockTranscriptOwner(file *os.File, before os.FileInfo) (err error) {
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		}
	}()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return errTranscriptOwner
	}
	stat := opened.Sys().(*syscall.Stat_t)
	named, err := os.Lstat(file.Name())
	if err != nil || !os.SameFile(opened, named) || stat.Nlink != 1 || int(stat.Uid) != os.Geteuid() {
		return errTranscriptOwner
	}
	return nil
}

func transcriptClaim(entry rendezvous.Entry, ids map[string]bool) bool {
	aliases := forceStopAliases(entry)
	return len(aliases) == 0 || ids[entry.InstanceID] || slices.ContainsFunc(aliases, func(id string) bool { return ids[id] })
}

func readTranscriptRegistration(path string, pid int) (rendezvous.Entry, error) {
	data, err := readTranscriptEvidence(path)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	var entry rendezvous.Entry
	if json.Unmarshal(data, &entry) != nil || entry.PID != pid || pid <= 0 || pid > 1<<31-1 {
		return rendezvous.Entry{}, errTranscriptOwner
	}
	return entry, nil
}

// ListStrict reads arbitrary files to EOF. During publication a PID artifact
// must never block on a FIFO, follow a link, or consume unbounded memory.
func checkTranscriptRendezvous(ctx context.Context, dir string, ids map[string]bool) error {
	run, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { _ = run.Close() }()
	for {
		entries, err := run.ReadDir(64)
		if errors.Is(err, io.EOF) {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		for _, de := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			base, ok := strings.CutSuffix(de.Name(), ".json")
			if !ok {
				continue
			}
			pid, err := strconv.Atoi(base)
			if err != nil {
				continue
			}
			entry, err := readTranscriptRegistration(filepath.Join(dir, de.Name()), pid)
			if err != nil {
				return err
			}
			if transcriptClaim(entry, ids) && !errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
				return errTranscriptOwner
			}
		}
	}
}
