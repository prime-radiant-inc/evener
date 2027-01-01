package agent

import (
	"context"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/events"
)

func newQueueEditSession(t *testing.T, messages ...string) *Session {
	t.Helper()
	sess := newQueueSession(t, t.TempDir(), SessionConfig{testOnly: sharingHostProbe(testConfig{})})
	t.Cleanup(func() { sess.Close() })
	enqueueTexts(t, sess, messages...)
	return sess
}

func closeAndReadLastQueueChange(t *testing.T, sess *Session) events.QueueChangedData {
	t.Helper()
	sess.Close()
	var last *events.QueueChangedData
	for ev := range sess.Events() {
		if d, ok := ev.Data.(events.QueueChangedData); ok {
			last = &d
		}
	}
	if last == nil {
		t.Fatal("expected at least one QueueChanged event")
	}
	return *last
}

func TestSession_PromoteQueuedAsSteer_RemovesOnlyThatEntry(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo", "charlie")
	markProcessing(sess)

	if err := sess.PromoteQueuedAsSteer(context.Background(), 1, ""); err != nil {
		t.Fatalf("PromoteQueuedAsSteer: %v", err)
	}

	// The other queued messages stay queued, in order.
	preview := sess.QueuePreview()
	if len(preview) != 2 || preview[0] != "alpha" || preview[1] != "charlie" {
		t.Fatalf("QueuePreview after promote: got %#v, want [alpha charlie]", preview)
	}

	// The promoted message — and only it — lands on the steering queue.
	sess.mu.Lock()
	var steering []string
	for _, m := range sess.inbox.SteeringSnapshot() {
		steering = append(steering, m.Text)
	}
	sess.mu.Unlock()
	if len(steering) != 1 || steering[0] != "bravo" {
		t.Fatalf("steeringQueue after promote: got %#v, want [bravo]", steering)
	}
}

