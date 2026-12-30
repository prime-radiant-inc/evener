//go:build evenerfuzz

package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/llm"
)

// FuzzSessionQueueLifecycleProgram drives the small state machines surrounding
// queued input, steering, follow-ups, interrupt draining, and job-notification
// retry scheduling. The target is deliberately single-threaded and uses a fake
// clock so replay never depends on provider, network, or wall-clock behavior.
// An expected queue of ids and texts is compared with the session's queue after
// every operation, so a reordering or a lost entry fails the input itself.
func FuzzSessionQueueLifecycleProgram(f *testing.F) {
	// A program byte is op + 16*variant. The variant picks the text (variant%6)
	// and image count (variant/6%3), so 32 is an "alpha" enqueue, 48 "beta" and
	// 80 "delta"; op 2 pushes an entry onto the queue head and op 3 pops it.
	for _, seed := range [][]byte{
		{},
		{1},
		{2},
		{3},
		{4},
		{5},
		{6},
		{7},
		{0, 1, 2, 3, 4, 5, 6, 7},
		{8, 9, 10, 11, 12, 13, 15, 14},
		{32, 48, 80, 3, 3, 3},
		{32, 48, 3, 2, 3, 3, 3},
		{32, 48, 6, 3, 14, 3, 32},
		{0, 1, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31},
		{102, 119, 204, 205, 206, 207, 208, 209, 210, 211, 212, 213, 214, 215, 216, 217, 218, 219, 220},
		{112, 3}, // blank text with an image: the queue holds the image and no text
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		first := qlifRunProgram(t, data)
		second := qlifRunProgram(t, data)
		if first != second {
			t.Fatalf("non-deterministic replay:\nfirst:  %s\nsecond: %s", first, second)
		}
		qlifCheckDrainContext(t, data)
	})
}

