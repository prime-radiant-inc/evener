package hubcore

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"testing"
)

func TestVoiceJournalSpeechSourceAndPlaybackSurviveReopen(t *testing.T) {
	t.Parallel()
	j, root, b := voiceJournalFixture(t)
	ctx := context.Background()
	source := voiceJournalDelivery(b)
	if err := j.CreateSpeechDelivery(ctx, source); err != nil {
		t.Fatalf("persist authoritative source before provider: %v", err)
	}
	generated := "opaque-generated-" + source.ID
	item := SpeechDeliveryItem{ResponseID: "response", ItemID: "item", GeneratedSamples: 24000}
	update := SpeechDeliveryUpdate{Epoch: b.Epoch, PresentationGeneration: source.PresentationGeneration, Item: &item, GeneratedTranscript: &generated}
	got, err := j.UpdateSpeechDelivery(ctx, source.ID, update)
	if err != nil || got.CanonicalText != source.CanonicalText || got.GeneratedTranscript != generated || len(got.Items) != 1 || got.Items[0].PlayedSamples != 0 {
		t.Fatalf("generation claimed playout or replaced source: %v", err)
	}
	item.QueuedSamples = 24000
	if _, err := j.UpdateSpeechDelivery(ctx, source.ID, update); err != nil {
		t.Fatal(err)
	}
	item.PlayedSamples = 12000
	got, err = j.UpdateSpeechDelivery(ctx, source.ID, update)
	if err != nil {
		t.Fatal(err)
	}
	reopened := reopenVoiceJournal(t, j, root)
	defer reopened.Close()
	stored, err := reopened.SpeechDelivery(ctx, source.ID)
	if err != nil || !reflect.DeepEqual(stored, got) {
		t.Fatalf("lost playback evidence: %v", err)
	}
	if err := reopened.CreateSpeechDelivery(ctx, source); err != nil {
		t.Fatalf("duplicate source: %v", err)
	}
	after, err := reopened.SpeechDelivery(ctx, source.ID)
	if err != nil || !reflect.DeepEqual(after, stored) {
		t.Fatalf("duplicate creation erased playback: %v", err)
	}
	update.Interrupted = true
	interrupted, err := reopened.UpdateSpeechDelivery(ctx, source.ID, update)
	if err != nil || !interrupted.Interrupted || interrupted.Items[0].PlayedSamples != 12000 {
		t.Fatalf("interrupt misrepresented rendering: %v", err)
	}
	if err := reopened.RetireBinding(ctx, b.ID, b.Epoch); err != nil {
		t.Fatal(err)
	}
	item.PlayedSamples = 18000
	if _, err := reopened.UpdateSpeechDelivery(ctx, source.ID, update); err != nil {
		t.Fatalf("late played evidence lost: %v", err)
	}
	item.GeneratedSamples++
	if _, err := reopened.UpdateSpeechDelivery(ctx, source.ID, update); !errors.Is(err, ErrVoiceStale) {
		t.Fatalf("retired generation extended: %v", err)
	}
}

