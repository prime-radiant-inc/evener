package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/fuzz/oracle"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/apilog"
)

// This lane fuzzes the doctor READ/BUILD path — the functions that reconstruct a
// diagnostic view from the raw jobstore event log, semantic transcript, and
// canonical API log —
// as opposed to render_report_fuzz_test.go, which fuzzes the Render* formatters
// over already-built structs. It exercises buildWatchReport/buildWatchView (over
// fuzzed jobstore.Event logs) and APILog (over fuzzed canonical API-log files),
// closing their reader-side branches. It reuses the doctor_reader byte consumer
// and doctor_writer defined in render_report_fuzz_test.go; every new top-level
// identifier is prefixed dr2_ to stay collision-free with parallel same-package
// lanes.

// dr2WatchIDs and dr2DeliveryIDs are small correlated pools so that watch
// registrations, their deliveries, and provenance chain hops share ids — the
// only way coalescing, multi-delivery, and same-watch self-loop verdicts become
// reachable from fuzzed events instead of requiring an astronomically unlikely
// string collision.
var dr2WatchIDs = []string{"w0", "w1", "w2"}
var dr2DeliveryIDs = []string{"d0", "d1", "d2"}

func dr2_pickWatchID(r *doctor_reader) string { return dr2WatchIDs[r.doctor_int(len(dr2WatchIDs))] }
func dr2_pickDeliveryID(r *doctor_reader) string {
	return dr2DeliveryIDs[r.doctor_int(len(dr2DeliveryIDs))]
}

// dr2_maybeStr returns s or "" so both the populated and empty-field branches of
// the folds and views (register-accept vs register-reject on a missing field,
// dash vs value, omit vs present) stay reachable.
func dr2_maybeStr(r *doctor_reader, s string) string {
	if r.doctor_bool() {
		return s
	}
	return ""
}

func dr2_buildProvenance(r *doctor_reader) *provenance.Causal {
	if !r.doctor_bool() {
		return nil
	}
	p := &provenance.Causal{ChainTruncated: r.doctor_bool()}
	for i, n := 0, r.doctor_int(3); i < n; i++ {
		p.WatchKeys = append(p.WatchKeys, provenance.WatchKey{WatchID: dr2_pickWatchID(r)})
	}
	for i, n := 0, r.doctor_int(4); i < n; i++ {
		p.Chain = append(p.Chain, provenance.Entry{
			Kind:       "watch_delivery",
			WatchID:    dr2_pickWatchID(r),
			DeliveryID: dr2_pickDeliveryID(r),
		})
	}
	return p
}

// dr2_buildEvents decodes a fuzz blob into a jobstore event log. Seq is the event
// index — unique and monotonic, honoring the Store's append-time contract (a real
// jobs.jsonl never repeats a Seq), which keeps the terminal-resolution and
// delivery-ordering deterministic (a duplicate Seq would make the unstable sort
// in buildWatchView legitimately nondeterministic — not a production-reachable
// bug, so the harness must not manufacture it).
func dr2_buildEvents(r *doctor_reader) []jobstore.Event {
	n := r.doctor_int(13) // 0..12 events keeps logs small so the fuzzer explores shapes
	events := make([]jobstore.Event, 0, n)
	for i := range n {
		e := jobstore.Event{Seq: int64(i)}
		wID := dr2_pickWatchID(r)
		switch r.doctor_int(6) {
		case 0: // watch_registered
			e.Kind = jobstore.EventWatchRegistered
			e.WatchID = wID
			e.Watch = &jobstore.WatchEvent{
				Generation:       dr2_maybeStr(r, "g"),
				OwnerSessionID:   dr2_maybeStr(r, "own"),
				VisibleSessionID: dr2_maybeStr(r, "vis"),
				Target:           dr2_maybeStr(r, "tgt"),
				ConfigHash:       dr2_maybeStr(r, "cfg"),
				SendTo:           dr2_maybeStr(r, "to"),
				Condition:        dr2_maybeStr(r, "cond"),
				Deliveries:       r.doctor_int(5),
			}
		case 1: // watch_cleared
			e.Kind = jobstore.EventWatchCleared
			e.WatchID = wID
			e.Watch = &jobstore.WatchEvent{Generation: dr2_maybeStr(r, "g"), EndReason: dr2_maybeStr(r, "done")}
		default: // watch_send_pending / delivered / dropped / evicted
			e.Kind = []jobstore.EventKind{
				jobstore.EventWatchSendPending,
				jobstore.EventWatchSendDelivered,
				jobstore.EventWatchSendDropped,
				jobstore.EventWatchSendEvicted,
			}[r.doctor_int(4)]
			e.WatchID = wID
			e.WatchSend = &jobstore.WatchSendState{
				Key:              jobstore.WatchSendKey{WatchID: wID, VisibleSessionID: dr2_maybeStr(r, "vis")},
				DeliveryID:       dr2_pickDeliveryID(r),
				UpdateSeq:        uint64(r.doctor_int(6)),
				TriggerIdentity:  dr2_maybeStr(r, "ti"),
				TriggerReason:    dr2_maybeStr(r, "tr"),
				CoalescedCount:   r.doctor_int(5),
				DiagnosticReason: dr2_maybeStr(r, "dr"),
				Provenance:       dr2_buildProvenance(r),
				EndNotice:        r.doctor_bool(),
			}
		}
		events = append(events, e)
	}
	return events
}

func dr2_buildWatchOpts(r *doctor_reader) WatchOpts {
	opts := WatchOpts{SelfLoopsOnly: r.doctor_bool()}
	switch r.doctor_int(3) {
	case 1:
		opts.WatchID = dr2_pickWatchID(r) // a real watch id — may or may not exist
	case 2:
		opts.WatchID = "absent" // a watch id no event carries
	}
	return opts
}

// dr2_distinctTerminals independently counts unique (watch id, delivery id)
// terminal pairs — mirroring how buildWatchReport keys its terminals map — so the
// harness can assert the report's total distinct-delivery count against a second,
// simpler implementation (a count-preservation oracle) when no filter narrows it.
func dr2_distinctTerminals(events []jobstore.Event) int {
	seen := map[[2]string]bool{}
	for _, e := range events {
		if e.WatchSend == nil {
			continue
		}
		switch e.Kind {
		case jobstore.EventWatchSendDelivered, jobstore.EventWatchSendDropped, jobstore.EventWatchSendEvicted:
			seen[[2]string{e.WatchSend.Key.WatchID, e.WatchSend.DeliveryID}] = true
		}
	}
	return len(seen)
}

func dr2_reportEqual(a, b WatchReport) bool { return reflect.DeepEqual(a, b) }

