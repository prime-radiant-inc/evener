package hub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/testperm"
	"primeradiant.com/evener/internal/testwait"
)

// registeringFakeEvener is a stub daemon that says one thing on each stream,
// registers a rendezvous entry under sessionID, and lingers just long enough
// to look alive. runDir is baked in rather than read from the environment so
// the stub cannot pick up an ambient EVENER_RUN_DIR from the machine running
// the test.
func registeringFakeEvener(runDir, sessionID, onStdout, onStderr string) string {
	return fmt.Sprintf(`#!/bin/sh
mkdir -p "%[1]s"
printf '%%s\n' '%[3]s'
printf '%%s\n' '%[4]s' >&2
cat > "%[1]s/$$.json" <<EOF
{"pid":$$,"address":"127.0.0.1:1","session_id":"%[2]s","started_at":"2999-01-01T00:00:00Z"}
EOF
sleep 1
`, runDir, sessionID, onStdout, onStderr)
}

// The hub log is shared by every daemon on the hub, and a daemon's lines
// arriving in it are what made attribution guesswork: "[serve] error: model
// returned empty response after 3 retries" sat as the last line of a hub log
// directly under a "[serve] listening…" line for a DIFFERENT session and read
// as the smoking gun for the session under investigation (kata vca1). A
// daemon's output now lives in a file of its own, named for the session that
// wrote it, and the hub log keeps only hub lines.
func TestSpawnedDaemonOutputStaysOutOfTheHubLog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin := filepath.Join(dir, "fake-evener")
	writeFakeEvener(t, bin, registeringFakeEvener(runDir, "033z7k96Nj0LLiLImAqa9s", "daemon says this on stdout", "daemon says this on stderr"))

	var hubLog bytes.Buffer
	entry, err := spawnDaemonWithProviderConfig(context.Background(), bin, runDir, hubcore.SpawnRequest{}, 60*time.Second, &hubLog, nil)
	if err != nil {
		t.Fatalf("spawnDaemon: %v", err)
	}
	if entry.SessionID != "033z7k96Nj0LLiLImAqa9s" {
		t.Fatalf("rendezvous session id = %q", entry.SessionID)
	}
	for _, said := range []string{"daemon says this on stdout", "daemon says this on stderr"} {
		if strings.Contains(hubLog.String(), said) {
			t.Fatalf("daemon output reached the hub log:\n%s", hubLog.String())
		}
	}

	logPath := filepath.Join(runDir, "logs", "daemon-033z7k96Nj0LLiLImAqa9s.log")
	daemonLog := readEventually(t, logPath, "daemon says this on stderr")
	if !strings.Contains(daemonLog, "daemon says this on stdout") {
		t.Fatalf("daemon stdout missing from %s:\n%s", logPath, daemonLog)
	}
}

// The operator habit of reading a daemon's errors out of the hub log has to be
// replaced by something, so the one hub line about a spawn says where that
// daemon's words went.
func TestSpawnBannerNamesTheDaemonLogFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin := filepath.Join(dir, "fake-evener")
	writeFakeEvener(t, bin, registeringFakeEvener(runDir, "033z7k96Nj0LLiLImAqa9s", "out", "err"))

	var hubLog bytes.Buffer
	entry, err := spawnDaemonWithProviderConfig(context.Background(), bin, runDir, hubcore.SpawnRequest{}, 60*time.Second, &hubLog, nil)
	if err != nil {
		t.Fatalf("spawnDaemon: %v", err)
	}
	want := fmt.Sprintf("[hub] daemon launch pid=%d\n[hub] daemon session=033z7k96Nj0LLiLImAqa9s pid=%d log=%s\n",
		entry.PID, entry.PID, filepath.Join(runDir, "logs", "daemon-033z7k96Nj0LLiLImAqa9s.log"))
	if hubLog.String() != want {
		t.Fatalf("hub log:\n got %q\nwant %q", hubLog.String(), want)
	}
}

// A daemon's PID must reach the hub log as soon as process start succeeds,
// before rendezvous completes, so an interrupted harness or operator can still
// observe and reap an in-flight launch even if rendezvous never arrives.
func TestDaemonLaunchBannerWrittenBeforeRendezvous(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin := filepath.Join(dir, "fake-evener-stall")
	writeFakeEvener(t, bin, "#!/bin/sh\nexec sleep 30\n")

	t.Run("spawn", func(t *testing.T) {
		t.Parallel()
		var hubLog bytes.Buffer
		_, err := spawnDaemonWithProviderConfig(context.Background(), bin, runDir, hubcore.SpawnRequest{}, 150*time.Millisecond, &hubLog, nil)
		if err == nil {
			t.Fatal("expected stalled spawn to time out waiting for rendezvous")
		}
		if !strings.Contains(hubLog.String(), "[hub] daemon launch pid=") {
			t.Fatalf("hub log missing pre-rendezvous launch banner:\n%q", hubLog.String())
		}
	})

	t.Run("resume", func(t *testing.T) {
		t.Parallel()
		var hubLog bytes.Buffer
		_, err := resumeDaemon(context.Background(), bin, runDir, hubcore.ResumeRequest{SessionID: "01JSTALL"}, 150*time.Millisecond, &hubLog)
		if err == nil {
			t.Fatal("expected stalled resume to time out waiting for rendezvous")
		}
		if !strings.Contains(hubLog.String(), "[hub] daemon launch pid=") {
			t.Fatalf("hub log missing pre-rendezvous launch banner on resume:\n%q", hubLog.String())
		}
	})
}

