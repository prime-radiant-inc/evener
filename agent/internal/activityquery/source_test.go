package activityquery

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestSessionActivityTailAccessPreservesProbePairing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	index := &Index{}
	source := Source{Offset: 4, Tail: []byte("old!")}
	err := index.captureTail(path, &source, 8)
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("tail access=%v", err)
	}
	if data := wire.Data.(appwire.ErrorData); data.RetryDisposition != appwire.RetryDispositionAutomatic {
		t.Fatalf("tail access parked: %+v", wire)
	}
	if source.Offset != 4 || string(source.Tail) != "old!" {
		t.Fatalf("old tail paired with new offset: %+v", source)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("restored"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := index.captureTail(path, &source, 8); err != nil {
		t.Fatal(err)
	}
	if string(source.Tail) != "restored" || index.RawBytes != 8 {
		t.Fatalf("restored tail=%+v bytes=%d", source, index.RawBytes)
	}
}
