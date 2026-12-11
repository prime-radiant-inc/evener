package doctor

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
)

// WatchReport is the forensic watch/delivery view of one session's jobs.jsonl.
type WatchReport struct {
	SessionID string         `json:"session_id"`
	JobsPath  string         `json:"jobs_path"`
	Filtered  string         `json:"filtered,omitempty"` // which filter narrowed the result: "self-loops" and/or "watch:<id>"
	Watches   []WatchView    `json:"watches"`
	Failures  []StateFailure `json:"failures,omitempty"`
}

// WatchView is one watch's registration, delivery accounting, and breaker
// telemetry (self-influence depth + runaway-fuse drops).
type WatchView struct {
	WatchID          string `json:"watch_id"`
	Generation       string `json:"generation,omitempty"`
	OwnerSessionID   string `json:"owner_session_id,omitempty"`
	VisibleSessionID string `json:"visible_session_id,omitempty"`
	Target           string `json:"target,omitempty"`
	SendTo           string `json:"send_to,omitempty"`
	Condition        string `json:"condition,omitempty"`
	Active           bool   `json:"active"`
	EndReason        string `json:"end_reason,omitempty"`

	// Receiver identity: WHO this watch reports to. A cross-session receiver watch
	// installs on the OWNER's manager, so owner and visible both name the owner and
	// neither answers "who is watching" — the question an operator asks first when a
	// watch's receiver link or delivery is missing. Empty means the owner watches for
	// itself, or the row predates the registry carrying the field.
	ReceiverSessionID  string `json:"receiver_session_id,omitempty"`
	ReceiverDelegateID string `json:"receiver_delegate_id,omitempty"`

	// TargetJob is the state of the watched JOB, joined from the same jobs.jsonl
	// fold — the answer to "why didn't my watch fire". A target that was already
	// terminal, or that produced no output, could never match its condition, and
	// without this the row invites the opposite conclusion (broken delivery
	// machinery). It is nil when the watch targets the session rather than a job;
	// TargetJobMissing distinguishes that from a job target this log never
	// recorded, which is reported rather than guessed at.
	TargetJob        *JobView `json:"target_job,omitempty"`
	TargetJobMissing bool     `json:"target_job_missing,omitempty"`

	// Delivery accounting. PendingLines is the raw watch_send_pending event count
	// — the number that overcounts deliveries when read by grep. DistinctDeliveries
	// is the settled count after coalescing collapses; Coalesced is true when the
	// two differ (the expected, non-anomalous case).
	PendingLines       int  `json:"pending_lines"`
	DistinctDeliveries int  `json:"distinct_deliveries"`
	Delivered          int  `json:"delivered"`
	Dropped            int  `json:"dropped"`
	Evicted            int  `json:"evicted"`
	StillPending       int  `json:"still_pending"`
	Coalesced          bool `json:"coalesced"`

	// EndNotices counts the settled teardown frames a watch sent to say it ended
	// without ever firing. They are kept OUT of the delivery counts above for the
	// reason the runtime keeps them out of its own: "deliveries" answers whether
	// the condition ever produced anything, and zero is exactly what an end
	// notice exists to explain.
	EndNotices int `json:"end_notices,omitempty"`

	// Breaker telemetry, read from the runtime's stamps (never re-derived from the
	// provenance Chain). Under the inform+breaker policy self-influence is normal;
	// what matters is the deepest stamped depth and whether the runaway fuse fired.
	MaxSelfInfluenceDepth int `json:"max_self_influence_depth"` // deepest stamped self-influence depth across deliveries
	RunawayDrops          int `json:"runaway_drops"`            // sends the depth fuse dropped (DiagnosticReason "runaway")

	Deliveries []DeliveryView `json:"deliveries,omitempty"`
}

// DeliveryView is one settled watch-send delivery.
type DeliveryView struct {
	DeliveryID         string             `json:"delivery_id,omitempty"`
	Terminal           string             `json:"terminal"` // delivered | dropped | evicted
	TriggerIdentity    string             `json:"trigger_identity,omitempty"`
	TriggerReason      string             `json:"trigger_reason,omitempty"`
	CoalescedCount     int                `json:"coalesced_count,omitempty"`
	DiagnosticReason   string             `json:"diagnostic_reason,omitempty"`
	SelfInfluenceDepth int                `json:"self_influence_depth,omitempty"`
	EndNotice          bool               `json:"end_notice,omitempty"`
	Provenance         *provenance.Causal `json:"provenance,omitempty"`
}

// WatchOpts narrows a watch report.
type WatchOpts struct {
	WatchID       string // scope to one watch_id
	SelfLoopsOnly bool   // only watches where the runaway fuse fired
}

// settledDelivery is one terminal watch-send event (delivered/dropped/evicted).
type settledDelivery struct {
	ev   jobstore.Event
	kind string
}