func qlifRunProgram(t *testing.T, data []byte) string {
	t.Helper()
	clk := agenttest.NewFakeClock()
	s := newSession(t, withConfig(SessionConfig{clock: clk}))
	if len(data) == 0 {
		data = []byte{0}
	}
	if len(data) > 32 {
		data = data[:32]
	}
	var trace strings.Builder
	notifyCount := 0
	s.SetNotifyFunc(func() { notifyCount++ })
	var want []qlifQueueEntry
	closed := false
	var claimed []queuedInput

	for _, raw := range data {
		op := int(raw) % 16
		variant := int(raw) / 16
		imageCount := (variant / 6) % 3
		text := []string{"", "  ", "alpha", "beta\nrest", "gamma\r", "delta"}[variant%6]
		switch op {
		case 0, 1: // enqueue, including the image-only and blank-text branches
			// Whether a closed session should refuse input is the handler's to
			// decide, so the program stops enqueueing once it closes.
			if closed {
				trace.WriteString("e:closed;")
				break
			}
			images := qlifImages(imageCount)
			err := s.EnqueueWithImages(context.Background(), text, images)
			wantErr := strings.TrimSpace(text) == "" && len(images) == 0
			if (err != nil) != wantErr {
				t.Fatalf("EnqueueWithImages(op=%d text=%q images=%d) error = %v, want error=%v", op, text, len(images), err, wantErr)
			}
			if err == nil {
				// The queue assigns the id; it must be new and stay fixed.
				got := qlifQueueSnapshot(s)
				if len(got) != len(want)+1 {
					t.Fatalf("queue after enqueue = %v, want %d entries", got, len(want)+1)
				}
				// Input keeps nonblank text exactly and drops blank text.
				queuedText := text
				if strings.TrimSpace(text) == "" {
					queuedText = ""
				}
				want = append(want, qlifQueueEntry{ID: got[len(got)-1].ID, Text: queuedText})
			}
			if err == nil && len(images) > 0 {
				images[0] = ImageAttachment{Name: "replacement"}
				// The inbox queue is rebuilt from the committed store, so the
				// store's image is what a drain reads.
				committed := s.clientMutations.Committed()
				copied := queuedInputFromClientMutation(committed.InputQueue[len(committed.InputQueue)-1]).Images[0].Name
				if copied == images[0].Name {
					t.Fatal("EnqueueWithImages retained caller image storage")
				}
			}
			fmt.Fprintf(&trace, "e:%v:%d;", err != nil, s.queueDepth())
		case 2:
			// Return the most recently claimed entry to the queue head, as a
			// turn that could not run it does.
			if len(claimed) == 0 {
				trace.WriteString("h:-;")
				break
			}
			entry := claimed[len(claimed)-1]
			claimed = claimed[:len(claimed)-1]
			if err := s.pushQueueHead(entry); err != nil {
				t.Fatal(err)
			}
			want = append([]qlifQueueEntry{{ID: entry.ID, Text: entry.Text}}, want...)
			fmt.Fprintf(&trace, "h:%d;", s.queueDepth())
		case 3:
			entry := s.popQueueHead()
			switch {
			case len(want) == 0:
				if entry.ID != "" || entry.Text != "" {
					t.Fatalf("pop from an empty queue returned %q %q", entry.ID, entry.Text)
				}
			case entry.ID != want[0].ID || entry.Text != want[0].Text:
				t.Fatalf("pop returned %q %q, want the head %q %q", entry.ID, entry.Text, want[0].ID, want[0].Text)
			default:
				want = want[1:]
				claimed = append(claimed, entry)
			}
			fmt.Fprintf(&trace, "p:%q:%d;", entry.Text, len(entry.Images))
		case 4:
			before := len(s.SteeringQueueSnapshot())
			images := qlifImages(imageCount)
			s.SteerWithImages(text, images)
			if len(images) > 0 {
				images[0] = ImageAttachment{Name: "replacement"}
			}
			after := s.SteeringQueueSnapshot()
			if len(after) > before && len(after[len(after)-1].Images) > 0 && after[len(after)-1].Images[0].Name == images[0].Name {
				t.Fatal("SteerWithImages retained caller image storage")
			}
			fmt.Fprintf(&trace, "s:%d;", len(after))
		case 5:
			drained := s.drainSteering()
			s.prependSteering(drained)
			fmt.Fprintf(&trace, "d:%d;", len(drained))
		case 6:
			preview := s.QueuePreview()
			if len(preview) > 0 {
				preview[0] = "mutated"
				if s.QueuePreview()[0] == "mutated" {
					t.Fatal("QueuePreview returned mutable session storage")
				}
			}
			fmt.Fprintf(&trace, "v:%q;", preview)
		case 7:
			n := delivery.JobNotification{JobID: fmt.Sprintf("job-%d", variant%4), Reason: text}
			s.enqueueJobNotificationAndNotify(n)
			fmt.Fprintf(&trace, "n:%d:%d;", s.peekNotifications(), notifyCount)
		case 8:
			n := delivery.JobNotification{JobID: fmt.Sprintf("retry-%d", variant%4), Reason: text}
			s.requeueJobNotifications([]delivery.JobNotification{n})
			s.pendingJobNotifsMu.Lock()
			retry := s.jobNotifs.RetryState()
			active := retry.Active()
			s.pendingJobNotifsMu.Unlock()
			fmt.Fprintf(&trace, "r:%d:%v;", s.peekNotifications(), active)
		case 9:
			drained := s.drainJobNotifications()
			if len(drained) > 0 {
				fmt.Fprintf(&trace, "j:%s:%d;", drained[0].JobID, len(drained))
			} else {
				trace.WriteString("j::0;")
			}
		case 10:
			s.resetJobNotificationRetry()
			s.pendingJobNotifsMu.Lock()
			retry := s.jobNotifs.RetryState()
			active := retry.Active()
			delay := retry.Delay()
			s.pendingJobNotifsMu.Unlock()
			fmt.Fprintf(&trace, "x:%v:%s;", active, delay)
		case 11:
			s.SetNotifyFunc(nil)
			trace.WriteString("z;")
		case 12:
			s.SetNotifyFunc(func() { notifyCount++ })
			fmt.Fprintf(&trace, "w:%d;", notifyCount)
		case 13:
			entries := s.drainSteering()
			if len(entries) > 0 {
				msg := (&Session{}).steeringMessageToLLM(entries[0])
				fmt.Fprintf(&trace, "m:%s:%d;", msg.Role, len(msg.Content))
			} else {
				trace.WriteString("m::0;")
			}
		case 14:
			s.Close()
			closed = true
			trace.WriteString("c;")
		case 15:
			entry := steeringMessage{Text: text, Images: qlifImages(imageCount), Provenance: queueWatchProvenance()}
			data := steeringInjectedDataFromMessage(entry)
			fmt.Fprintf(&trace, "i:%q:%d;", data.Text, len(data.Images))
		}
		qlifCheckQueue(t, s, want)
	}

	return trace.String()
}

