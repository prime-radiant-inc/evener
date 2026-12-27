package jobstore

import (
	"errors"
	"os"
	"testing"

	"github.com/spf13/afero"
)

// readValidPendingOutputMeta reconciles a crash mid-prune. The prefix-recovery
// branch (metaRetained < retained) has a chain of consistency checks against a
// crafted output file, a pending journal, and the older final metadata. These
// tests drive each rejection arm with deliberately inconsistent sidecars, and
// drive the filesystem-read error arms with the fault seam.

// w3subSeedPendingScenario writes the canonical valid prefix-recovery triple
// used by TestW2Tail_readValidPendingOutputMeta_DeepReconcile:
//
//	output   = "0123456789" (retained 10)
//	pending  = {Total 20, RetainedStart 14}  -> metaRetained 6, prefixLen 4
//	final    = {Total 14, RetainedStart 10}  -> finalRetained 4
func w3subSeedPendingScenario(t *testing.T, fs afero.Fs) (outPath, pendingPath, finalPath string) {
	t.Helper()
	outPath = "job.out"
	if err := afero.WriteFile(fs, outPath, []byte("0123456789"), 0o644); err != nil {
		t.Fatalf("seed output: %v", err)
	}
	pendingPath = outputPendingMetaPath(outputMetaPath(outPath))
	finalPath = outputMetaPath(outPath)
	if err := writeOutputMetaFileFs(fs, pendingPath, outputMeta{
		TotalBytes: 20, RetainedStart: 14, RetainedSHA256: outputBytesSHA256([]byte("456789")),
	}); err != nil {
		t.Fatalf("seed pending: %v", err)
	}
	if err := writeOutputMetaFileFs(fs, finalPath, outputMeta{
		TotalBytes: 14, RetainedStart: 10, RetainedSHA256: outputBytesSHA256([]byte("0123")),
	}); err != nil {
		t.Fatalf("seed final: %v", err)
	}
	return outPath, pendingPath, finalPath
}