// Watches resolves the selector and reports each watch's registration, distinct
// (coalescing-collapsed) deliveries, provenance, and breaker telemetry (the
// runtime-stamped self-influence depth + runaway-fuse drops) — read from the real
// jobstore folds + a raw scan of the settled watch_send_* events (FoldWatchSends
// discards terminal payloads, surfacing only pending frames). A cancelled ctx
// stops the read and returns its error with no partial report.
func Watches(ctx context.Context, stateBase, selector string, opts WatchOpts) (WatchReport, error) {
	paths, err := Locate(stateBase, selector)
	if err != nil {
		return WatchReport{}, err
	}
	events, err := jobstore.ScanEvents(ctx, paths.JobsPath, jobstore.ScanLimits{})
	if err != nil {
		return WatchReport{}, err
	}
	report := buildWatchReport(paths, events, opts)
	return report, nil
}

func buildWatchReport(paths Paths, events []jobstore.Event, opts WatchOpts) WatchReport {
	fold := foldWatchReport(events)

	report := WatchReport{SessionID: paths.SessionID, JobsPath: paths.JobsPath, Watches: []WatchView{}}
	report.Filtered = filterLabel(opts)
	for _, wID := range orderedWatchIDs(fold.registry, fold.terminals) {
		if opts.WatchID != "" && wID != opts.WatchID {
			continue
		}
		view := buildWatchView(wID, fold.registry[wID], fold.terminals[wID], fold.pendingLines[wID], fold.stillPending[wID])
		attachTargetJob(&view, fold.jobs)
		if opts.SelfLoopsOnly && view.RunawayDrops == 0 {
			continue
		}
		report.Watches = append(report.Watches, view)
	}
	report.Failures = legacyDelegateFailuresFromFolds(fold.jobs, fold.registry)
	return report
}

// watchReportFolds is the watch report's whole read of the journal.
type watchReportFolds struct {
	registry     map[string]*jobstore.WatchRecord
	jobs         map[string]*jobstore.JobRecord
	pendingLines map[string]int
	stillPending map[string]int
	terminals    map[string]map[string]settledDelivery // watchID -> deliveryID -> settled
}

// foldWatchReport folds every view the watch report reads from the journal in
// one seq-ordered pass: watch registrations, job records, raw pending-line
// counts, surviving pending frames, and settled deliveries. jobstore's
// individual folds each sort and walk the whole log on their own; this report
// needs all of them, so it applies the same reducers once. Registrations and
// job records go through jobstore.Apply; pending-frame survival replays
// FoldWatchSends's key rule (a terminal frame at or past a pending frame's
// update settles it, and an older pending update never replaces a newer one).
func foldWatchReport(events []jobstore.Event) watchReportFolds {
	ordered := append([]jobstore.Event(nil), events...)
	slices.SortStableFunc(ordered, func(a, b jobstore.Event) int { return cmp.Compare(a.Seq, b.Seq) })

	fold := watchReportFolds{
		registry:     make(map[string]*jobstore.WatchRecord),
		jobs:         make(map[string]*jobstore.JobRecord),
		pendingLines: map[string]int{},
		terminals:    map[string]map[string]settledDelivery{},
	}
	pendingUpdateSeq := map[jobstore.WatchSendKey]uint64{}
	terminalUpdateSeq := map[jobstore.WatchSendKey]uint64{}
	for _, e := range ordered {
		jobstore.Apply(fold.jobs, fold.registry, e)
		if e.WatchSend == nil {
			continue
		}
		key := e.WatchSend.Key
		switch e.Kind {
		case jobstore.EventWatchSendPending:
			fold.pendingLines[key.WatchID]++
			if settled, ok := terminalUpdateSeq[key]; ok && e.WatchSend.UpdateSeq <= settled {
				continue
			}
			if update, ok := pendingUpdateSeq[key]; ok && e.WatchSend.UpdateSeq < update {
				continue
			}
			pendingUpdateSeq[key] = e.WatchSend.UpdateSeq
		case jobstore.EventWatchSendDelivered, jobstore.EventWatchSendDropped, jobstore.EventWatchSendEvicted:
			if settled, ok := terminalUpdateSeq[key]; !ok || e.WatchSend.UpdateSeq > settled {
				terminalUpdateSeq[key] = e.WatchSend.UpdateSeq
			}
			if update, ok := pendingUpdateSeq[key]; ok && e.WatchSend.UpdateSeq >= update {
				delete(pendingUpdateSeq, key)
			}
			byID := fold.terminals[key.WatchID]
			if byID == nil {
				byID = map[string]settledDelivery{}
				fold.terminals[key.WatchID] = byID
			}
			id := e.WatchSend.DeliveryID
			if prev, ok := byID[id]; !ok || e.Seq > prev.ev.Seq {
				byID[id] = settledDelivery{ev: e, kind: terminalKind(e.Kind)}
			}
		}
	}
	fold.stillPending = map[string]int{}
	for key := range pendingUpdateSeq {
		fold.stillPending[key.WatchID]++
	}
	return fold
}

