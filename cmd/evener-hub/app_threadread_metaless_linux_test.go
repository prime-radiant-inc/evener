package hub

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

// watchReads reports, for each call of the returned function, whether any of
// the directories was listed or had a file opened since the last one.
func watchReads(t *testing.T, dirs ...string) func() (listed, opened bool) {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	for _, dir := range dirs {
		if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_ACCESS|unix.IN_OPEN); err != nil {
			t.Fatal(err)
		}
	}
	return func() (listed, opened bool) {
		buf := make([]byte, 64<<10)
		for {
			n, err := unix.Read(fd, buf)
			if errors.Is(err, unix.EAGAIN) {
				return listed, opened
			}
			if err != nil {
				t.Fatal(err)
			}
			for at := 0; at < n; {
				// struct inotify_event: wd, mask, cookie and the name's length.
				mask := uint32(buf[at+4]) | uint32(buf[at+5])<<8 | uint32(buf[at+6])<<16 | uint32(buf[at+7])<<24
				size := int(buf[at+12]) | int(buf[at+13])<<8
				isDir := mask&unix.IN_ISDIR != 0
				listed = listed || isDir && mask&unix.IN_ACCESS != 0
				opened = opened || !isDir && mask&unix.IN_OPEN != 0
				at += unix.SizeofInotifyEvent + size
			}
		}
	}
}

func TestDerivedDelegateMissIsCheap(t *testing.T) {
	s := seedSavedDelegates(t)
	// A name that is no session id has every file a delegate would need.
	invalid := "not-a-session"
	s.writeDelegate(t, s.stateDir, invalid, s.rootID)
	s.damage(t, "missing", s.childID, invalid)
	s.writeJournal(t, s.childID, invalid)
	cfg := s.config(t)
	reads := watchReads(t, filepath.Join(s.root, "projects"), s.stateDir, schema.SessionsDir(s.stateDir))

	if _, err := os.ReadDir(schema.SessionsDir(s.stateDir)); err != nil {
		t.Fatal(err)
	}
	if listed, _ := reads(); !listed {
		t.Skip("this file system reports no directory reads")
	}
	unknown := identifier.MustNewSessionID()
	for range 3 {
		for _, id := range []string{unknown, invalid, "../" + s.childID} {
			if _, ok := derivedEntryForRead(t.Context(), cfg, appwire.ThreadReadParams{ThreadID: id}); ok {
				t.Errorf("%q was derived", id)
			}
			if listed, opened := reads(); listed || opened {
				t.Errorf("a miss for %q listed a folder (%v) or opened a file (%v)", id, listed, opened)
			}
		}
	}
	if _, ok := derivedEntryForRead(t.Context(), cfg, appwire.ThreadReadParams{ThreadID: s.childID}); !ok {
		t.Error("the delegate beside the misses was not derived")
	}
	if listed, opened := reads(); listed || !opened {
		t.Errorf("deriving the delegate listed a folder (%v), opened its files (%v)", listed, opened)
	}
}
