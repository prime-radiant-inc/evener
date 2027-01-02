package jobmgr

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/fuzz/oracle"
)

type wobs_reader struct {
	data []byte
	pos  int
}

func (r *wobs_reader) b() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	v := r.data[r.pos]
	r.pos++
	return v
}

func (r *wobs_reader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.b()) % n
}

func (r *wobs_reader) boolean() bool { return r.b()&1 == 1 }

func (r *wobs_reader) pick(opts []string) string {
	if len(opts) == 0 {
		return ""
	}
	return opts[r.intn(len(opts))]
}

// str draws a short bounded string from the byte plan, mixing in CRLF and
// multi-byte runes so the frame renderer's line-ending normalization and rune
// truncation get exercised without unbounded plateau growth.
func (r *wobs_reader) str() string {
	n := r.intn(6)
	alphabet := []string{"a", "b", "\n", "\r\n", "\r", "  ", "é", "🙂", ":", "long-token-"}
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(alphabet[r.intn(len(alphabet))])
	}
	return b.String()
}

// ==========================================================================
// Target 1: snapshotWatchSendFrame
// ==========================================================================

// wobs_drawEvent synthesizes a SessionEvent whose Data is one of the payload
// shapes writeWatchFrameEvent switches on (plus a nil-data case), with fuzzed
// string fields so truncation and line-ending normalization inside the frame
// renderer are exercised.
func wobs_drawEvent(r *wobs_reader) events.SessionEvent {
	ev := events.SessionEvent{SessionID: "S1"}
	switch r.intn(5) {
	case 0:
		// nil data: writeWatchFrameEvent falls through with no event block.
	case 1:
		ev.Kind = events.EventCommunicate
		ev.Data = events.CommunicateData{EndTurn: r.boolean(), Message: r.str()}
	case 2:
		ev.Data = events.AssistantTextEndData{Text: r.str(), Model: r.str(), FinishReason: r.str()}
	case 3:
		ev.Kind = events.EventToolCallEnd
		ev.Data = events.ToolCallEndData{ToolName: r.str(), CallID: r.str(), ArgumentsJSON: r.str(), Output: r.str(), Error: r.str()}
	case 4:
		code := r.intn(256)
		ev.Data = events.JobFinishedData{JobID: r.str(), Status: r.str(), Reason: r.str(), ExitCode: &code, OutputBytes: int64(r.intn(1 << 20))}
	}
	return ev
}

func wobs_drawProvenance(r *wobs_reader) *provenance.Causal {
	switch r.intn(3) {
	case 0:
		return nil
	case 1:
		return &provenance.Causal{}
	default:
		return provenance.WithWatch(nil, r.str(), r.str(), r.str(), "S1", "job_watched")
	}
}

// FuzzWobsBuildWatchFrame renders a model-facing watch frame from a fuzzed watch
// config, target job, triggering event, and provenance. The frame is what the
// model actually reads, so it must render for any input, stay bounded, and be
// reproducible for the same trigger.
func FuzzWobsBuildWatchFrame(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 0, 0})
	f.Add([]byte{2, 1, 1})
	f.Add([]byte{5, 1, 2, 3, 1})
	f.Add([]byte{7, 0, 1, 2, 3, 4, 5})
	f.Add([]byte{3, 3, 3, 9, 9, 9, 2, 2, 2})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &wobs_reader{data: data}
		jm := newTestJM(t)
		t.Cleanup(func() { jm.SetCloseGrace(0); _ = jm.Close() })

		shell, err := createTestShell(jm, createShellOpts{Command: "worker"})
		if err != nil {
			return
		}
		if b := r.intn(9000); b > 0 {
			feedJob(jm, shell.JobID, []byte(fmt.Sprintf("output-%s-%d", r.str(), b)))
		}

		watchID := r.str()
		sendTo := r.pick([]string{"caller", "dlg_obs", ""})
		jobIDs := []string{shell.JobID, "caller", "*", "", "job_missing"}
		jobID := jobIDs[r.intn(len(jobIDs))]
		trigger := r.str()
		deliveryID := r.str()
		ev := wobs_drawEvent(r)
		ev.SessionID = jm.SessionID()
		p := wobs_drawProvenance(r)

		d := watchSendDelivery{
			cfg:               &watchConfig{watchID: watchID},
			send:              &watch.Send{To: sendTo},
			watchedIdentity:   jobID,
			trigger:           trigger,
			deliveryID:        deliveryID,
			triggerProvenance: p,
			eventKind:         ev.Kind,
			eventData:         ev.Data,
		}
		build := func(struct{}) string {
			return jm.snapshotWatchSendFrame(d).frame
		}
		oracle.Deterministic(t, build, struct{}{}, func(a, b string) bool { return a == b })

		frame := build(struct{}{})
		if want := watch.Frame(watchID, "", jobID, trigger, deliveryID, ev, p, nil); frame != want {
			t.Fatalf("snapshot = %q, want %q", frame, want)
		}
		if n := len([]rune(frame)); n > watch.FrameMaxChars {
			t.Fatalf("wobs: frame exceeds cap: %d > %d runes", n, watch.FrameMaxChars)
		}
	})
}

// ==========================================================================
// Target 2: restoreWatchSendPending
// ==========================================================================

// wobs_drawWatchSendKey draws a durable watch-send key. WatchTarget is drawn
// from a set that includes the caller alias so restore's "parent" sourcePublic
// branch (receiver + caller target) is reachable.
func wobs_drawWatchSendKey(r *wobs_reader) jobstore.WatchSendKey {
	return jobstore.WatchSendKey{
		VisibleSessionID:        r.pick([]string{"S1", "S2", ""}),
		WatchID:                 r.pick([]string{"wch_a", "wch_b", ""}),
		WatchTarget:             r.pick([]string{"caller", "job_1", "job_2", ""}),
		ResolvedWatchedIdentity: r.pick([]string{"job_1", "job_2", "job_3"}),
		ResolvedSendTo:          r.pick([]string{"caller", "dlg_x", ""}),
		WatchGeneration:         r.pick([]string{"g1", "g2", ""}),
	}
}

// wobs_seedWatchSendEvents appends a fuzzed sequence of pending / settling
// watch-send events to a store so restoreWatchSendPending has durable state to
// fold and reconstruct.
func wobs_seedWatchSendEvents(r *wobs_reader, store *jobstore.Store, base time.Time) {
	n := r.intn(10) + 1
	for i := 0; i < n; i++ {
		key := wobs_drawWatchSendKey(r)
		seq := uint64(r.intn(64))
		st := &jobstore.WatchSendState{
			Key:               key,
			DeliveryID:        fmt.Sprintf("dlv_%d", i),
			UpdateSeq:         seq,
			Frame:             r.str(),
			ReceiverSessionID: r.pick([]string{"", "S9"}),
			CreatedAt:         base.Add(time.Duration(r.intn(8)) * time.Second),
			UpdatedAt:         base.Add(time.Duration(r.intn(8)) * time.Second),
		}
		kind := jobstore.EventWatchSendPending
		switch r.intn(4) {
		case 1:
			kind = jobstore.EventWatchSendDelivered
		case 2:
			kind = jobstore.EventWatchSendDropped
		case 3:
			kind = jobstore.EventWatchSendEvicted
		}
		_ = store.Append(jobstore.Event{Kind: kind, TS: base, WatchSend: st})
	}
}

