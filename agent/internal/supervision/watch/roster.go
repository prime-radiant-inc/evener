package watch

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
)

const rosterRecoveryFrame = "roster_resync: true\nrecovery: re-register the same roster watch — job_watch with hub={\"scope\":\"top_level\"} and the same note — for a fresh snapshot\n"

// Roster JSON is a separate segment from the ordinary 4096-rune watch body.
// Drop whole entries, never JSON fragments, and leave a bounded recovery trail.
const hubRosterSegmentRunes = 57344
const hubRosterDroppedRefs = 64

type hubRosterDropped struct {
	count int
	refs  []string
}

func hubRosterEntryRef(entry json.RawMessage) string {
	var identity struct {
		Ref string `json:"ref"`
	}
	_ = json.Unmarshal(entry, &identity)
	return identity.Ref
}

func hubRosterDroppedFields(dropped hubRosterDropped) string {
	if dropped.count == 0 {
		return ""
	}
	refs, _ := json.Marshal(dropped.refs)
	recovery, _ := json.Marshal(struct {
		PerRef     []string `json:"perRef"`     //nolint:tagliatelle // Model-visible roster recovery field.
		SmallFleet string   `json:"smallFleet"` //nolint:tagliatelle // Model-visible roster recovery field.
		Unlisted   int      `json:"unlisted"`
	}{[]string{"job_status", "read_transcript"}, "job_list", dropped.count - len(dropped.refs)})
	return fmt.Sprintf("roster_dropped: %d\nroster_dropped_refs: %s\nroster_recovery: %s\n", dropped.count, refs, recovery)
}

func boundHubRosterSegment(entries []json.RawMessage, inherited hubRosterDropped, markers string) string {
	const envelope = "roster_events: []\n"
	prefix := make([]int, len(entries)+1)
	for i, entry := range entries {
		prefix[i+1] = prefix[i] + utf8.RuneCount(entry)
		if i > 0 {
			prefix[i+1]++ // JSON array comma.
		}
	}
	base := utf8.RuneCountInString(markers + envelope)
	keep := len(entries)
	for base+prefix[keep] > hubRosterSegmentRunes {
		keep--
	}
	for {
		dropped := hubRosterDropped{count: inherited.count + len(entries) - keep, refs: make([]string, 0, hubRosterDroppedRefs)}
		dropped.refs = append(dropped.refs, inherited.refs[:min(len(inherited.refs), hubRosterDroppedRefs)]...)
		for _, entry := range entries[keep:] {
			if len(dropped.refs) == hubRosterDroppedRefs {
				break
			}
			dropped.refs = append(dropped.refs, hubRosterEntryRef(entry))
		}
		fields := hubRosterDroppedFields(dropped)
		// An oversized ref is untrusted data too. Omit whole named refs rather
		// than clipping their JSON, and account for them through unlisted.
		for base+utf8.RuneCountInString(fields) > hubRosterSegmentRunes && len(dropped.refs) > 0 {
			dropped.refs = dropped.refs[:len(dropped.refs)-1]
			fields = hubRosterDroppedFields(dropped)
		}
		if base+prefix[keep]+utf8.RuneCountInString(fields) <= hubRosterSegmentRunes {
			var out strings.Builder
			out.WriteString(markers)
			out.WriteString("roster_events: [")
			for i, entry := range entries[:keep] {
				if i > 0 {
					out.WriteByte(',')
				}
				out.Write(entry)
			}
			out.WriteString("]\n")
			out.WriteString(fields)
			return out.String()
		}
		keep--
	}
}

func hubRosterFrameDropped(frame string) hubRosterDropped {
	count, _ := strconv.Atoi(rosterFrameField(frame, "roster_dropped: "))
	var refs []string
	_ = json.Unmarshal([]byte(rosterFrameField(frame, "roster_dropped_refs: ")), &refs)
	return hubRosterDropped{count: count, refs: refs}
}

// MergeRosterFrames coalesces a roster update at revision with its undelivered
// predecessor, returning the merged frame and trigger. Resync and authoritative
// initials replace earlier pending entries. Deltas, including ordinary rebind
// changes, retain pending entries and initial markers. The merged trigger
// formats the revision and counts the coalesced changes, including entries the
// roster budget drops.
func MergeRosterFrames(previous, current string, revision uint64) (string, string) {
	currentTrigger := rosterFrameField(current, "trigger: ")
	if strings.Contains(current, "\nroster_resync: true\n") ||
		strings.Contains(current, "\nroster_initial: true\n") {
		return current, currentTrigger
	}
	var old, next []json.RawMessage
	oldPayload := rosterFrameField(previous, "roster_events: ")
	if oldPayload != "" && json.Unmarshal([]byte(oldPayload), &old) != nil {
		return current, currentTrigger
	}
	if json.Unmarshal([]byte(rosterFrameField(current, "roster_events: ")), &next) != nil {
		return current, currentTrigger
	}
	positions := make(map[string]int, len(old))
	merged := make([]json.RawMessage, 0, len(old)+len(next))
	for _, entry := range append(old, next...) {
		ref := hubRosterEntryRef(entry)
		if ref == "" {
			continue
		}
		if at, found := positions[ref]; found {
			merged[at] = entry
		} else {
			positions[ref] = len(merged)
			merged = append(merged, entry)
		}
	}
	dropped, newDropped := hubRosterFrameDropped(previous), hubRosterFrameDropped(current)
	dropped.count += newDropped.count
	dropped.refs = append(dropped.refs, newDropped.refs...)
	return renderRosterFrame(previous, current, revision, merged, dropped)
}