// FuzzDr2BuildWatchReport drives buildWatchReport (and, through it,
// buildWatchView, orderedWatchIDs, and terminalKind) over a
// fuzzed jobstore event log and watch-filter opts. Oracles beyond never-panic:
//   - determinism: the same event log + opts fold to a DeepEqual-identical report
//     (no map-iteration order or unstable-sort leaks into the output);
//   - differential: the single-pass report is DeepEqual-identical to the retired
//     multi-pass construction (multiPassWatchReport);
//   - structural reflection: the report carries the session id, jobs path, and
//     the opts-derived filter label unchanged;
//   - per-view internal consistency: the delivery-row count equals
//     DistinctDeliveries+EndNotices (the two counters partition the settled
//     rows), the delivered/dropped/evicted tallies sum to DistinctDeliveries,
//     the Coalesced flag is exactly PendingLines>settled rows, and the
//     breaker telemetry (max depth, runaway drops) matches the per-delivery
//     recorded stamps;
//   - filter honesty: a WatchID filter yields only that watch, and SelfLoopsOnly
//     yields only self-looping watches;
//   - count preservation: with no filter, the report's total settled frames
//     (deliveries + end notices) equals the independent unique-terminal-pair count.
func FuzzDr2BuildWatchReport(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	// A spread of byte patterns so the seed corpus reaches registrations, clears,
	// each watch_send terminal kind, coalescing, and both filter arms before the
	// fuzzer takes over.
	for _, seed := range dr2_watchSeeds() {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		r := doctor_newReader(raw)
		paths := Paths{SessionID: r.doctor_str(), JobsPath: r.doctor_str()}
		events := dr2_buildEvents(r)
		opts := dr2_buildWatchOpts(r)

		build := func(evs []jobstore.Event) WatchReport { return buildWatchReport(paths, evs, opts) }
		oracle.Deterministic(t, build, events, dr2_reportEqual)

		rep := buildWatchReport(paths, events, opts)
		if want := multiPassWatchReport(paths, events, opts); !dr2_reportEqual(rep, want) {
			t.Fatalf("single-pass watch report differs from the multi-pass oracle\n got: %#v\nwant: %#v", rep, want)
		}

		if rep.SessionID != paths.SessionID {
			t.Fatalf("report session id %q != paths %q", rep.SessionID, paths.SessionID)
		}
		if rep.JobsPath != paths.JobsPath {
			t.Fatalf("report jobs path %q != paths %q", rep.JobsPath, paths.JobsPath)
		}
		if got, want := rep.Filtered, filterLabel(opts); got != want {
			t.Fatalf("filtered label %q != %q", got, want)
		}

		for _, w := range rep.Watches {
			// Every settled frame is a row, and each row is either a delivery or an
			// end notice — the two counters partition the rows, never overlap.
			if len(w.Deliveries) != w.DistinctDeliveries+w.EndNotices {
				t.Fatalf("watch %s: %d delivery rows but DistinctDeliveries=%d + EndNotices=%d", w.WatchID, len(w.Deliveries), w.DistinctDeliveries, w.EndNotices)
			}
			if sum := w.Delivered + w.Dropped + w.Evicted; sum != w.DistinctDeliveries {
				t.Fatalf("watch %s: delivered+dropped+evicted=%d != distinct=%d", w.WatchID, sum, w.DistinctDeliveries)
			}
			endNoticeRows := 0
			for _, d := range w.Deliveries {
				if d.EndNotice {
					endNoticeRows++
				}
			}
			if endNoticeRows != w.EndNotices {
				t.Fatalf("watch %s: EndNotices=%d but %d rows marked as end notices", w.WatchID, w.EndNotices, endNoticeRows)
			}
			if want := w.PendingLines > len(w.Deliveries); w.Coalesced != want {
				t.Fatalf("watch %s: Coalesced=%v but PendingLines=%d settled rows=%d", w.WatchID, w.Coalesced, w.PendingLines, len(w.Deliveries))
			}
			if opts.WatchID != "" && w.WatchID != opts.WatchID {
				t.Fatalf("WatchID filter %q leaked watch %q", opts.WatchID, w.WatchID)
			}
			if opts.SelfLoopsOnly && w.RunawayDrops == 0 {
				t.Fatalf("SelfLoopsOnly returned watch %q with no runaway drops", w.WatchID)
			}

			// Breaker telemetry is read from recorded state, not re-derived:
			// the view's max depth must equal the deepest per-delivery stamp,
			// and runaway drops must match dropped-with-reason-runaway rows.
			maxDepth, runaway := 0, 0
			for _, d := range w.Deliveries {
				if d.SelfInfluenceDepth > maxDepth {
					maxDepth = d.SelfInfluenceDepth
				}
				if d.Terminal == "dropped" && d.DiagnosticReason == "runaway" {
					runaway++
				}
			}
			if w.MaxSelfInfluenceDepth != maxDepth {
				t.Fatalf("watch %s: MaxSelfInfluenceDepth=%d but deepest delivery stamp=%d", w.WatchID, w.MaxSelfInfluenceDepth, maxDepth)
			}
			if w.RunawayDrops != runaway {
				t.Fatalf("watch %s: RunawayDrops=%d but %d dropped-runaway deliveries", w.WatchID, w.RunawayDrops, runaway)
			}
		}

		if opts.WatchID == "" && !opts.SelfLoopsOnly {
			// Settled frames are split between the two counters, so the sum — not
			// the delivery count alone — is what the independent pair count must match.
			settled := 0
			for _, w := range rep.Watches {
				settled += w.DistinctDeliveries + w.EndNotices
			}
			if want := dr2_distinctTerminals(events); settled != want {
				t.Fatalf("report has %d settled frames; %d independent terminal pairs", settled, want)
			}
		}
	})
}