// wobs_pendingKeySet collects every pending key across a manager's terminal-flush
// configs, plus the internal-consistency assertions, and returns the sorted key
// list for a determinism comparison.
func wobs_pendingKeySet(t *testing.T, jm *Manager) []jobstore.WatchSendKey {
	t.Helper()
	jm.mu.Lock()
	defer jm.mu.Unlock()
	var keys []jobstore.WatchSendKey
	for cfg := range jm.watches.Detached() {
		if len(cfg.pending) == 0 {
			t.Fatalf("wobs: terminalFlush config with empty pending")
		}
		order := make(map[jobstore.WatchSendKey]bool, len(cfg.pendingOrder))
		for _, k := range cfg.pendingOrder {
			order[k] = true
		}
		for k, st := range cfg.pending {
			if st == nil {
				t.Fatalf("wobs: nil pending state for key %+v", k)
			}
			if !order[k] {
				t.Fatalf("wobs: pending key %+v absent from pendingOrder", k)
			}
			if st.UpdateSeq > cfg.nextUpdateSeq {
				t.Fatalf("wobs: pending update seq %d exceeds nextUpdateSeq %d", st.UpdateSeq, cfg.nextUpdateSeq)
			}
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return watchSendKeyLess(keys[i], keys[j]) })
	return keys
}

// FuzzWobsRestoreWatchSendPending feeds two fresh managers the SAME fuzzed
// durable watch-send event stream, restores both, and asserts they reconstruct
// the identical pending set (a real determinism oracle over a map-driven
// reconstruction) while each stays internally consistent.
func FuzzWobsRestoreWatchSendPending(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 1, 2, 3})
	f.Add([]byte{1, 1, 1, 1, 2, 2, 2, 2})
	f.Add([]byte{4, 4, 8, 8, 0, 0, 16, 16})
	f.Add([]byte{2, 5, 7, 11, 13, 17, 19, 23})

	f.Fuzz(func(t *testing.T, data []byte) {
		jmA := newTestJM(t)
		jmB := newTestJM(t)
		t.Cleanup(func() {
			jmA.SetCloseGrace(0)
			jmB.SetCloseGrace(0)
			_ = jmA.Close()
			_ = jmB.Close()
		})
		base := agenttest.ClockStart()

		// Draw the event plan once, replay it into both stores identically.
		rA := &wobs_reader{data: data}
		wobs_seedWatchSendEvents(rA, jmA.store, base)
		rB := &wobs_reader{data: data}
		wobs_seedWatchSendEvents(rB, jmB.store, base)

		if err := jmA.restoreWatchSendPending(); err != nil {
			t.Fatalf("wobs: restore A: %v", err)
		}
		if err := jmB.restoreWatchSendPending(); err != nil {
			t.Fatalf("wobs: restore B: %v", err)
		}

		keysA := wobs_pendingKeySet(t, jmA)
		keysB := wobs_pendingKeySet(t, jmB)
		if !oracle.DeepEqual(keysA, keysB) {
			t.Fatalf("wobs: restore nondeterministic\n A = %+v\n B = %+v", keysA, keysB)
		}
	})
}

// ==========================================================================
// Target 3: configureWatch (session-target / receiver remainder)
// ==========================================================================

// FuzzWobsConfigureWatchSession drives configureWatch through its session-target
// and receiver-observer paths — caller/"*" targets, output_match
// session-target rejections, receiver_session_id / receiver_delegate_id parent
// observers, and clears — asserting the watch state stays internally consistent
// after each op regardless of the fuzzed shape.
func FuzzWobsConfigureWatchSession(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 1, 2})
	f.Add([]byte{1, 3, 5, 7})
	f.Add([]byte{2, 2, 2, 2, 1, 1})
	f.Add([]byte{4, 0, 6, 0, 3, 0, 5})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &wobs_reader{data: data}
		jm := newTestJM(t)

		t.Cleanup(func() {
			jm.mu.Lock()
			for cfg := range jm.watches.Values() {
				closeWatchConfig(cfg)
			}
			jm.mu.Unlock()
			jm.SetCloseGrace(0)
			_ = jm.Close()
		})

		nOps := r.intn(6) + 1
		for i := 0; i < nOps; i++ {
			a := watch.Request{
				Target:             r.pick([]string{"caller", "*"}),
				Source:             r.pick([]string{"", "self", "parent"}),
				OutputMatch:        r.pick([]string{"", "ready", "("}),
				ProgressIntervalMS: []int{0, 0, 1000, -1}[r.intn(4)],
				Every:              r.intn(3),
			}
			nEvents := r.intn(3)
			for j := 0; j < nEvents; j++ {
				a.Events = append(a.Events, r.pick([]string{"assistant.tool", "communicate", "job.notification", "*"}))
			}
			if r.boolean() {
				a.EventFilter = &watch.EventFilter{
					ToolName: r.pick([]string{"", "read_file"}),
					Status:   r.pick([]string{"", "ok", "error"}),
				}
			}
			switch r.intn(4) {
			case 1:
				a.Send = &watch.Send{To: r.pick([]string{"caller", "dlg_obs"})}
			case 2:
				a.ReceiverSessionID = "S-observer"
			case 3:
				a.ReceiverDelegateID = "dlg_obs"
			}
			res, err := jm.ConfigureWatch(a)
			wobs_checkConfigureInvariants(t, jm)
			if err == nil && res.WatchID != "" && r.boolean() {
				if a.ReceiverSessionID != "" || a.ReceiverDelegateID != "" {
					_, _ = jm.ClearReceiverWatchByID(res.WatchID, a.ReceiverSessionID, a.ReceiverDelegateID)
				} else {
					_, _ = jm.ClearWatchByID(res.WatchID)
				}
				wobs_checkConfigureInvariants(t, jm)
			}
		}
	})
}

func wobs_checkConfigureInvariants(t *testing.T, jm *Manager) {
	t.Helper()
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for key, cfg := range jm.watches.All() {
		if cfg == nil {
			t.Fatalf("wobs: nil live watch config for key %+v", key)
		}
		if cfg.watchID == "" {
			t.Fatalf("wobs: live watch config with empty watch id for key %+v", key)
		}
		order := make(map[jobstore.WatchSendKey]bool, len(cfg.pendingOrder))
		for _, k := range cfg.pendingOrder {
			order[k] = true
		}
		for k, st := range cfg.pending {
			if st == nil {
				t.Fatalf("wobs: nil pending state for key %+v", k)
			}
			if !order[k] {
				t.Fatalf("wobs: pending key %+v absent from pendingOrder", k)
			}
		}
	}
}

// ==========================================================================
// ==========================================================================

func isWatchSendTerminalEvent(kind jobstore.EventKind) bool {
	return kind == jobstore.EventWatchSendDelivered || kind == jobstore.EventWatchSendDropped || kind == jobstore.EventWatchSendEvicted
}

// FuzzWatchPendingFrameProgram exercises two deterministic job-watch seams:
// durable pending-send history selection and model-facing frame rendering. The
// history oracle models a pending -> terminal -> pending lifecycle, while the
// renderer oracle checks bounded, normalized, typed output for value and pointer
// event payloads. Neither phase needs a Session, provider, process, or real clock.
func FuzzWatchPendingFrameProgram(f *testing.F) {
	for _, seed := range [][]byte{
		{},
		{0, 0, 0, 0},
		{1, 2, 3, 4, 5, 6},
		{255, 254, 253, 252, 251},
		{0, 0, 1, 1},
		{0, 0, 2, 2},
		{0, 0, 3, 3},
		{0, 0, 0, 5, 1},
		{0, 0, 0, 6, 7},
		{0, 0, 0, 7, 8},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &wpfpReader{data: data}
		wpfpPendingHistory(t, r)
		wpfpTerminalSnapshots(t, r)
		wpfpRenderFrames(t, r)
	})
}

