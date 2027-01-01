package watch

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

type ledgerConfig struct{ watchID string }

type ledgerReceipt struct{ controller string }

func newTestLedger() *Ledger[*ledgerConfig, *ledgerReceipt] {
	var l Ledger[*ledgerConfig, *ledgerReceipt]
	return &l
}

func settlement(id string, seq uint64) Settlement[*ledgerConfig] {
	return Settlement[*ledgerConfig]{
		Config: &ledgerConfig{watchID: id},
		State:  jobstore.WatchSendState{DeliveryID: id, UpdateSeq: seq},
	}
}

func TestLedgerPendingPlanRejectsStaleUpdates(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	key := jobstore.WatchSendKey{WatchID: "w", WatchGeneration: "g"}
	current := jobstore.WatchSendState{Key: key, DeliveryID: "wd_current", UpdateSeq: 4}
	queue := PendingQueue{
		Frames:  map[jobstore.WatchSendKey]*jobstore.WatchSendState{key: &current},
		Settled: map[jobstore.WatchSendKey]uint64{key: 2},
		Limit:   1,
	}
	next := jobstore.WatchSendState{Key: key, DeliveryID: "wd_next", UpdateSeq: 3}
	if _, ok := l.PlanPending(queue, next, nil, time.Time{}); ok || l.Claimed(current.DeliveryID) {
		t.Fatal("an older frame must not replace or reserve the current one")
	}
	delete(queue.Frames, key)
	next.UpdateSeq = 2
	if _, ok := l.PlanPending(queue, next, nil, time.Time{}); ok {
		t.Fatal("a settled update must not re-enter the queue")
	}
	next.Key.WatchGeneration = "other"
	if _, ok := l.PlanPending(queue, next, nil, time.Time{}); !ok {
		t.Fatal("a different generation must not inherit the settled cursor")
	}
}

func TestLedgerPendingPlanOrdersEvictionsAfterTeardown(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	now := time.Unix(100, 0)
	first := jobstore.WatchSendState{Key: jobstore.WatchSendKey{ResolvedSendTo: "z"}, DeliveryID: "wd_first"}
	second := jobstore.WatchSendState{Key: jobstore.WatchSendKey{ResolvedSendTo: "a"}, DeliveryID: "wd_second"}
	queue := PendingQueue{
		Frames: map[jobstore.WatchSendKey]*jobstore.WatchSendState{first.Key: &first, second.Key: &second},
		Order:  []jobstore.WatchSendKey{first.Key, {ResolvedSendTo: "removed"}, second.Key},
		Limit:  1,
	}
	next := jobstore.WatchSendState{Key: jobstore.WatchSendKey{ResolvedSendTo: "b"}, DeliveryID: "wd_next"}
	plan, ok := l.PlanPending(queue, next, nil, now)
	if !ok || plan.State.CreatedAt != now || plan.State.UpdatedAt != now {
		t.Fatalf("new pending frame: %+v, ok=%t", plan, ok)
	}
	teardown := jobstore.Event{Kind: jobstore.EventWatchCleared, WatchID: "w"}
	group := plan.Events([]jobstore.Event{teardown})
	if len(group) != 4 || group[0].Kind != jobstore.EventWatchSendPending || group[0].TS != now || *group[0].WatchSend != plan.State {
		t.Fatalf("the pending frame must lead the group: %+v", group)
	}
	if group[1].Kind != teardown.Kind || group[1].WatchID != teardown.WatchID {
		t.Fatalf("the teardown must precede evictions: %+v", group)
	}
	for i, want := range []*jobstore.WatchSendState{&first, &second} {
		event := group[i+2]
		if event.Kind != jobstore.EventWatchSendEvicted || event.TS != now || event.WatchSend.DeliveryID != want.DeliveryID || event.WatchSend.Key != want.Key {
			t.Fatalf("eviction %d: %+v, published frame: %+v", i, event, want)
		}
		if want.DiagnosticReason != "" || event.WatchSend.DiagnosticReason == "" {
			t.Fatal("only the terminal copy must carry the diagnostic")
		}
	}
}