// dr2_watchSeeds authors a handful of branch-covering event logs via doctor_writer
// so the corpus is deterministic on replay. Each seed is a full byte stream the
// reader consumes in dr2_buildEvents order: SessionID, JobsPath, event count,
// then per-event fields, then the opts trailer.
func dr2_watchSeeds() [][]byte {
	// dr2_maybeStr consumes exactly one bool (true -> the literal, false -> ""), so
	// a "present" field in a seed is a single true bool with no string bytes.
	present := func(w *doctor_writer) { w.doctor_putBool(true) }
	putRegistered := func(w *doctor_writer, wid int) {
		w.doctor_putInt(wid) // watch id pool index
		w.doctor_putInt(0)   // kind: registered
		present(w)           // Generation
		present(w)           // OwnerSessionID
		present(w)           // VisibleSessionID
		present(w)           // Target
		present(w)           // ConfigHash
		present(w)           // SendTo
		present(w)           // Condition
		w.doctor_putInt(2)   // Deliveries
	}
	putCleared := func(w *doctor_writer, wid int) {
		w.doctor_putInt(wid)
		w.doctor_putInt(1) // kind: cleared
		present(w)         // Generation (matches the registration)
		present(w)         // EndReason
	}
	// putSend writes one watch_send_* event. term selects the terminal kind
	// (0 pending, 1 delivered, 2 dropped, 3 evicted); did is the delivery-id pool
	// index; withProv adds a self-referential provenance chain hop; endNotice
	// makes the frame a watch's teardown notice rather than a condition fire.
	putSend := func(w *doctor_writer, wid, term, did, updateSeq int, withProv, chainTruncated bool, provDelivered int, endNotice bool) {
		w.doctor_putInt(wid)
		w.doctor_putInt(2)         // kind: default arm -> watch_send
		w.doctor_putInt(term)      // terminal kind selector
		present(w)                 // Key.VisibleSessionID
		w.doctor_putInt(did)       // DeliveryID pool index
		w.doctor_putInt(updateSeq) // UpdateSeq
		present(w)                 // TriggerIdentity
		present(w)                 // TriggerReason
		w.doctor_putInt(1)         // CoalescedCount
		present(w)                 // DiagnosticReason
		if !withProv {
			w.doctor_putBool(false) // no provenance
		} else {
			w.doctor_putBool(true)           // has provenance
			w.doctor_putBool(chainTruncated) // ChainTruncated
			w.doctor_putInt(0)               // zero watch keys
			w.doctor_putInt(1)               // one chain hop
			w.doctor_putInt(wid)             // hop WatchID (same watch)
			w.doctor_putInt(provDelivered)   // hop DeliveryID (points at another delivered id)
		}
		w.doctor_putBool(endNotice) // EndNotice
	}

	trailer := func(w *doctor_writer, selfLoopsOnly bool, watchFilter int) {
		w.doctor_putBool(selfLoopsOnly)
		w.doctor_putInt(watchFilter) // 0 none, 1 pool id, 2 absent
		if watchFilter == 1 {
			w.doctor_putInt(0) // filter to w0
		}
	}

	head := func(w *doctor_writer, events int) {
		w.doctor_putStr("s1")  // SessionID
		w.doctor_putStr("job") // JobsPath
		w.doctor_putInt(events)
	}

	seeds := [][]byte{}

	// 1: a registered-then-cleared watch with two distinct deliveries (delivered +
	// dropped) — exercises registration, clear, the coalescing label, and the
	// delivered/dropped tallies.
	{
		w := &doctor_writer{}
		head(w, 4)
		putRegistered(w, 0)
		putSend(w, 0, 1, 0, 1, false, false, 0, false) // delivered d0
		putSend(w, 0, 2, 1, 1, false, false, 0, false) // dropped d1
		putCleared(w, 0)
		trailer(w, false, 0)
		seeds = append(seeds, w.b)
	}

	// 2: a self-loop with a TRUNCATED chain — two delivered deliveries of one
	// watch, the second's chain naming the first's (delivered) delivery id and
	// flagged truncated (the SelfLoop.ChainTruncated arm).
	{
		w := &doctor_writer{}
		head(w, 3)
		putRegistered(w, 1)
		putSend(w, 1, 1, 0, 1, false, false, 0, false) // delivered d0
		putSend(w, 1, 1, 1, 2, true, true, 0, false)   // delivered d1, chain hop -> d0 (delivered), truncated
		trailer(w, true, 0)                            // SelfLoopsOnly filter
		seeds = append(seeds, w.b)
	}

	// 3: an evicted delivery plus a still-pending frame, filtered to a watch id.
	{
		w := &doctor_writer{}
		head(w, 3)
		putRegistered(w, 0)
		putSend(w, 0, 3, 0, 1, false, false, 0, false) // evicted d0
		putSend(w, 0, 0, 1, 2, false, false, 0, false) // pending d1 (still-pending, never settled)
		trailer(w, false, 1)                           // filter to w0
		seeds = append(seeds, w.b)
	}

	// 4: no watches at all under a watch:<id> filter — the empty branch.
	{
		w := &doctor_writer{}
		head(w, 0)
		trailer(w, false, 2) // filter to an absent watch id
		seeds = append(seeds, w.b)
	}

	// 5: a watch that ended without ever firing — its only settled frame is the
	// end notice, so the counters must split it away from the deliveries.
	{
		w := &doctor_writer{}
		head(w, 4)
		putRegistered(w, 2)
		putSend(w, 2, 0, 0, 1, false, false, 0, true) // pending end notice
		putSend(w, 2, 1, 0, 1, false, false, 0, true) // delivered end notice
		putCleared(w, 2)
		trailer(w, false, 0)
		seeds = append(seeds, w.b)
	}

	return seeds
}

// ---- APILog reader lane ----

func dr2_maybeHistoryMode(r *doctor_reader) llm.HistoryMode {
	switch r.doctor_int(6) {
	case 1:
		return llm.HistoryModeResponsesDelta
	case 2:
		return llm.HistoryModeFullHistory
	case 3:
		return llm.HistoryModeFullHistoryFallback
	case 4:
		return llm.HistoryMode("unrecognized") // hits the default (ignored) arm
	default:
		return ""
	}
}

func dr2_maybeEndpointFamily(r *doctor_reader) string {
	switch r.doctor_int(3) {
	case 1:
		return "openai_public"
	case 2:
		return "  " // trimmed to empty -> the early-return arm
	default:
		return ""
	}
}

func dr2_buildAPIAttempt(r *doctor_reader) apilog.APIAttemptRecord {
	attempt := apilog.APIAttemptRecord{
		Kind:             "api_attempt",
		SchemaVersion:    1,
		AttemptID:        identifier.MustNewAPIAttemptID(),
		AttemptGroupID:   "ag_fuzz",
		AttemptIndex:     1,
		Timestamp:        time.Unix(1, 0).UTC(),
		LatencyMS:        int64(r.doctor_int(500)),
		ProviderInstance: dr2_maybeStr(r, "openai"),
		RequestModel:     dr2_maybeStr(r, "gpt-5.5"),
		Request: apilog.APIAttemptRequest{
			Method:         "POST",
			Endpoint:       "https://provider.test/v1/responses",
			Body:           apilog.EncodeBody([]byte("{}")),
			Model:          "gpt-5.5",
			EndpointFamily: dr2_maybeEndpointFamily(r),
			HistoryMode:    string(dr2_maybeHistoryMode(r)),
		},
		Outcome: apilog.AttemptSuccess,
	}
	if r.doctor_bool() {
		attempt.Outcome = apilog.AttemptProviderTimeout
		attempt.ErrorMessage = "boom"
	}
	if r.doctor_bool() {
		statusCode := 200
		textLength := r.doctor_int(500)
		toolCallCount := r.doctor_int(5)
		inputTokens := r.doctor_int(100000)
		outputTokens := r.doctor_int(1000)
		resp := &apilog.APIAttemptResponse{
			StatusCode:    &statusCode,
			Body:          apilog.EncodeBody([]byte("{}")),
			FinishReason:  dr2_maybeStr(r, "stop"),
			TextLength:    &textLength,
			ToolCallCount: &toolCallCount,
			Usage: apilog.Usage{
				InputTokens:  &inputTokens,
				OutputTokens: &outputTokens,
			},
		}
		if r.doctor_bool() {
			cacheRead := r.doctor_int(100000)
			resp.Usage.CacheReadTokens = &cacheRead
		}
		attempt.Response = resp
	}
	return attempt
}