// A resumed session keeps its id, so it keeps its log: the second run appends
// to the first one's file instead of starting a new one an operator has to go
// find.
func TestResumedDaemonAppendsToTheSessionsOwnLog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	logPath := filepath.Join(runDir, "logs", "daemon-01JRESUME.log")

	for _, said := range []string{"first run", "second run"} {
		bin := filepath.Join(dir, "fake-evener-"+strings.ReplaceAll(said, " ", "-"))
		writeFakeEvener(t, bin, registeringFakeEvener(runDir, "01JRESUME", said, said+" on stderr"))
		var hubLog bytes.Buffer
		entry, err := resumeDaemon(context.Background(), bin, runDir, hubcore.ResumeRequest{SessionID: "01JRESUME"}, 60*time.Second, &hubLog)
		if err != nil {
			t.Fatalf("resumeDaemon(%s): %v", said, err)
		}
		want := fmt.Sprintf("[hub] daemon launch pid=%d\n[hub] daemon session=01JRESUME pid=%d log=%s\n", entry.PID, entry.PID, logPath)
		if hubLog.String() != want {
			t.Fatalf("hub log after %s:\n got %q\nwant %q", said, hubLog.String(), want)
		}
	}
	got := readEventually(t, logPath, "second run on stderr")
	if !strings.Contains(got, "first run") {
		t.Fatalf("resume truncated the session's earlier log:\n%s", got)
	}
}

// A failed resume must explain this launch, not quote the tail of the session
// history that happened to be in the file before it opened. The replacement
// candidate scopes the failure diagnostic to the bytes this resume wrote,
// while the canonical history remains untouched until a successful resume.
func TestFailedResumeReportsOnlyCurrentLaunchOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	const sessionID = "01JRESUME"
	const staleMarker = "STALE_OUTPUT_FROM_EARLIER_RUN"
	const currentStdout = "CURRENT_RESUME_DIAGNOSTIC_STDOUT"
	const currentStderr = "CURRENT_RESUME_DIAGNOSTIC_STDERR"
	logPath := filepath.Join(runDir, daemonLogDirName, daemonLogName(sessionID))
	stale := strings.Repeat(staleMarker+"\n", daemonLaunchOutputLimit/len(staleMarker)+100)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatalf("mkdir logs: %v", err)
	}
	if err := os.WriteFile(logPath, []byte(stale), 0o600); err != nil {
		t.Fatalf("seed earlier log: %v", err)
	}

	bin := filepath.Join(dir, "fake-evener")
	writeFakeEvener(t, bin, "#!/bin/sh\nprintf '%s\\n' '"+currentStdout+"'\nprintf '%s\\n' '"+currentStderr+"' >&2\nexit 42\n")

	var hubLog bytes.Buffer
	_, err := resumeDaemon(context.Background(), bin, runDir, hubcore.ResumeRequest{SessionID: sessionID}, 60*time.Second, &hubLog)
	if err == nil {
		t.Fatal("resume succeeded, want the fake daemon to fail before rendezvous")
	}
	for _, want := range []string{currentStdout, currentStderr} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("resume failure dropped current-launch output %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), staleMarker) {
		t.Fatalf("resume failure quoted stale output from an earlier run: %v", err)
	}
}

// A replacement resume must get a new inode before it records its launch
// offset. An older daemon can still hold the previous descriptor and append to
// it after the replacement has opened the session's path; those bytes must not
// displace the replacement's diagnostic tail.
func TestResumedDaemonLogExcludesOutputFromAnExistingWriter(t *testing.T) {
	t.Parallel()
	runDir := filepath.Join(t.TempDir(), "run")
	const sessionID = "01JRESUME"
	logPath := filepath.Join(runDir, daemonLogDirName, daemonLogName(sessionID))
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatalf("mkdir logs: %v", err)
	}
	if err := os.WriteFile(logPath, []byte("earlier run\n"), 0o600); err != nil {
		t.Fatalf("seed earlier log: %v", err)
	}

	existingWriter, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open existing writer: %v", err)
	}
	defer func() { _ = existingWriter.Close() }()

	dlog, err := openDaemonLog(runDir, sessionID)
	if err != nil {
		t.Fatalf("openDaemonLog: %v", err)
	}
	defer func() {
		dlog.close()
		dlog.removeIfUncommitted()
	}()

	const currentDiagnostic = "CURRENT_REPLACEMENT_DIAGNOSTIC\n"
	if _, err := dlog.file.WriteString(currentDiagnostic); err != nil {
		t.Fatalf("write replacement diagnostic: %v", err)
	}
	oldOutput := strings.Repeat("OLD_DAEMON_OUTPUT\n", daemonLaunchOutputLimit/len("OLD_DAEMON_OUTPUT\n")+1)
	if _, err := existingWriter.WriteString(oldOutput); err != nil {
		t.Fatalf("write existing daemon output: %v", err)
	}

	got := dlog.tail(daemonLaunchOutputLimit)
	if !strings.Contains(got, currentDiagnostic) {
		t.Fatalf("replacement diagnostic was displaced by an existing writer: %q", got)
	}
	if strings.Contains(got, "OLD_DAEMON_OUTPUT") {
		t.Fatalf("existing daemon output leaked into replacement diagnostic: %q", got)
	}
}

