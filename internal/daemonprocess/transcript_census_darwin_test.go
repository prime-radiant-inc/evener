package daemonprocess

import (
	"debug/macho"
	"os"
	"testing"
)

func TestTranscriptCensusImageUUID(t *testing.T) {
	child, _ := startNativeChild(t, "locked")
	id, err := transcriptRunningID(child.PID)
	if err != nil || id == (transcriptImageID{}) {
		t.Fatalf("missing main image UUID: %v", err)
	}
	if self, err := transcriptRunningID(os.Getpid()); err != nil || self != id {
		t.Fatalf("self and child image UUIDs differ: %v", err)
	}
	file, err := transcriptOpenImage(child.PID, id)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	image, err := macho.NewFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !transcriptUUIDMatches(image, id) {
		t.Fatal("mismatched UUID for unchanged image")
	}
	// Use a real, unrelated non-Go image. The wrong UUID must veto exclusion
	// even though the opened path itself is a valid native executable.
	f, err := os.Open("/bin/cat")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if transcriptClassify(f, id) != transcriptUnknown {
		t.Fatal("accepted a replaced executable path")
	}
}