func TestLedgerPendingPlanPrunesOnlyAnUnheldPredecessor(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	key := jobstore.WatchSendKey{WatchID: "w", WatchGeneration: "g"}
	prior := provenance.WithWatch(nil, "w", "previous", "wd_prior", "", "")
	current := jobstore.WatchSendState{
		Key: key, DeliveryID: "wd_current", UpdateSeq: 2, CreatedAt: time.Unix(50, 0),
		Provenance: provenance.WithWatch(prior, "w", "g", "wd_current", "", ""),
	}
	queue := PendingQueue{
		WatchID: key.WatchID, Limit: 1, Order: []jobstore.WatchSendKey{key},
		Frames: map[jobstore.WatchSendKey]*jobstore.WatchSendState{key: &current},
	}
	l.MarkDelivered("wd_prior")
	l.MarkDelivered("wd_other")
	l.RememberReceipt(current.DeliveryID, &ledgerReceipt{})
	next := jobstore.WatchSendState{Key: key, DeliveryID: "wd_next", UpdateSeq: 3, Provenance: provenance.WithWatch(nil, "w", "g", "wd_other", "", "")}
	plan, ok := l.PlanPending(queue, next, nil, time.Unix(100, 0))
	if !ok || plan.ReservedDelivery != current.DeliveryID || !l.Claimed(current.DeliveryID) {
		t.Fatal("the plan must reserve the predecessor until publication or rollback")
	}
	if plan.State.CoalescedCount != 1 || plan.State.CreatedAt != current.CreatedAt || len(plan.Evictions) != 0 {
		t.Fatalf("coalescing must reuse the old slot: %+v", plan)
	}
	if plan.State.SelfInfluenceDepth != 2 || len(plan.State.Provenance.FireKeys) != 2 || len(current.Provenance.FireKeys) != 2 {
		t.Fatalf("wanted both delivered priors and an intact published frame: %+v, %+v", plan.State, current.Provenance)
	}
	l.ReleaseClaim(plan.ReservedDelivery)
	l.NoteTranscribed(current.DeliveryID)
	plan, ok = l.PlanPending(queue, next, nil, time.Unix(101, 0))
	if !ok || plan.ReservedDelivery != "" || len(plan.State.Provenance.FireKeys) != 3 {
		t.Fatalf("a transcribed predecessor must keep its fire: %+v", plan)
	}
}

func TestLedgerClaimIsExclusiveUntilReleased(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	for range 2 {
		if !l.Claim("") {
			t.Fatal("an empty delivery id must always be claimable")
		}
	}
	if l.Claimed("wd_one") || l.Held("wd_one") {
		t.Fatal("an unclaimed delivery id must not read as claimed or held")
	}
	if !l.Claim("wd_one") || l.Claim("wd_one") {
		t.Fatal("a real delivery id must be claimable exactly once")
	}
	if !l.Claimed("wd_one") || !l.Held("wd_one") {
		t.Fatal("a claimed delivery id must read as claimed and held")
	}
	if kick, release := l.ReleaseClaim("wd_one"); kick || release {
		t.Fatalf("ordinary release: kick=%v release=%v", kick, release)
	}
	if !l.Claim("wd_one") {
		t.Fatal("a released delivery id must be claimable again")
	}
	if kick, release := l.ReleaseClaim("wd_never_claimed"); kick || release {
		t.Fatalf("unknown claim: kick=%v release=%v", kick, release)
	}
}

func TestLedgerSupersededClaimKeepsReceiptForExistingRetry(t *testing.T) {
	t.Parallel()
	for _, retrying := range []bool{false, true} {
		l := newTestLedger()
		l.RememberReceipt("wd_one", &ledgerReceipt{controller: "tree"})
		l.Claim("wd_one")
		if count, release := l.ReplacePending("wd_one"); count || release {
			t.Fatalf("claimed replacement: count=%v release=%v", count, release)
		}
		if retrying {
			l.RememberRetry(settlement("wd_one", 2))
		}
		kick, release := l.ReleaseClaim("wd_one")
		if kick || release == retrying || l.HasRetry("wd_one") != retrying {
			t.Fatalf("retrying=%v: kick=%v release=%v retry=%v", retrying, kick, release, l.HasRetry("wd_one"))
		}
	}
}

