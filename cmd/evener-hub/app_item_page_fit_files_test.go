package hub

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestTranscriptWindowItemFilesCountAsBody(t *testing.T) {
	t.Parallel()
	item := appwire.ThreadItem{
		Type: "user",
		Files: []appwire.AttachedFile{{
			Name:      "notes.txt",
			MediaType: "text/plain",
			SHA:       "sha256:abc",
			Size:      5,
		}},
	}
	if !transcriptWindowItemHasBody(item) {
		t.Fatal("transcriptWindowItemHasBody said a file-only item has no body")
	}
	if got := transcriptWindowItemBodyBytes(item); got == 0 {
		t.Fatal("transcriptWindowItemBodyBytes counted no bytes for an item carrying files")
	}
	bounded := transcriptWindowBodylessItem(item, 42)
	if bounded.Files != nil {
		t.Fatalf("transcriptWindowBodylessItem kept files: %+v", bounded.Files)
	}
	if bounded.TruncatedBytes != 42 {
		t.Fatalf("TruncatedBytes = %d, want 42", bounded.TruncatedBytes)
	}
}