func TestSession_PromoteQueuedAsSteer_MarksUserSource(t *testing.T) {
	t.Parallel()
	s := &Session{state: SessionProcessing}
	if err := s.Enqueue(context.Background(), "human queued text"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := s.PromoteQueuedAsSteer(context.Background(), 0, ""); err != nil {
		t.Fatalf("PromoteQueuedAsSteer: %v", err)
	}
	got := s.drainSteeringForTurn()
	if len(got) != 1 {
		t.Fatalf("drained = %d, want 1", len(got))
	}
	if got[0].Source != events.SteeringSourceUser {
		t.Fatalf("drained steering Source = %q, want %q", got[0].Source, events.SteeringSourceUser)
	}
	if got[0].Text != "human queued text" {
		t.Fatalf("drained steering Text = %q, want %q", got[0].Text, "human queued text")
	}
}

// TestSession_PromoteQueuedAsSteer_AcceptsIdle covers the contract the wire
// documents for turn/promoteQueuedAsSteer: unlike steer, promote does NOT
// require a turn in flight. A queue a Stop parked still offers the queue
// strip's "run this now" (appwire-client sessionControls gates it on
// canDrainQueue, which admits a parked queue), so an idle promote is accepted
// and the message becomes pending steering for the next turn.
func TestSession_PromoteQueuedAsSteer_AcceptsIdle(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha")
	// No turn in flight: the promote is accepted and the queued message leaves
	// the queue for the steering rail rather than being refused.
	if err := sess.PromoteQueuedAsSteer(context.Background(), 0, ""); err != nil {
		t.Fatalf("PromoteQueuedAsSteer idle err=%v, want accepted", err)
	}
	if preview := sess.QueuePreview(); len(preview) != 0 {
		t.Fatalf("QueuePreview after idle promote: got %#v, want []", preview)
	}
	if pending := len(sess.clientMutations.Snapshot().PendingExecutions); pending != 1 {
		t.Fatalf("pending steering after idle promote = %d, want 1", pending)
	}
}

func TestSession_PromoteQueuedAsSteer_IndexOutOfRange(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha")
	markProcessing(sess)
	for _, idx := range []int{-1, 1, 42} {
		assertClientMutationConflict(t, sess.PromoteQueuedAsSteer(context.Background(), idx, ""))
	}
	if preview := sess.QueuePreview(); len(preview) != 1 || preview[0] != "alpha" {
		t.Fatalf("QueuePreview after out-of-range promotes: got %#v, want [alpha]", preview)
	}
}

func TestSession_PromoteQueuedAsSteer_EmitsQueueChanged(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo")
	markProcessing(sess)
	if err := sess.PromoteQueuedAsSteer(context.Background(), 0, ""); err != nil {
		t.Fatalf("PromoteQueuedAsSteer: %v", err)
	}
	last := closeAndReadLastQueueChange(t, sess)
	if last.Depth != 1 || len(last.Preview) != 1 || last.Preview[0] != "bravo" {
		t.Fatalf("final QueueChanged = %+v, want depth 1 preview [bravo]", last)
	}
}

// The queue head can be consumed while a turn is in flight, so an index that was valid when
// the UI snapshotted the preview may now point at a DIFFERENT queued message.
// The entry id decides: a promote of a consumed message leaves the queue
// untouched, and one of a message that moved finds it.
func TestSession_PromoteQueuedAsSteer_ShiftedIndex(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo")
	ids := sess.QueueIDs()
	if len(ids) != 2 || ids[0] == "" || ids[1] == "" || ids[0] == ids[1] {
		t.Fatalf("QueueIDs = %#v, want two distinct non-empty ids", ids)
	}
	markProcessing(sess)

	// Simulate the shift: the head (alpha) is consumed into a fresh user
	// turn, so index 0 now holds bravo. A promote carrying alpha's id must
	// not steer bravo into the running turn.
	_ = sess.popQueueHead()
	if err := sess.PromoteQueuedAsSteer(context.Background(), 0, ids[0]); err != nil {
		t.Fatalf("promote of the message that runs: %v", err)
	}
	if preview := sess.QueuePreview(); len(preview) != 1 || preview[0] != "bravo" {
		t.Fatalf("QueuePreview after the promote of a consumed message: got %#v, want [bravo]", preview)
	}
	sess.mu.Lock()
	steeringDepth := len(sess.inbox.SteeringSnapshot())
	sess.mu.Unlock()
	if steeringDepth != 0 {
		t.Fatalf("steeringQueue after the promote of a consumed message: got %d, want 0", steeringDepth)
	}

	// The message that moved is found where it stands now.
	if err := sess.PromoteQueuedAsSteer(context.Background(), 1, ids[1]); err != nil {
		t.Fatalf("PromoteQueuedAsSteer of a message that moved: %v", err)
	}
	if depth := sess.queueDepth(); depth != 0 {
		t.Fatalf("QueueDepth after promote: got %d, want 0", depth)
	}
}

func TestSession_PromoteQueuedAsSteer_QueueChangedCarriesIDs(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha")
	markProcessing(sess)
	ids := sess.QueueIDs()
	if err := sess.PromoteQueuedAsSteer(context.Background(), 0, ids[0]); err != nil {
		t.Fatalf("PromoteQueuedAsSteer: %v", err)
	}
	last := closeAndReadLastQueueChange(t, sess)
	if len(last.IDs) != len(last.Preview) {
		t.Fatalf("QueueChanged IDs=%#v misaligned with Preview=%#v", last.IDs, last.Preview)
	}
	// The enqueue-time event carried the minted id.
	if len(last.IDs) != 0 {
		t.Fatalf("final QueueChanged IDs=%#v, want empty after promote", last.IDs)
	}
}

func TestSession_CancelQueued_RemovesOnlyThatEntry(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo", "charlie")
	markProcessing(sess)

	text, images, err := sess.CancelQueued(context.Background(), 1, "")
	if err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	if text != "bravo" || images != 0 {
		t.Fatalf("CancelQueued returned (%q, %d), want (bravo, 0)", text, images)
	}

	// The other queued messages stay queued, in order.
	preview := sess.QueuePreview()
	if len(preview) != 2 || preview[0] != "alpha" || preview[1] != "charlie" {
		t.Fatalf("QueuePreview after cancel: got %#v, want [alpha charlie]", preview)
	}
	texts := sess.QueueTexts()
	if len(texts) != 2 || texts[0] != "alpha" || texts[1] != "charlie" {
		t.Fatalf("QueueTexts after cancel: got %#v, want [alpha charlie]", texts)
	}
}

func TestSession_CancelQueued_WorksWhileIdle(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "buffered on idle session")
	// No turn in flight: cancel is still valid — removal needs no in-flight
	// turn to inject into.
	text, _, err := sess.CancelQueued(context.Background(), 0, "")
	if err != nil {
		t.Fatalf("CancelQueued idle: %v", err)
	}
	if text != "buffered on idle session" {
		t.Fatalf("CancelQueued returned %q, want the queued text", text)
	}
	if depth := sess.queueDepth(); depth != 0 {
		t.Fatalf("QueueDepth after cancel: got %d, want 0", depth)
	}
}

func TestSession_CancelQueued_ReturnsFullMultilineText(t *testing.T) {
	t.Parallel()
	full := "first line\nsecond line\nthird line"
	sess := newQueueEditSession(t, full)
	text, _, err := sess.CancelQueued(context.Background(), 0, "")
	if err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	if text != full {
		t.Fatalf("CancelQueued text = %q, want the full untruncated message %q", text, full)
	}
}