// A failed replacement must not rename the canonical log away from an older
// daemon that still has it open. The old writer's later output remains the
// evidence for that live process, while the failed replacement's diagnostics
// belong only to its temporary candidate and must not be promoted.
func TestFailedReplacementResumeLeavesLiveDaemonLogNamed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	const sessionID = "01JRESUME"
	logPath := filepath.Join(runDir, daemonLogDirName, daemonLogName(sessionID))
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatalf("mkdir logs: %v", err)
	}
	if err := os.WriteFile(logPath, []byte("earlier run\n"), 0o600); err != nil {
		t.Fatalf("seed earlier log: %v", err)
	}

	existingWriter, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open existing writer: %v", err)
	}
	defer func() { _ = existingWriter.Close() }()

	const replacementDiagnostic = "FAILED_REPLACEMENT_DIAGNOSTIC"
	bin := filepath.Join(dir, "fake-evener")
	writeFakeEvener(t, bin, fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '%s'\nprintf '%%s\\n' '%s' >&2\nexit 42\n", replacementDiagnostic, replacementDiagnostic))

	var hubLog bytes.Buffer
	_, err = resumeDaemon(context.Background(), bin, runDir, hubcore.ResumeRequest{SessionID: sessionID}, 60*time.Second, &hubLog)
	if err == nil {
		t.Fatal("resume succeeded, want the replacement daemon to fail before rendezvous")
	}
	if !strings.Contains(err.Error(), replacementDiagnostic) {
		t.Fatalf("resume failure dropped replacement diagnostics: %v", err)
	}

	const oldDaemonOutput = "OLD_DAEMON_AFTER_FAILED_RESUME\n"
	if _, err := existingWriter.WriteString(oldDaemonOutput); err != nil {
		t.Fatalf("write existing daemon output: %v", err)
	}
	got, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read canonical daemon log: %v", err)
	}
	if !strings.Contains(string(got), oldDaemonOutput) {
		t.Fatalf("failed replacement stranded output from the existing writer: %q", got)
	}
	if strings.Contains(string(got), replacementDiagnostic) {
		t.Fatalf("failed replacement promoted its candidate over the canonical log: %q", got)
	}
	if candidates, globErr := filepath.Glob(filepath.Join(filepath.Dir(logPath), "daemon-replacement-*.log")); globErr != nil {
		t.Fatalf("glob replacement candidates: %v", globErr)
	} else if len(candidates) != 0 {
		t.Fatalf("failed replacement left candidate logs behind: %v", candidates)
	}
}

// A hub-owned pipe on a daemon's stdout or stderr kills that daemon the moment
// the hub exits: the child's next write gets EPIPE, and Go raises SIGPIPE to
// the default handler for writes to fd 1 and 2. Spawned daemons must outlive a
// hub restart, so both streams have to be a real file the child inherits —
// which is also the only wiring os/exec passes through without interposing a
// pipe of its own (it does that for every io.Writer that is not an *os.File).
func TestDaemonStreamsAreInheritedFilesNotHubPipes(t *testing.T) {
	t.Parallel()
	runDir := filepath.Join(t.TempDir(), "run")
	dlog, err := openDaemonLog(runDir, "033z7k96Nj0LLiLImAqa9s")
	if err != nil {
		t.Fatalf("openDaemonLog: %v", err)
	}
	defer func() {
		dlog.close()
		dlog.removeIfUncommitted()
	}()

	cmd := exec.Command("/bin/echo") //nolint:noctx // never started; this inspects the wiring
	dlog.attach(cmd)
	for name, w := range map[string]any{"stdout": cmd.Stdout, "stderr": cmd.Stderr} {
		f, ok := w.(*os.File)
		if !ok {
			t.Fatalf("daemon %s is a %T: os/exec will interpose a hub-owned pipe and SIGPIPE the daemon when the hub exits", name, w)
		}
		if f == os.Stderr || f == os.Stdout {
			t.Fatalf("daemon %s is the hub's own %s: its output belongs in the daemon's log file", name, name)
		}
	}
}

// A daemon whose output cannot be attributed is the whole problem this fixes,
// so a hub that cannot open the log refuses the launch rather than quietly
// pouring the daemon back into the shared log. The run dir is where the
// rendezvous file has to land too, so a run dir this broken fails the launch
// either way; failing here says which.
func TestSpawnFailsWhenTheDaemonLogCannotBeOpened(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatalf("mkdir run: %v", err)
	}
	// A regular file where the log directory belongs: nothing can be created
	// underneath it.
	if err := os.WriteFile(filepath.Join(runDir, "logs"), []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("write logs blocker: %v", err)
	}
	ran := filepath.Join(dir, "ran")
	bin := filepath.Join(dir, "fake-evener")
	writeFakeEvener(t, bin, "#!/bin/sh\ntouch "+ran+"\n")

	var hubLog bytes.Buffer
	_, err := spawnDaemonWithProviderConfig(context.Background(), bin, runDir, hubcore.SpawnRequest{}, 60*time.Second, &hubLog, nil)
	if err == nil {
		t.Fatal("spawn succeeded with an unopenable daemon log")
	}
	// A regular file where the log directory belongs is what refused the
	// create, so the failure is about a path under it.
	if pathErr, ok := errors.AsType[*fs.PathError](err); !ok || !strings.HasPrefix(pathErr.Path, filepath.Join(runDir, "logs")) {
		t.Fatalf("error is not the daemon log's own failure: %v", err)
	}
	if _, statErr := os.Stat(ran); statErr == nil {
		t.Fatal("the daemon was launched anyway, with nowhere to log")
	}
}