func buildWatchView(wID string, rec *jobstore.WatchRecord, settledByID map[string]settledDelivery, pendingLines, stillPending int) WatchView {
	v := WatchView{WatchID: wID, PendingLines: pendingLines, StillPending: stillPending}
	if rec != nil {
		v.Generation = rec.Generation
		v.OwnerSessionID = rec.OwnerSessionID
		v.VisibleSessionID = rec.VisibleSessionID
		target := rec.Target
		if target == "caller" {
			target = "self"
		}
		v.Target = target
		v.SendTo = rec.SendTo
		v.Condition = rec.Condition
		v.Active = rec.Active
		v.EndReason = rec.EndReason
		v.ReceiverSessionID = rec.ReceiverSessionID
		v.ReceiverDelegateID = rec.ReceiverDelegateID
	}

	deliveries := make([]settledDelivery, 0, len(settledByID))
	for _, d := range settledByID {
		deliveries = append(deliveries, d)
	}
	slices.SortFunc(deliveries, func(a, b settledDelivery) int { return cmp.Compare(a.ev.Seq, b.ev.Seq) })

	for _, d := range deliveries {
		ws := d.ev.WatchSend
		dv := DeliveryView{
			DeliveryID:         ws.DeliveryID,
			Terminal:           d.kind,
			TriggerIdentity:    ws.TriggerIdentity,
			TriggerReason:      ws.TriggerReason,
			CoalescedCount:     ws.CoalescedCount,
			DiagnosticReason:   ws.DiagnosticReason,
			SelfInfluenceDepth: ws.SelfInfluenceDepth,
			EndNotice:          ws.EndNotice,
			Provenance:         ws.Provenance,
		}
		switch {
		case ws.EndNotice:
			v.EndNotices++
		case d.kind == "delivered":
			v.Delivered++
		case d.kind == "dropped":
			v.Dropped++
		case d.kind == "evicted":
			v.Evicted++
		}
		if ws.SelfInfluenceDepth > v.MaxSelfInfluenceDepth {
			v.MaxSelfInfluenceDepth = ws.SelfInfluenceDepth
		}
		if d.kind == "dropped" && ws.DiagnosticReason == "runaway" {
			v.RunawayDrops++
		}
		v.Deliveries = append(v.Deliveries, dv)
	}
	// Settled end notices are frames, so they count against the raw pending lines
	// for the coalescing verdict, but they are not deliveries and never join the
	// delivery count.
	v.DistinctDeliveries = len(deliveries) - v.EndNotices
	v.Coalesced = v.PendingLines > len(deliveries)
	return v
}

// attachTargetJob joins a watch row with its target job's folded state. A watch
// targets either a concrete job id or the session itself (the runtime's watch
// source is "self"/"parent" — recorded as an alias — or a "job_" id), so a
// target that names no job is simply not a job watch, while a job target absent
// from this log is marked missing rather than silently rendered as nothing.
func attachTargetJob(v *WatchView, jobs map[string]*jobstore.JobRecord) {
	if v.Target == "" {
		return
	}
	if rec := jobs[v.Target]; rec != nil {
		job := jobViewFrom(rec)
		v.TargetJob = &job
		return
	}
	v.TargetJobMissing = strings.HasPrefix(v.Target, "job_")
}

func terminalKind(k jobstore.EventKind) string {
	switch k {
	case jobstore.EventWatchSendDelivered:
		return "delivered"
	case jobstore.EventWatchSendDropped:
		return "dropped"
	case jobstore.EventWatchSendEvicted:
		return "evicted"
	}
	return string(k)
}

