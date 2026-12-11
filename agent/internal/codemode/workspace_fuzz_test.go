package codemode

import (
	"bytes"
	"encoding/json"
	"testing"
)

// FuzzWorkspaceStoreDecode exercises generation/head JSON decoding, blob hash
// and generation ID validation, and in-memory staging/loading round-trips.
func FuzzWorkspaceStoreDecode(f *testing.F) {
	f.Add(
		[]byte(`{"gen_id":"gen_1","snapshot":{"schema_version":1,"bindings":{}}}`),
		[]byte(`{"gen_id":"gen_1"}`),
		"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		"gen_abc123",
	)
	f.Add([]byte(`{}`), []byte(`{}`), "../escape", "../bad")
	f.Add([]byte(`not json`), []byte(`not json`), "", "")

	f.Fuzz(func(t *testing.T, genJSON, headJSON []byte, hashStr, genIDStr string) {
		_ = validateBlobHash(hashStr)
		_ = validateGenerationID(genIDStr)

		var gen generationRecord
		if err := json.Unmarshal(genJSON, &gen); err == nil {
			_ = gen.snapshotBytes()
		}
		var head headRecord
		_ = json.Unmarshal(headJSON, &head)

		store := NewWorkspaceStore("")
		hash, _, err := store.PutBlobStream(bytes.NewReader(genJSON), MaxBlobBytes)
		if err != nil {
			return
		}
		got, err := store.ReadBlob(hash)
		if err != nil {
			t.Fatalf("ReadBlob(%s) failed after PutBlobStream: %v", hash, err)
		}
		if !bytes.Equal(got, genJSON) {
			t.Fatalf("ReadBlob(%s) mismatch: got %d bytes, want %d", hash, len(got), len(genJSON))
		}
		genID, err := store.StageGeneration(headJSON, []string{hash})
		if len(headJSON) > 0 && !json.Valid(headJSON) {
			if err == nil {
				t.Fatalf("StageGeneration accepted invalid JSON %q", headJSON)
			}
			return
		}
		if err != nil {
			t.Fatalf("StageGeneration failed on valid JSON: %v", err)
		}
		loadedSnap, loadedBlobs, err := store.loadGenerationWithBlobs(genID)
		if err != nil {
			t.Fatalf("LoadGeneration(%s) failed: %v", genID, err)
		}
		if !bytes.Equal(loadedSnap, headJSON) || len(loadedBlobs) != 1 || loadedBlobs[0] != hash {
			t.Fatalf("LoadGeneration(%s) mismatch: blobs=%v", genID, loadedBlobs)
		}
	})
}