// A failed launch's log is adopted by nobody. The session id that would name
// it arrives only with the rendezvous entry the launch never got, so the file
// keeps the opaque daemon-pending-<random>.log name it was opened under — and
// the launch has already quoted its tail into the error, which is the only
// account of the failure anyone reads. Nothing in the hub sweeps
// <run-dir>/logs (rendezvous.List skips it; hubcore.Roster prunes rendezvous
// entries only), so every failed launch used to leave one more of these behind
// forever (kata dd8d). Adopt it or delete it; there is no third thing to do
// with it.
func TestFailedLaunchLeavesNoPendingDaemonLogBehind(t *testing.T) {
	t.Parallel()
	// Both ways a launch can fail before the daemon reports a session id: the
	// binary never starts, and the daemon starts, says why it is unhappy, and
	// exits before rendezvous.
	for _, tc := range []struct {
		name   string
		script string
		start  bool // the fake evener is written at all
		quotes string
	}{
		{
			name:   "daemon exits before rendezvous",
			script: "#!/bin/sh\necho 'evener serve: session creation: no such model' >&2\nexit 42\n",
			start:  true,
			quotes: "no such model",
		},
		{
			name:  "the daemon binary cannot be started",
			start: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			runDir := filepath.Join(dir, "run")
			bin := filepath.Join(dir, "fake-evener")
			if tc.start {
				writeFakeEvener(t, bin, tc.script)
			}

			var hubLog bytes.Buffer
			_, err := spawnDaemonWithProviderConfig(context.Background(), bin, runDir, hubcore.SpawnRequest{}, 60*time.Second, &hubLog, nil)
			if err == nil {
				t.Fatal("spawn should have failed")
			}
			// The tail is taken before the file goes, and it has to stay that
			// way: deleting the log first would trade a leaked file for a
			// failure that says nothing about why.
			if tc.quotes != "" && !strings.Contains(err.Error(), tc.quotes) {
				t.Fatalf("failure dropped the daemon's own words: %v", err)
			}
			pending, globErr := filepath.Glob(filepath.Join(runDir, "logs", "daemon-pending-*.log"))
			if globErr != nil {
				t.Fatalf("glob pending logs: %v", globErr)
			}
			if len(pending) > 0 {
				t.Fatalf("failed launch left %d pending daemon log(s) nobody can name or read: %v", len(pending), pending)
			}
		})
	}
}

// The other half: a launch that succeeds owns its log, and a resume appends to
// it. Nothing about reaping the unadopted ones may touch a file a session has
// its name on — that file is an operator's account of a daemon that ran.
func TestAdoptedDaemonLogSurvivesTheLaunchThatMadeIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin := filepath.Join(dir, "fake-evener")
	writeFakeEvener(t, bin, registeringFakeEvener(runDir, "033z7k96Nj0LLiLImAqa9s", "out", "daemon says this on stderr"))

	var hubLog bytes.Buffer
	if _, err := spawnDaemonWithProviderConfig(context.Background(), bin, runDir, hubcore.SpawnRequest{}, 60*time.Second, &hubLog, nil); err != nil {
		t.Fatalf("spawnDaemon: %v", err)
	}
	logPath := filepath.Join(runDir, "logs", "daemon-033z7k96Nj0LLiLImAqa9s.log")
	readEventually(t, logPath, "daemon says this on stderr")
}

// removeIfPending's guard is the only thing between a future caller — the
// resume failure path is the obvious candidate, and its log is the SESSION's,
// holding every earlier run of it — and deleting an operator's account of a
// daemon that ran. The spawn paths that call it today are all pre-adopt, so
// nothing else in this package can hold that guard to its name. Assert the
// contract directly, in all three states a log can be in.
func TestRemoveIfPendingSparesALogASessionOwns(t *testing.T) {
	t.Parallel()
	runDir := filepath.Join(t.TempDir(), "run")
	open := func(sessionID string) *daemonLog {
		t.Helper()
		l, err := openDaemonLog(runDir, sessionID)
		if err != nil {
			t.Fatalf("openDaemonLog(%q): %v", sessionID, err)
		}
		l.close()
		if sessionID != "" {
			if err := l.promote(); err != nil {
				t.Fatalf("promote %q: %v", sessionID, err)
			}
		}
		return l
	}

	named := open("033z7k96Nj0LLiLImAqa9s")
	named.removeIfPending()
	if _, err := os.Stat(named.path); err != nil {
		t.Fatalf("a log opened under a session's own name was reaped: %v", err)
	}

	adopted := open("")
	adopted.adopt("01JADOPTEDSESSIONID000")
	adopted.removeIfPending()
	if _, err := os.Stat(adopted.path); err != nil {
		t.Fatalf("a log a session has adopted was reaped: %v", err)
	}

	orphan := open("")
	orphan.removeIfPending()
	if _, err := os.Stat(orphan.path); !os.IsNotExist(err) {
		t.Fatalf("a log no session ever claimed survived removeIfPending (stat err=%v)", err)
	}
}

// A session id reaches the hub from a client on the resume path, so the log
// file it names has to stay inside the log directory no matter what the id
// says.
func TestDaemonLogNameCannotEscapeItsDirectory(t *testing.T) {
	t.Parallel()
	ids := []string{
		"../../../../etc/passwd",
		"..",
		"a/b",
		`a\b`,
		"033z7k96Nj0LLiLImAqa9s",
	}
	dir := t.TempDir()
	for _, id := range ids {
		name := daemonLogName(id)
		if got := filepath.Dir(filepath.Join(dir, name)); got != dir {
			t.Fatalf("session id %q names %q, which lands in %q instead of %q", id, name, got, dir)
		}
	}
	// Every character that is not an id character is folded to an underscore.
	if got, want := daemonLogName("session/../evil"), "daemon-session____evil.log"; got != want {
		t.Fatalf("daemonLogName(%q) = %q, want %q", "session/../evil", got, want)
	}
	if want := "daemon-033z7k96Nj0LLiLImAqa9s.log"; daemonLogName("033z7k96Nj0LLiLImAqa9s") != want {
		t.Fatalf("an ordinary session id must keep its own name: got %q, want %q", daemonLogName("033z7k96Nj0LLiLImAqa9s"), want)
	}
}

type growingDaemonLogReader struct {
	chunks []string
	reads  int
}

func (r *growingDaemonLogReader) Read(p []byte) (int, error) {
	if r.reads == len(r.chunks) {
		return 0, io.EOF
	}
	chunk := r.chunks[r.reads]
	r.reads++
	return copy(p, chunk), nil
}

// A live writer can append after the replacement captures the source size.
// Snapshot copying must stop at that captured boundary rather than consuming
// the later chunk or waiting for the writer to close.
func TestDaemonLogSnapshotStopsAtCapturedSize(t *testing.T) {
	t.Parallel()
	const initial = "initial output\n"
	source := &growingDaemonLogReader{chunks: []string{initial, "appended while snapshotting\n"}}
	var got bytes.Buffer

	if err := copyDaemonLogSnapshot(&got, source, int64(len(initial))); err != nil {
		t.Fatalf("copyDaemonLogSnapshot: %v", err)
	}
	if got.String() != initial {
		t.Fatalf("snapshot copied beyond its captured size: got %q, want %q", got.String(), initial)
	}
	if source.reads != 1 {
		t.Fatalf("snapshot read %d growing-source chunks, want 1", source.reads)
	}
}

