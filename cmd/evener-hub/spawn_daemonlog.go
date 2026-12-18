package hub

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/execsupport/tailbuf"
)

// daemonLogDirName is the directory under the hub's run dir that holds one log
// file per spawned daemon. It sits beside the rendezvous files because that is
// the directory a hub already owns per-daemon state in, and rendezvous.List
// reads only <pid>.json entries there, so a subdirectory is invisible to it.
const daemonLogDirName = "logs"

// daemonLogRetainedBytes bounds how much of its own past a session's log
// carries into a launch. A resume appends under the session's own name by
// design (kata vca1), so a session resumed daily for months used to hold every
// line its daemon ever wrote, with only deleting the session to end it (kata
// rcxy).
//
// 1 MiB, because `evener serve` writes startup banners and errors to these
// streams rather than a per-request log: a run costs on the order of a
// kilobyte, so this holds hundreds of runs of history and only bites on a
// daemon that is actually spewing. It is also 16x daemonLaunchOutputLimit, so
// the 64 KiB window a failed launch quotes back always fits inside what is
// kept — that window is the FLOOR this cap has to clear, not, as it might
// look, the natural bound: capping at it would leave an operator exactly the
// bytes the error message already showed them and nothing to scroll back
// through, which is the whole value of a per-session file.
const daemonLogRetainedBytes = 1 << 20

// daemonLog is the file one spawned daemon's stdout and stderr are wired to.
//
// The hub used to forward both into its own stderr, the log every daemon on
// that hub shares. A daemon line there names no session and no time, so it
// belongs to whichever daemon wrote last: "[serve] error: model returned empty
// response after 3 retries" sat as the last line of a hub log directly under a
// "[serve] listening…" line for a DIFFERENT session and read as the smoking
// gun for the session under investigation. Disproving it took
// cross-referencing API logs across all three live sessions sharing that hub
// (kata vca1). Each daemon now says what it has to say in a file of its own.
//
// The file goes to the child as an inherited descriptor and never through a
// writer of the hub's own: os/exec interposes a pipe for any io.Writer that is
// not an *os.File, and a hub-owned pipe kills the daemon on its first write
// after the hub exits — Go raises SIGPIPE to the default handler for writes to
// fd 1 and 2, and spawned daemons are documented to outlive a hub restart
// (spawnDaemonWithProviderConfig, hubcore.Roster).
type daemonLog struct {
	file *os.File
	// path is the file the child currently writes. For a resume this is a
	// replacement candidate until promote succeeds; for a fresh spawn it is
	// the pending file until adopt names it.
	path string
	// replacementTarget is the canonical session path a successful resume
	// promotes over. It stays untouched while the candidate is in flight.
	replacementTarget string
	// launchOffset marks the first byte written by this launch. A resume
	// appends to a session log, but a failed-launch diagnostic must not quote
	// the earlier runs that were already there.
	launchOffset int64
	// pending is true until a session id is known for this log. Only a pending
	// log may be deleted: see removeIfPending.
	pending bool
}

