package agent

import (
	"fmt"
	"os"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/execsupport/fsatomic/fsatomictest"
)

// The watcher exits from init, before TestMain and without running any test,
// so TestMain's HOME, git and temp isolation never apply to it. Package-level
// variable initializers, including the offline toolchain probe, still run
// first; the child's environment has no HOME or XDG variables, so they cannot
// reach the watched fixture files.

func init() {
	if os.Getenv(memoryEvalAmbientWatcherEnv) != "1" {
		return
	}
	os.Exit(memoryEvalWatchAmbientReads(os.Args[1:]))
}

// memoryEvalWatchAmbientReads watches each path for IN_OPEN/IN_ACCESS after a
// positive control proves the watch observes a real read of that path. It
// prints READY, waits for stdin to close, and returns exit status 1 when any
// watched fixture file was opened or accessed in between. No mount atime
// assumption and no product hook.
func memoryEvalWatchAmbientReads(paths []string) int {
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		panic(err)
	}
	defer syscall.Close(fd)
	buffer := make([]byte, 65536)
	for _, path := range paths {
		if _, err := syscall.InotifyAddWatch(fd, path, syscall.IN_OPEN|syscall.IN_ACCESS); err != nil {
			panic(err)
		}
		if _, err := os.ReadFile(path); err != nil {
			panic(err)
		}
		n, err := syscall.Read(fd, buffer)
		if err != nil || n == 0 {
			panic("positive inotify read control failed")
		}
	}
	fmt.Println("READY")
	var signal [1]byte
	_, _ = os.Stdin.Read(signal[:])
	n, err := syscall.Read(fd, buffer)
	if err != nil && err != syscall.EAGAIN {
		panic(err)
	}
	if n > 0 {
		fmt.Fprintln(os.Stderr, "ambient fixture file content was opened or accessed")
		return 1
	}
	return 0
}

// Whichever of these creates the first directory of its kind in a new state
// directory syncs its name, so a power cut cannot take what is stored in it.
func TestStateSubdirectoryNamesAreSyncedByTheirCreator(t *testing.T) {
	t.Parallel()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	for name, use := range map[string]func(dir string) error{
		"steering queue": func(dir string) error {
			return saveQueues(dir, sessionID, []steeringMessage{{Text: "steer"}})
		},
		"job journal": func(dir string) error {
			jm, err := newJobManager(dir, sessionID, func(delivery.JobNotification) {})
			if err != nil {
				return err
			}
			return jm.closeStoreOnly()
		},
		"delegate artifacts": func(dir string) error {
			_, err := delegatestore.EnsureArtifactsDir(dir, sessionID)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			opens := fsatomictest.DirOpens(t, dir)
			for _, wantSync := range []bool{true, false} {
				if err := use(dir); err != nil {
					t.Fatal(err)
				}
				if n := opens(); (n != 0) != wantSync {
					t.Fatalf("syncs of the state directory = %d, want any: %t", n, wantSync)
				}
			}
		})
	}
}