// seedDaemonLogHistory writes want bytes of fixed-width, self-numbering lines
// to a session's log, as an earlier run of that session would have left them,
// and returns the line function and the highest number it got to. Every line is
// the same length, so a line that comes back a different length came back torn.
func seedDaemonLogHistory(t *testing.T, logPath string, want int) (line func(int) string, last int) {
	t.Helper()
	line = func(n int) string {
		return fmt.Sprintf("[serve] earlier run line %06d %s\n", n, strings.Repeat("x", 200))
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatalf("mkdir logs: %v", err)
	}
	var seeded bytes.Buffer
	for seeded.Len() < want {
		seeded.WriteString(line(last))
		last++
	}
	last--
	if err := os.WriteFile(logPath, seeded.Bytes(), 0o600); err != nil {
		t.Fatalf("seed log history: %v", err)
	}
	return line, last
}

// A resume keeps its session's id, so it keeps and appends to that session's
// own log (kata vca1) — and nothing ever trimmed that file, so a session
// resumed daily for months held every line its daemon had ever written, with
// only deleting the session to end it (kata rcxy). A launch now carries at most
// daemonLogRetainedBytes of history in: the newest lines stay, the oldest go,
// and what stays is whole lines rather than a torn prefix.
func TestResumingASessionBoundsTheHistoryItsLogCarriesIn(t *testing.T) {
	t.Parallel()
	runDir := filepath.Join(t.TempDir(), "run")
	const sessionID = "033z7k96Nj0LLiLImAqa9s"
	logPath := filepath.Join(runDir, daemonLogDirName, daemonLogName(sessionID))
	line, last := seedDaemonLogHistory(t, logPath, 3*daemonLogRetainedBytes)

	dlog, err := openDaemonLog(runDir, sessionID)
	if err != nil {
		t.Fatalf("openDaemonLog: %v", err)
	}
	defer func() {
		dlog.close()
		dlog.removeIfUncommitted()
	}()

	// Measured before this run writes anything: the bound is on what a launch
	// inherits, which is the only part of the file the hub gets to decide.
	info, err := os.Stat(dlog.path)
	if err != nil {
		t.Fatalf("stat replacement log: %v", err)
	}
	if info.Size() > daemonLogRetainedBytes {
		t.Fatalf("resume carried %d bytes of earlier runs into this one, past the %d byte cap", info.Size(), daemonLogRetainedBytes)
	}

	const thisRun = "[serve] this run's very first line\n"
	if _, err := dlog.file.WriteString(thisRun); err != nil {
		t.Fatalf("write this run's line: %v", err)
	}
	got, err := os.ReadFile(dlog.path)
	if err != nil {
		t.Fatalf("read replacement log: %v", err)
	}
	if !strings.HasSuffix(string(got), thisRun) {
		t.Fatalf("this run appends to the log it inherited; its first line is not at the end")
	}
	if !strings.Contains(string(got), line(last)) {
		t.Fatalf("the previous run's newest line did not survive the trim")
	}
	if strings.Contains(string(got), line(0)) {
		t.Fatalf("the oldest line survived a trim whose whole job was to drop it")
	}

	// A trimmed log has to say so, or it reads as the session's complete
	// history and an operator counts the absence of a line as evidence.
	// The admission is a line of its own, ahead of the retained ones.
	kept := strings.SplitAfter(string(got), "\n")
	if strings.TrimSpace(kept[0]) == "" || strings.HasPrefix(kept[0], "[serve] earlier run line ") {
		t.Fatalf("a trimmed log does not admit to being trimmed; it opens with %q", kept[0])
	}
	if len(kept[1]) != len(line(0)) || !strings.HasPrefix(kept[1], "[serve] earlier run line ") {
		t.Fatalf("the oldest retained line came back torn: %q", kept[1])
	}
}