type wpfpReader struct {
	data []byte
	pos  int
}

func (r *wpfpReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *wpfpReader) text(prefix string) string {
	return prefix + []string{"", "alpha", "line1\r\nline2", strings.Repeat("x", 1100)}[int(r.next())%4]
}

func wpfpPendingHistory(t *testing.T, r *wpfpReader) {
	t.Helper()
	key := jobstore.WatchSendKey{
		VisibleSessionID:        "session_visible",
		WatchID:                 "watch_primary",
		WatchTarget:             "job_target",
		ResolvedWatchedIdentity: "job_target",
		ResolvedSendTo:          "dlg_receiver",
		WatchGeneration:         "generation_primary",
	}
	other := key
	other.WatchID = "watch_other"
	first := jobstore.WatchSendState{Key: key, DeliveryID: "delivery_first", UpdateSeq: 1}
	current := jobstore.WatchSendState{Key: key, DeliveryID: "delivery_current", UpdateSeq: 2}
	eventsLog := []jobstore.Event{
		{Kind: jobstore.EventWatchSendPending, Seq: 1, WatchSend: &first},
		{Kind: jobstore.EventWatchSendPending, Seq: 2, WatchSend: &jobstore.WatchSendState{Key: other, DeliveryID: "other", UpdateSeq: 1}},
		{Kind: jobstore.EventWatchSendDelivered, Seq: 3, WatchSend: &first},
		{Kind: jobstore.EventWatchSendPending, Seq: 4, WatchSend: &current},
	}
	if r.next()&1 != 0 {
		eventsLog[2].Kind = jobstore.EventWatchSendDropped
	}
	folded := jobstore.FoldWatchSends(eventsLog)
	got := folded.Pending[key]
	if got == nil {
		t.Fatal("current pending state missing")
	}
	if got.DeliveryID != current.DeliveryID {
		t.Fatalf("current delivery ID = %q, want %q", got.DeliveryID, current.DeliveryID)
	}
	if got.UpdateSeq != current.UpdateSeq {
		t.Fatalf("current update seq = %d, want %d", got.UpdateSeq, current.UpdateSeq)
	}
	if len(folded.Pending) != 2 {
		t.Fatalf("pending state count = %d, want 2", len(folded.Pending))
	}
	for _, kind := range []jobstore.EventKind{jobstore.EventWatchSendDelivered, jobstore.EventWatchSendDropped, jobstore.EventWatchSendEvicted} {
		if !isWatchSendTerminalEvent(kind) {
			t.Fatalf("terminal kind %q not recognized", kind)
		}
	}
	if isWatchSendTerminalEvent(jobstore.EventWatchSendPending) {
		t.Fatal("pending event classified terminal")
	}
}

func wpfpTerminalSnapshots(t *testing.T, r *wpfpReader) {
	t.Helper()
	key := jobstore.WatchSendKey{
		VisibleSessionID: "session_visible", WatchID: "watch_snap", WatchTarget: "job_snap",
		ResolvedWatchedIdentity: "job_snap", ResolvedSendTo: "dlg_snap", WatchGeneration: "gen_snap",
	}
	state := &jobstore.WatchSendState{Key: key, DeliveryID: "delivery_snap", UpdateSeq: 7}
	cfg := &watchConfig{
		watchID: "watch_snap", target: "job_snap", receiverSessionID: "receiver_session",
		receiverDelegateID: "receiver_delegate", send: &watch.Send{To: "dlg_snap"},
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{key: state}, pendingOrder: []jobstore.WatchSendKey{key},
	}
	request := watchKey{VisibleSessionID: "session_visible", Target: "job_snap", SendTo: "dlg_snap", ReceiverSessionID: "receiver_session", ReceiverDelegateID: "receiver_delegate"}
	snapshot := watchSendTerminalSnapshotMatchingKeyLocked(cfg, request, jobstore.EventWatchSendDropped, "fixture drop", time.Unix(int64(r.next()), 0))
	if len(snapshot.events) != 1 || snapshot.events[0].WatchSend == nil || snapshot.events[0].WatchSend.DiagnosticReason != "fixture drop" {
		t.Fatalf("matching terminal snapshot = %+v", snapshot)
	}
	if state.DiagnosticReason != "" {
		t.Fatal("terminal snapshot mutated live pending state")
	}
	if !watchConfigMatchesWatchKey(cfg, request) || !watchConfigSendToMatchesWatchKey(cfg, request) || !watchConfigReceiverMatchesWatchKey(cfg, request) {
		t.Fatal("matching watch config rejected its exact public key")
	}
	wrongReceiver := request
	wrongReceiver.ReceiverSessionID = "someone_else"
	if watchConfigMatchesWatchKey(cfg, wrongReceiver) || watchConfigSendToMatchesWatchKey(cfg, wrongReceiver) {
		t.Fatal("receiver-scoped watch matched a different receiver")
	}
	alias := request
	alias.SendTo = watch.Watched
	if !watchConfigMatchesWatchKey(cfg, alias) {
		t.Fatal("historical watched alias did not match watch configuration")
	}
	wrongTarget := request
	wrongTarget.Target = "job_other"
	if got := watchSendTerminalSnapshotMatchingKeyLocked(cfg, wrongTarget, jobstore.EventWatchSendDropped, "no", time.Time{}); len(got.events) != 0 {
		t.Fatalf("wrong target snapshot emitted events: %+v", got.events)
	}
}

func wpfpRenderFrames(t *testing.T, r *wpfpReader) {
	t.Helper()
	text := r.text("message-")
	selector := int(r.next()) % 4
	var data events.EventData
	switch selector {
	case 0:
		data = events.AssistantTextEndData{Text: text, Model: "model-x", FinishReason: "stop"}
	case 1:
		data = events.ToolCallEndData{ToolName: "read_file", CallID: "call-1", ArgumentsJSON: "{}", Output: text}
	case 2:
		data = events.CommunicateData{Message: text, EndTurn: r.next()&1 != 0}
	default:
		exit := int(r.next())
		data = events.JobFinishedData{JobID: "job_child", JobType: "delegate", Status: "completed", Reason: text, ExitCode: &exit, OutputBytes: int64(r.next())}
	}
	p := provenance.WithWatch(nil, "watch_source", "generation_source", "delivery_source", "session_source", "job_source")
	ev := events.SessionEvent{Data: data}
	frame := watch.Frame("", "", "", "", "", ev, p, nil)
	if again := watch.Frame("", "", "", "", "", ev, p, nil); frame != again {
		t.Fatalf("frame rendering is non-deterministic:\nfirst=%q\nsecond=%q", frame, again)
	}
	if strings.Contains(frame, "\r") || !strings.Contains(frame, "watch_id: watch_source") || !strings.Contains(frame, "latest_delivery_id: delivery_source") || !strings.Contains(frame, "event:\n") {
		t.Fatalf("malformed normalized frame: %q", frame)
	}
	external := watch.Frame("", "", "", "", "", events.SessionEvent{}, nil, nil)
	if !strings.HasSuffix(external, "provenance: external\n") {
		t.Fatalf("external provenance = %q", external)
	}

	unicodeText := "a\u03b2\u4e16\u754c"
	for _, max := range []int{-1, 0, 1, 3, utf8.RuneCountInString(unicodeText), 100} {
		got := delivery.LimitWatchText(unicodeText, max)
		if !utf8.ValidString(got) {
			t.Fatalf("delivery.LimitWatchText split UTF-8 at max %d: %q", max, got)
		}
		if max > 0 && utf8.RuneCountInString(got) > max {
			t.Fatalf("delivery.LimitWatchText returned %d runes for max %d", utf8.RuneCountInString(got), max)
		}
	}
}