// FilterRosterFrame rechecks the entire queued view in one membership read.
// Recovery refs can name sessions even when the roster budget omitted the rows.
// A nil result means the read failed, so even an initial frame must wait.
func FilterRosterFrame(frame string, revision uint64, authorize func(refs []string, initial bool) map[string]bool) string {
	payload := rosterFrameField(frame, "roster_events: ")
	if payload == "" {
		return frame
	}
	var entries []json.RawMessage
	if json.Unmarshal([]byte(payload), &entries) != nil {
		return ""
	}
	dropped := hubRosterFrameDropped(frame)
	refs := make([]string, 0, len(entries)+len(dropped.refs))
	for _, entry := range entries {
		refs = append(refs, hubRosterEntryRef(entry))
	}
	initial := strings.Contains(frame, "\nroster_initial: true\n")
	allowed := authorize(append(refs, dropped.refs...), initial)
	if allowed == nil {
		return ""
	}
	kept := entries[:0]
	for i, entry := range entries {
		if allowed[refs[i]] {
			kept = append(kept, entry)
		}
	}
	// The segment budget may have omitted even the names of some rows.
	// Remove only the named rows that failed the current membership check.
	named := len(dropped.refs)
	dropped.refs = slices.DeleteFunc(dropped.refs, func(ref string) bool { return !allowed[ref] })
	dropped.count -= named - len(dropped.refs)
	if len(kept)+dropped.count == 0 && !initial {
		return ""
	}
	filtered, _ := renderRosterFrame(frame, frame, revision, kept, dropped)
	return filtered
}

func renderRosterFrame(previous, current string, revision uint64, merged []json.RawMessage, dropped hubRosterDropped) (string, string) {
	trigger := rosterTrigger(revision, len(merged)+dropped.count)
	markers := ""
	if strings.Contains(previous, "\nroster_resync: true\n") {
		markers = rosterRecoveryFrame
	} else if strings.Contains(previous, "\nroster_initial: true\n") {
		markers = "roster_initial: true\n"
	}
	var body strings.Builder
	for line := range strings.SplitAfterSeq(current, "\n") {
		if strings.HasPrefix(line, "trigger: ") {
			writeWatchFrameTopField(&body, "trigger", trigger)
		} else if !strings.HasPrefix(line, "roster_") {
			body.WriteString(line)
		}
	}
	return boundFrameBody(body.String()) + boundHubRosterSegment(merged, dropped, markers), trigger
}

func rosterFrameField(frame, field string) string {
	for line := range strings.SplitSeq(frame, "\n") {
		if value, found := strings.CutPrefix(line, field); found {
			return value
		}
	}
	return ""
}

func rosterTrigger(revision uint64, changes int) string {
	return fmt.Sprintf("roster revision %d, %d changes", revision, changes)
}

// RosterSegment returns the trigger and separately bounded roster suffix for
// the changes selected for delivery. Initial marks an authoritative snapshot.
func RosterSegment(update appwire.SessionRosterUpdate) (trigger, segment string, err error) {
	markers := ""
	if update.Initial {
		markers = "roster_initial: true\n"
	}
	if update.Resync {
		return "roster resync: re-register the same roster watch — job_watch with hub={scope:top_level} and the same note — for a fresh snapshot", markers + rosterRecoveryFrame, nil
	}
	type rosterChange struct {
		appwire.AttentionEntry
		Kind            string `json:"kind"`
		AskPending      bool   `json:"askPending"`              //nolint:tagliatelle // The model-visible roster contract uses askPending.
		ApprovalPending bool   `json:"approvalPending"`         //nolint:tagliatelle // The model-visible roster contract uses approvalPending.
		NeedsResponse   bool   `json:"needsResponse"`           //nolint:tagliatelle // The model-visible roster contract uses needsResponse.
		AwaitingAnswer  bool   `json:"awaitingAnswer"`          //nolint:tagliatelle // The model-visible roster contract uses awaitingAnswer.
		TruncatedList   bool   `json:"truncatedList,omitempty"` //nolint:tagliatelle // Model-visible roster field.
		ListReason      string `json:"listReason,omitempty"`    //nolint:tagliatelle // Model-visible roster field.
	}
	entries := make([]json.RawMessage, 0, len(update.Events))
	for _, event := range update.Events {
		entry := appwire.CloneAttentionEntry(event.AttentionEntry)
		entry.CompositeTotal = max(entry.CompositeTotal, len(entry.CompositeList))
		entry.CompositeList = entry.CompositeList[:min(len(entry.CompositeList), appwire.MaxPendingAskComposites)]
		truncated := entry.CompositeTotal > len(entry.CompositeList)
		reason := ""
		if truncated {
			reason = "unavailable"
			if entry.AskPageable {
				reason = "pageable"
			}
		}
		encoded, err := json.Marshal(rosterChange{
			AttentionEntry: entry, Kind: event.Kind,
			AskPending: event.AskPending, ApprovalPending: event.ApprovalPending,
			NeedsResponse: event.NeedsResponse, AwaitingAnswer: event.AwaitingAnswer,
			TruncatedList: truncated, ListReason: reason,
		})
		if err != nil {
			return "", "", err
		}
		entries = append(entries, encoded)
	}
	trigger = rosterTrigger(update.Revision, len(update.Events))
	return trigger, boundHubRosterSegment(entries, hubRosterDropped{}, markers), nil
}