func TestLedgerSupersededClaimHandsItsUnsettledFrameToTheRetry(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	receipt := &ledgerReceipt{controller: "tree"}
	l.RememberReceipt("wd_one", receipt)
	l.Claim("wd_one")
	l.ReplacePending("wd_one")
	if l.Receipt("wd_one") != receipt {
		t.Fatal("a remembered receipt must read back for its delivery")
	}
	l.NoteUnsettled(settlement("wd_one", 2))
	if !l.Unsettled("wd_one") {
		t.Fatal("a noted frame must read as unsettled")
	}
	if !l.SupersededClaim("wd_one") {
		t.Fatal("a marked claim must read as superseded")
	}
	if kick, release := l.ReleaseClaim("wd_one"); !kick || release {
		t.Fatalf("superseded unsettled frame: kick=%v release=%v", kick, release)
	}
	if l.SupersededClaim("wd_one") || l.Claimed("wd_one") {
		t.Fatal("a released claim must clear its claim and supersession mark")
	}
	if l.Unsettled("wd_one") || !l.HasRetry("wd_one") {
		t.Fatal("the released superseded frame must move from unsettled to the settlement retry")
	}
	batch, _ := l.ClaimRetries()
	if len(batch) != 1 || batch[0].State != settlement("wd_one", 2).State || batch[0].Config.watchID != "wd_one" {
		t.Fatalf("handed retry = %+v, want the unsettled frame's own state and config", batch)
	}
	if l.HandUnsettledToRetry("wd_one") {
		t.Fatal("a frame handed to the retry once must not be handed again")
	}
	if !l.Held("wd_one") {
		t.Fatal("a frame in the settlement retry must read as held")
	}
}

func TestLedgerReplacedUnarmedFrameKeepsItsReceiptForRetry(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	receipt := &ledgerReceipt{controller: "tree"}
	frame := settlement("wd_one", 2)
	frame.Unarmed = true
	l.RememberReceipt("wd_one", receipt)
	l.NoteUnsettled(frame)
	if count, release := l.ReplacePending("wd_one"); count || release || l.Receipt("wd_one") != receipt {
		t.Fatalf("unacknowledged replacement: count=%v release=%v", count, release)
	}
	batch, owned := l.ClaimRetries()
	if !owned || len(batch) != 1 || batch[0] != frame || l.Unsettled("wd_one") {
		t.Fatalf("retry must own the exact unarmed settlement: %+v", batch)
	}
}

func TestLedgerUnsettledNoteNeedsAHeldReceipt(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	l.NoteUnsettled(settlement("wd_orphan", 1))
	if l.Unsettled("wd_orphan") {
		t.Fatal("a frame without a receipt must not be noted: nothing would ever clear the note")
	}
	l.RememberReceipt("wd_one", &ledgerReceipt{controller: "tree"})
	l.NoteUnsettled(Settlement[*ledgerConfig]{Config: &ledgerConfig{}, State: jobstore.WatchSendState{DeliveryID: "wd_one", UpdateSeq: 3}, Unarmed: true})
	if !l.Unsettled("wd_one") {
		t.Fatal("a frame with a receipt must be noted")
	}
}

func TestLedgerReleaseReceiptReturnsItAndDropsItsUnsettledNote(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	receipt := &ledgerReceipt{controller: "tree"}
	l.RememberReceipt("wd_one", receipt)
	l.NoteUnsettled(settlement("wd_one", 1))
	if got := l.Receipt("wd_one"); got != receipt {
		t.Fatalf("Receipt = %v, want the remembered receipt", got)
	}
	if got := l.ReleaseReceipt("wd_one"); got != receipt {
		t.Fatalf("ReleaseReceipt = %v, want the remembered receipt", got)
	}
	if l.Receipt("wd_one") != nil || l.HasReceipts() {
		t.Fatal("a released receipt must be gone")
	}
	if l.Unsettled("wd_one") {
		t.Fatal("a released receipt must take its unsettled note with it: its acknowledgement no longer needs a retry")
	}
	if got := l.ReleaseReceipt("wd_missing"); got != nil {
		t.Fatalf("ReleaseReceipt of an unknown id = %v, want none", got)
	}
}