// FuzzWatchRestoreClearHistoryProgram exercises the durable watch-send restore
// rail and the manager's clear/list/history projections. It uses only test-owned
// job stores and direct job-manager calls: no provider, process, network, or
// repository operation is reachable from this target.
func FuzzWatchRestoreClearHistoryProgram(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0})
	f.Add([]byte{1, 2, 3, 4})
	f.Add([]byte{7, 11, 13, 17, 19})
	f.Add([]byte{255, 0, 255, 0, 255, 0})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &wrcReader{data: data}
		wrcExerciseRestore(t, r)
		wrcExerciseClearAndDurability(t, r)
		wrcExerciseClearHelpers(t, r)
		wrcExerciseHistoryAndProjections(t, r)
	})
}

type wrcReader struct {
	data []byte
	pos  int
}

func (r *wrcReader) next() byte {
	if len(r.data) == 0 {
		return 0
	}
	b := r.data[r.pos%len(r.data)]
	r.pos++
	return b
}

func (r *wrcReader) bool() bool { return r.next()&1 != 0 }

func (r *wrcReader) pick(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[int(r.next())%len(values)]
}

func wrcNewJM(t *testing.T) *Manager {
	t.Helper()
	jm := newTestJM(t)
	t.Cleanup(func() {
		jm.SetCloseGrace(0)
		_ = jm.Close()
	})
	return jm
}

func wrcConfig(id, source, target, sendTo, receiverSessionID, receiverDelegateID string) *watchConfig {
	cfg := &watchConfig{
		watchID:            id,
		configHash:         "hash-" + id,
		sourcePublic:       source,
		receiverSessionID:  receiverSessionID,
		receiverDelegateID: receiverDelegateID,
		target:             target,
		outputMatch:        "ready",
		progressIntervalMS: watch.MinProgressIntervalMS,
		events:             []string{"assistant.tool"},
		eventKinds:         map[events.EventKind]bool{events.EventToolCallEnd: true},
		eventFilter:        &watch.EventFilter{ToolName: "read_file", Status: "ok"},
		generation:         "gen-" + id,
		pending:            make(map[jobstore.WatchSendKey]*jobstore.WatchSendState),
		settledUpdateSeq:   make(map[jobstore.WatchSendKey]uint64),
		createdAt:          agenttest.ClockStart(),
	}
	if sendTo != "" {
		cfg.send = &watch.Send{To: sendTo}
	}
	cfg.stableReceiver = receiverSessionID != "" && receiverDelegateID != ""
	return cfg
}

func wrcAddPending(cfg *watchConfig, key jobstore.WatchSendKey, seq uint64) {
	if cfg.pending == nil {
		cfg.pending = make(map[jobstore.WatchSendKey]*jobstore.WatchSendState)
	}
	cfg.pending[key] = &jobstore.WatchSendState{
		Key:           key,
		DeliveryID:    "delivery-" + cfg.watchID + fmt.Sprintf("-%d", seq),
		UpdateSeq:     seq,
		Frame:         "observe " + cfg.watchID,
		TriggerReason: "output_match: ready",
		CreatedAt:     agenttest.ClockStart(),
		UpdatedAt:     agenttest.ClockStart(),
	}
	cfg.pendingOrder = append(cfg.pendingOrder, key)
	if seq > cfg.nextUpdateSeq {
		cfg.nextUpdateSeq = seq
	}
}

func wrcInstall(jm *Manager, key watchKey, cfg *watchConfig) {
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()
}

func wrcExerciseRestore(t *testing.T, r *wrcReader) {
	t.Helper()
	jmA := wrcNewJM(t)
	jmB := wrcNewJM(t)
	base := agenttest.ClockStart().Add(time.Duration(r.next()) * time.Second)

	states := []jobstore.WatchSendState{
		{
			Key: jobstore.WatchSendKey{
				VisibleSessionID:        "S1",
				WatchID:                 "watch-alpha",
				WatchTarget:             "job_alpha",
				ResolvedWatchedIdentity: "job_alpha",
				ResolvedSendTo:          "dlg_alpha",
				WatchGeneration:         "gen-alpha",
			},
			DeliveryID: "delivery-alpha-1",
			UpdateSeq:  2,
			Frame:      "alpha",
			CreatedAt:  base.Add(2 * time.Second),
			UpdatedAt:  base.Add(4 * time.Second),
		},
		{
			Key: jobstore.WatchSendKey{
				VisibleSessionID:        "S1",
				WatchID:                 "watch-alpha",
				WatchTarget:             "job_alpha",
				ResolvedWatchedIdentity: "job_alpha-child",
				ResolvedSendTo:          "dlg_alpha",
				WatchGeneration:         "gen-alpha",
			},
			DeliveryID: "delivery-alpha-2",
			UpdateSeq:  7,
			Frame:      "alpha child",
			CreatedAt:  base.Add(time.Second),
			UpdatedAt:  base.Add(3 * time.Second),
		},
		{
			Key: jobstore.WatchSendKey{
				VisibleSessionID:        "S1",
				WatchID:                 "watch-parent",
				WatchTarget:             watch.Caller,
				ResolvedWatchedIdentity: watch.Caller,
				ResolvedSendTo:          "dlg_observer",
				WatchGeneration:         "gen-parent",
			},
			DeliveryID:         "delivery-parent",
			UpdateSeq:          5,
			Frame:              "parent",
			ReceiverSessionID:  "child-session",
			ReceiverDelegateID: "dlg_observer",
			CreatedAt:          base,
			UpdatedAt:          base.Add(2 * time.Second),
		},
		{
			Key: jobstore.WatchSendKey{
				VisibleSessionID:        "S2",
				WatchID:                 "watch-beta",
				WatchTarget:             "job_beta",
				ResolvedWatchedIdentity: "job_beta",
				ResolvedSendTo:          "dlg_beta",
				WatchGeneration:         "gen-beta",
			},
			DeliveryID: "delivery-beta",
			UpdateSeq:  1,
			Frame:      "beta",
			CreatedAt:  base.Add(3 * time.Second),
			UpdatedAt:  base.Add(5 * time.Second),
		},
	}
	if r.bool() {
		states[0], states[3] = states[3], states[0]
	}
	for _, jm := range []*Manager{jmA, jmB} {
		for i := range states {
			state := states[i]
			if err := jm.Store().Append(jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: base, WatchSend: &state}); err != nil {
				t.Fatalf("append restore state: %v", err)
			}
		}
		if err := jm.restoreWatchSendPending(); err != nil {
			t.Fatalf("restore pending: %v", err)
		}
	}

	gotA := wrcRestoredStateSummary(t, jmA)
	gotB := wrcRestoredStateSummary(t, jmB)
	if !equalStrings(gotA, gotB) {
		t.Fatalf("restore reconstruction diverged\nA=%v\nB=%v", gotA, gotB)
	}
	if len(gotA) != len(states) {
		t.Fatalf("restored pending = %d, want %d (%v)", len(gotA), len(states), gotA)
	}

	jmA.mu.Lock()
	var parent *watchConfig
	for cfg := range jmA.watches.Detached() {
		if cfg.watchID == "watch-parent" {
			parent = cfg
		}
		for i := 1; i < len(cfg.pendingOrder); i++ {
			left := cfg.pending[cfg.pendingOrder[i-1]]
			right := cfg.pending[cfg.pendingOrder[i]]
			if left == nil || right == nil || watchSendStateLess(right, left) {
				jmA.mu.Unlock()
				t.Fatalf("restore pending order is not stable for %q: %+v", cfg.watchID, cfg.pendingOrder)
			}
		}
	}
	jmA.mu.Unlock()
	if parent == nil || parent.sourcePublic != "parent" || parent.nextUpdateSeq != 5 {
		t.Fatalf("parent restore config = %+v, want parent source and next seq 5", parent)
	}
}

