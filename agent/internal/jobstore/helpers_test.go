package jobstore

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/provenance"
)

func openMemStoreFs(t *testing.T, fs afero.Fs, path string) *Store {
	t.Helper()
	s, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("openFs: %v", err)
	}
	s.disableSync = true
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// mustCommitted reads s's committed journal boundary, failing the test with
// what when the read fails.
func mustCommitted(t *testing.T, s *Store, what string) CommittedJournalState {
	t.Helper()
	state, err := s.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return state
}

// incrementalTestEvent builds a payload-carrying event of a kind chosen by i, so
// the generated logs exercise every fold and every pointer-bearing field rather
// than a single trivial kind.
func incrementalTestEvent(i int) Event {
	ts := time.Unix(1700000000, int64(i)).UTC()
	jobID := fmt.Sprintf("job_%d", i%7)
	switch i % 6 {
	case 0:
		started := ts
		processStarted := ts
		return Event{
			Kind: EventJobStarted, TS: ts, JobID: jobID, Type: JobShell,
			Task: strings.Repeat("t", i%17), OwnerSessionID: "ses_owner",
			VisibleToSession: "ses_owner", StartedAt: &started, OutputPath: "/tmp/out",
			Background: true, ProcessGroupID: 4242, ProcessStartTime: &processStarted,
			Provenance: &provenance.Causal{
				WatchKeys: []provenance.WatchKey{{WatchID: "w1", WatchGeneration: "g1"}},
				FireKeys:  []provenance.FireKey{{WatchID: "w1", WatchGeneration: "g1", DeliveryID: "d1"}},
			},
		}
	case 1:
		return Event{
			Kind: EventJobNotificationPending, TS: ts, JobID: jobID, TerminalGen: fmt.Sprintf("gen_%d", i),
			Provenance: &provenance.Causal{Chain: []provenance.Entry{{Kind: "job", JobID: jobID}}},
		}
	case 2:
		code := i % 5
		ended := ts
		valid := i%2 == 1
		return Event{
			Kind: EventJobFinished, TS: ts, JobID: jobID, Status: StatusCompleted,
			ExitCode: &code, EndedAt: &ended, OutputBytes: int64(i),
			TerminalGen: fmt.Sprintf("gen_%d", i), StructuredResultValid: &valid,
			StructuredResult: map[string]any{"ok": true, "items": []any{float64(i), "s"}},
			Provenance:       &provenance.Causal{ChainTruncated: true, Chain: []provenance.Entry{{Kind: "job", JobID: jobID}}},
		}
	case 3:
		return Event{
			Kind: EventJobNotificationDelivered, TS: ts, JobID: jobID, TerminalGen: fmt.Sprintf("gen_%d", i),
		}
	case 4:
		return Event{
			Kind: EventWatchRegistered, TS: ts, WatchID: fmt.Sprintf("w_%d", i%3),
			Watch: &WatchEvent{
				Generation: fmt.Sprintf("g%d", i), OwnerSessionID: "ses_owner",
				VisibleSessionID: "ses_owner", Target: "job:1", ConfigHash: "h",
				Condition: "done", Deliveries: i,
				Config: &WatchConfigSnapshot{
					Target: "job:1", Events: []string{"tool", "message"},
					EventFilter:       &WatchEventFilterSnapshot{ToolName: "bash", Status: "ok"},
					ReceiverSessionID: "ses_owner",
				},
			},
		}
	default:
		return Event{
			Kind: EventWatchSendPending, TS: ts,
			WatchSend: &WatchSendState{
				Key:        WatchSendKey{VisibleSessionID: "ses_owner", WatchID: fmt.Sprintf("w_%d", i%3), WatchTarget: "job:1", WatchGeneration: "g1"},
				DeliveryID: fmt.Sprintf("d%d", i), UpdateSeq: uint64(i), Frame: "m",
				CreatedAt: ts, UpdatedAt: ts,
				Provenance: &provenance.Causal{
					Chain:    []provenance.Entry{{Kind: "watch", WatchID: "w1"}},
					FireKeys: []provenance.FireKey{{WatchID: "w1", WatchGeneration: "g1", DeliveryID: "d1"}},
				},
			},
		}
	}
}

// staleStatFs answers every Stat with the metadata the file had when the fs was
// armed, standing in for a mount whose attributes lag behind its data (NFS
// attribute caching being the everyday example). The bytes it hands back on read
// are always current — only the metadata lies.
type staleStatFs struct {
	afero.Fs
	stale os.FileInfo
}

// snapshotFileInfo copies the metadata VALUES out of a FileInfo. afero's
// in-memory FileInfo is a live view of the file it names — its Size() tracks
// later writes — so a stale-metadata fixture has to hold its own copy.
type snapshotFileInfo struct {
	name string
	size int64
	mode os.FileMode
	mod  time.Time
}

func snapshotInfo(info os.FileInfo) os.FileInfo {
	return snapshotFileInfo{name: info.Name(), size: info.Size(), mode: info.Mode(), mod: info.ModTime()}
}

func (i snapshotFileInfo) Name() string       { return i.name }
func (i snapshotFileInfo) Size() int64        { return i.size }
func (i snapshotFileInfo) Mode() os.FileMode  { return i.mode }
func (i snapshotFileInfo) ModTime() time.Time { return i.mod }
func (i snapshotFileInfo) IsDir() bool        { return false }
func (i snapshotFileInfo) Sys() any           { return nil }

func (f *staleStatFs) Stat(name string) (os.FileInfo, error) {
	info, err := f.Fs.Stat(name)
	if err != nil {
		return nil, err
	}
	if f.stale != nil {
		return f.stale, nil
	}
	return info, nil
}

// countingFs counts the bytes a store reads back out of the log, so a test can
// assert on the work a reload does rather than on how long it takes.
type countingFs struct {
	afero.Fs
	bytesRead *int64
}

func (c countingFs) Open(name string) (afero.File, error) {
	f, err := c.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return countingFile{File: f, bytesRead: c.bytesRead}, nil
}

type countingFile struct {
	afero.File
	bytesRead *int64
}

func (c countingFile) Read(p []byte) (int, error) {
	n, err := c.File.Read(p)
	*c.bytesRead += int64(n)
	return n, err
}

func (c countingFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.File.ReadAt(p, off)
	*c.bytesRead += int64(n)
	return n, err
}

func loadOrderedForTest(s *Store) ([]*JobRecord, error) {
	events, err := s.LoadEvents()
	if err != nil {
		return nil, err
	}
	return FoldOrdered(events), nil
}

func writeOutputMetaFile(path string, meta outputMeta) error {
	return writeOutputMetaFileFs(afero.NewOsFs(), path, meta)
}

func writeOutputMetaFileFs(fs afero.Fs, path string, meta outputMeta) error {
	return writeOutputMetaFileFsSync(fs, path, meta, true)
}

// readValidOutputMeta validates final output metadata on the OS filesystem.
// readValidOutputMetaFs carries the injectable seam; this preserves the
// os-backed signature the package's tests already use.
func readValidOutputMeta(path string, outputPath string, retained int64) (outputMeta, bool, error) {
	return readValidOutputMetaFs(afero.NewOsFs(), path, outputPath, retained)
}