func TestLedgerDeliveredMarkerClearsTheTranscription(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	l.NoteTranscribed("wd_one")
	l.NoteTranscribed("wd_one")
	if !l.Transcribed("wd_one") {
		t.Fatal("a noted frame must read as transcribed")
	}
	l.MarkDelivered("wd_one")
	if !l.Delivered("wd_one") || l.Transcribed("wd_one") {
		t.Fatal("a delivered marker must record the delivery and clear its transcription")
	}
	if l.Delivered("") || l.Transcribed("") {
		t.Fatal("an empty delivery id must never read as delivered or transcribed")
	}
}

func TestLedgerTranscribedSettleFailureCountKeepsGrowing(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	l.NoteTranscribed("wd_one")
	for want := 1; want <= 4; want++ {
		if got := l.NoteTranscribedSettleFailure("wd_one"); got != want {
			t.Fatalf("NoteTranscribedSettleFailure = %d, want %d", got, want)
		}
	}
}

func TestLedgerReplacedTranscribedFrameIsRecordedDeliveredOnce(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	if count, release := l.ReplacePending("wd_untranscribed"); count || !release || l.Delivered("wd_untranscribed") {
		t.Fatal("a frame the receiver never transcribed must not be recorded delivered by a replacement")
	}
	l.NoteTranscribed("wd_one")
	if count, release := l.ReplacePending("wd_one"); !count || !release {
		t.Fatal("a transcribed frame replaced in the pending map must be recorded delivered")
	}
	if !l.Delivered("wd_one") || l.Transcribed("wd_one") {
		t.Fatal("the replaced transcribed frame must read delivered and no longer transcribed")
	}
	if count, _ := l.ReplacePending("wd_one"); count {
		t.Fatal("a frame recorded delivered once must not be recorded again")
	}
}

func TestLedgerSettlementRetryClaimIsExclusiveAndItsBatchIsOrdered(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	later := settlement("wd_later", 9)
	third := settlement("wd_third", 3)
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	// Creation time orders first, then update time, then the update sequence.
	later.State.CreatedAt, later.State.UpdatedAt = base.Add(10*time.Minute), base
	earlier := settlement("wd_earlier", 1)
	earlier.State.CreatedAt, earlier.State.UpdatedAt = base, base.Add(2*time.Minute)
	third.State.CreatedAt, third.State.UpdatedAt = base, base.Add(5*time.Minute)

	l.RememberRetry(later)
	l.RememberRetry(third)
	l.RememberRetry(earlier)
	if !l.HasPendingRetries() || !l.HasRetry("wd_third") {
		t.Fatal("remembered retries must read as pending")
	}
	batch, claimed := l.ClaimRetries()
	if !claimed {
		t.Fatal("an unclaimed retry set must be claimable")
	}
	if len(batch) != 3 || batch[0].State.DeliveryID != "wd_earlier" || batch[1].State.DeliveryID != "wd_third" || batch[2].State.DeliveryID != "wd_later" {
		t.Fatalf("claim batch = %+v, want the retries ordered by their state", batch)
	}
	if batch[1].Config != third.Config {
		t.Fatal("a claimed retry must carry its own watch config")
	}
	if _, claimed := l.ClaimRetries(); claimed {
		t.Fatal("a claimed retry set must not be claimed again")
	}
	l.ForgetRetry(earlier.State)
	l.ForgetRetry(third.State)
	l.ForgetRetry(later.State)
	if l.HasRetry("wd_third") || !l.HasPendingRetries() {
		t.Fatal("forgotten retries must leave only the held claim pending")
	}
	if more, ok := l.NextRetryBatch(); ok || more != nil {
		t.Fatal("an empty retry set must end the claimed batch")
	}
	if l.HasPendingRetries() {
		t.Fatal("ending an empty batch must release the claim")
	}
	l.RememberRetry(later)
	l.ForgetRetry(jobstore.WatchSendState{DeliveryID: "wd_later", UpdateSeq: 8})
	if !l.HasRetry("wd_later") {
		t.Fatal("a forget for another update sequence must leave the retry")
	}
	if _, claimed := l.ClaimRetries(); !claimed {
		t.Fatal("a released claim must be claimable again")
	}
	l.FinishRetry()
	if !l.HasRetry("wd_later") {
		t.Fatal("finishing the claim must leave the queued retry itself")
	}
	reclaimed, owned := l.ClaimRetries()
	if !owned || len(reclaimed) != 1 || reclaimed[0].State != later.State || reclaimed[0].Config != later.Config {
		t.Fatalf("retry reclaimed after finish = %+v (owned=%t), want exactly %v with its own config", reclaimed, owned, later)
	}
	l.ForgetRetry(later.State)
	if l.HasRetry("wd_later") {
		t.Fatal("a settled retry must be forgotten")
	}
	if !l.HasPendingRetries() {
		t.Fatal("a held claim must keep the ledger pending after its retry settled")
	}
	l.FinishRetry()
	if l.HasPendingRetries() {
		t.Fatal("a finished claim over an empty retry set must not read as pending")
	}
}