// openDaemonLog opens the file a daemon's output goes to, under runDir.
//
// sessionID identifies the file when the caller already knows it. A resume
// snapshots that session's log into a candidate and promotes the candidate
// only after rendezvous, so a failed replacement leaves the canonical path and
// inode untouched. An empty id opens a pending file instead, which adopt names
// once the daemon reports the id it minted for itself.
func openDaemonLog(runDir, sessionID string) (*daemonLog, error) {
	if runDir == "" {
		return nil, errors.New("daemon log: no run dir to write it under")
	}
	dir := filepath.Join(runDir, daemonLogDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("daemon log: %w", err)
	}
	if sessionID == "" {
		f, err := os.CreateTemp(dir, "daemon-pending-*.log")
		if err != nil {
			return nil, fmt.Errorf("daemon log: %w", err)
		}
		return &daemonLog{file: f, path: f.Name(), pending: true}, nil
	}
	canonicalPath := filepath.Join(dir, daemonLogName(sessionID))
	f, err := openDaemonLogReplacement(dir, canonicalPath)
	if err != nil {
		return nil, fmt.Errorf("daemon log: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, fmt.Errorf("daemon log: %w", err)
	}
	return &daemonLog{
		file:              f,
		path:              f.Name(),
		replacementTarget: canonicalPath,
		launchOffset:      info.Size(),
	}, nil
}

func openDaemonLogReplacement(dir, canonicalPath string) (*os.File, error) {
	tmp, err := os.CreateTemp(dir, "daemon-replacement-*.log")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	if err := writeDaemonLogSnapshot(tmp, canonicalPath); err != nil {
		cleanUpDaemonLogTemp(tmp)
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	return f, nil
}

// hubLogLine renders one hub-component record as a standalone line. The daemon
// log trim notice and the hub's spawn banner are written into other logs, so
// they keep a formatted message rather than attributes: the unquoted
// session=/pid=/log= shape is what operators and fixtures parse.
func hubLogLine(format string, args ...any) string {
	var b strings.Builder
	componentlog.NewWriter("hub", &b).Info(fmt.Sprintf(format, args...))
	return b.String()
}

// daemonLogTrimNotice is the line a trimmed log opens with. Without it the file
// reads as the session's complete history, and an operator counts the absence
// of a line as evidence the daemon never wrote it. It is charged to the cap it
// explains, so a trimmed log is at most daemonLogRetainedBytes on disk.
var daemonLogTrimNotice = hubLogLine(
	"earlier output dropped: this log is trimmed to its most recent %d bytes at each launch",
	daemonLogRetainedBytes)

// writeDaemonLogSnapshot copies one bounded view of sourcePath into dst. The
// source size is captured once, so a daemon that still writes the canonical
// inode cannot make preparation follow EOF forever. A source that changes
// after that point remains the old daemon's file; the replacement candidate
// never observes bytes outside its captured range.
func writeDaemonLogSnapshot(dst *os.File, sourcePath string) error {
	src, err := os.Open(sourcePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer func() { _ = src.Close() }()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	snapshotSize := info.Size()
	if snapshotSize <= daemonLogRetainedBytes {
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return copyDaemonLogSnapshot(dst, src, snapshotSize)
	}

	keep := int64(daemonLogRetainedBytes) - int64(len(daemonLogTrimNotice))
	if keep <= 0 {
		return errors.New("daemon log retention is smaller than its trim notice")
	}
	if _, err := src.Seek(snapshotSize-keep, io.SeekStart); err != nil {
		return err
	}
	var tail bytes.Buffer
	if err := copyDaemonLogSnapshot(&tail, src, keep); err != nil {
		return err
	}
	retained := tail.Bytes()
	if nl := bytes.IndexByte(retained, '\n'); nl >= 0 && nl+1 < len(retained) {
		retained = retained[nl+1:]
	}
	if _, err := dst.WriteString(daemonLogTrimNotice); err != nil {
		return err
	}
	_, err = dst.Write(retained)
	return err
}

// cleanUpDaemonLogTemp drops a half-written daemon log copy. The log it was going to
// replace is untouched, so there is nothing to roll back — only this file to
// avoid leaving behind, since nothing in the hub sweeps <run-dir>/logs (kata
// dd8d).
func cleanUpDaemonLogTemp(tmp *os.File) {
	_ = tmp.Close()
	_ = os.Remove(tmp.Name())
}

// copyDaemonLogSnapshot is the bounded-copy seam used when a replacement
// launch snapshots a live daemon log. It consumes exactly the bytes visible at
// the captured boundary; it never waits for the source to report EOF after
// that boundary.
func copyDaemonLogSnapshot(dst io.Writer, src io.Reader, snapshotSize int64) error {
	if snapshotSize < 0 {
		return errors.New("daemon log snapshot size is negative")
	}
	copied, err := io.Copy(dst, io.LimitReader(src, snapshotSize))
	if err != nil {
		return err
	}
	if copied != snapshotSize {
		return io.ErrUnexpectedEOF
	}
	return nil
}

// daemonLogName is the file name a session's log goes by. A session id reaches
// the hub from a client on the resume path, so anything that is not an id
// character is folded away: the name has to stay one component of the log
// directory and cannot be talked into naming a file outside it.
func daemonLogName(sessionID string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, sessionID)
	return "daemon-" + safe + ".log"
}

// attach wires cmd's stdout and stderr to this log.
func (l *daemonLog) attach(cmd *exec.Cmd) {
	cmd.Stdout = l.file
	cmd.Stderr = l.file
}

// adopt renames the log to the session that turned out to own it. A fresh
// spawn cannot know the id when it opens the file — the daemon mints it and
// reports it through rendezvous — and a descriptor follows its file through a
// rename, so nothing the daemon has written or is about to write is lost. A
// rename that fails leaves a log that still works and a path that still names
// it.
func (l *daemonLog) adopt(sessionID string) {
	if sessionID == "" {
		return
	}
	// A session owns this file from here on, whatever the rename does next: a
	// failed rename leaves the pending NAME, not a log nobody can account for.
	l.pending = false
	target := filepath.Join(filepath.Dir(l.path), daemonLogName(sessionID))
	if target == l.path {
		return
	}
	if err := os.Rename(l.path, target); err != nil {
		return
	}
	l.path = target
}

// promote makes a replacement candidate canonical only after its daemon has
// reached rendezvous. Until then, a failed launch can be discarded without
// changing the path and inode an older daemon still writes.
func (l *daemonLog) promote() error {
	if l.replacementTarget == "" {
		return nil
	}
	if err := os.Rename(l.path, l.replacementTarget); err != nil {
		return err
	}
	l.path = l.replacementTarget
	l.replacementTarget = ""
	return nil
}

// tail returns the last limit bytes written by this launch, which is what a
// failed launch quotes back to the operator as the reason the daemon would not
// start. A resume's log already contains earlier runs, so reading from the
// beginning would present stale output as this launch's failure.
func (l *daemonLog) tail(limit int) string {
	f, err := os.Open(l.path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(l.launchOffset, io.SeekStart); err != nil {
		return ""
	}
	b := tailbuf.New(limit)
	if _, err := io.Copy(b, f); err != nil {
		return ""
	}
	return b.String()
}

// removeIfPending deletes a log no session ever claimed. A launch that fails
// before rendezvous has already quoted this file's tail into its error, and
// nothing can name it after a session afterwards — the id arrives only with
// the rendezvous entry the launch did not get. Left behind, it is an opaque
// daemon-pending-*.log under <run-dir>/logs that no hub code reads, lists, or
// removes, one more per failed launch, forever (kata dd8d).
//
// A log a session HAS its name on is never removed here, whoever calls this:
// that file is an operator's account of a daemon that ran, and a resume
// appends to it.
func (l *daemonLog) removeIfPending() {
	if !l.pending {
		return
	}
	_ = os.Remove(l.path)
}

// removeIfUncommitted drops a replacement candidate or an unclaimed fresh
// spawn log. A promoted or adopted log is never removed by a launch failure.
func (l *daemonLog) removeIfUncommitted() {
	if l.replacementTarget != "" {
		_ = os.Remove(l.path)
		return
	}
	l.removeIfPending()
}

// close releases the hub's own descriptor. Call it once the child has been
// started and holds its own: the hub has no reason to keep a descriptor open
// for the whole life of a daemon it does not manage.
func (l *daemonLog) close() {
	_ = l.file.Close()
}

// daemonLaunchBanner announces a newly started daemon PID immediately after
// process start, before rendezvous completes, so harnesses and operators can
// observe or reap an in-flight launch even if the hub is interrupted first.
func daemonLaunchBanner(pid int) string {
	return hubLogLine("daemon launch pid=%d", pid)
}

// daemonSpawnBanner is the one line the hub log keeps about a launched daemon.
// It has to say where that daemon's own words went, because they no longer
// arrive here.
func daemonSpawnBanner(sessionID string, pid int, logPath string) string {
	return hubLogLine("daemon session=%s pid=%d log=%s", sessionID, pid, logPath)
}