func TestVoiceJournalSpeechIdentityAndWatermarkFences(t *testing.T) {
	t.Parallel()
	j, _, b := voiceJournalFixture(t)
	ctx := context.Background()
	source := voiceJournalDelivery(b)
	if err := j.CreateSpeechDelivery(ctx, source); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*SpeechDelivery){
		func(d *SpeechDelivery) { d.CanonicalSourceItemID += "x" },
		func(d *SpeechDelivery) { d.CanonicalText += "x" },
		func(d *SpeechDelivery) { d.OriginatingRequestID += "x" },
		func(d *SpeechDelivery) { d.FrontierID += "x" },
		func(d *SpeechDelivery) { d.RunGeneration++ },
		func(d *SpeechDelivery) { d.InstanceID += "x" },
	} {
		changed := source
		change(&changed)
		if err := j.CreateSpeechDelivery(ctx, changed); !errors.Is(err, ErrVoiceConflict) {
			t.Fatalf("replaced immutable source: %v", err)
		}
	}
	other := source
	other.ID += "x"
	if err := j.CreateSpeechDelivery(ctx, other); !errors.Is(err, ErrVoiceConflict) {
		t.Fatalf("reused presentation generation: %v", err)
	}
	item := SpeechDeliveryItem{ResponseID: "response", ItemID: "item", GeneratedSamples: 24000, QueuedSamples: 12000, PlayedSamples: 6000}
	update := SpeechDeliveryUpdate{Epoch: b.Epoch, PresentationGeneration: source.PresentationGeneration, Item: &item}
	if _, err := j.UpdateSpeechDelivery(ctx, source.ID, update); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*SpeechDeliveryUpdate){
		func(u *SpeechDeliveryUpdate) { u.Epoch += "x" },
		func(u *SpeechDeliveryUpdate) { u.PresentationGeneration++ },
	} {
		changed := update
		change(&changed)
		if _, err := j.UpdateSpeechDelivery(ctx, source.ID, changed); !errors.Is(err, ErrVoiceStale) {
			t.Fatalf("stale playback update: %v", err)
		}
	}
	for _, change := range []func(*SpeechDeliveryItem){
		func(i *SpeechDeliveryItem) { i.GeneratedSamples-- },
		func(i *SpeechDeliveryItem) { i.QueuedSamples-- },
		func(i *SpeechDeliveryItem) { i.PlayedSamples-- },
		func(i *SpeechDeliveryItem) { i.PlayedSamples = i.GeneratedSamples + 1 },
		func(i *SpeechDeliveryItem) { i.QueuedSamples = i.GeneratedSamples + 1 },
		func(i *SpeechDeliveryItem) { i.ResponseID += "x" },
	} {
		changed := item
		change(&changed)
		u := update
		u.Item = &changed
		if _, err := j.UpdateSpeechDelivery(ctx, source.ID, u); !errors.Is(err, ErrVoiceConflict) {
			t.Fatalf("invalid item mutation: %v", err)
		}
	}
	next := SpeechDeliveryItem{ResponseID: item.ResponseID, ItemID: "next", GeneratedSamples: 8000}
	update.Item = &next
	if _, err := j.UpdateSpeechDelivery(ctx, source.ID, update); err != nil {
		t.Fatal(err)
	}
	if err := j.RetireBinding(ctx, b.ID, b.Epoch); err != nil {
		t.Fatal(err)
	}
	got, err := j.SpeechDelivery(ctx, source.ID)
	if err != nil || !got.Interrupted || len(got.Items) != 2 || got.Items[1].PlayedSamples != 0 {
		t.Fatalf("retirement lost playback uncertainty: %v", err)
	}
}

func TestVoiceJournalSpeechCompletionSurvivesReopen(t *testing.T) {
	t.Parallel()
	j, root, binding := voiceJournalFixture(t)
	ctx := context.Background()
	source := voiceJournalDelivery(binding)
	if err := j.CreateSpeechDelivery(ctx, source); err != nil {
		t.Fatal(err)
	}
	item := SpeechDeliveryItem{ResponseID: "response", ItemID: "item", GeneratedSamples: 480, QueuedSamples: 480, PlayedSamples: 480}
	update := SpeechDeliveryUpdate{Epoch: binding.Epoch, PresentationGeneration: source.PresentationGeneration, Item: &item}
	got, err := j.UpdateSpeechDelivery(ctx, source.ID, update)
	if err != nil || got.OutputComplete || got.Items[0].PlaybackComplete {
		t.Fatalf("sample equality became completion without acknowledgements: %+v %v", got, err)
	}
	update.Item, update.OutputComplete = nil, true
	got, err = j.UpdateSpeechDelivery(ctx, source.ID, update)
	if err != nil || !got.OutputComplete || got.Items[0].PlaybackComplete {
		t.Fatalf("provider completion did not persist independently of rendering: %+v %v", got, err)
	}
	item.PlaybackComplete = true
	update.Item, update.OutputComplete = &item, false
	if _, err := j.UpdateSpeechDelivery(ctx, source.ID, update); err != nil {
		t.Fatal(err)
	}
	reopened := reopenVoiceJournal(t, j, root)
	defer reopened.Close()
	got, err = reopened.SpeechDelivery(ctx, source.ID)
	if err != nil || !got.OutputComplete || !got.Items[0].PlaybackComplete {
		t.Fatalf("restart lost independent completion evidence: %+v %v", got, err)
	}
	if err := reopened.CreateSpeechDelivery(ctx, source); err != nil {
		t.Fatalf("idempotent creation rejected a completed delivery: %v", err)
	}
	item.PlaybackComplete = false
	got, err = reopened.UpdateSpeechDelivery(ctx, source.ID, update)
	if err != nil || !got.OutputComplete || !got.Items[0].PlaybackComplete {
		t.Fatalf("late cumulative acknowledgement erased completion: %+v %v", got, err)
	}
}