func TestSession_CancelQueued_ReportsImageCount(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t)
	images := []ImageAttachment{
		{MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "a.png"},
		{MediaType: "image/png", Data: []byte{4, 5, 6}, Name: "b.png"},
	}
	if err := sess.EnqueueWithImages(context.Background(), "look at these", images); err != nil {
		t.Fatalf("EnqueueWithImages: %v", err)
	}
	text, n, err := sess.CancelQueued(context.Background(), 0, "")
	if err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	if text != "look at these" || n != 2 {
		t.Fatalf("CancelQueued returned (%q, %d), want (look at these, 2)", text, n)
	}
}

func TestSession_CancelQueued_EmitsQueueChangedWithTexts(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo")
	if _, _, err := sess.CancelQueued(context.Background(), 0, ""); err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	last := closeAndReadLastQueueChange(t, sess)
	if last.Depth != 1 {
		t.Fatalf("QueueChanged depth = %d, want 1", last.Depth)
	}
	if len(last.Texts) != 1 || last.Texts[0] != "bravo" {
		t.Fatalf("QueueChanged Texts = %#v, want [bravo] (full text, FIFO-aligned with Preview)", last.Texts)
	}
	if len(last.IDs) != 1 || last.IDs[0] == "" {
		t.Fatalf("QueueChanged IDs = %#v, want one non-empty id", last.IDs)
	}
}

func TestSession_CancelQueued_IndexOutOfRange(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha")
	if _, _, err := sess.CancelQueued(context.Background(), 5, ""); err == nil {
		t.Fatal("CancelQueued out-of-range: expected error, got nil")
	}
	if _, _, err := sess.CancelQueued(context.Background(), -1, ""); err == nil {
		t.Fatal("CancelQueued negative index: expected error, got nil")
	}
	if preview := sess.QueuePreview(); len(preview) != 1 || preview[0] != "alpha" {
		t.Fatalf("QueuePreview after rejected cancel: got %#v, want [alpha]", preview)
	}
}

func TestSession_CancelQueued_UnknownExpectedIDLeavesQueueIntact(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo")
	if _, _, err := sess.CancelQueued(context.Background(), 0, "no-such-entry"); !isClientMutationConflict(err) {
		t.Fatalf("CancelQueued of an unknown entry = %v, want a conflict", err)
	}
	if preview := sess.QueuePreview(); len(preview) != 2 {
		t.Fatalf("QueuePreview after the refusal: got %#v, want both entries intact", preview)
	}
}

func TestSession_CancelQueued_MatchingExpectedIDSucceeds(t *testing.T) {
	t.Parallel()
	sess := newQueueEditSession(t, "alpha", "bravo")
	ids := sess.QueueIDs()
	text, _, err := sess.CancelQueued(context.Background(), 1, ids[1])
	if err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	if text != "bravo" {
		t.Fatalf("CancelQueued text = %q, want bravo", text)
	}
	if preview := sess.QueuePreview(); len(preview) != 1 || preview[0] != "alpha" {
		t.Fatalf("QueuePreview after cancel: got %#v, want [alpha]", preview)
	}
}

// TestCovPopSteeringHead_Empty covers popSteeringHead on empty queue.
func TestCovPopSteeringHead_Empty(t *testing.T) {
	t.Parallel()
	s := &Session{}
	message, ok := s.popSteeringHead()
	if ok || !reflect.DeepEqual(message, steeringMessage{}) {
		t.Fatalf("empty pop = (%+v, %v), want zero message and false", message, ok)
	}
}

// TestCovTrySteerEnqueue_EmptyMsg covers empty message + no images.
func TestCovTrySteerEnqueue_EmptyMsg(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if ok, err := s.trySteerEnqueue("", nil, nil, "", ""); err != nil || ok {
		t.Fatal("empty msg + no images should return false")
	}
	if ok, err := s.trySteerEnqueue("  ", nil, nil, "", ""); err != nil || ok {
		t.Fatal("whitespace msg should return false")
	}
}

// TestCovPushQueueHead_Empty covers pushQueueHead: empty text + no images — no-op.
func TestCovPushQueueHead_Empty(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if err := s.pushQueueHead(queuedInput{}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	if s.inbox.InputDepth() != 0 {
		t.Fatal("empty entry should be no-op")
	}
	s.mu.Unlock()
}

// TestCovPushQueueHead_NoClientMutation covers pushQueueHead without
// a client mutation ID — the direct-input-queue path.
func TestCovPushQueueHead_NoClientMutation(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if err := s.pushQueueHead(queuedInput{ID: "q1", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	if data := s.inbox.QueueChangedData(); data.Depth != 1 || data.Texts[0] != "hello" {
		t.Fatalf("input queue: %+v", data)
	}
	s.mu.Unlock()
}