func wrcRestoredStateSummary(t *testing.T, jm *Manager) []string {
	t.Helper()
	jm.mu.Lock()
	defer jm.mu.Unlock()
	var out []string
	for cfg := range jm.watches.Detached() {
		if cfg == nil || len(cfg.pending) == 0 {
			t.Fatalf("restore retained an empty terminal-flush config: %+v", cfg)
		}
		for key, state := range cfg.pending {
			if state == nil {
				t.Fatalf("restore retained nil state for %+v", key)
			}
			out = append(out, fmt.Sprintf("%s|%s|%s|%d", cfg.watchID, key.ResolvedWatchedIdentity, state.DeliveryID, state.UpdateSeq))
		}
	}
	slices.Sort(out)
	return out
}

func wrcExerciseClearAndDurability(t *testing.T, r *wrcReader) {
	t.Helper()
	jm := wrcNewJM(t)
	target := r.pick([]string{"job_shared", "job_shared_alt"})
	keyA := watchKey{VisibleSessionID: jm.SessionID(), Target: target, SendTo: "dlg_a"}
	keyB := watchKey{VisibleSessionID: jm.SessionID(), Target: target, SendTo: "dlg_b"}
	keyOther := watchKey{VisibleSessionID: jm.SessionID(), Target: "job_other", SendTo: "dlg_a"}
	cfgA := wrcConfig("watch-a", "self", target, "dlg_a", "", "")
	cfgB := wrcConfig("watch-b", "self", target, "dlg_b", "", "")
	cfgOther := wrcConfig("watch-other", "job_other", "job_other", "dlg_a", "", "")
	wrcInstall(jm, keyA, cfgA)
	wrcInstall(jm, keyB, cfgB)
	wrcInstall(jm, keyOther, cfgOther)
	if exists, err := jm.HasWatchID(cfgA.watchID); err != nil || !exists {
		t.Fatal("installed watch is not clearable")
	}

	res, err := jm.ClearWatchByID(cfgA.watchID)
	if err != nil {
		t.Fatalf("clear exact watch: %v", err)
	}
	if res.Watching || res.WatchID != cfgA.watchID || res.Source != "self" || res.Target != target {
		t.Fatalf("exact clear result = %+v", res)
	}
	if existsA, errA := jm.HasWatchID(cfgA.watchID); errA != nil || existsA {
		t.Fatalf("cleared watch A still active: %t, %v", existsA, errA)
	}
	if existsB, errB := jm.HasWatchID(cfgB.watchID); errB != nil || !existsB {
		t.Fatalf("clearing watch A removed sibling watch B: %t, %v", existsB, errB)
	}

	res, err = jm.ClearWatchByID(cfgB.watchID)
	if err != nil {
		t.Fatalf("clear sibling watch: %v", err)
	}
	existsB, errB := jm.HasWatchID(cfgB.watchID)
	existsOther, errOther := jm.HasWatchID(cfgOther.watchID)
	if res.Watching || res.WatchID != cfgB.watchID || res.Source != "self" || errB != nil || existsB || errOther != nil || !existsOther {
		t.Fatalf("clear sibling result/state = %+v, B=%t/%v, other=%t/%v", res, existsB, errB, existsOther, errOther)
	}

	// A failed teardown must leave the watch callable and accepting delivery so a
	// later retry has the same semantic target.
	failing := wrcConfig("watch-failing", "self", "job_failing", "dlg_f", "", "")
	failingKey := watchKey{VisibleSessionID: jm.SessionID(), Target: "job_failing", SendTo: "dlg_f"}
	wrcInstall(jm, failingKey, failing)
	failErr := errors.New("injected teardown failure")
	originalAppendEvents := jm.appendEvents
	jm.appendEvents = func([]jobstore.Event) error { return failErr }
	if _, err := jm.clearWatchByIDMatching(failing.watchID, func(*watchConfig) bool { return true }, false); !errors.Is(err, failErr) {
		t.Fatalf("failed teardown error = %v, want %v", err, failErr)
	}
	jm.appendEvents = originalAppendEvents
	jm.mu.Lock()
	_, _, stillLive := jm.watchConfigByIDLocked(failing.watchID)
	rejecting := failing.rejectingDelivery
	jm.mu.Unlock()
	if !stillLive || rejecting {
		t.Fatalf("failed teardown lost retryable state: live=%t rejecting=%t", stillLive, rejecting)
	}
	if exists, err := jm.HasWatchID(failing.watchID); err != nil || !exists {
		t.Fatalf("live hasWatchID = %t, %v", exists, err)
	}

	// clearWatchByID has the same retry promise and clears cleanly once the
	// store recovers.
	failingRetry := wrcConfig("watch-failing-retry", "self", "job_failing_retry", "dlg_fr", "", "")
	failingRetryKey := watchKey{VisibleSessionID: jm.SessionID(), Target: "job_failing_retry", SendTo: "dlg_fr"}
	wrcInstall(jm, failingRetryKey, failingRetry)
	jm.appendEvents = func([]jobstore.Event) error { return failErr }
	if _, err := jm.ClearWatchByID(failingRetry.watchID); !errors.Is(err, failErr) {
		t.Fatalf("failed id teardown error = %v, want %v", err, failErr)
	}
	jm.appendEvents = originalAppendEvents
	if exists, err := jm.HasWatchID(failingRetry.watchID); err != nil || !exists || failingRetry.rejectingDelivery {
		t.Fatalf("failed id teardown lost retryable state: exists=%t err=%v rejecting=%t", exists, err, failingRetry.rejectingDelivery)
	}
	if _, err := jm.ClearWatchByID(failingRetry.watchID); err != nil {
		t.Fatalf("retry clearWatchByID: %v", err)
	}
	if exists, err := jm.HasWatchID(failingRetry.watchID); err != nil || exists {
		t.Fatalf("retried clearWatchByID left watch active: exists=%t err=%v", exists, err)
	}

	// The durable fall-back handles a runtime-lost watch without making the
	// clear operation falsely succeed while the persisted watch remains active.
	durable, err := jm.ConfigureWatch(watch.Request{Target: "*", Events: []string{"communicate"}})
	if err != nil {
		t.Fatalf("configure durable watch: %v", err)
	}
	jm.mu.Lock()
	for key, cfg := range jm.watches.All() {
		if cfg.watchID == durable.WatchID {
			jm.watches.Remove(key)
		}
	}
	jm.mu.Unlock()
	if exists, err := jm.HasWatchID(durable.WatchID); err != nil || !exists {
		t.Fatalf("durable hasWatchID = %t, %v", exists, err)
	}
	clearEvent, _, err := jm.durableWatchClearEvent(durable.WatchID, "cleared")
	if err != nil || clearEvent == nil || clearEvent.WatchID != durable.WatchID {
		t.Fatalf("durable clear event = %+v, %v", clearEvent, err)
	}
	res, err = jm.ClearWatchByID(durable.WatchID)
	if err != nil || res.Watching || res.WatchID != durable.WatchID {
		t.Fatalf("durable clear = %+v, %v", res, err)
	}
	if exists, err := jm.HasWatchID(durable.WatchID); err != nil || exists {
		t.Fatalf("durable watch remains active: %t, %v", exists, err)
	}
	if event, _, err := jm.durableWatchClearEvent(durable.WatchID, "cleared"); err != nil || event != nil {
		t.Fatalf("cleared durable watch made another clear event: %+v, %v", event, err)
	}

	// A failed durable append must leave the folded registry active for the
	// subsequent retry instead of dropping runtime state that is already gone.
	durableFailure, err := jm.ConfigureWatch(watch.Request{Target: "*", Events: []string{"job.notification"}})
	if err != nil {
		t.Fatalf("configure durable failure watch: %v", err)
	}
	jm.mu.Lock()
	for key, cfg := range jm.watches.All() {
		if cfg.watchID == durableFailure.WatchID {
			jm.watches.Remove(key)
		}
	}
	jm.mu.Unlock()
	jm.appendEvents = func([]jobstore.Event) error { return failErr }
	if _, err := jm.ClearWatchByID(durableFailure.WatchID); !errors.Is(err, failErr) {
		t.Fatalf("durable append failure = %v, want %v", err, failErr)
	}
	jm.appendEvents = originalAppendEvents
	if exists, err := jm.HasWatchID(durableFailure.WatchID); err != nil || !exists {
		t.Fatalf("durable append failure lost active registry: %t, %v", exists, err)
	}
	if _, err := jm.ClearWatchByID(durableFailure.WatchID); err != nil {
		t.Fatalf("durable retry: %v", err)
	}

	if res, err := jm.ClearWatchByID("not-a-watch"); err != nil || res.Watching {
		t.Fatalf("unknown durable clear = %+v, %v", res, err)
	}
	if res, err := jm.clearWatchByIDMatching("not-a-watch", nil, false); err != nil || res.Watching {
		t.Fatalf("unknown non-durable clear = %+v, %v", res, err)
	}
	if res, err := jm.clearWatchByIDMatching(failing.watchID, func(*watchConfig) bool { return false }, false); err != nil || res.Watching {
		t.Fatalf("disallowed clear = %+v, %v", res, err)
	}
	if res, err := jm.ClearReceiverWatchByID("not-a-watch", "receiver", "dlg_receiver"); err != nil || res.Watching {
		t.Fatalf("missing receiver clear = %+v, %v", res, err)
	}

	// Store-closed reads are an explicit error contract rather than an implicit
	// empty watch registry. This manager owns only a test temp directory.
	errorJM := wrcNewJM(t)
	if err := errorJM.CloseStoreOnly(); err != nil {
		t.Fatalf("close error store: %v", err)
	}
	if err := errorJM.restoreWatchSendPending(); err == nil {
		t.Fatal("restore from closed store succeeded")
	}
	if _, _, err := errorJM.durableWatchClearEvent("watch", "cleared"); err == nil {
		t.Fatal("durable clear event from closed store succeeded")
	}
	if _, err := errorJM.HasWatchID("watch"); err == nil {
		t.Fatal("hasWatchID from closed store succeeded")
	}
}