func TestVoiceJournalSpeechCompletionFencesFurtherAudio(t *testing.T) {
	t.Parallel()
	j, _, binding := voiceJournalFixture(t)
	ctx := context.Background()
	source := voiceJournalDelivery(binding)
	if err := j.CreateSpeechDelivery(ctx, source); err != nil {
		t.Fatal(err)
	}
	item := SpeechDeliveryItem{ResponseID: "response", ItemID: "item", GeneratedSamples: 480, QueuedSamples: 480, PlayedSamples: 240, PlaybackComplete: true}
	update := SpeechDeliveryUpdate{Epoch: binding.Epoch, PresentationGeneration: source.PresentationGeneration, Item: &item}
	if _, err := j.UpdateSpeechDelivery(ctx, source.ID, update); !errors.Is(err, ErrVoiceConflict) {
		t.Fatalf("partial rendering claimed completion: %v", err)
	}
	item.PlaybackComplete = false
	update.OutputComplete = true
	if _, err := j.UpdateSpeechDelivery(ctx, source.ID, update); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*SpeechDeliveryItem){
		func(i *SpeechDeliveryItem) { i.ItemID = "later-item" },
		func(i *SpeechDeliveryItem) { i.GeneratedSamples++ },
	} {
		changed := item
		change(&changed)
		update.Item = &changed
		if _, err := j.UpdateSpeechDelivery(ctx, source.ID, update); !errors.Is(err, ErrVoiceStale) {
			t.Fatalf("completed output acquired new audio: %v", err)
		}
	}
	item.PlayedSamples, item.PlaybackComplete = 480, true
	update.Item, update.Interrupted = &item, true
	got, err := j.UpdateSpeechDelivery(ctx, source.ID, update)
	if err != nil || !got.OutputComplete || !got.Items[0].PlaybackComplete || !got.Interrupted {
		t.Fatalf("late rendering evidence was discarded after output completion: %+v %v", got, err)
	}
}

func TestVoiceJournalMaxSpeechGenerationSurvivesReopen(t *testing.T) {
	t.Parallel()
	j, root, binding := voiceJournalFixture(t)
	ctx := context.Background()
	if got, err := j.MaxSpeechGeneration(ctx, binding.ID, binding.Epoch); err != nil || got != 0 {
		t.Fatalf("fresh binding generation = %d, %v", got, err)
	}
	// Insert out of order and across decimal widths. Neither rowid nor lexical
	// order identifies the greatest reserved generation.
	for _, generation := range []uint64{2, 100, 10, 9} {
		delivery := voiceJournalDelivery(binding)
		delivery.ID = "generation-" + strconv.FormatUint(generation, 10)
		delivery.PresentationGeneration = generation
		if err := j.CreateSpeechDelivery(ctx, delivery); err != nil {
			t.Fatal(err)
		}
		if _, err := j.UpdateSpeechDelivery(ctx, delivery.ID, SpeechDeliveryUpdate{Epoch: binding.Epoch, PresentationGeneration: generation, Interrupted: true}); err != nil {
			t.Fatal(err)
		}
	}
	reopened := reopenVoiceJournal(t, j, root)
	t.Cleanup(func() { _ = reopened.Close() })
	if got, err := reopened.MaxSpeechGeneration(ctx, binding.ID, binding.Epoch); err != nil || got != 100 {
		t.Fatalf("reopened interrupted generation floor = %d, %v", got, err)
	}
	next := voiceJournalDelivery(binding)
	next.ID, next.PresentationGeneration = "next-generation", 101
	if err := reopened.CreateSpeechDelivery(ctx, next); err != nil {
		t.Fatal(err)
	}
	next.ID = "conflicting-generation"
	if err := reopened.CreateSpeechDelivery(ctx, next); !errors.Is(err, ErrVoiceConflict) {
		t.Fatalf("duplicate durable generation accepted: %v", err)
	}
	if got, err := reopened.MaxSpeechGeneration(ctx, binding.ID, binding.Epoch); err != nil || got != 101 {
		t.Fatalf("new durable generation floor = %d, %v", got, err)
	}
}

func TestVoiceJournalMaxSpeechGenerationScopesBindingAndEpoch(t *testing.T) {
	t.Parallel()
	j, _, binding := voiceJournalFixture(t)
	ctx := context.Background()
	delivery := voiceJournalDelivery(binding)
	delivery.PresentationGeneration = ^uint64(0)
	if err := j.CreateSpeechDelivery(ctx, delivery); err != nil {
		t.Fatal(err)
	}
	if got, err := j.MaxSpeechGeneration(ctx, binding.ID, binding.Epoch); err != nil || got != delivery.PresentationGeneration {
		t.Fatalf("unsigned journal generation was narrowed: %d, %v", got, err)
	}
	if _, err := j.MaxSpeechGeneration(ctx, binding.ID, binding.Epoch+"-stale"); !errors.Is(err, ErrVoiceStale) {
		t.Fatalf("stale epoch read a generation floor: %v", err)
	}
	replacement := binding
	replacement.ID, replacement.Epoch = "replacement", "replacement-epoch"
	if err := j.CreateBinding(ctx, replacement, true); err != nil {
		t.Fatal(err)
	}
	if got, err := j.MaxSpeechGeneration(ctx, replacement.ID, replacement.Epoch); err != nil || got != 0 {
		t.Fatalf("takeover inherited another binding's generation: %d, %v", got, err)
	}
	if _, err := j.MaxSpeechGeneration(ctx, binding.ID, binding.Epoch); !errors.Is(err, ErrVoiceStale) {
		t.Fatalf("retired binding supplied a generation floor: %v", err)
	}
}