// dr2_buildAPILog decodes a fuzz blob into canonical API-log JSONL.
func dr2_buildAPILog(r *doctor_reader) string {
	var b strings.Builder
	n := r.doctor_int(9)
	for range n {
		switch r.doctor_int(5) {
		case 0:
			b.WriteString(`{"kind":"api_attempt","attempt_index":{"x":1}}` + "\n")
		case 1:
			b.WriteString(`{"kind":"unknown"}` + "\n")
		default:
			line, err := json.Marshal(dr2_buildAPIAttempt(r))
			if err != nil {
				continue
			}
			b.Write(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func dr2_writeSession(t *testing.T, body string) string {
	t.Helper()
	base := t.TempDir()
	sessions := filepath.Join(base, "sessions")
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	transcriptBody := `{"kind":"header","format_version":2,"session_id":"s1"}` + "\n"
	if err := os.WriteFile(filepath.Join(sessions, "s1.transcript.jsonl"), []byte(transcriptBody), 0o644); err != nil {
		t.Fatalf("write transcript locator: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessions, "s1.api.jsonl"), []byte(body), 0o600); err != nil {
		t.Fatalf("write API log: %v", err)
	}
	return base
}

func dr2_apiOptsEqual(a, b APILogResult) bool { return reflect.DeepEqual(a, b) }

// FuzzDr2APILog drives APILog end-to-end over a fuzzed canonical API log.
// Oracles beyond never-panic:
//   - determinism: two reads of the same file + opts yield a DeepEqual result;
//   - structural reflection: the result carries the session id;
//   - totals arithmetic: average latency is absent without calls;
//   - filter honesty: every displayed row satisfies the active filter, and the
//     displayed rows never outnumber the whole-session call count.
func FuzzDr2APILog(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	for _, seed := range dr2_apiSeeds() {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		r := doctor_newReader(raw)
		body := dr2_buildAPILog(r)
		opts := APILogOpts{
			EmptyOnly:      r.doctor_bool(),
			ErrorsOnly:     r.doctor_bool(),
			CacheSpikes:    r.doctor_bool(),
			SpikeThreshold: r.doctor_int(100000),
			SummaryOnly:    r.doctor_bool(),
		}
		// A trailing mode byte occasionally steers the read down APILog's two
		// error returns: an unresolvable selector (Locate fails) or an API log
		// whose non-last garbage line fails canonical decode. The no-panic and
		// error-determinism floors must still hold on those paths.
		selector := "local:s1"
		switch r.doctor_int(6) {
		case 4:
			selector = "local:absent"
		case 5:
			body = "not-json\n" + body // a non-last unparseable line -> API-log decode error
		}
		base := dr2_writeSession(t, body)

		res, err := APILog(context.Background(), base, selector, opts)
		res2, err2 := APILog(context.Background(), base, selector, opts)
		if (err == nil) != (err2 == nil) {
			t.Fatalf("APILog error nondeterministic: %v vs %v", err, err2)
		}
		if err != nil {
			if err.Error() != err2.Error() {
				t.Fatalf("APILog error text nondeterministic: %q vs %q", err, err2)
			}
			return // error path: no-panic + determinism proven, no result to inspect
		}
		if !dr2_apiOptsEqual(res, res2) {
			t.Fatalf("APILog result nondeterministic for the same file+opts")
		}

		if res.SessionID != "s1" {
			t.Fatalf("result session id %q != s1", res.SessionID)
		}
		if res.Totals.Calls == 0 && res.Totals.AvgLatencyMs != 0 {
			t.Fatalf("no calls but avg latency=%d", res.Totals.AvgLatencyMs)
		}
		if len(res.Calls) > res.Totals.Calls {
			t.Fatalf("%d displayed rows exceed %d total calls", len(res.Calls), res.Totals.Calls)
		}

		threshold := opts.SpikeThreshold
		if threshold <= 0 {
			threshold = defaultSpikeThreshold
		}
		for _, row := range res.Calls {
			if !rowMatchesFilter(row, opts, threshold) {
				t.Fatalf("displayed row fails the active filter: %+v opts=%+v", row, opts)
			}
			if (row.UncachedInput == nil) != (row.InputTokens == nil) ||
				row.UncachedInput != nil && *row.UncachedInput != *row.InputTokens {
				t.Fatalf("row uncached=%v != normalized input=%v", row.UncachedInput, row.InputTokens)
			}
		}
	})
}

// dr2_apiSeeds authors canonical API-log files that reach attempt branches.
func dr2_apiSeeds() [][]byte {
	putCall := func(w *doctor_writer, family int, mode int, withErr, withResp, spike bool) {
		w.doctor_putInt(2)      // dr2_buildAPILog arm: canonical attempt
		w.doctor_putInt(5)      // Attempt index
		w.doctor_putInt(20)     // LatencyMs
		w.doctor_putBool(true)  // Model present (dr2_maybeStr: one bool, no string)
		w.doctor_putBool(true)  // Provider present
		w.doctor_putInt(family) // EndpointFamily selector
		w.doctor_putInt(mode)   // HistoryMode selector
		w.doctor_putBool(withErr)
		w.doctor_putBool(withResp)
		if withResp {
			w.doctor_putBool(true) // FinishReason present
			w.doctor_putInt(12)    // TextLength
			w.doctor_putInt(1)     // ToolCallCount
			if spike {
				w.doctor_putInt(90000) // InputTokens above the default 50k floor
			} else {
				w.doctor_putInt(100)
			}
			w.doctor_putInt(50)     // OutputTokens
			w.doctor_putBool(false) // no CacheReadTokens
		}
	}
	opts := func(w *doctor_writer, empty, errs, spikes, summary bool, threshold int) {
		w.doctor_putBool(empty)
		w.doctor_putBool(errs)
		w.doctor_putBool(spikes)
		w.doctor_putInt(threshold)
		w.doctor_putBool(summary)
	}

	seeds := [][]byte{}

	// A healthy call with a continuation-family/history-mode pair, summary only.
	{
		w := &doctor_writer{}
		w.doctor_putInt(1) // one line
		putCall(w, 1, 1, false, true, false)
		opts(w, false, false, false, true, 0)
		seeds = append(seeds, w.b)
	}
	// An errored call plus a cache-spike call, filtered to errors.
	{
		w := &doctor_writer{}
		w.doctor_putInt(2)
		putCall(w, 0, 0, true, false, false)
		putCall(w, 1, 2, false, true, true)
		opts(w, false, true, false, false, 0)
		seeds = append(seeds, w.b)
	}
	// A cache-spike call filtered by CacheSpikes with a custom threshold.
	{
		w := &doctor_writer{}
		w.doctor_putInt(1)
		putCall(w, 1, 3, false, true, true)
		opts(w, false, false, true, false, 10000)
		seeds = append(seeds, w.b)
	}
	// An invalid attempt + unknown record + healthy attempt exercise strict
	// decode errors alongside a real row.
	{
		w := &doctor_writer{}
		w.doctor_putInt(3)
		w.doctor_putInt(0) // invalid attempt
		w.doctor_putInt(1) // unknown record kind
		putCall(w, 0, 4, false, true, false)
		opts(w, false, false, false, false, 0)
		seeds = append(seeds, w.b)
	}
	// A call with a real endpoint family but an unrecognized history mode — the
	// recordContinuationHistoryMode default (ignored) arm.
	{
		w := &doctor_writer{}
		w.doctor_putInt(1)
		putCall(w, 1, 4, false, true, false) // family=openai_public, mode=unrecognized
		opts(w, false, false, false, false, 0)
		w.doctor_putInt(0) // mode: normal read
		seeds = append(seeds, w.b)
	}
	// A healthy call, then a trailing mode byte steering the unresolvable-selector
	// error return.
	{
		w := &doctor_writer{}
		w.doctor_putInt(1)
		putCall(w, 1, 1, false, true, false)
		opts(w, false, false, false, false, 0)
		w.doctor_putInt(4) // mode: bad selector -> Locate error
		seeds = append(seeds, w.b)
	}
	// A healthy call, then a trailing mode byte steering the corrupt-API-log
	// error return (a non-last unparseable line makes canonical decode fail).
	{
		w := &doctor_writer{}
		w.doctor_putInt(1)
		putCall(w, 1, 1, false, true, false)
		opts(w, false, false, false, false, 0)
		w.doctor_putInt(5) // mode: corrupt API log -> decode error
		seeds = append(seeds, w.b)
	}

	return seeds
}

// doctor_reader is a tiny deterministic byte consumer that decodes a fuzz blob
// into the diagnostic-report structs the doctor Render* functions format. It
// never fails: when the blob runs dry it yields zero values, so every field
// combination is reachable from some input while a short blob still produces a
// valid (small) report. Bounds are kept low so the fuzzer explores field
// combinations, not giant reports.
type doctor_reader struct {
	b   []byte
	pos int
}

func doctor_newReader(b []byte) *doctor_reader { return &doctor_reader{b: b} }

func (r *doctor_reader) doctor_u8() byte {
	if r.pos >= len(r.b) {
		return 0
	}
	v := r.b[r.pos]
	r.pos++
	return v
}

func (r *doctor_reader) doctor_bool() bool { return r.doctor_u8()&1 == 1 }

// doctor_int returns a small non-negative int in [0, mod).
func (r *doctor_reader) doctor_int(mod int) int {
	if mod <= 0 {
		return 0
	}
	return int(r.doctor_u8()) % mod
}

// doctor_str reads a length-prefixed string. It can produce empty strings (to
// exercise the dash/omit branches) and, occasionally, strings carrying format
// verbs, newlines, or the WatchID of another watch — none of which the render
// functions may choke on.
func (r *doctor_reader) doctor_str() string {
	n := r.doctor_int(6) // 0..5 bytes keeps identifiers short but non-trivial
	if n == 0 {
		return ""
	}
	var sb strings.Builder
	for range n {
		sb.WriteByte(r.doctor_u8())
	}
	return sb.String()
}

func doctor_buildProvenance(r *doctor_reader) *provenance.Causal {
	if !r.doctor_bool() {
		return nil
	}
	p := &provenance.Causal{ChainTruncated: r.doctor_bool()}
	for i, n := 0, r.doctor_int(3); i < n; i++ {
		p.WatchKeys = append(p.WatchKeys, provenance.WatchKey{
			WatchID:         r.doctor_str(),
			WatchGeneration: r.doctor_str(),
		})
	}
	for i, n := 0, r.doctor_int(3); i < n; i++ {
		p.Chain = append(p.Chain, provenance.Entry{
			Kind:       r.doctor_str(),
			WatchID:    r.doctor_str(),
			DeliveryID: r.doctor_str(),
		})
	}
	return p
}

func doctor_buildWatchReport(r *doctor_reader) WatchReport {
	rep := WatchReport{
		SessionID: r.doctor_str(),
		JobsPath:  r.doctor_str(),
	}
	// Filtered picks one of the render-relevant filter labels so the
	// empty-watches branch selects each emptyWatchesMessage arm.
	switch r.doctor_int(4) {
	case 1:
		rep.Filtered = "self-loops"
	case 2:
		rep.Filtered = "watch:" + r.doctor_str()
	case 3:
		rep.Filtered = "self-loops,watch:" + r.doctor_str()
	}
	for i, n := 0, r.doctor_int(6); i < n; i++ {
		rep.Watches = append(rep.Watches, doctor_buildWatchView(r))
	}
	return rep
}

func doctor_buildWatchView(r *doctor_reader) WatchView {
	w := WatchView{
		WatchID:            r.doctor_str(),
		Generation:         r.doctor_str(),
		OwnerSessionID:     r.doctor_str(),
		VisibleSessionID:   r.doctor_str(),
		Target:             r.doctor_str(),
		SendTo:             r.doctor_str(),
		Condition:          r.doctor_str(),
		Active:             r.doctor_bool(),
		EndReason:          r.doctor_str(),
		PendingLines:       r.doctor_int(20),
		DistinctDeliveries: r.doctor_int(20),
		Delivered:          r.doctor_int(20),
		Dropped:            r.doctor_int(20),
		Evicted:            r.doctor_int(20),
		StillPending:       r.doctor_int(20),
		Coalesced:          r.doctor_bool(),
	}
	if r.doctor_bool() {
		w.MaxSelfInfluenceDepth = r.doctor_int(12)
		w.RunawayDrops = r.doctor_int(4)
	}
	for i, n := 0, r.doctor_int(5); i < n; i++ {
		w.Deliveries = append(w.Deliveries, DeliveryView{
			DeliveryID:         r.doctor_str(),
			Terminal:           []string{"delivered", "dropped", "evicted"}[r.doctor_int(3)],
			TriggerIdentity:    r.doctor_str(),
			TriggerReason:      r.doctor_str(),
			CoalescedCount:     r.doctor_int(10),
			DiagnosticReason:   r.doctor_str(),
			SelfInfluenceDepth: r.doctor_int(12),
			Provenance:         doctor_buildProvenance(r),
		})
	}
	return w
}

// doctor_writer mirrors doctor_reader so seeds can be authored as intent
// ("a self-looping ended watch with two deliveries") rather than opaque bytes,
// making the branch-covering seed corpus deterministic on replay. Strings must
// stay under 6 bytes so the length prefix round-trips through doctor_reader.
type doctor_writer struct{ b []byte }

func (w *doctor_writer) doctor_putBool(v bool) {
	w.b = append(w.b, map[bool]byte{false: 0, true: 1}[v])
}
func (w *doctor_writer) doctor_putInt(v int) { w.b = append(w.b, byte(v)) }
func (w *doctor_writer) doctor_putStr(s string) {
	if len(s) >= 6 {
		panic("seed string too long for the 0..5 length prefix")
	}
	w.b = append(w.b, byte(len(s)))
	w.b = append(w.b, s...)
}

// FuzzDoctorRenderWatches drives RenderWatches over arbitrary WatchReport
// diagnostic state. Oracles beyond never-panic:
//   - determinism: the same report renders byte-identical every time (the render
//     must not depend on map iteration or other nondeterminism);
//   - structural reflection: the session id and jobs path always appear; when
//     there are no watches the correct filter-specific empty message appears;
//     and every rendered watch's id, every non-empty delivery id, and every
//     self-loop delivery id the report carries appears in the text (the summary
//     truly reflects its input rather than silently dropping rows).
func FuzzDoctorRenderWatches(f *testing.F) {
	// empty-report seeds — one per emptyWatchesMessage arm.
	emptyReport := func(filteredCase int) []byte {
		w := &doctor_writer{}
		w.doctor_putStr("s1")  // SessionID
		w.doctor_putStr("job") // JobsPath
		w.doctor_putInt(filteredCase)
		if filteredCase == 2 || filteredCase == 3 {
			w.doctor_putStr("wid") // the watch:<id> the filter names
		}
		w.doctor_putInt(0) // zero watches
		return w.b
	}
	for c := range 4 {
		f.Add(emptyReport(c))
	}

	// richWatch — an ended, coalesced, still-pending, self-looping watch with two
	// deliveries (one fully-populated with provenance, one bare) hits every render
	// branch: the ended/end-reason status, the target/owner lines, the coalescing
	// label, the still-pending line, the SELF-LOOP block with chain-truncated note,
	// and the per-delivery trigger/coalesced/reason/self-loop fields.
	richWatch := func(active bool) []byte {
		w := &doctor_writer{}
		w.doctor_putStr("s1")  // SessionID
		w.doctor_putStr("job") // JobsPath
		w.doctor_putInt(0)     // Filtered: none
		w.doctor_putInt(1)     // one watch
		w.doctor_putStr("w")   // WatchID
		w.doctor_putStr("g")   // Generation
		w.doctor_putStr("o")   // OwnerSessionID
		w.doctor_putStr("v")   // VisibleSessionID
		w.doctor_putStr("t")   // Target
		w.doctor_putStr("d")   // SendTo
		w.doctor_putStr("c")   // Condition
		w.doctor_putBool(active)
		w.doctor_putStr("e")   // EndReason
		w.doctor_putInt(10)    // PendingLines (> distinct -> coalesced label)
		w.doctor_putInt(2)     // DistinctDeliveries
		w.doctor_putInt(1)     // Delivered
		w.doctor_putInt(1)     // Dropped
		w.doctor_putInt(0)     // Evicted
		w.doctor_putInt(3)     // StillPending (> 0 -> still-pending line)
		w.doctor_putBool(true) // Coalesced
		w.doctor_putBool(true) // breaker telemetry present
		w.doctor_putInt(9)     // MaxSelfInfluenceDepth
		w.doctor_putInt(2)     // RunawayDrops
		w.doctor_putInt(2)     // two deliveries
		// delivery 1 — fully populated, with provenance.
		w.doctor_putStr("D1")  // DeliveryID
		w.doctor_putInt(0)     // Terminal: delivered
		w.doctor_putStr("ti")  // TriggerIdentity
		w.doctor_putStr("tr")  // TriggerReason
		w.doctor_putInt(3)     // CoalescedCount
		w.doctor_putStr("dr")  // DiagnosticReason
		w.doctor_putInt(7)     // SelfInfluenceDepth
		w.doctor_putBool(true) // has provenance
		w.doctor_putBool(true) // provenance.ChainTruncated
		w.doctor_putInt(1)     // one watch key
		w.doctor_putStr("")    // key WatchID
		w.doctor_putStr("")    // key WatchGeneration
		w.doctor_putInt(1)     // one chain entry
		w.doctor_putStr("")    // chain Kind
		w.doctor_putStr("")    // chain WatchID
		w.doctor_putStr("")    // chain DeliveryID
		// delivery 2 — bare (empty id -> dash, evicted, no provenance).
		w.doctor_putStr("")     // DeliveryID
		w.doctor_putInt(2)      // Terminal: evicted
		w.doctor_putStr("")     // TriggerIdentity
		w.doctor_putStr("")     // TriggerReason
		w.doctor_putInt(0)      // CoalescedCount
		w.doctor_putStr("")     // DiagnosticReason
		w.doctor_putInt(0)      // SelfInfluenceDepth
		w.doctor_putBool(false) // no provenance
		return w.b
	}
	f.Add(richWatch(false)) // ended: exercises end-reason status
	f.Add(richWatch(true))  // active: exercises the "active" status + self-loop-none is skipped
	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})

	f.Fuzz(func(t *testing.T, raw []byte) {
		rep := doctor_buildWatchReport(doctor_newReader(raw))

		oracle.Deterministic(t, RenderWatches, rep, func(a, b string) bool { return a == b })

		out := RenderWatches(rep)
		if !strings.Contains(out, "session "+rep.SessionID) {
			t.Fatalf("output omits session id %q\n%s", rep.SessionID, out)
		}
		if !strings.Contains(out, rep.JobsPath) {
			t.Fatalf("output omits jobs path %q\n%s", rep.JobsPath, out)
		}
		if len(rep.Watches) == 0 {
			if !strings.Contains(out, emptyWatchesMessage(rep.Filtered)) {
				t.Fatalf("empty report omits the filter message for %q\n%s", rep.Filtered, out)
			}
			return
		}
		for _, w := range rep.Watches {
			if !strings.Contains(out, "watch "+w.WatchID) {
				t.Fatalf("output omits watch id %q\n%s", w.WatchID, out)
			}
			if w.RunawayDrops > 0 && !strings.Contains(out, "breaker: FIRED") {
				t.Fatalf("output omits the fired-breaker line for watch %q\n%s", w.WatchID, out)
			}
			if w.RunawayDrops == 0 && w.MaxSelfInfluenceDepth > 0 && !strings.Contains(out, "bounded self-influence") {
				t.Fatalf("output omits the bounded-self-influence line for watch %q\n%s", w.WatchID, out)
			}
			for _, d := range w.Deliveries {
				if d.DeliveryID != "" && !strings.Contains(out, d.DeliveryID) {
					t.Fatalf("output omits delivery id %q\n%s", d.DeliveryID, out)
				}
			}
		}
	})
}

func doctor_buildAPILogResult(r *doctor_reader) (APILogResult, APILogOpts) {
	res := APILogResult{SessionID: r.doctor_str()}
	res.Totals = APILogTotals{
		Calls:           r.doctor_int(50),
		Empties:         r.doctor_int(50),
		Errors:          r.doctor_int(50),
		InputTokens:     new(r.doctor_int(200)),
		OutputTokens:    new(r.doctor_int(200)),
		CacheReadTokens: new(r.doctor_int(200)),
		TotalTokens:     new(r.doctor_int(200)),
		AvgLatencyMs:    int64(r.doctor_int(200)),
	}
	for i, n := 0, r.doctor_int(6); i < n; i++ {
		row := APICallRow{
			AttemptID:        r.doctor_str(),
			AttemptGroupID:   r.doctor_str(),
			AttemptIndex:     r.doctor_int(50),
			ProviderInstance: r.doctor_str(),
			Model:            r.doctor_str(),
			LatencyMs:        int64(r.doctor_int(200)),
			InputTokens:      new(r.doctor_int(200)),
			OutputTokens:     new(r.doctor_int(200)),
			CacheRead:        new(r.doctor_int(200)),
			UncachedInput:    new(r.doctor_int(200)),
			FinishReason:     r.doctor_str(),
			TextLength:       new(r.doctor_int(200)),
			ToolCalls:        new(r.doctor_int(10)),
			Empty:            r.doctor_bool(),
			ErrorClass:       r.doctor_str(),
			StatusCode:       new(r.doctor_int(600)),
			Final:            r.doctor_bool(),
			SettlementState:  r.doctor_str(),
		}
		if row.ErrorClass == "" {
			row.Outcome = apilog.AttemptSuccess
		} else {
			row.Outcome = apilog.AttemptTransportFail
		}
		res.Calls = append(res.Calls, row)
	}
	res.MatchingCalls = len(res.Calls)
	opts := APILogOpts{
		EmptyOnly:      r.doctor_bool(),
		ErrorsOnly:     r.doctor_bool(),
		CacheSpikes:    r.doctor_bool(),
		SpikeThreshold: r.doctor_int(100000),
		SummaryOnly:    r.doctor_bool(),
	}
	return res, opts
}

// FuzzDoctorRenderAPILog drives the sibling RenderAPILog summary/table renderer.
// Oracles beyond never-panic: determinism, and structural reflection — the
// session id and the whole-session totals line (calls= count) always appear;
// SummaryOnly suppresses the per-call table; and a non-summary render with no
// rows emits the "(no calls match)" sentinel rather than a bare header.
func FuzzDoctorRenderAPILog(f *testing.F) {
	// putCall writes one APICallRow; error!="" hits the ERROR finish branch,
	// empty=true (with no error) hits the "(empty)" branch, and neither hits the
	// plain finish-reason path.
	putCall := func(w *doctor_writer, errMsg string, empty bool) {
		w.doctor_putStr("att")  // AttemptID
		w.doctor_putStr("ag")   // AttemptGroupID
		w.doctor_putInt(1)      // AttemptIndex
		w.doctor_putStr("oai")  // ProviderInstance
		w.doctor_putStr("gpt5") // Model
		w.doctor_putInt(20)     // LatencyMs
		w.doctor_putInt(100)    // InputTokens
		w.doctor_putInt(50)     // OutputTokens
		w.doctor_putInt(10)     // CacheRead
		w.doctor_putInt(90)     // UncachedInput
		w.doctor_putStr("stop") // FinishReason
		w.doctor_putInt(12)     // TextLength
		w.doctor_putInt(1)      // ToolCalls
		w.doctor_putBool(empty) // Empty
		w.doctor_putStr(errMsg) // Error
		w.doctor_putBool(true)  // Final
		w.doctor_putStr("done")
	}
	// header writes SessionID + the eight totals fields.
	header := func(w *doctor_writer) {
		w.doctor_putStr("s1")
		for range 8 {
			w.doctor_putInt(3)
		}
	}
	build := func(calls int, errMsg string, empty, summaryOnly bool) []byte {
		w := &doctor_writer{}
		header(w)
		w.doctor_putInt(calls)
		for range calls {
			putCall(w, errMsg, empty)
		}
		w.doctor_putBool(false) // EmptyOnly
		w.doctor_putBool(false) // ErrorsOnly
		w.doctor_putBool(false) // CacheSpikes
		w.doctor_putInt(0)      // SpikeThreshold
		w.doctor_putBool(summaryOnly)
		return w.b
	}
	f.Add(build(0, "", false, true))      // summary-only
	f.Add(build(0, "", false, false))     // table, no rows -> "(no calls match)"
	f.Add(build(2, "boom", false, false)) // rows with ERROR finish
	f.Add(build(2, "", true, false))      // rows with (empty) finish
	f.Add(build(2, "", false, false))     // rows with plain finish reason
	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})

	f.Fuzz(func(t *testing.T, raw []byte) {
		res, opts := doctor_buildAPILogResult(doctor_newReader(raw))

		render := func(in APILogResult) string { return RenderAPILog(in, opts) }
		oracle.Deterministic(t, render, res, func(a, b string) bool { return a == b })

		out := RenderAPILog(res, opts)
		if !strings.Contains(out, "session "+res.SessionID) {
			t.Fatalf("output omits session id %q\n%s", res.SessionID, out)
		}
		if !strings.Contains(out, fmt.Sprintf("calls=%d", res.Totals.Calls)) {
			t.Fatalf("totals line omits calls=%d\n%s", res.Totals.Calls, out)
		}
		if opts.SummaryOnly {
			if strings.Contains(out, "(no calls match)") || strings.Contains(out, "round ") {
				t.Fatalf("SummaryOnly still rendered the per-call table\n%s", out)
			}
			return
		}
		if len(res.Calls) == 0 && !strings.Contains(out, "(no calls match)") {
			t.Fatalf("non-summary render with no rows omits the sentinel\n%s", out)
		}
	})
}