func wrcExerciseClearHelpers(t *testing.T, r *wrcReader) {
	t.Helper()
	jm := wrcNewJM(t)
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: "job_helpers", SendTo: "dlg_helpers"}
	cfg := wrcConfig("watch-helpers", "self", key.Target, key.SendTo, "", "")
	wrcInstall(jm, key, cfg)

	jm.mu.Lock()
	live := jm.watches.Get(key)
	if live != cfg {
		jm.mu.Unlock()
		t.Fatalf("live watch under %+v = %p, want the installed config %p", key, live, cfg)
	}
	pruned := jm.pruneWatchedTargetWatchesLocked(key.Target, "finished", agenttest.ClockStart())
	jm.mu.Unlock()
	if len(pruned) != 1 || !cfg.rejectingDelivery {
		t.Fatalf("prune result = %+v rejecting=%t", pruned, cfg.rejectingDelivery)
	}
	jm.rollbackWatchConfigSnapshotsRejecting(pruned)
	if cfg.rejectingDelivery {
		t.Fatal("rollback did not restore a live pruned config")
	}

	// The terminal-flush rail remains clearable even after a live config has
	// detached. Its pending key must respect target/send and receiver scoping.
	detached := wrcConfig("watch-detached", "self", key.Target, key.SendTo, "receiver", "dlg_receiver")
	pendingKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.SessionID(),
		WatchID:                 detached.watchID,
		WatchTarget:             key.Target,
		ResolvedWatchedIdentity: key.Target,
		ResolvedSendTo:          key.SendTo,
		WatchGeneration:         detached.generation,
	}
	wrcAddPending(detached, pendingKey, 3)
	jm.mu.Lock()
	jm.watches.MarkDetached(detached)
	jm.mu.Unlock()

	if _, err := jm.ClearReceiverWatchByID(detached.watchID, "", "dlg_receiver"); err == nil {
		t.Fatal("empty receiver clear succeeded")
	}
	if result, err := jm.ClearReceiverWatchByID(detached.watchID, "other", "dlg_receiver"); err != nil || result.Watching {
		t.Fatalf("non-owner receiver clear = %+v, %v", result, err)
	}
	if result, err := jm.ClearReceiverWatchByID(detached.watchID, "receiver", "dlg_receiver"); err != nil || result.Watching || result.WatchID != detached.watchID {
		t.Fatalf("owner receiver clear = %+v, %v", result, err)
	}

	batchKey := watchKey{VisibleSessionID: jm.SessionID(), Target: "job_batch", SendTo: "dlg_batch"}
	batchCfg := wrcConfig("watch-batch", "self", batchKey.Target, batchKey.SendTo, "", "")
	wrcInstall(jm, batchKey, batchCfg)
	originalAppendEvents := jm.appendEvents

	// Projection helpers must preserve value ownership and receiver privacy.
	progressCfg := wrcConfig("watch-progress", "self", "caller", "dlg_progress", "", "")
	if stop := progressCfg.initProgressStop(); stop == nil {
		t.Fatal("progress watch did not allocate a stop channel")
	}
	closeWatchConfig(progressCfg)
	closeWatchConfig(progressCfg)
	plainCfg := wrcConfig("watch-plain", "self", "caller", "", "", "")
	plainCfg.progressIntervalMS = 0
	if stop := plainCfg.initProgressStop(); stop != nil {
		t.Fatal("non-progress watch allocated a stop channel")
	}
	plainResult := watchResultFromConfig(plainCfg, r.bool())
	if plainResult.Send != nil || !plainResult.Watching {
		t.Fatalf("plain watch result = %+v", plainResult)
	}
	progressResult := watchResultFromConfig(progressCfg, false)
	if progressResult.Send == nil || progressResult.Send == progressCfg.send {
		t.Fatalf("watch result did not clone send args: %+v", progressResult)
	}
	progressResult.Send.To = "mutated"
	if progressCfg.send.To == "mutated" {
		t.Fatal("watch result leaked mutable send args")
	}
	internalCfg := wrcConfig("watch-internal", "parent", "caller", "dlg_internal", "child", "dlg_internal")
	if result := watchResultFromConfig(internalCfg, false); result.Send != nil {
		t.Fatalf("receiver-internal send leaked into public result: %+v", result)
	}
	if watchConfigSnapshot(nil) != nil {
		t.Fatal("nil watch config produced a snapshot")
	}
	snapshot := watchConfigSnapshot(progressCfg)
	if snapshot == nil || snapshot.SendTo != "dlg_progress" || snapshot.EventFilter == nil || snapshot.EventFilter.ToolName != "read_file" {
		t.Fatalf("watch snapshot = %+v", snapshot)
	}

	registered := watchRegisteredEvent(jm, progressCfg)
	cleared := watchClearedEvent(jm, progressCfg, "cleared", progressCfg.accounting.Deliveries())
	if registered.Kind != jobstore.EventWatchRegistered || registered.Watch == nil || cleared.Kind != jobstore.EventWatchCleared || cleared.Watch == nil {
		t.Fatalf("watch registry events are malformed: registered=%+v cleared=%+v", registered, cleared)
	}
	if err := jm.appendWatchRegisteredEvent(progressCfg); err != nil {
		t.Fatalf("append registered event: %v", err)
	}
	if err := jm.appendWatchRegistryEvents(nil); err != nil {
		t.Fatalf("append empty registry events: %v", err)
	}
	if err := jm.appendWatchRegistryEvents([]jobstore.Event{registered, cleared}); err != nil {
		t.Fatalf("append registry events: %v", err)
	}
	jm.appendEvents = func([]jobstore.Event) error { return errors.New("registry append failed") }
	if err := jm.appendWatchRegistryEvents([]jobstore.Event{registered}); err == nil {
		t.Fatal("registry append failure succeeded")
	}
	jm.appendEvents = originalAppendEvents
	terminal := watchSendTerminalSnapshot{cfg: progressCfg, events: []jobstore.Event{cleared}}
	targets := []watchConfigTerminalSnapshot{
		{key: batchKey, cfg: batchCfg, terminal: terminal, endReason: "cleared"},
		{key: watchKey{Target: "skip-nil"}, terminal: terminal},
	}
	if err := jm.appendWatchReplacementBatch(progressCfg, targets, []watchSendTerminalSnapshot{terminal}); err != nil {
		t.Fatalf("append replacement batch: %v", err)
	}
	if err := jm.appendWatchTeardownBatch([]watchSendTerminalSnapshot{terminal}, targets); err != nil {
		t.Fatalf("append teardown batch: %v", err)
	}
	if events := watchSendTerminalEvents([]watchSendTerminalSnapshot{terminal}); len(events) != 1 || events[0].Kind != jobstore.EventWatchCleared {
		t.Fatalf("terminal event flattening = %+v", events)
	}
}