// The trim is a launch-time act and has to stay one. A daemon's log is the
// account of the incident it is in the middle of, so trimming it while that
// daemon writes cuts the evidence out from under the crash being investigated
// — and a trim that replaces the file also strands the descriptor the daemon
// is holding, so everything it says afterwards goes nowhere at all.
//
// This runs the production handle lifecycle: the hub opens the log, the child
// inherits a descriptor of its own, and the hub drops its own the moment the
// child is started (spawnDaemonWithProviderConfig, resumeDaemon) while the daemon writes on past
// the cap. Every byte this run wrote has to be in the file.
func TestATrimNeverCutsTheRunItOpenedFor(t *testing.T) {
	t.Parallel()
	runDir := filepath.Join(t.TempDir(), "run")
	const sessionID = "01JLOUDSESSION0000000"
	logPath := filepath.Join(runDir, daemonLogDirName, daemonLogName(sessionID))
	seedDaemonLogHistory(t, logPath, 2*daemonLogRetainedBytes)

	dlog, err := openDaemonLog(runDir, sessionID)
	if err != nil {
		t.Fatalf("openDaemonLog: %v", err)
	}
	defer func() {
		dlog.close()
		dlog.removeIfUncommitted()
	}()
	child, err := os.OpenFile(dlog.path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("inherit child descriptor: %v", err)
	}
	defer func() { _ = child.Close() }()

	first := "[serve] this run's first word\n"
	if _, err := child.WriteString(first); err != nil {
		t.Fatalf("write first: %v", err)
	}
	// Well past the cap, as a daemon in trouble would.
	shout := strings.Repeat("[serve] retrying\n", 2*daemonLogRetainedBytes/len("[serve] retrying\n"))
	if _, err := child.WriteString(shout); err != nil {
		t.Fatalf("write shout: %v", err)
	}
	dlog.close()
	last := "[serve] this run's dying words\n"
	if _, err := child.WriteString(last); err != nil {
		t.Fatalf("write last: %v", err)
	}

	got, err := os.ReadFile(dlog.path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if !strings.Contains(string(got), first) {
		t.Fatalf("this run's first line was trimmed away while the run was still going")
	}
	if !strings.HasSuffix(string(got), last) {
		t.Fatalf("this run's last line is not at the end of its own log")
	}
	if len(got) < len(first)+len(shout)+len(last) {
		t.Fatalf("log is %d bytes; this run alone wrote %d, so something cut it mid-incident", len(got), len(first)+len(shout)+len(last))
	}
}

// readEventually reads path until it contains want. The daemon writes on its
// own schedule; the rendezvous entry the hub waited for is written after these
// lines, so the wait covers buffering, not a race.
func readEventually(t *testing.T, path, want string) string {
	t.Helper()
	var last string
	testwait.UntilSeen(t, fmt.Sprintf("%s to contain %q", path, want), func() (bool, string) {
		data, err := os.ReadFile(path)
		if err != nil {
			return false, err.Error()
		}
		last = string(data)
		return strings.Contains(last, want), last
	})
	return last
}

// readDirNames lists the entry names of dir, failing the test when it cannot.
func readDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// unwritableLogsDir creates <run>/logs read-only so that creating a file in it
// fails, and returns the run dir.
func unwritableLogsDir(t *testing.T) string {
	t.Helper()
	testperm.RequireUnwritableDirEnforced(t)
	runDir := filepath.Join(t.TempDir(), "run")
	dir := filepath.Join(runDir, daemonLogDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	return runDir
}

// A log that cannot be opened refuses the launch, whichever step failed, and
// leaves nothing behind that a later sweep would have to find.
func TestOpenDaemonLogRefusesWhenItCannotCreateTheFile(t *testing.T) {
	t.Parallel()
	t.Run("no run dir", func(t *testing.T) {
		t.Parallel()
		if _, err := openDaemonLog("", "session-1"); err == nil {
			t.Fatal("openDaemonLog with no run dir succeeded")
		}
	})
	t.Run("run dir under a regular file", func(t *testing.T) {
		t.Parallel()
		conflict := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(conflict, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := openDaemonLog(filepath.Join(conflict, "sub"), ""); err == nil {
			t.Fatal("openDaemonLog under a regular file succeeded")
		}
	})
	t.Run("pending log in an unwritable logs dir", func(t *testing.T) {
		t.Parallel()
		runDir := unwritableLogsDir(t)
		if _, err := openDaemonLog(runDir, ""); err == nil {
			t.Fatal("openDaemonLog for a pending log succeeded in an unwritable dir")
		}
	})
	t.Run("session log in an unwritable logs dir", func(t *testing.T) {
		t.Parallel()
		runDir := unwritableLogsDir(t)
		if _, err := openDaemonLog(runDir, "033z7k96Nj0LLiLImAqa9s"); err == nil {
			t.Fatal("openDaemonLog for a session log succeeded in an unwritable dir")
		}
	})
	t.Run("canonical path is a directory", func(t *testing.T) {
		t.Parallel()
		runDir := filepath.Join(t.TempDir(), "run")
		const sessionID = "033z7k96Nj0LLiLImAqa9s"
		logs := filepath.Join(runDir, daemonLogDirName)
		if err := os.MkdirAll(filepath.Join(logs, daemonLogName(sessionID)), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := openDaemonLog(runDir, sessionID); err == nil {
			t.Fatal("openDaemonLog succeeded with a directory where the session log belongs")
		}
		if got := readDirNames(t, logs); len(got) != 1 || got[0] != daemonLogName(sessionID) {
			t.Fatalf("failed snapshot left a half-written copy behind: %v", got)
		}
	})
}

// A pending log is named by nobody yet; a session log is a replacement
// candidate aimed at the session's canonical path and starts counting this
// launch's bytes after whatever history it inherited.
func TestOpenDaemonLogStates(t *testing.T) {
	t.Parallel()
	const sessionID = "033z7k96Nj0LLiLImAqa9s"
	t.Run("pending", func(t *testing.T) {
		t.Parallel()
		l, err := openDaemonLog(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		defer l.close()
		if !l.pending || l.replacementTarget != "" || l.launchOffset != 0 {
			t.Fatalf("pending log = %+v", l)
		}
		if _, err := os.Stat(l.path); err != nil {
			t.Fatalf("pending log file: %v", err)
		}
	})
	t.Run("session without history", func(t *testing.T) {
		t.Parallel()
		runDir := t.TempDir()
		l, err := openDaemonLog(runDir, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		defer l.close()
		want := filepath.Join(runDir, daemonLogDirName, daemonLogName(sessionID))
		if l.pending || l.replacementTarget != want || l.launchOffset != 0 || l.path == want {
			t.Fatalf("session log = %+v, want an unpending candidate for %s", l, want)
		}
		if _, err := os.Stat(want); !os.IsNotExist(err) {
			t.Fatalf("opening a session log created the canonical file before promote: %v", err)
		}
		if _, err := l.file.WriteString("one\n"); err != nil {
			t.Fatalf("log file is not writable: %v", err)
		}
	})
	t.Run("session with history", func(t *testing.T) {
		t.Parallel()
		runDir := t.TempDir()
		logPath := filepath.Join(runDir, daemonLogDirName, daemonLogName(sessionID))
		if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
			t.Fatal(err)
		}
		const history = "old daemon output\n"
		if err := os.WriteFile(logPath, []byte(history), 0o644); err != nil {
			t.Fatal(err)
		}
		l, err := openDaemonLog(runDir, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		defer l.close()
		if l.launchOffset != int64(len(history)) {
			t.Fatalf("launchOffset = %d, want %d", l.launchOffset, len(history))
		}
		got, err := os.ReadFile(l.path)
		if err != nil || string(got) != history {
			t.Fatalf("candidate = %q, %v; want the history copied in", got, err)
		}
	})
}

func TestDaemonLogAdopt(t *testing.T) {
	t.Parallel()
	const sessionID = "033z7k96Nj0LLiLImAqa9s"
	t.Run("renames a pending log to the session's name", func(t *testing.T) {
		t.Parallel()
		l, err := openDaemonLog(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		defer l.close()
		old := l.path
		l.adopt(sessionID)
		if l.pending || filepath.Base(l.path) != daemonLogName(sessionID) {
			t.Fatalf("adopt left %+v", l)
		}
		if _, err := os.Stat(old); !os.IsNotExist(err) {
			t.Fatalf("pending name survived adopt: %v", err)
		}
		if _, err := os.Stat(l.path); err != nil {
			t.Fatalf("adopted log missing: %v", err)
		}
	})
	t.Run("an empty id leaves the log pending", func(t *testing.T) {
		t.Parallel()
		l, err := openDaemonLog(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		defer l.close()
		old := l.path
		l.adopt("")
		if !l.pending || l.path != old {
			t.Fatalf("adopt(\"\") changed the log: %+v", l)
		}
		if _, err := os.Stat(old); err != nil {
			t.Fatalf("pending log missing: %v", err)
		}
	})
	t.Run("a log already at the session's path stays put", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, daemonLogName(sessionID))
		if err := os.WriteFile(path, []byte("kept\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		l := &daemonLog{path: path, pending: true}
		l.adopt(sessionID)
		if l.pending || l.path != path {
			t.Fatalf("adopt at the same path left %+v", l)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != "kept\n" {
			t.Fatalf("log = %q, %v", got, err)
		}
	})
}

func TestDaemonLogPromote(t *testing.T) {
	t.Parallel()
	t.Run("moves the candidate over the canonical path", func(t *testing.T) {
		t.Parallel()
		const sessionID = "033z7k96Nj0LLiLImAqa9s"
		runDir := t.TempDir()
		canonical := filepath.Join(runDir, daemonLogDirName, daemonLogName(sessionID))
		if err := os.MkdirAll(filepath.Dir(canonical), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(canonical, []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		l, err := openDaemonLog(runDir, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		defer l.close()
		candidate := l.path
		if _, err := l.file.WriteString("new\n"); err != nil {
			t.Fatal(err)
		}
		if err := l.promote(); err != nil {
			t.Fatalf("promote: %v", err)
		}
		if l.path != canonical || l.replacementTarget != "" {
			t.Fatalf("promote left %+v", l)
		}
		if got, err := os.ReadFile(canonical); err != nil || string(got) != "old\nnew\n" {
			t.Fatalf("canonical log = %q, %v", got, err)
		}
		if _, err := os.Stat(candidate); !os.IsNotExist(err) {
			t.Fatalf("candidate name survived promote: %v", err)
		}
	})
	t.Run("a log with no replacement target is left alone", func(t *testing.T) {
		t.Parallel()
		l, err := openDaemonLog(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		defer l.close()
		before := l.path
		if err := l.promote(); err != nil {
			t.Fatalf("promote: %v", err)
		}
		if l.path != before {
			t.Fatalf("promote moved a log with no target: %q -> %q", before, l.path)
		}
	})
	t.Run("a rename that fails is reported", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		l := &daemonLog{path: filepath.Join(dir, "missing.log"), replacementTarget: filepath.Join(dir, "target.log")}
		if err := l.promote(); err == nil {
			t.Fatal("promote of a missing candidate succeeded")
		}
		if l.replacementTarget == "" {
			t.Fatal("a failed promote forgot its target")
		}
	})
}

// tail returns the last limit bytes this launch wrote and nothing from before
// launchOffset; a log it cannot read yields an empty string rather than a
// partial one.
func TestDaemonLogTail(t *testing.T) {
	t.Parallel()
	const content = "old content\nnew content\n"
	write := func(t *testing.T) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "daemon-test.log")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct {
		name   string
		offset int64
		limit  int
		want   string
	}{
		{"whole log", 0, 1024, content},
		{"from the launch offset", int64(len("old content\n")), 1024, "new content\n"},
		{"limit keeps the newest bytes", 0, 4, "ent\n"},
		{"limit applies after the offset", int64(len("old content\n")), 4, "ent\n"},
		{"negative offset", -1, 1024, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := &daemonLog{path: write(t), launchOffset: tc.offset}
			if got := l.tail(tc.limit); got != tc.want {
				t.Fatalf("tail(%d) = %q, want %q", tc.limit, got, tc.want)
			}
		})
	}
	t.Run("log path that cannot be read", func(t *testing.T) {
		t.Parallel()
		l := &daemonLog{path: t.TempDir()}
		if got := l.tail(1024); got != "" {
			t.Fatalf("tail of an unreadable log = %q, want empty", got)
		}
	})
	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		l := &daemonLog{path: filepath.Join(t.TempDir(), "nonexistent.log")}
		if got := l.tail(1024); got != "" {
			t.Fatalf("tail of a missing log = %q, want empty", got)
		}
	})
}

// A launch that fails drops what it was going to promote or adopt, and never
// touches a log a session already owns.
func TestDaemonLogRemoveIfUncommitted(t *testing.T) {
	t.Parallel()
	const sessionID = "033z7k96Nj0LLiLImAqa9s"
	t.Run("replacement candidate is removed and the canonical log kept", func(t *testing.T) {
		t.Parallel()
		runDir := t.TempDir()
		canonical := filepath.Join(runDir, daemonLogDirName, daemonLogName(sessionID))
		if err := os.MkdirAll(filepath.Dir(canonical), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(canonical, []byte("history\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		l, err := openDaemonLog(runDir, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		l.close()
		l.removeIfUncommitted()
		if _, err := os.Stat(l.path); !os.IsNotExist(err) {
			t.Fatalf("candidate survived: %v", err)
		}
		if got, err := os.ReadFile(canonical); err != nil || string(got) != "history\n" {
			t.Fatalf("canonical log = %q, %v", got, err)
		}
	})
	t.Run("pending log is removed", func(t *testing.T) {
		t.Parallel()
		l, err := openDaemonLog(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		l.close()
		l.removeIfUncommitted()
		if _, err := os.Stat(l.path); !os.IsNotExist(err) {
			t.Fatalf("pending log survived: %v", err)
		}
	})
	t.Run("adopted log is kept", func(t *testing.T) {
		t.Parallel()
		l, err := openDaemonLog(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		l.close()
		l.adopt(sessionID)
		l.removeIfUncommitted()
		if _, err := os.Stat(l.path); err != nil {
			t.Fatalf("adopted log was removed: %v", err)
		}
	})
}

func TestDaemonLogCloseReleasesTheHubDescriptor(t *testing.T) {
	t.Parallel()
	l, err := openDaemonLog(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	l.close()
	if _, err := l.file.WriteString("x"); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("write after close = %v, want os.ErrClosed", err)
	}
}

// failingDaemonLogReader yields data once and then err.
type failingDaemonLogReader struct {
	data []byte
	err  error
}

func (r *failingDaemonLogReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestCopyDaemonLogSnapshotRefusals(t *testing.T) {
	t.Parallel()
	errBoom := errors.New("boom")
	t.Run("negative size", func(t *testing.T) {
		t.Parallel()
		err := copyDaemonLogSnapshot(io.Discard, strings.NewReader("x"), -1)
		if err == nil || errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("negative size error = %v, want a refusal that is not a short copy", err)
		}
	})
	t.Run("read error is returned", func(t *testing.T) {
		t.Parallel()
		err := copyDaemonLogSnapshot(io.Discard, &failingDaemonLogReader{err: errBoom}, 10)
		if !errors.Is(err, errBoom) {
			t.Fatalf("err = %v, want the reader's error", err)
		}
	})
	t.Run("a source shorter than its captured size is an unexpected EOF", func(t *testing.T) {
		t.Parallel()
		var dst bytes.Buffer
		err := copyDaemonLogSnapshot(&dst, strings.NewReader("short"), 100)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
		}
	})
}

func TestWriteDaemonLogSnapshot(t *testing.T) {
	t.Parallel()
	snapshot := func(t *testing.T, source []byte) (string, error) {
		t.Helper()
		dir := t.TempDir()
		src := filepath.Join(dir, "source.log")
		if source != nil {
			if err := os.WriteFile(src, source, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		dst, err := os.CreateTemp(dir, "dst-*.log")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dst.Close() }()
		if err := writeDaemonLogSnapshot(dst, src); err != nil {
			return "", err
		}
		got, err := os.ReadFile(dst.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(got), nil
	}

	t.Run("missing source copies nothing", func(t *testing.T) {
		t.Parallel()
		got, err := snapshot(t, nil)
		if err != nil || got != "" {
			t.Fatalf("snapshot of a missing source = %q, %v", got, err)
		}
	})
	t.Run("small source is copied whole", func(t *testing.T) {
		t.Parallel()
		got, err := snapshot(t, []byte("small log\n"))
		if err != nil || got != "small log\n" {
			t.Fatalf("snapshot = %q, %v", got, err)
		}
	})
	t.Run("source at the cap is copied whole", func(t *testing.T) {
		t.Parallel()
		source := bytes.Repeat([]byte("x"), daemonLogRetainedBytes)
		got, err := snapshot(t, source)
		if err != nil || got != string(source) {
			t.Fatalf("snapshot of %d bytes returned %d bytes, %v", len(source), len(got), err)
		}
	})
	t.Run("oversized source keeps whole trailing lines under a trim notice", func(t *testing.T) {
		t.Parallel()
		line := strings.Repeat("y", 99) + "\n"
		source := strings.Repeat("x", 1000) + "\n" + strings.Repeat(line, daemonLogRetainedBytes/len(line)+10)
		got, err := snapshot(t, []byte(source))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) > daemonLogRetainedBytes {
			t.Fatalf("snapshot is %d bytes, cap is %d", len(got), daemonLogRetainedBytes)
		}
		if !strings.HasPrefix(got, daemonLogTrimNotice) {
			t.Fatalf("snapshot does not open with the trim notice")
		}
		kept := strings.TrimPrefix(got, daemonLogTrimNotice)
		if !strings.HasSuffix(source, kept) || !strings.HasPrefix(kept, line) {
			t.Fatalf("retained %d bytes are not the source's trailing whole lines", len(kept))
		}
	})
	t.Run("oversized source with no newline keeps its trailing bytes", func(t *testing.T) {
		t.Parallel()
		source := strings.Repeat("a", 100) + strings.Repeat("b", daemonLogRetainedBytes)
		got, err := snapshot(t, []byte(source))
		if err != nil {
			t.Fatal(err)
		}
		kept := strings.TrimPrefix(got, daemonLogTrimNotice)
		if len(got) != daemonLogRetainedBytes || strings.Trim(kept, "b") != "" {
			t.Fatalf("snapshot = %d bytes with a non-b byte kept=%v", len(got), strings.Trim(kept, "b") != "")
		}
	})
	t.Run("directory source is an error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		dst, err := os.CreateTemp(dir, "dst-*.log")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dst.Close() }()
		if err := writeDaemonLogSnapshot(dst, dir); err == nil {
			t.Fatal("snapshot of a directory succeeded")
		}
	})
}