// The consistency-rejection arms: each mutates one sidecar of the otherwise
// valid prefix-recovery triple and asserts the read is rejected with an error.
func TestReadValidPendingOutputMetaRejectsInconsistentMetadata(t *testing.T) {
	tests := []struct {
		name     string
		retained int64
		mutate   func(t *testing.T, fs afero.Fs, pendingPath, finalPath string)
	}{
		{
			name: "pending retained bytes invalid", retained: 10,
			mutate: func(t *testing.T, fs afero.Fs, pendingPath, _ string) {
				// TotalBytes < RetainedStart -> outputMetaRetainedBytes error.
				w2tailWriteMeta(t, fs, pendingPath, outputMeta{TotalBytes: 5, RetainedStart: 20})
			},
		},
		{
			name: "suffix sha mismatch", retained: 10,
			mutate: func(t *testing.T, fs afero.Fs, pendingPath, _ string) {
				// metaRetained<retained but the retained tail hash is wrong.
				w2tailWriteMeta(t, fs, pendingPath, outputMeta{TotalBytes: 20, RetainedStart: 14, RetainedSHA256: "deadbeef"})
			},
		},
		{
			name: "final meta corrupt", retained: 10,
			mutate: func(t *testing.T, fs afero.Fs, _, finalPath string) {
				// Final metadata is unparseable JSON.
				if err := afero.WriteFile(fs, finalPath, []byte("{not json"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "final meta missing", retained: 10,
			mutate: func(t *testing.T, fs afero.Fs, _, finalPath string) {
				// A valid pending prefix but no final journal to reconcile against.
				if err := fs.Remove(finalPath); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "final retained bytes invalid", retained: 10,
			mutate: func(t *testing.T, fs afero.Fs, _, finalPath string) {
				// Final TotalBytes < RetainedStart -> outputMetaRetainedBytes error.
				w2tailWriteMeta(t, fs, finalPath, outputMeta{TotalBytes: 2, RetainedStart: 10})
			},
		},
		{
			name: "final invariant mismatch", retained: 10,
			mutate: func(t *testing.T, fs afero.Fs, _, finalPath string) {
				// Final RetainedStart no longer lines up with pending's prefix.
				w2tailWriteMeta(t, fs, finalPath, outputMeta{TotalBytes: 14, RetainedStart: 5, RetainedSHA256: outputBytesSHA256([]byte("0123"))})
			},
		},
		{
			name: "metaRetained exceeds retained", retained: 5,
			mutate: func(t *testing.T, fs afero.Fs, pendingPath, finalPath string) {
				// metaRetained > retained falls to the equal-check mismatch arm.
				if err := afero.WriteFile(fs, "job.out", []byte("hello"), 0o644); err != nil {
					t.Fatal(err)
				}
				w2tailWriteMeta(t, fs, pendingPath, outputMeta{TotalBytes: 10, RetainedStart: 2})
				if err := fs.Remove(finalPath); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			outPath, pendingPath, finalPath := w3subSeedPendingScenario(t, fs)
			tt.mutate(t, fs, pendingPath, finalPath)
			if _, _, err := readValidPendingOutputMeta(fs, pendingPath, finalPath, outPath, tt.retained); err == nil {
				t.Fatalf("expected rejection")
			}
		})
	}
}

func TestReadValidPendingOutputMeta(t *testing.T) {
	const (
		helloHash = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
		lloHash   = "13d896353557f29e6c8aac4bde65c743f4206df820ff8328ae567f924189d339"
		fullHash  = "84d89877f0d4041efb6bf91a16f0248f2fd573e6af05c19f96bedb9f882f7882"
	)
	tests := []struct {
		name               string
		retained           int64
		seed               func(t *testing.T, fs afero.Fs) (outPath, pendingPath, finalPath string)
		wantOK             bool
		wantTotalBytes     int64
		wantRetainedStart  int64
		wantRetainedSHA256 string
	}{
		{
			name: "pending retained bytes invalid is rejected", retained: 10,
			seed: func(t *testing.T, fs afero.Fs) (string, string, string) {
				outPath, pendingPath, finalPath := w3subSeedPendingScenario(t, fs)
				// TotalBytes < RetainedStart -> outputMetaRetainedBytes error.
				w2tailWriteMeta(t, fs, pendingPath, outputMeta{TotalBytes: 5, RetainedStart: 20})
				return outPath, pendingPath, finalPath
			},
		},
		{
			name: "pending suffix sha mismatch is rejected", retained: 10,
			seed: func(t *testing.T, fs afero.Fs) (string, string, string) {
				outPath, pendingPath, finalPath := w3subSeedPendingScenario(t, fs)
				// metaRetained<retained but the retained tail hash is wrong.
				w2tailWriteMeta(t, fs, pendingPath, outputMeta{TotalBytes: 20, RetainedStart: 14, RetainedSHA256: "deadbeef"})
				return outPath, pendingPath, finalPath
			},
		},
		{
			name: "final metadata corrupt is rejected", retained: 10,
			seed: func(t *testing.T, fs afero.Fs) (string, string, string) {
				outPath, pendingPath, finalPath := w3subSeedPendingScenario(t, fs)
				// Final metadata is unparseable JSON.
				if err := afero.WriteFile(fs, finalPath, []byte("{not json"), 0o644); err != nil {
					t.Fatal(err)
				}
				return outPath, pendingPath, finalPath
			},
		},
		{
			name: "final metadata missing is rejected", retained: 10,
			seed: func(t *testing.T, fs afero.Fs) (string, string, string) {
				outPath, pendingPath, finalPath := w3subSeedPendingScenario(t, fs)
				// A valid pending prefix but no final journal to reconcile against.
				if err := fs.Remove(finalPath); err != nil {
					t.Fatal(err)
				}
				return outPath, pendingPath, finalPath
			},
		},
		{
			name: "final retained bytes invalid is rejected", retained: 10,
			seed: func(t *testing.T, fs afero.Fs) (string, string, string) {
				outPath, pendingPath, finalPath := w3subSeedPendingScenario(t, fs)
				// Final TotalBytes < RetainedStart -> outputMetaRetainedBytes error.
				w2tailWriteMeta(t, fs, finalPath, outputMeta{TotalBytes: 2, RetainedStart: 10})
				return outPath, pendingPath, finalPath
			},
		},
		{
			name: "final invariant mismatch is rejected", retained: 10,
			seed: func(t *testing.T, fs afero.Fs) (string, string, string) {
				outPath, pendingPath, finalPath := w3subSeedPendingScenario(t, fs)
				// Final RetainedStart no longer lines up with pending's prefix.
				w2tailWriteMeta(t, fs, finalPath, outputMeta{TotalBytes: 14, RetainedStart: 5, RetainedSHA256: outputBytesSHA256([]byte("0123"))})
				return outPath, pendingPath, finalPath
			},
		},
		{
			name: "pending retained bytes exceed retained output is rejected", retained: 5,
			seed: func(t *testing.T, fs afero.Fs) (string, string, string) {
				outPath, pendingPath, finalPath := w3subSeedPendingScenario(t, fs)
				// metaRetained > retained falls to the equal-check mismatch arm.
				if err := afero.WriteFile(fs, "job.out", []byte("hello"), 0o644); err != nil {
					t.Fatal(err)
				}
				w2tailWriteMeta(t, fs, pendingPath, outputMeta{TotalBytes: 10, RetainedStart: 2})
				if err := fs.Remove(finalPath); err != nil {
					t.Fatal(err)
				}
				return outPath, pendingPath, finalPath
			},
		},
		{
			name: "pending prefix reconciles over older final metadata", retained: 10,
			// See package output.go: metaRetained=6, prefixLen=4.
			// pending: TotalBytes=20, RetainedStart=14, tail = output[4:10] "456789".
			// final (older): TotalBytes=14, RetainedStart=10, prefix = output[0:4] "0123".
			seed:               w3subSeedPendingScenario,
			wantOK:             true,
			wantTotalBytes:     20,
			wantRetainedStart:  10,
			wantRetainedSHA256: fullHash,
		},
		{
			name: "exact pending metadata is accepted", retained: 5,
			seed: func(t *testing.T, fs afero.Fs) (string, string, string) {
				outPath := "j.out"
				if err := afero.WriteFile(fs, outPath, []byte("hello"), 0o644); err != nil {
					t.Fatal(err)
				}
				pendingPath := outputPendingMetaPath(outputMetaPath(outPath))
				finalPath := outputMetaPath(outPath)
				// Exact happy path.
				w2tailWriteMeta(t, fs, pendingPath, outputMeta{TotalBytes: 5, RetainedStart: 0, RetainedSHA256: helloHash})
				return outPath, pendingPath, finalPath
			},
			wantOK:             true,
			wantTotalBytes:     5,
			wantRetainedStart:  0,
			wantRetainedSHA256: helloHash,
		},
		{
			name: "equal-size pending sha mismatch is rejected", retained: 5,
			seed: func(t *testing.T, fs afero.Fs) (string, string, string) {
				outPath := "j.out"
				if err := afero.WriteFile(fs, outPath, []byte("hello"), 0o644); err != nil {
					t.Fatal(err)
				}
				pendingPath := outputPendingMetaPath(outputMetaPath(outPath))
				finalPath := outputMetaPath(outPath)
				// SHA mismatch.
				w2tailWriteMeta(t, fs, pendingPath, outputMeta{TotalBytes: 5, RetainedStart: 0, RetainedSHA256: "nope"})
				return outPath, pendingPath, finalPath
			},
		},
		{
			name: "short pending total with missing final metadata is rejected", retained: 5,
			seed: func(t *testing.T, fs afero.Fs) (string, string, string) {
				outPath := "j.out"
				if err := afero.WriteFile(fs, outPath, []byte("hello"), 0o644); err != nil {
					t.Fatal(err)
				}
				pendingPath := outputPendingMetaPath(outputMetaPath(outPath))
				finalPath := outputMetaPath(outPath)
				// Suffix mismatch on the metaRetained<retained arm (final meta missing).
				w2tailWriteMeta(t, fs, pendingPath, outputMeta{TotalBytes: 3, RetainedStart: 0, RetainedSHA256: lloHash})
				return outPath, pendingPath, finalPath
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			outPath, pendingPath, finalPath := tt.seed(t, fs)
			meta, ok, err := readValidPendingOutputMeta(fs, pendingPath, finalPath, outPath, tt.retained)
			if (err == nil) != tt.wantOK {
				t.Fatalf("readValidPendingOutputMeta error = %v, want accepted=%v", err, tt.wantOK)
			}
			if ok != tt.wantOK {
				t.Fatalf("readValidPendingOutputMeta ok = %v, want %v", ok, tt.wantOK)
			}
			if meta.TotalBytes != tt.wantTotalBytes || meta.RetainedStart != tt.wantRetainedStart || meta.RetainedSHA256 != tt.wantRetainedSHA256 {
				t.Fatalf("readValidPendingOutputMeta meta = %+v, want TotalBytes=%d RetainedStart=%d RetainedSHA256=%s", meta, tt.wantTotalBytes, tt.wantRetainedStart, tt.wantRetainedSHA256)
			}
		})
	}
}

// The filesystem-read error arms: sweep the fault seam over the valid
// prefix-recovery scenario so that each output-file open/seek/read faults once,
// proving the suffix/prefix/full-file hash error arms surface the injected
// fault.
func TestW3Sub_ReadValidPendingMeta_HashReadFaultArms(t *testing.T) {
	errs := faultSweep(t, 48,
		func(base afero.Fs) {
			w3subSeedPendingScenario(t, base)
		},
		func(fs afero.Fs) error {
			outPath := "job.out"
			_, _, err := readValidPendingOutputMeta(fs,
				outputPendingMetaPath(outputMetaPath(outPath)), outputMetaPath(outPath), outPath, 10)
			return err
		},
	)
	assertArmReached(t, errs, "jobstore: open output for metadata hash")
	assertArmReached(t, errs, "jobstore: seek output for metadata hash")
	assertArmReached(t, errs, "jobstore: hash output metadata")
}

// The equal-branch full-file hash open faults through the seam.
func TestW3Sub_ReadValidPendingMeta_ExactHashFaultArm(t *testing.T) {
	errs := faultSweep(t, 24,
		func(base afero.Fs) {
			if err := afero.WriteFile(base, "j.out", []byte("hello"), 0o644); err != nil {
				t.Fatalf("seed output: %v", err)
			}
			if err := writeOutputMetaFileFs(base, outputPendingMetaPath(outputMetaPath("j.out")),
				outputMeta{TotalBytes: 5, RetainedStart: 0, RetainedSHA256: outputBytesSHA256([]byte("hello"))}); err != nil {
				t.Fatalf("seed pending: %v", err)
			}
		},
		func(fs afero.Fs) error {
			_, _, err := readValidPendingOutputMeta(fs,
				outputPendingMetaPath(outputMetaPath("j.out")), outputMetaPath("j.out"), "j.out", 5)
			return err
		},
	)
	assertArmReached(t, errs, "jobstore: open output for metadata hash")
}

// writeOutputMetaFileFs guards its tmp-file Write against a short write and its
// Close against an error; the fault seam (fuzz/fault) never short-writes and
// does not intercept Close, so those two durable-write arms need a purpose-built
// filesystem double that fails exactly those File operations. closeErr and
// statErr are the errors every file it hands out returns from Close and Stat.
type badWriteFs struct {
	afero.Fs
	shortWrite bool
	closeErr   error
	statErr    error
}

func (b badWriteFs) Open(name string) (afero.File, error) {
	f, err := b.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return &badWriteFile{File: f, shortWrite: b.shortWrite, closeErr: b.closeErr, statErr: b.statErr}, nil
}

func (b badWriteFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := b.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &badWriteFile{File: f, shortWrite: b.shortWrite, closeErr: b.closeErr, statErr: b.statErr}, nil
}

type badWriteFile struct {
	afero.File
	shortWrite bool
	closeErr   error
	statErr    error
}

func (b *badWriteFile) Stat() (os.FileInfo, error) {
	if b.statErr != nil {
		return nil, b.statErr
	}
	return b.File.Stat()
}

func (b *badWriteFile) Write(p []byte) (int, error) {
	if b.shortWrite && len(p) > 0 {
		// Write one fewer byte and report the short count without an error, so
		// writeOutputMetaFileFs takes its n != len(b) arm rather than its err arm.
		n, err := b.File.Write(p[:len(p)-1])
		if err != nil {
			return n, err
		}
		return n, nil
	}
	return b.File.Write(p)
}

func (b *badWriteFile) Close() error {
	_ = b.File.Close()
	return b.closeErr
}

func TestW3Sub_WriteOutputMetaFileFs_ShortWriteAndCloseArms(t *testing.T) {
	t.Run("short write", func(t *testing.T) {
		fs := badWriteFs{Fs: afero.NewMemMapFs(), shortWrite: true}
		if err := writeOutputMetaFileFs(fs, "meta.json", outputMeta{TotalBytes: 1}); err == nil {
			t.Fatalf("expected short-write error")
		}
	})
	t.Run("close error", func(t *testing.T) {
		fs := badWriteFs{Fs: afero.NewMemMapFs(), closeErr: errors.New("injected close error")}
		if err := writeOutputMetaFileFs(fs, "meta.json", outputMeta{TotalBytes: 1}); err == nil {
			t.Fatalf("expected close error")
		}
	})
}