type qlifQueueEntry struct{ ID, Text string }

func qlifQueueSnapshot(s *Session) []qlifQueueEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	data := s.inbox.QueueChangedData()
	got := make([]qlifQueueEntry, 0, data.Depth)
	for i, id := range data.IDs {
		got = append(got, qlifQueueEntry{ID: id, Text: data.Texts[i]})
	}
	return got
}

func qlifCheckQueue(t *testing.T, s *Session, want []qlifQueueEntry) {
	t.Helper()
	got := qlifQueueSnapshot(s)
	if len(got) != len(want) {
		t.Fatalf("queue = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("queue = %v, want %v", got, want)
		}
	}
}

func qlifImages(n int) []ImageAttachment {
	images := make([]ImageAttachment, n)
	for i := range images {
		images[i] = ImageAttachment{MediaType: "image/png", Name: fmt.Sprintf("image-%d", i), Data: []byte{byte(i + 1)}}
	}
	return images
}

func qlifCheckDrainContext(t *testing.T, data []byte) {
	t.Helper()
	r := &seqReader{data: data}
	root, cancelRoot := context.WithCancel(context.Background())
	turn, cancelTurn := context.WithCancel(root)
	mode := r.intn(8)
	var nextCanceled context.CancelFunc
	marked := WithQueuedInputDrainOnInterruptHandler(turn, root, func(parent context.Context) (context.Context, context.CancelFunc) {
		if mode == 7 {
			return nil, func() {}
		}
		next, cancel := context.WithCancel(parent)
		nextCanceled = cancel
		return next, cancel
	})

	err := error(context.Canceled)
	want := true
	switch mode {
	case 0:
		marked = context.Background()
		want = false
	case 1:
		err = errors.New("ordinary failure")
		want = false
	case 2:
		err = context.DeadlineExceeded
		want = false
	case 3:
		err = llm.NewAbortError("sub-operation", context.Canceled)
		want = false
	case 4:
		cancelTurn()
		err = llm.NewAbortError("turn canceled", context.Canceled)
	case 5:
		cancelRoot()
		want = false
	case 6:
		cancelTurn()
	case 7:
		// The factory declines to build a next-turn context. Draining is still
		// allowed: by the time a context is wanted the queue head is already
		// durably claimed, so refusing here would mean putting it back, and the
		// pop/restore pair is the two-commit window kata 9f5x closed. A
		// declining factory drains under the root context instead, exactly as a
		// handler that installs no factory at all already did.
		cancelTurn()
	}
	cfg, ok := interruptDrainConfig(marked, err)
	if ok != want {
		t.Fatalf("mode %d: interruptDrainConfig ok=%v, want %v (err=%v)", mode, ok, want, err)
	}
	if !ok {
		cancelTurn()
		cancelRoot()
		return
	}
	got := cfg.nextTurnContext()
	if got == nil || got.Err() != nil {
		t.Fatalf("mode %d: drain context = %#v, err=%v", mode, got, got.Err())
	}
	if mode == 7 && got != root {
		t.Fatalf("mode 7: a declining factory must drain under the root context, got %#v", got)
	}
	if nextCanceled != nil {
		nextCanceled()
	}
	cancelTurn()
	cancelRoot()
}