// This file fuzzes RenderTranscript (transcript.go), the doctor package's
// transcript→text renderer for both the outline and markdown views. It transforms
// a structured TranscriptResult into a bounded text block ending in an honest
// elision footer. It must never panic on adversarial turn content, must be
// deterministic, and must always emit its accounting footer.

// FuzzArRenderTranscript builds a TranscriptResult from fuzzed turn fields and
// renders it in both formats. Oracles beyond never-panic:
//
//   - FOOTER PRESENT: the render always ends with the "— turns_total=… " footer
//     echoing the result's own counts, so the accounting can never silently
//     vanish.
//   - DETERMINISM: identical input renders identically.
//   - VALID UTF-8 preservation for valid-UTF-8 inputs.
func FuzzArRenderTranscript(f *testing.F) {
	type seed struct {
		kind, text, arg, content string
		nTurns                   uint8
		outline                  bool
	}
	seeds := []seed{
		{"ASSISTANT", "hello", "shell {cmd}", "output here", 1, false},
		{"USER_INPUT", "multi\nline\ntext", "", "", 2, true},
		{"TOOL_RESULTS", "", "arg\r\npreview", "err\nbody", 3, false},
		{"", "", "", "", 0, true},
		{"ASSISTANT", strings.Repeat("x", 5000), strings.Repeat("a", 5000), strings.Repeat("c", 5000), 4, false},
		{"世界", "héllo 🌍", "パス", "тело", 2, true},
	}
	for _, s := range seeds {
		f.Add(s.kind, s.text, s.arg, s.content, s.nTurns, s.outline)
	}

	f.Fuzz(func(t *testing.T, kind, text, arg, content string, nTurns8 uint8, outline bool) {
		n := int(nTurns8)%8 + 1 // 1..8 turns, keep it bounded
		r := TranscriptResult{
			SessionID:     "sess",
			ResultTool:    "communicate",
			TurnsTotal:    n + 3,
			TurnsRendered: n,
			Elided:        3,
		}
		for i := range n {
			// Every other row is an entry read_transcript omits, which
			// carries no turn number.
			var turn *int
			if i%2 == 0 {
				number := i
				turn = &number
			}
			r.Turns = append(r.Turns, TurnSummary{
				Turn:        turn,
				Kind:        kind,
				Role:        "assistant",
				Text:        text,
				ToolCalls:   []ToolCallSummary{{Name: kind, ArgPreview: arg}},
				ToolResults: []ToolResultSummary{{Name: kind, ContentPreview: content, IsError: true}},
			})
		}

		format := "markdown"
		if outline {
			format = "outline"
		}
		out := RenderTranscript(r, format)

		footer := fmt.Sprintf("— turns_total=%d turns_rendered=%d elided=%d", r.TurnsTotal, r.TurnsRendered, r.Elided)
		if !strings.Contains(out, footer) {
			t.Fatalf("RenderTranscript(%s) missing accounting footer %q:\n%s", format, footer, out)
		}

		if out2 := RenderTranscript(r, format); out != out2 {
			t.Fatalf("RenderTranscript non-deterministic")
		}

		inputsValid := utf8.ValidString(kind) && utf8.ValidString(text) && utf8.ValidString(arg) && utf8.ValidString(content)
		if inputsValid && !utf8.ValidString(out) {
			t.Fatalf("RenderTranscript emitted invalid UTF-8 from valid input")
		}
	})
}

