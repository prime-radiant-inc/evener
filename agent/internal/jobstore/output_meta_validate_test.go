package jobstore

import (
	"errors"
	"os"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/fuzz/fault"
)

// An unanchored sidecar that describes only a prefix of the log is trusted only
// when its checksum matches that prefix; otherwise the log is not the one the
// sidecar was written for.

const validatedLog = "0123456789"

func logWithSidecar(t *testing.T, meta outputMeta) (afero.Fs, string, string) {
	t.Helper()
	fs := afero.NewMemMapFs()
	const outPath = "job.out"
	if err := afero.WriteFile(fs, outPath, []byte(validatedLog), 0o644); err != nil {
		t.Fatalf("seed output: %v", err)
	}
	if err := writeOutputMetaFileFs(fs, outputMetaPath(outPath), meta); err != nil {
		t.Fatalf("seed sidecar: %v", err)
	}
	return fs, outPath, outputMetaPath(outPath)
}

func TestReadValidOutputMetaRejectsPrefixWithWrongChecksum(t *testing.T) {
	fs, outPath, metaPath := logWithSidecar(t, outputMeta{TotalBytes: 4, RetainedSHA256: outputBytesSHA256([]byte("0123x"))})
	meta, ok, err := readValidOutputMetaFs(fs, metaPath, outPath, int64(len(validatedLog)))
	if err == nil || ok {
		t.Fatalf("readValidOutputMetaFs = %+v, %v, %v; want a rejection", meta, ok, err)
	}
}

func TestReadValidOutputMetaSurfacesMissingOutput(t *testing.T) {
	fs, outPath, metaPath := logWithSidecar(t, outputMeta{TotalBytes: 4, RetainedSHA256: outputBytesSHA256([]byte("0123"))})
	if err := fs.Remove(outPath); err != nil {
		t.Fatalf("remove output: %v", err)
	}
	if _, ok, err := readValidOutputMetaFs(fs, metaPath, outPath, int64(len(validatedLog))); ok || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readValidOutputMetaFs without its output = %v, %v; want os.ErrNotExist", ok, err)
	}
}

// A sidecar for a prefix of the log is checked against that prefix and then
// adopted for the whole log, which reads the file twice. The operations of the
// call, in order: open the sidecar and read it (two reads), open and read the
// output for the prefix checksum, open and read the output again for the whole.
func TestReadValidOutputMetaSurfacesFaultAtEachStep(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   int
	}{
		{"open the sidecar", 0},
		{"read the sidecar", 1},
		{"read the end of the sidecar", 2},
		{"open for the prefix checksum", 3},
		{"read for the prefix checksum", 4},
		{"open for the whole-log checksum", 5},
		{"read for the whole-log checksum", 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, outPath, metaPath := logWithSidecar(t, outputMeta{TotalBytes: 4, RetainedSHA256: outputBytesSHA256([]byte("0123"))})
			fs := fault.FS(base, planFaultAt(tc.op))
			if _, ok, err := readValidOutputMetaFs(fs, metaPath, outPath, int64(len(validatedLog))); ok || !errors.Is(err, fault.ErrInjected) {
				t.Fatalf("readValidOutputMetaFs with op %d faulted = %v, %v; want the injected error", tc.op, ok, err)
			}
		})
	}
	t.Run("no fault", func(t *testing.T) {
		base, outPath, metaPath := logWithSidecar(t, outputMeta{TotalBytes: 4, RetainedSHA256: outputBytesSHA256([]byte("0123"))})
		fs := fault.FS(base, planFaultAt(63))
		meta, ok, err := readValidOutputMetaFs(fs, metaPath, outPath, int64(len(validatedLog)))
		if err != nil || !ok || meta.TotalBytes != int64(len(validatedLog)) {
			t.Fatalf("readValidOutputMetaFs = %+v, %v, %v; want the sidecar adopted for the whole log", meta, ok, err)
		}
	})
}
