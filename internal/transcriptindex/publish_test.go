package transcriptindex

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/testswap"
)

// The CURRENT pointer is published beside the builds in the sidecar
// directory; a symlink planted at a predictable temp name there must not
// redirect the write.
func TestOpenDoesNotFollowSymlinkPlantedAtPointerTempName(t *testing.T) {
	path := writeFixture(t, fixture{name: "fresh", header: everything().header, lines: []fixtureLine{entryLine(user("hello"))}})
	dir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, currentFileName+".tmp")); err != nil {
		t.Fatal(err)
	}

	x := openIndex(t, path, dir)
	catchUp(t, x)

	if got, err := os.ReadFile(victim); err != nil || string(got) != "untouched" {
		t.Fatalf("symlink target = %q, %v; want untouched", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, currentFileName)); err != nil {
		t.Fatalf("CURRENT not published: %v", err)
	}
}

func historyGenerations(t *testing.T) (string, string) {
	t.Helper()
	write := func(id string) string {
		return writeFixture(t, fixture{header: commTestHeader(), lines: []fixtureLine{
			entryLine(opens(id, schema.TurnSpanExecution, at(user(id), 1))),
		}})
	}
	path, replacement := write("A"), write("B")
	matchHistoryTimes(t, path, replacement)
	return path, replacement
}

func matchHistoryTimes(t *testing.T, path, replacement string) {
	t.Helper()
	old, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, old.ModTime(), old.ModTime()); err != nil {
		t.Fatal(err)
	}
	next, err := os.Stat(replacement)
	if err != nil {
		t.Fatal(err)
	}
	if old.Size() != next.Size() || !old.ModTime().Equal(next.ModTime()) || apptranscript.FileIdentity(old) == apptranscript.FileIdentity(next) {
		t.Fatal("need distinct history files with equal lengths and modification times")
	}
}

func TestExtensionRejectsReplacedHistoryBeforeCommittingMeta(t *testing.T) {
	path, replacement := historyGenerations(t)
	dir := t.TempDir()
	owner := openWithoutCatchUp(t, path, dir)
	if err := owner.CatchUpTo(int64(len(encodeHeader(t, commTestHeader())))); err != nil {
		t.Fatal(err)
	}
	reader := openRefusing(t, path, dir)
	testswap.Swap(t, &testKillAfterRecordWrites, func() error {
		return os.Rename(replacement, path)
	})
	err := reader.CatchUp()
	after, readErr := owner.readMeta()
	if readErr != nil || after.Length != owner.meta.Length {
		t.Errorf("committed coverage = %d, %v; want %d", after.Length, readErr, owner.meta.Length)
	}
	requireRefusal(t, err, 0)
}

func TestFallbackRebuildDoesNotCarryIncarnationAcrossReplacement(t *testing.T) {
	fx := orphansFixture()
	x, path, _, rest := openSeededHeader(t, fx, len(fx.lines)-1)
	appendBytes(t, path, rest[0])
	replacement := writeFixture(t, fx)
	matchHistoryTimes(t, path, replacement)
	held := x.meta
	// The last result requires a full build. Replace the file with an
	// identical copy once the incremental scan is reading that result.
	x.transcript = readRecorder{real: x.transcript, note: func(off, _ int64) {
		if off == held.Length {
			if err := os.Rename(replacement, path); err != nil {
				t.Fatal(err)
			}
		}
	}}
	catchUp(t, x)
	if x.meta.FileIdentity == held.FileIdentity || x.meta.Incarnation == held.Incarnation {
		t.Fatalf("reopened history: file %q -> %q, incarnation %q -> %q", held.FileIdentity, x.meta.FileIdentity, held.Incarnation, x.meta.Incarnation)
	}
}

type publishOnSync struct {
	recordFile
	publish func() error
}

func (f publishOnSync) Sync() error {
	if err := f.recordFile.Sync(); err != nil {
		return err
	}
	return f.publish()
}

func TestLateRebuildCannotDisplaceCurrentHistory(t *testing.T) {
	path, replacement := historyGenerations(t)
	x := openIndex(t, path, t.TempDir())
	next := openIndex(t, replacement, t.TempDir())
	// Hand off a complete build while the old rebuild syncs its records,
	// after its private meta is written but before it can move CURRENT.
	testswap.Swap(t, &testKillAfterRecordWrites, func() error {
		x.items.file = publishOnSync{x.items.file, func() error {
			if err := os.Rename(replacement, path); err != nil {
				return err
			}
			if err := os.Rename(filepath.Join(next.dir, next.build), filepath.Join(x.dir, next.build)); err != nil {
				return err
			}
			return os.Rename(filepath.Join(next.dir, currentFileName), filepath.Join(x.dir, currentFileName))
		}}
		return nil
	})
	if err := x.Rebuild(x.meta.Length); !errors.Is(err, errAnotherFile) {
		t.Errorf("late rebuild returned %v, want errAnotherFile", err)
	}
	if got := filepath.Base(liveBuild(t, x.dir)); got != next.build {
		t.Fatalf("late rebuild installed %s over %s", got, next.build)
	}
	window, err := x.Latest(1)
	if err != nil || window.Incarnation != next.meta.Incarnation || window.LatestExecutionTurnID != "B" {
		t.Fatalf("read after handoff: incarnation=%q, turn=%q, err=%v", window.Incarnation, window.LatestExecutionTurnID, err)
	}
}

func TestRetainedSnapshotFinishesBeforeNextReadUsesCurrentHistory(t *testing.T) {
	path, replacement := historyGenerations(t)
	x := openIndex(t, path, t.TempDir())
	held := appwire.SnapshotIdentity{Incarnation: x.meta.Incarnation, Length: x.meta.Length}
	err := x.ReadAt(held.Length, func(s *Snapshot) error {
		if err := os.Rename(replacement, path); err != nil {
			return err
		}
		window, err := s.Latest(1)
		if window.Incarnation != held.Incarnation || window.LatestExecutionTurnID != "A" {
			t.Errorf("retained read: incarnation=%q, turn=%q", window.Incarnation, window.LatestExecutionTurnID)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	window, changes, err := x.LatestSince(1, held)
	if err != nil || window.LatestExecutionTurnID != "B" || window.Incarnation == held.Incarnation || changes != nil {
		t.Fatalf("next read: incarnation=%q, turn=%q, changes=%v, err=%v", window.Incarnation, window.LatestExecutionTurnID, changes, err)
	}
}
