//go:build unix

package agent

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
)

// TestProcessInput_NonRegularAttachmentEntry_NotFollowed pins the entry shape
// the promotion gate must refuse without opening: a FIFO at the sanitized
// attachment name must neither block the turn (os.Open of a FIFO read-only
// blocks until a writer appears) nor be written through. The bytes land at the
// SHA fallback instead. The guard timer bounds the test, not the production
// path: with the no-follow check the refusal is immediate; without it, the open
// blocks.
func TestProcessInput_NonRegularAttachmentEntry_NotFollowed(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	png := validPNGFixture(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}

	uploadsDir := expectedUploadsDir(t, sess)
	if err := os.MkdirAll(uploadsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll uploads: %v", err)
	}
	primary := filepath.Join(uploadsDir, "shot.png")
	if err := syscall.Mkfifo(primary, 0o600); err != nil {
		t.Fatalf("plant fifo: %v", err)
	}

	type inputResult struct {
		err error
	}
	done := make(chan inputResult, 1)
	go func() {
		_, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img})
		done <- inputResult{err: err}
	}()
	// TRIPWIRE: bounds the missing-refusal case only — with the no-follow gate
	// the refusal is immediate and this case never selects; without it the open
	// blocks, and the test must fail fast rather than hang.
	timeout := time.After(10 * time.Second)
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("ProcessInput: %v", res.err)
		}
	case <-timeout:
		t.Fatal("ProcessInput did not refuse the non-regular entry promptly (it blocked opening it)")
	}

	if info, err := os.Lstat(primary); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("the planted FIFO at %q was replaced: err=%v", primary, err)
	}
	wantPath := collisionPathFor(t, uploadsDir, "shot.png", png)
	if got, err := os.ReadFile(wantPath); err != nil || !bytes.Equal(got, png) {
		t.Fatalf("attachment bytes not materialized at the SHA fallback %s: %v", wantPath, err)
	}
	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	note, ok := findSystemNotificationPart(turn.Message)
	if !ok || !strings.Contains(note, wantPath) {
		t.Errorf("the SHA fallback path must be announced: note=%q want path %q", note, wantPath)
	}
}