// TestCovFinishStableWatchSettlementRetry covers finishing the settlement
// retry claim: the claim stops reading as pending work once it is finished,
// and a later claim is available again.
func TestCovFinishStableWatchSettlementRetry(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	settled := settlement("wd_finished", 4)
	l.RememberRetry(settled)
	if _, owned := l.ClaimRetries(); !owned {
		t.Fatal("setup: the retry set must be claimable")
	}
	l.ForgetRetry(settled.State)
	if !l.HasPendingRetries() {
		t.Fatal("setup: the held claim must keep the ledger pending")
	}
	l.FinishRetry()
	if l.HasPendingRetries() {
		t.Fatal("a finished claim over an empty retry set must not read as pending")
	}
	if batch, owned := l.ClaimRetries(); owned && len(batch) != 0 {
		t.Fatalf("an empty retry set must claim no batch, got %+v", batch)
	}
}

func TestLedgerHeldCoversEveryHoldThatCanStillSettle(t *testing.T) {
	t.Parallel()
	l := newTestLedger()
	l.RememberReceipt("wd_unsettled", &ledgerReceipt{controller: "tree"})
	l.Claim("wd_claimed")
	l.NoteUnsettled(settlement("wd_unsettled", 1))
	l.RememberRetry(settlement("wd_retry", 1))
	for _, id := range []string{"wd_claimed", "wd_unsettled", "wd_retry"} {
		if !l.Held(id) {
			t.Fatalf("%s must read as held", id)
		}
	}
	if l.Held("wd_free") || l.Held("") {
		t.Fatal("a delivery with no claim, unsettled note or retry must not read as held")
	}
}

func TestSendWatchConditionMarkersNameDeliveriesThatCanStillSettle(t *testing.T) {
	t.Parallel()
	var a Accounting
	// A busy receiver keeps one held frame and coalesces each new match
	// over the pending frame. Neither has settled yet.
	held := func(id string) bool { return id == "held" }
	a.TrackFrame("held", held)
	for i := range 10 {
		a.TrackFrame(strconv.Itoa(i), held)
	}
	if len(a.conditionFrames) != 2 {
		t.Fatalf("condition markers = %v, want held and latest", a.conditionFrames)
	}
	a.DiscardFrame("9")
	if _, ok := a.conditionFrames["held"]; !ok || len(a.conditionFrames) != 1 {
		t.Fatalf("after discard: %v", a.conditionFrames)
	}
}

