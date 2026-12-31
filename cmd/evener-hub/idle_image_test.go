package hub

import (
	"bytes"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestIdleTranscriptImage(t *testing.T) {
	t.Parallel()
	data := []byte("image-data")
	msg := llm.User("image")
	msg.Content = append(msg.Content, llm.ContentPart{Kind: llm.ContentImage, Image: &llm.ImageData{Data: data, MediaType: "image/png"}})
	path, plain := transcripttest.SeedIdle(t, t.TempDir(), "image", schema.NewTurn(schema.TurnUserInput, msg))
	if stamp, ok := (&transcriptIndexRepairRegistry{}).statLocked(path); !ok || stamp.Size != int64(len(plain)) {
		t.Errorf("repair stamp size: %d, want %d", stamp.Size, len(plain))
	}
	got, mediaType, found, err := findImageInTranscript(path, imageSha(data))
	if err != nil || !found || !bytes.Equal(got, data) || mediaType != "image/png" {
		t.Errorf("image: %v, %s, %d bytes: %v", found, mediaType, len(got), err)
	}
}