func voiceJournalChangeCount(t *testing.T, journal *VoiceJournal) int64 {
	t.Helper()
	var count int64
	// The journal owns a single SQLite connection, so this counts real writes
	// across each completed transaction without instrumenting production code.
	if err := journal.db.QueryRowContext(t.Context(), `SELECT total_changes()`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestVoiceJournalUnchangedSpeechProgressDoesNotWrite(t *testing.T) {
	t.Parallel()
	journal, _, binding := voiceJournalFixture(t)
	source := voiceJournalDelivery(binding)
	if err := journal.CreateSpeechDelivery(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	item := SpeechDeliveryItem{ResponseID: "response", ItemID: "item", GeneratedSamples: 480, QueuedSamples: 480, PlayedSamples: 240}
	transcript := "fixture-862"
	update := SpeechDeliveryUpdate{Epoch: binding.Epoch, PresentationGeneration: source.PresentationGeneration, Item: &item, GeneratedTranscript: &transcript}
	apply := func(writes int64) SpeechDelivery {
		t.Helper()
		before := voiceJournalChangeCount(t, journal)
		got, err := journal.UpdateSpeechDelivery(t.Context(), source.ID, update)
		if err != nil {
			t.Fatal(err)
		}
		if changed := voiceJournalChangeCount(t, journal) - before; changed != writes {
			t.Errorf("speech update wrote %d rows, want %d", changed, writes)
		}
		stored, err := journal.SpeechDelivery(t.Context(), source.ID)
		if err != nil || !reflect.DeepEqual(got, stored) {
			t.Fatalf("returned progress differs from durable progress: %+v %+v %v", got, stored, err)
		}
		return got
	}
	apply(1)
	apply(0)
	item.PlayedSamples = 480
	apply(1)
	apply(0)
	item.PlaybackComplete = true
	apply(1)
	apply(0)
	item.PlaybackComplete = false
	if got := apply(0); !got.Items[0].PlaybackComplete {
		t.Fatal("duplicate acknowledgement erased rendering completion")
	}
	update.OutputComplete = true
	apply(1)
	apply(0)
	transcript += "-tail"
	apply(1)
	apply(0)
	update.Interrupted = true
	apply(1)
	apply(0)
	update.Interrupted, update.OutputComplete = false, false
	if got := apply(0); !got.Interrupted || !got.OutputComplete {
		t.Fatal("duplicate acknowledgement erased completion or interruption")
	}
	before := voiceJournalChangeCount(t, journal)
	update.Epoch += "-stale"
	if _, err := journal.UpdateSpeechDelivery(t.Context(), source.ID, update); !errors.Is(err, ErrVoiceStale) {
		t.Fatalf("unchanged values bypassed identity validation: %v", err)
	}
	update.Epoch = binding.Epoch
	item.PlayedSamples--
	if _, err := journal.UpdateSpeechDelivery(t.Context(), source.ID, update); !errors.Is(err, ErrVoiceConflict) {
		t.Fatalf("decreasing watermark bypassed validation: %v", err)
	}
	if voiceJournalChangeCount(t, journal) != before {
		t.Fatal("rejected receipt wrote progress")
	}
}

func TestVoiceJournalUnchangedSpeechProgressPersistsExpiry(t *testing.T) {
	t.Parallel()
	journal, _, binding, source := voiceJournalExpiredOwner(t)
	update := SpeechDeliveryUpdate{Epoch: binding.Epoch, PresentationGeneration: source.PresentationGeneration}
	before := voiceJournalChangeCount(t, journal)
	got, err := journal.UpdateSpeechDelivery(t.Context(), source.ID, update)
	if err != nil || !got.Interrupted {
		t.Fatalf("elapsed binding failed to interrupt delivery: %+v %v", got, err)
	}
	if changed := voiceJournalChangeCount(t, journal) - before; changed != 1 {
		t.Fatalf("expiry wrote %d rows, want 1", changed)
	}
	before = voiceJournalChangeCount(t, journal)
	if _, err := journal.UpdateSpeechDelivery(t.Context(), source.ID, update); err != nil {
		t.Fatal(err)
	}
	if voiceJournalChangeCount(t, journal) != before {
		t.Error("unchanged expired receipt rewrote delivery")
	}
	stored, err := journal.SpeechDelivery(t.Context(), source.ID)
	if err != nil || !stored.Interrupted {
		t.Fatalf("expiry interruption was not durable: %+v %v", stored, err)
	}
}
