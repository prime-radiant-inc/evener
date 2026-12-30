package hub

import (
	"context"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
)

type messageWindowTimingKey struct{}

// A single turns request can retry a source or fall back to a thread read.
// Its source calls run serially, so one request owns these counters.
type messageWindowTiming struct {
	started  time.Time
	source   string
	duration time.Duration
	attempts int
	received messageWindowSize
}

func startMessageWindowTiming(ctx context.Context) (context.Context, *messageWindowTiming) {
	timing := &messageWindowTiming{started: time.Now(), source: "none"}
	return context.WithValue(ctx, messageWindowTimingKey{}, timing), timing
}

type messageWindowSize struct {
	turns, items, bodyBytes int
}

// Count the inline fields only. Attachment arrays and envelope sizes would
// require re-encoding the response just to log it.
func (s *messageWindowSize) add(turns []appwire.Turn) {
	s.turns += len(turns)
	for i := range turns {
		items := turns[i].Items
		s.items += len(items)
		for j := range items {
			s.bodyBytes += transcriptWindowInlineBytes(&items[j])
		}
	}
}

func (s *messageWindowTiming) record(source appsource.Source, started time.Time, turns []appwire.Turn, overlay []appwire.OverlayItem) {
	s.source = "daemon"
	if _, remote := source.(*appsource.RemoteHubSource); remote {
		s.source = "remote"
	}
	s.duration += time.Since(started)
	s.attempts++
	s.received.add(turns)
	s.received.items += len(overlay)
	for i := range overlay {
		s.received.bodyBytes += transcriptWindowInlineBytes(&overlay[i].Item)
	}
}

func (s *messageWindowTiming) log(relays *hubRelay, turns []appwire.Turn, failed bool) {
	total := time.Since(s.started)
	if total < 500*time.Millisecond || relays == nil || relays.log == nil {
		return
	}
	var sent messageWindowSize
	sent.add(turns)
	relays.log.Info("slow message window",
		"total_ms", total.Milliseconds(), "source", s.source, "source_ms", s.duration.Milliseconds(),
		"attempts", s.attempts, "source_turns", s.received.turns, "source_items", s.received.items,
		"source_body_bytes", s.received.bodyBytes, "turns", sent.turns, "items", sent.items,
		"body_bytes", sent.bodyBytes, "failed", failed)
}