func wrcExerciseHistoryAndProjections(t *testing.T, r *wrcReader) {
	t.Helper()
	jm := wrcNewJM(t)
	jm.sessionID = "S1"

	// Live and detached rows deliberately overlap on an id so the projection's
	// de-duplication and source/id sort tie-breaker are observable.
	plainA := wrcConfig("live-a", "same", "job_a", "", "", "")
	plainB := wrcConfig("live-b", "same", "job_b", "", "", "")
	owned := wrcConfig("owned", "parent", watch.Caller, "dlg_owned", "S1", "dlg_owned")
	ownedTie := wrcConfig("owned-tie", "parent", watch.Caller, "dlg_owned", "S1", "dlg_owned")
	ownedEarlier := wrcConfig("owned-earlier", "aaa", watch.Caller, "dlg_owned", "S1", "dlg_owned")
	hidden := wrcConfig("hidden", "hidden", "job_hidden", "", "OTHER", "dlg_hidden")
	detached := wrcConfig("detached", "zzz", "job_detached", "", "", "")
	duplicate := wrcConfig("live-a", "same", "job_a", "", "", "")
	hiddenDetached := wrcConfig("hidden-detached", "hidden", "job_hidden_detached", "", "OTHER", "dlg_hidden")
	blankDetached := wrcConfig("", "blank", "job_blank", "", "", "")
	receiverDetached := wrcConfig("receiver-detached", "parent", watch.Caller, "dlg_owned", "S1", "dlg_owned")
	jm.mu.Lock()
	jm.watches.Put(watchKey{VisibleSessionID: jm.SessionID(), Target: "job_a"}, plainA)
	jm.watches.Put(watchKey{VisibleSessionID: jm.SessionID(), Target: "job_b"}, plainB)
	jm.watches.Put(watchKey{VisibleSessionID: jm.SessionID(), Target: watch.Caller, ReceiverSessionID: "S1", ReceiverDelegateID: "dlg_owned"}, owned)
	jm.watches.Put(watchKey{VisibleSessionID: jm.SessionID(), Target: "job_owned_tie", ReceiverSessionID: "S1", ReceiverDelegateID: "dlg_owned"}, ownedTie)
	jm.watches.Put(watchKey{VisibleSessionID: jm.SessionID(), Target: "job_owned_earlier", ReceiverSessionID: "S1", ReceiverDelegateID: "dlg_owned"}, ownedEarlier)
	jm.watches.Put(watchKey{VisibleSessionID: jm.SessionID(), Target: "job_hidden", ReceiverSessionID: "OTHER", ReceiverDelegateID: "dlg_hidden"}, hidden)
	for _, cfg := range []*watchConfig{nil, detached, duplicate, hiddenDetached, blankDetached, receiverDetached} {
		jm.watches.MarkDetached(cfg)
	}
	for i := 0; i < WatchHistoryCap+2; i++ {
		cfg := wrcConfig(fmt.Sprintf("history-%02d", i), r.pick([]string{"self", "parent"}), fmt.Sprintf("job_history_%02d", i), "dlg_history", "", "")
		if i%3 == 0 {
			cfg.receiverSessionID = "S1"
			cfg.receiverDelegateID = "dlg_owned"
		}
		if i%5 == 0 {
			cfg.receiverSessionID = "OTHER"
			cfg.receiverDelegateID = "dlg_hidden"
		}
		key := watchKey{VisibleSessionID: jm.SessionID(), Target: cfg.target, SendTo: "dlg_history", ReceiverSessionID: cfg.receiverSessionID, ReceiverDelegateID: cfg.receiverDelegateID}
		cfg.accounting = watchAccounting(i)
		jm.recordWatchEndedLocked(key, cfg, r.pick([]string{"cleared", "finished", "budget_exhausted"}))
	}
	jm.mu.Unlock()

	list := jm.WatchListToolResult()
	if list.Count != len(list.Watches) {
		t.Fatalf("watch list count=%d rows=%d", list.Count, len(list.Watches))
	}
	wrcAssertInspectSorted(t, list.Watches)
	if !wrcHasWatch(list.Watches, "live-a") || !wrcHasWatch(list.Watches, "live-b") || !wrcHasWatch(list.Watches, "owned") || !wrcHasWatch(list.Watches, "detached") || wrcHasWatch(list.Watches, "hidden") {
		t.Fatalf("session-visible watch list leaked or omitted rows: %+v", list.Watches)
	}
	if len(list.RecentWatches) == 0 || len(list.RecentWatches) > WatchHistoryCap {
		t.Fatalf("recent history length=%d", len(list.RecentWatches))
	}
	for _, entry := range list.RecentWatches {
		if strings.HasPrefix(entry.WatchID, "history-00") || strings.HasPrefix(entry.WatchID, "history-05") || strings.HasPrefix(entry.WatchID, "history-10") || strings.HasPrefix(entry.WatchID, "history-15") {
			t.Fatalf("hidden receiver history leaked into session list: %+v", entry)
		}
	}
	recent := jm.RecentWatchSummaries()
	if len(recent) != len(list.RecentWatches) || len(recent) == 0 || recent[0].ID != list.RecentWatches[0].WatchID {
		t.Fatalf("recent projection diverged: recent=%+v list=%+v", recent, list.RecentWatches)
	}

	receiverList := jm.WatchListToolResultForReceiverShapes("S1", "dlg_owned")
	if receiverList.Count != len(receiverList.Watches) || !wrcHasWatch(receiverList.Watches, "owned") || !wrcHasWatch(receiverList.Watches, "receiver-detached") || wrcHasWatch(receiverList.Watches, "live-a") {
		t.Fatalf("receiver watch list = %+v", receiverList)
	}
	wrcAssertInspectSorted(t, receiverList.Watches)
	if empty := jm.WatchListToolResultForReceiverShapes("", "dlg_owned"); empty.Count != 0 || len(empty.Watches) != 0 {
		t.Fatalf("empty receiver list = %+v", empty)
	}

	if inspect := jm.InspectWatchByID("live-a"); !inspect.Watching || inspect.WatchID != "live-a" {
		t.Fatalf("live inspect = %+v", inspect)
	}
	if inspect := jm.InspectWatchByID("detached"); inspect.Watching || inspect.WatchID != "detached" {
		t.Fatalf("detached inspect = %+v", inspect)
	}
	if inspect := jm.InspectWatchByID("history-17"); inspect.Watching || inspect.WatchID != "history-17" || inspect.EndReason == "" {
		t.Fatalf("history inspect = %+v", inspect)
	}
	if inspect := jm.InspectWatchByID("history-15"); inspect.Watching || inspect.WatchID != "history-15" {
		t.Fatalf("hidden history inspect = %+v", inspect)
	}
	if inspect := jm.InspectWatchByID("not-a-watch"); inspect.Watching || inspect.WatchID != "not-a-watch" {
		t.Fatalf("missing inspect = %+v", inspect)
	}
	if inspect, ok := jm.InspectReceiverWatchByID("owned", "S1", "dlg_owned"); !ok || !inspect.Watching {
		t.Fatalf("receiver inspect = %+v, %t", inspect, ok)
	}
	if inspect, ok := jm.InspectReceiverWatchByID("receiver-detached", "S1", "dlg_owned"); !ok || inspect.Watching {
		t.Fatalf("receiver detached inspect = %+v, %t", inspect, ok)
	}
	if inspect, ok := jm.InspectReceiverWatchByID("history-03", "S1", "dlg_owned"); !ok || inspect.Watching || inspect.EndReason == "" {
		t.Fatalf("receiver history inspect = %+v, %t", inspect, ok)
	}
	if inspect, ok := jm.InspectReceiverWatchByID("owned", "OTHER", "dlg_owned"); ok || inspect.WatchID != "" {
		t.Fatalf("wrong receiver inspect = %+v, %t", inspect, ok)
	}
	if inspect, ok := jm.InspectReceiverWatchByID("owned", "", "dlg_owned"); ok || inspect.WatchID != "" {
		t.Fatalf("empty receiver inspect = %+v, %t", inspect, ok)
	}

	live := jm.LiveWatchSummaries()
	if !wrcHasLiveWatch(live, "live-a") || !wrcHasLiveWatch(live, "owned") || wrcHasLiveWatch(live, "hidden") {
		t.Fatalf("live summaries visibility = %+v", live)
	}
	wrcAssertLiveSorted(t, live)
	receiverLive := jm.LiveWatchSummariesForReceiver("S1", "dlg_owned")
	if len(receiverLive) != 3 || !wrcHasLiveWatch(receiverLive, "owned") || !wrcHasLiveWatch(receiverLive, "owned-tie") || !wrcHasLiveWatch(receiverLive, "owned-earlier") {
		t.Fatalf("receiver live summaries = %+v", receiverLive)
	}
	wrcAssertLiveSorted(t, receiverLive)
	if got := jm.LiveWatchSummariesForReceiver("S1", ""); got != nil {
		t.Fatalf("receiver live summaries without delegate = %+v", got)
	}

	condition := watchConditionSummary(&watchConfig{
		outputMatch:        "ready",
		progressIntervalMS: watch.MinProgressIntervalMS,
		events:             []string{"assistant.tool"},
		triggerEvery:       2,
		eventFilter:        &watch.EventFilter{ToolName: "read_file", Status: "ok"},
	})
	if !strings.Contains(condition, "output_match") || !strings.Contains(condition, "every 2") || !strings.Contains(condition, "tool_name=read_file") {
		t.Fatalf("condition summary = %q", condition)
	}
	if got := watchConditionSummary(&watchConfig{wildcardEvents: true}); got != "events: [*]" {
		t.Fatalf("wildcard condition summary = %q", got)
	}
	if got := watchConditionSummary(&watchConfig{}); got != "" {
		t.Fatalf("empty condition summary = %q", got)
	}
	if got := watch.EventFilterSummary(&watch.EventFilter{}); got != "" {
		t.Fatalf("empty filter summary = %q", got)
	}
	if !watchConfigMatchesReceiver(owned, "S1", "dlg_owned") || watchConfigMatchesReceiver(nil, "S1", "dlg_owned") || !watchConfigVisibleToSession(plainA, "S1") || watchConfigVisibleToSession(hidden, "S1") || watchConfigVisibleToSession(nil, "S1") {
		t.Fatal("watch receiver visibility predicates diverged")
	}
	ownedHistory := watchHistoryEntry{receiverSessionID: "S1", receiverDelegateID: "dlg_owned"}
	visible := watch.VisibleTo("S1")
	if !watch.NewReceiver("S1", "dlg_owned").Matches(ownedHistory.receiver()) || !visible(watch.Receiver{}) || visible(watch.Receiver{SessionID: "OTHER"}) {
		t.Fatal("watch history visibility predicates diverged")
	}
}

func wrcHasWatch(watches []watch.InspectResult, id string) bool {
	for _, watch := range watches {
		if watch.WatchID == id {
			return true
		}
	}
	return false
}

func wrcHasLiveWatch(watches []watch.Summary, id string) bool {
	for _, watch := range watches {
		if watch.ID == id {
			return true
		}
	}
	return false
}

func wrcAssertInspectSorted(t *testing.T, watches []watch.InspectResult) {
	t.Helper()
	for i := 1; i < len(watches); i++ {
		left, right := watches[i-1], watches[i]
		if right.Source < left.Source || right.Source == left.Source && right.WatchID < left.WatchID {
			t.Fatalf("inspect rows are not source/id sorted: %+v", watches)
		}
	}
}

func wrcAssertLiveSorted(t *testing.T, watches []watch.Summary) {
	t.Helper()
	for i := 1; i < len(watches); i++ {
		left, right := watches[i-1], watches[i]
		if right.Source < left.Source || right.Source == left.Source && right.ID < left.ID {
			t.Fatalf("live rows are not source/id sorted: %+v", watches)
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