func TestWatchBackstopReservedUntilSettlement(t *testing.T) {
	t.Parallel()
	var a Accounting
	now := time.Unix(10000, 0)
	noPending := func(string) bool { return false }
	at := func() time.Time { return now }
	for i := range 60 {
		id := strconv.Itoa(i)
		a.TrackFrame(id, noPending)
		if got := a.FrameNotice(id, at); got != 0 {
			t.Fatalf("early notice: %d", got)
		}
		a.SettleFrame(id, at, noPending)
	}
	pending := func(string) bool { return true }
	a.TrackFrame("first", pending)
	a.TrackFrame("second", pending)
	reads := 0
	clock := func() time.Time {
		reads++
		return now.Add(time.Duration(reads))
	}
	if got := a.FrameNotice("first", clock); got != 61 {
		t.Fatalf("first notice = %d", got)
	}
	if a.FrameNotice("second", clock) != 0 || a.FrameNotice("first", clock) != 61 || reads != 1 {
		t.Fatalf("reservation changed during retry, reads = %d", reads)
	}
	a.DiscardFrame("first")
	if got := a.FrameNotice("second", clock); got != 61 {
		t.Fatalf("replacement notice = %d", got)
	}
	a.SettleFrame("second", clock, noPending)
	if len(a.recentDeliveries) != 61 || reads != 4 || !a.lastBackstopNotice.Equal(now.Add(4)) {
		t.Fatalf("settled deliveries = %d, reads = %d, notice = %v", len(a.recentDeliveries), reads, a.lastBackstopNotice)
	}
}

func TestBootstrapSnapshotRepairDelayedReceipt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	const sessionID = "receiver"
	old := jobstore.WatchSendState{
		Key: jobstore.WatchSendKey{WatchID: "w"}, DeliveryID: "send", UpdateSeq: 1,
		StableReceiver: true, ReceiverSessionID: sessionID, Frame: "first",
	}
	current := old
	const body = "second"
	current.UpdateSeq, current.Frame = 2, body+"\n delivery_id: send"
	store, err := jobstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	err = store.AppendBatch([]jobstore.Event{
		{Kind: jobstore.EventWatchSendPending, WatchSend: &old},
		{Kind: jobstore.EventWatchSendPending, WatchSend: &current},
	})
	if err := errors.Join(err, store.Close()); err != nil {
		t.Fatal(err)
	}
	assertDelivered := func(want ...uint64) {
		t.Helper()
		events, err := jobstore.ReadEvents(path)
		if err != nil {
			t.Fatal(err)
		}
		var got []uint64
		for _, event := range events {
			if event.Kind == jobstore.EventWatchSendDelivered {
				if event.WatchSend.DeliveryID != old.DeliveryID {
					t.Fatalf("unexpected identity: %+v", event.WatchSend)
				}
				got = append(got, event.WatchSend.UpdateSeq)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("delivered updates = %v, want %v", got, want)
		}
	}
	snapshot := BootstrapSnapshot{StateDir: dir, StorePaths: []string{path}}
	if err := snapshot.Repair(); err == nil {
		t.Fatal("missing receiver accepted")
	}
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: "other"})
	snapshot.ReceiverByID = map[string]ReceiverSnapshot{"": {SessionID: sessionID, TranscriptRef: "local:other"}}
	if err := snapshot.Repair(); err == nil {
		t.Fatal("mismatched transcript accepted")
	}
	assertDelivered()

	// The old frame must not be resent just because its source lacks an ack.
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID})
	snapshot.ReceiverByID[""] = ReceiverSnapshot{SessionID: sessionID, TranscriptRef: "local:" + sessionID}
	if err := snapshot.Repair(); err != nil {
		t.Fatal(err)
	}
	assertDelivered(2)
	// The older receipt becomes visible after the newer cursor settled.
	transcriptPath := schema.SessionTranscriptPath(dir, sessionID)
	writer, _, err := transcript.OpenWriterForSession(transcriptPath, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	receipt := schema.NewTurn(schema.TurnSteering, llm.User(old.Frame))
	receipt.AttentionID = "watch:send:1"
	transcripttest.RecordTurns(t, writer, []schema.Turn{receipt})
	// Force the actual source append to fail while encoding the timestamp.
	snapshot.Now = func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) }
	var marshalErr *json.MarshalerError
	if err := snapshot.Repair(); !errors.As(err, &marshalErr) {
		t.Fatalf("acknowledgement error = %v", err)
	}
	assertDelivered(2)
	snapshot.Now = nil
	for range 2 {
		if err := snapshot.Repair(); err != nil {
			t.Fatal(err)
		}
		assertDelivered(2, 1)
		fold, err := attentionfold.Read(transcriptPath, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(fold.PendingIDs(), []string{"watch:send:2", "watch:send:1"}) || fold.Content["watch:send:2"].Text() != body {
			t.Fatalf("repaired notices = %+v", fold.Content)
		}
	}
}