func orderedWatchIDs(registry map[string]*jobstore.WatchRecord, terminals map[string]map[string]settledDelivery) []string {
	seen := map[string]bool{}
	ids := make([]string, 0, len(registry)+len(terminals))
	for id := range registry {
		ids = append(ids, id)
		seen[id] = true
	}
	for id := range terminals {
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	slices.Sort(ids)
	return ids
}

// RenderWatches renders a WatchReport as a human-readable summary (the default,
// non-JSON output). Summary-by-default: headers, distinct counts, and verdicts.
func RenderWatches(r WatchReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "session %s  (jobs: %s)\n", r.SessionID, r.JobsPath)
	if len(r.Watches) == 0 {
		b.WriteString(emptyWatchesMessage(r.Filtered))
		b.WriteString("\n")
		return b.String()
	}
	for _, w := range r.Watches {
		b.WriteString("\n")
		status := "active"
		if !w.Active {
			status = "ended"
			if w.EndReason != "" {
				status = "ended: " + w.EndReason
			}
		}
		fmt.Fprintf(&b, "watch %s", w.WatchID)
		if w.Generation != "" {
			fmt.Fprintf(&b, " [gen %s]", w.Generation)
		}
		fmt.Fprintf(&b, "  (%s)\n", status)
		target := w.Target
		if target == "caller" {
			target = "self"
		}
		if target != "" || w.SendTo != "" || w.Condition != "" {
			fmt.Fprintf(&b, "  target=%s  send_to=%s  condition=%s\n", dash(target), dash(w.SendTo), dash(w.Condition))
		}
		switch {
		case w.TargetJob != nil:
			fmt.Fprintf(&b, "  target job: status=%s  reason=%s  exit=%s  output_bytes=%d  ended=%s\n",
				dash(w.TargetJob.Status), dash(w.TargetJob.Reason), optionalIntString(w.TargetJob.ExitCode),
				w.TargetJob.OutputBytes, jobTimePtr(w.TargetJob.EndedAt))
		case w.TargetJobMissing:
			b.WriteString("  target job: not recorded in this session's jobs.jsonl\n")
		}
		if w.OwnerSessionID != "" || w.VisibleSessionID != "" {
			fmt.Fprintf(&b, "  owner=%s  visible=%s\n", dash(w.OwnerSessionID), dash(w.VisibleSessionID))
		}
		// Printed only when there is a receiver, so an owner's own watch reads as
		// before and a receiver watch is visibly a different animal on sight.
		if w.ReceiverSessionID != "" || w.ReceiverDelegateID != "" {
			fmt.Fprintf(&b, "  receiver session=%s  receiver delegate=%s\n", dash(w.ReceiverSessionID), dash(w.ReceiverDelegateID))
		}
		fmt.Fprintf(&b, "  deliveries: %d distinct (%d delivered, %d dropped, %d evicted) from %d pending lines",
			w.DistinctDeliveries, w.Delivered, w.Dropped, w.Evicted, w.PendingLines)
		if w.Coalesced {
			b.WriteString("  [latest-wins coalescing collapsed — expected]")
		}
		b.WriteString("\n")
		if w.EndNotices > 0 {
			fmt.Fprintf(&b, "  end notices: %d — the watch ended without ever firing and said so (teardown, not a condition fire)\n", w.EndNotices)
		}
		if w.StillPending > 0 {
			fmt.Fprintf(&b, "  still-pending (unsettled) frames: %d\n", w.StillPending)
		}
		switch {
		case w.RunawayDrops > 0:
			fmt.Fprintf(&b, "  breaker: FIRED — %d runaway drop(s) (depth fuse); max self-influence depth %d\n", w.RunawayDrops, w.MaxSelfInfluenceDepth)
		case w.MaxSelfInfluenceDepth > 0:
			fmt.Fprintf(&b, "  breaker: bounded self-influence, max depth %d (no runaway)\n", w.MaxSelfInfluenceDepth)
		default:
			b.WriteString("  breaker: no self-influence\n")
		}
		for _, d := range w.Deliveries {
			fmt.Fprintf(&b, "  · %s %s", dash(d.DeliveryID), d.Terminal)
			if d.EndNotice {
				b.WriteString(" [end notice]")
			}
			if d.TriggerIdentity != "" || d.TriggerReason != "" {
				fmt.Fprintf(&b, "  trigger=%s/%s", dash(d.TriggerIdentity), dash(d.TriggerReason))
			}
			if d.CoalescedCount > 0 {
				fmt.Fprintf(&b, "  coalesced=%d", d.CoalescedCount)
			}
			if d.DiagnosticReason != "" {
				fmt.Fprintf(&b, "  reason=%s", d.DiagnosticReason)
			}
			if d.SelfInfluenceDepth > 0 {
				fmt.Fprintf(&b, "  depth=%d", d.SelfInfluenceDepth)
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// filterLabel records which filters narrowed a watch report, so the render and
// JSON consumers can tell "no watches at all" from "none matched the filter".
func filterLabel(opts WatchOpts) string {
	var parts []string
	if opts.SelfLoopsOnly {
		parts = append(parts, "self-loops")
	}
	if opts.WatchID != "" {
		parts = append(parts, "watch:"+opts.WatchID)
	}
	return strings.Join(parts, ",")
}

// emptyWatchesMessage renders the right "no rows" message for the active filter,
// so a healthy session under --self-loops does not read as "no watches recorded"
// (it has watches — just none that self-loop).
func emptyWatchesMessage(filtered string) string {
	switch {
	case strings.Contains(filtered, "self-loops"):
		return "no watches where the runaway fuse fired (self-influence is bounded)"
	case strings.HasPrefix(filtered, "watch:"):
		return "watch " + strings.TrimPrefix(filtered, "watch:") + " not found in this session"
	default:
		return "no watches recorded"
	}
}
