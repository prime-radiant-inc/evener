package transcript

import (
	"bytes"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/fuzz/fault"
)

// The first transcript of a new project is found again after a power cut, with
// its header.
func TestNewTranscriptOutlivesAPowerCut(t *testing.T) {
	fs, err := fault.NewPowerLossFs("/state")
	if err != nil {
		t.Fatal(err)
	}
	const path = "/state/projects/one/sessions/s1.transcript.jsonl"
	w, err := NewWriterWithFS(fs, path, Header{SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	written, err := afero.ReadFile(fs, path)
	if err != nil || len(written) == 0 {
		t.Fatalf("transcript = %q, %v", written, err)
	}
	if after, err := afero.ReadFile(fs.AfterPowerLoss()["names lost"], path); err != nil || !bytes.Equal(after, written) {
		t.Fatalf("after the cut the transcript = %q, %v; want %q", after, err, written)
	}
}