func TestRepairStableWatchDeliveriesForBootstrap(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		setup   func(t *testing.T) string
		wantErr bool
	}{
		{
			name:  "no store file",
			setup: func(t *testing.T) string { return filepath.Join(t.TempDir(), "jobs.jsonl") },
		},
		{
			name:    "directory store file",
			setup:   func(t *testing.T) string { return t.TempDir() },
			wantErr: true,
		},
		{
			name: "valid store file",
			setup: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "jobs.jsonl")
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				return path
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			snapshot := BootstrapSnapshot{StorePaths: []string{tc.setup(t)}}
			err := snapshot.Repair()
			if tc.wantErr && err == nil {
				t.Fatal("expected error")
			}
			if !tc.wantErr && err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestExactUnacknowledgedStableWatchSends(t *testing.T) {
	t.Parallel()
	ws := func(id string, stable bool) *jobstore.WatchSendState {
		return &jobstore.WatchSendState{DeliveryID: id, UpdateSeq: 1, StableReceiver: stable}
	}
	tests := []struct {
		name   string
		events []jobstore.Event
		want   []string
	}{
		{name: "empty"},
		{
			name:   "no stable receiver",
			events: []jobstore.Event{{Kind: jobstore.EventWatchSendPending, WatchSend: ws("del_1", false)}},
		},
		{
			name:   "pending only",
			events: []jobstore.Event{{Kind: jobstore.EventWatchSendPending, WatchSend: ws("del_1", true)}},
			want:   []string{"del_1"},
		},
		{
			name: "delivered",
			events: []jobstore.Event{
				{Kind: jobstore.EventWatchSendPending, WatchSend: ws("del_1", true)},
				{Kind: jobstore.EventWatchSendDelivered, WatchSend: ws("del_1", true)},
			},
		},
		{
			name: "dropped",
			events: []jobstore.Event{
				{Kind: jobstore.EventWatchSendPending, WatchSend: ws("del_1", true)},
				{Kind: jobstore.EventWatchSendDropped, WatchSend: ws("del_1", false)},
			},
		},
		{
			name: "evicted",
			events: []jobstore.Event{
				{Kind: jobstore.EventWatchSendPending, WatchSend: ws("del_1", true)},
				{Kind: jobstore.EventWatchSendEvicted, WatchSend: ws("del_1", false)},
			},
		},
		{
			name: "multiple pending sorted by deliveryID",
			events: []jobstore.Event{
				{Kind: jobstore.EventWatchSendPending, WatchSend: ws("del_2", true)},
				{Kind: jobstore.EventWatchSendPending, WatchSend: ws("del_1", true)},
			},
			want: []string{"del_1", "del_2"},
		},
		{
			name:   "skip empty delivery ID",
			events: []jobstore.Event{{Kind: jobstore.EventWatchSendPending, WatchSend: ws("", true)}},
		},
		{
			name:   "nil watch send",
			events: []jobstore.Event{{Kind: jobstore.EventWatchSendPending, WatchSend: nil}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := exactUnacknowledgedStableWatchSends(tc.events)
			got := make([]string, len(result))
			for i, r := range result {
				got[i] = r.DeliveryID
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("deliveryIDs = %v, want %v", got, tc.want)
			}
		})
	}
}