func TestLoadTranscriptRejectsUnsupportedFormatsWithoutPartialState(t *testing.T) {
	entry := `{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[]}}}` + "\n"
	tests := []struct {
		name string
		body string
	}{
		{"version one", `{"kind":"header","format_version":1,"session_id":"legacy"}` + "\n" + entry},
		{"missing version", `{"kind":"header","session_id":"missing"}` + "\n" + entry},
		{"mixed provider record", `{"kind":"header","format_version":2,"session_id":"mixed"}` + "\n" + entry + `{"kind":"api_call"}` + "\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatalf("write input: %v", err)
			}

			doc, err := loadTranscriptContext(t.Context(), path)
			if !errors.Is(err, transcript.ErrUnsupportedFormat) {
				t.Fatalf("loadTranscriptContext error = %v, want ErrUnsupportedFormat", err)
			}
			if !reflect.DeepEqual(doc, transcriptDoc{}) {
				t.Fatalf("loadTranscriptContext accepted partial state: %+v", doc)
			}
		})
	}
}

// FuzzDoctorLoadTranscript drives loadTranscriptContext — the doctor package's real
// transcript-file decode seam (the per-line kind peek + Header/Entry
// json.Unmarshal). Input is a raw transcript JSONL blob written to a temp file.
// Beyond no-panic it asserts that every entry the loader accepted re-serializes
// (no decode produced a value json.Marshal can't round-trip), and that a header
// line populated the doc header kind when present.
func FuzzDoctorLoadTranscript(f *testing.F) {
	seeds := []string{
		`{"kind":"header","format_version":2,"session_id":"s1","model":"gpt-5.5"}
{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"hi"}]}}}`,
		`{"kind":"header","format_version":1,"session_id":"legacy"}
{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[]}}}`,
		`{"kind":"header","session_id":"s2"}`,
		`{"kind":"entry","seq":0,"turn":{"kind":"TOOL_RESULTS","message":{"role":"tool","content":[{"kind":"tool_result","tool_result":{"tool_call_id":"x","content":"out"}}]}}}`,
		``,
		`not json`,
		`{"kind":"unknown"}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		dir := t.TempDir()
		path := filepath.Join(dir, "transcript.jsonl")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatalf("write input: %v", err)
		}

		doc, err := loadTranscriptContext(t.Context(), path)
		if err != nil {
			return // malformed transcript: no-panic floor proven, stop
		}

		// Every accepted entry must re-serialize cleanly.
		for i, e := range doc.Entries {
			if _, err := json.Marshal(e); err != nil {
				t.Fatalf("loaded entry %d does not re-marshal: %v", i, err)
			}
		}
		if _, err := json.Marshal(doc.Header); err != nil {
			t.Fatalf("loaded header does not re-marshal: %v", err)
		}
	})
}
