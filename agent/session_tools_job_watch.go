package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

func managerWatchDefinition(def llm.ToolDefinition) llm.ToolDefinition {
	params := tool.CloneSchemaMap(def.Parameters)
	target := hubWatchSelectorSchema(map[string]any{"ref": map[string]any{"type": "string"}}, []string{"ref"})
	params["properties"].(map[string]any)["hub"] = map[string]any{
		"type": "object",
		"oneOf": []any{
			target,
			map[string]any{"type": "object", "additionalProperties": false,
				"properties": map[string]any{"scope": map[string]any{"type": "string", "const": "top_level"}},
				"required":   []string{"scope"}},
		},
	}
	def.Description += " In a Manager session, operation=create and hub={ref,events,completion} watches one local or remote session; a hub create selects its target and events inside `hub`, not with a top-level trigger. A hub create takes the ordinary `note` payload (it comes back with every fire) and `every` where the hub object selects exactly one event kind (each Nth matching observation fires); ordinary arguments a session watch cannot express are refused naming the argument. hub={scope:\"top_level\"} is one aggregate global roster watch with fixed events: new, needs_you, error, disappeared; events and completion cannot be selected for this scope. Re-register the same roster watch — hub={\"scope\":\"top_level\"} with the same note — after resync for a fresh snapshot. Completion fires when the watched turn is accepted as ended, including targets that do not offer an end reason, such as delegates and headless sessions. Active or question-pending watches retain their turn across reconnect; fresh idle watches catch up only with the latest recorded work. Connection loss suspends, target replacement ends a target watch, and Manager runtime restart requires re-registration."
	def.Parameters = params
	return def
}

var errHubWatchUnavailable = errors.New("invalid_request: a hub watch needs a Manager with hub-enabled job_watch; `hub` is unavailable here. " +
	`Hand roster monitoring to a Manager, or omit hub and watch an observable source (for one running shell job: job_watch(operation="create", source="<job_id>", progress_interval_ms=120000))`)

// rejectHubWatchArgs refuses Manager-only hub selectors before schema repair can
// drop them and leave an ordinary session with a terse missing-source error.
func rejectHubWatchArgs(args map[string]any) error {
	if _, ok := args["hub"]; !ok {
		return nil
	}
	return errHubWatchUnavailable
}

func jobWatchToolWithContext(ctx context.Context, s *Session, args map[string]any, maxChars int) (any, error) {
	jm, err := sessionJobManager(s)
	if err != nil {
		return "", err
	}
	a, err := watch.Parse(args)
	if err != nil {
		return "", err
	}
	a.ResultTool = s.resultToolName()
	a.NoResultTool = a.ResultTool == ""
	if a.Operation == "create" && watch.IsTimer(a) && s.cfg.TurnEndsProcess {
		return "", fmt.Errorf("invalid_request: timers need a session that outlives the turn. No timer was armed. Hand off the requested timing and purpose through %s (next=\"send_and_end_turn\", content, plus schema-valid output when required) so a persistent session can arm the timer", s.resultToolName())
	}
	var res watch.Result
	switch a.Operation {
	case "create":
		var source watch.Source
		source, err = watch.NormalizeSource(a.Source)
		if err != nil {
			return "", err
		}
		if source.Kind == watch.ParentSession {
			if s.delegateController == nil {
				return "", errors.New("source_not_watchable: stable delegate controller is unavailable")
			}
			actor, actorErr := s.delegateActor(ctx)
			if actorErr != nil {
				return "", actorErr
			}
			binding, bindErr := s.delegateController.ResolveParentWatchSource(actor)
			if bindErr != nil {
				return "", bindErr
			}
			res, err = s.configureStableWatchOnSource("parent", binding, a)
			break
		}
		if source.Kind == watch.Delegate {
			if s.delegateController == nil {
				return "", errors.New("delegate controller is unavailable")
			}
			actor, actorErr := s.delegateActor(ctx)
			if actorErr != nil {
				return "", actorErr
			}
			binding, bindErr := s.delegateController.ResolveStableWatchSource(actor, source.Public)
			if bindErr != nil {
				return "", bindErr
			}
			res, err = s.configureStableWatchOnSource(source.Public, binding, a)
			break
		}
		a.Source = source.Public
		a.Target = source.Internal
		if source.Kind == watch.ConcreteJob {
			if ownerRes, forwarded, ownerErr := s.configureDescendantReceiverWatch(a); forwarded || ownerErr != nil {
				res, err = ownerRes, ownerErr
				break
			}
		}
		res, err = jm.configureWatch(a)
	case "clear":
		local, localErr := jm.hasWatchID(a.WatchID)
		if localErr != nil {
			return "", localErr
		}
		if local {
			res, err = jm.clearWatchByID(a.WatchID)
			if err == nil {
				s.cancelHubWatch(a.WatchID)
			}
			break
		}
		if ownerRes, found, ownerErr := s.clearStableReceiverWatchByID(a.WatchID); found || ownerErr != nil {
			res, err = ownerRes, ownerErr
			break
		}
		// #655: the watch may still live in this manager keyed to another
		// session's receiver (hasWatchID reports the visibility verdict, not
		// presence), or in a descendant's manager the receiver-path above did
		// not cover. Either way the clear is authorized by topology — the
		// receiver must be this session's own delegate or a descendant of it —
		// never by source labels: a source delegate must not be able to clear
		// its ancestor's watch on it, and a sibling must not clear another
		// sibling's.
		if receiverSession, receiverDelegate, ok := s.receiverWatchAnywhereByID(a.WatchID); ok {
			if s.delegateController == nil || !s.delegateController.watchClearAuthority(s.ID(), s.owningDelegateID, receiverSession, receiverDelegate) {
				receiver := receiverDelegate
				if receiver == "" {
					receiver = "session " + receiverSession
				}
				return "", fmt.Errorf("invalid_request: watch %s delivers to %s, which this session may not clear", a.WatchID, receiver)
			}
			holder := s.jobManagerHoldingWatch(a.WatchID)
			if holder == nil {
				holder = jm
			}
			res, err = holder.clearReceiverWatchByID(a.WatchID, receiverSession, receiverDelegate)
			break
		}
		res, err = jm.clearWatchByID(a.WatchID)
	case "list":
		return watch.MarshalListResult(s.watchListToolResultWithDescendantReceivers(jm.watchListToolResult()), maxChars)
	case "inspect":
		inspect := jm.inspectWatchByID(a.WatchID)
		if watch.InspectFound(inspect) {
			return watch.MarshalInspectResult(inspect, maxChars)
		}
		if ownerInspect, found := s.inspectDescendantReceiverWatchByID(a.WatchID); found {
			return watch.MarshalInspectResult(ownerInspect, maxChars)
		}
		return watch.MarshalInspectResult(inspect, maxChars)
	}
	if err != nil {
		return "", err
	}
	return watch.MarshalResult(res, maxChars)
}

func (s *Session) configureStableWatchOnSource(sourcePublic string, binding delegateWatchSourceBinding, a watch.Request) (watch.Result, error) {
	if s == nil || binding.runtime == nil || binding.runtime.jobManager == nil || s.delegateController == nil {
		return watch.Result{}, errors.New("source_not_watchable: stable watch source is unavailable")
	}
	a.Source = sourcePublic
	a.Target = watch.Caller
	a.ReceiverSessionID = s.ID()
	a.ReceiverDelegateID = s.owningDelegateID
	a.StableReceiver = true
	a.ReceiverSendInternal = true
	if binding.lease != nil {
		a.SourceDelegateID = binding.lease.delegateID
		a.SourceGeneration = binding.lease.generation
	}
	return binding.runtime.jobManager.configureWatch(a)
}

func (s *Session) configureDescendantReceiverWatch(a watch.Request) (watch.Result, bool, error) {
	if s == nil || !strings.HasPrefix(a.Target, "job_") {
		return watch.Result{}, false, nil
	}
	ownerJM, ownerSess, _, _, ok := s.resolveDescendantJobOwner(a.Target)
	if !ok || ownerJM == nil || ownerSess == nil {
		return watch.Result{}, false, nil
	}
	childArgs := a
	childArgs.Source = a.Source
	childArgs.Target = a.Target
	childArgs.ReceiverSessionID = s.ID()
	childArgs.ReceiverDelegateID = ""
	childArgs.ReceiverNotify = s.enqueueJobNotificationAndNotify
	childArgs.ReceiverHoldWake = s.holdJobNotificationWake
	res, err := ownerJM.configureWatch(childArgs)
	return res, true, err
}

func (s *Session) watchListToolResultWithDescendantReceivers(local watch.ListResult) watch.ListResult {
	for _, child := range s.watchHolderSessions() {
		descendant := child.jobManager.watchListToolResultForReceiverShapes(s.ID(), s.owningDelegateID)
		local.Watches = append(local.Watches, descendant.Watches...)
		local.RecentWatches = append(local.RecentWatches, descendant.RecentWatches...)
	}
	return watch.MergeRows(local, watchHistoryCap)
}

func (s *Session) inspectDescendantReceiverWatchByID(watchID string) (watch.InspectResult, bool) {
	for _, child := range s.watchHolderSessions() {
		if inspect, ok := child.jobManager.inspectReceiverWatchByIDShapes(watchID, s.ID(), s.owningDelegateID); ok {
			return inspect, true
		}
	}
	return watch.InspectResult{}, false
}

func (s *Session) clearStableReceiverWatchByID(watchID string) (watch.Result, bool, error) {
	receiverDelegateID := s.owningDelegateID
	for _, child := range s.watchHolderSessions() {
		if _, ok := child.jobManager.inspectReceiverWatchByID(watchID, s.ID(), receiverDelegateID); !ok {
			continue
		}
		res, err := child.jobManager.clearReceiverWatchByID(watchID, s.ID(), receiverDelegateID)
		return res, true, err
	}
	return watch.Result{}, false, nil
}

// receiverWatchAnywhereByID finds a watch's receiver identity across this
// session's own manager and the watch-source sessions, ignoring visibility.
// Returns ok=false when no manager holds the watch.
func (s *Session) receiverWatchAnywhereByID(watchID string) (receiverSessionID, receiverDelegateID string, found bool) {
	if s == nil || watchID == "" {
		return "", "", false
	}
	if s.jobManager != nil {
		if receiverSession, receiverDelegate, ok := s.jobManager.watchReceiverIdentity(watchID); ok {
			return receiverSession, receiverDelegate, true
		}
	}
	for _, holder := range s.watchHolderSessions() {
		if holder.jobManager == s.jobManager {
			continue
		}
		if receiverSession, receiverDelegate, ok := holder.jobManager.watchReceiverIdentity(watchID); ok {
			return receiverSession, receiverDelegate, true
		}
	}
	return "", "", false
}

// jobManagerHoldingWatch returns the manager (of this session or the watch
// source sessions) that currently holds the watch, or nil when none does.
func (s *Session) jobManagerHoldingWatch(watchID string) *jobManager {
	if s == nil || watchID == "" {
		return nil
	}
	holders := make([]*jobManager, 0, 2)
	if s.jobManager != nil {
		holders = append(holders, s.jobManager)
	}
	for _, holder := range s.watchHolderSessions() {
		if holder.jobManager != s.jobManager {
			holders = append(holders, holder.jobManager)
		}
	}
	for _, holder := range holders {
		if _, _, found := holder.watchReceiverIdentity(watchID); found {
			return holder
		}
	}
	return nil
}

func (s *Session) stableWatchSourceSessions() []*Session {
	if s == nil || s.delegateController == nil {
		return s.liveDescendantSessions()
	}
	return s.delegateController.watchSourceSessions()
}

// watchHolderSessions returns every session whose job manager may hold a
// receiver-keyed watch relevant to this session, deduplicated by job manager. It
// covers the stable controller sources (the root runtime plus every live
// delegate runtime) AND their live ordinary-subagent descendants:
// configureDescendantReceiverWatch routes its watch into the target job's owner
// manager, and resolveDescendantJobOwner finds that owner by walking
// liveSubagentSessions, so an ordinary nested subagent's manager is a real
// holder the stable sources alone do not name.
func (s *Session) watchHolderSessions() []*Session {
	if s == nil {
		return nil
	}
	// Collect distinct sessions first, so a session that shares a manager with a
	// sibling still contributes its own descendants to the traversal.
	sessionSeen := make(map[*Session]struct{})
	var sessions []*Session
	add := func(session *Session) {
		if session == nil {
			return
		}
		if _, ok := sessionSeen[session]; ok {
			return
		}
		sessionSeen[session] = struct{}{}
		sessions = append(sessions, session)
	}
	addTree := func(root *Session) {
		add(root)
		for _, descendant := range root.liveDescendantSessions() {
			add(descendant)
		}
	}
	for _, source := range s.stableWatchSourceSessions() {
		addTree(source)
	}
	addTree(s)
	// Dedup by manager for the scan: two live sessions can share one manager, and
	// a per-session scan would double every row.
	managerSeen := make(map[*jobManager]struct{})
	out := make([]*Session, 0, len(sessions))
	for _, session := range sessions {
		if session.jobManager == nil {
			continue
		}
		if _, ok := managerSeen[session.jobManager]; ok {
			continue
		}
		managerSeen[session.jobManager] = struct{}{}
		out = append(out, session)
	}
	return out
}

// liveWatchesDeliveringToDelegate returns the armed watches that deliver to a
// delegate and the members of the subtree rooted at it, keyed by receiver
// identity — the #655 inventory. The stopper (parent) session is always a
// member of stableWatchSourceSessions(), and the parent-source watch an
// observer child installs lives in that same manager
// (configureStableWatchOnSource), so one scan covers it without
// double-reporting. Receiver keys come from the durable descriptors, readable
// before, during, and after a stop. Managers are deduped per delegate: two
// live sessions can share one job manager, and a naive per-session append
// would double every row. Both receiver-key shapes are scanned: the
// delegate-keyed (session, delegate) pair and the session-keyed (session, "")
// pair a configureDescendantReceiverWatch installs.
//
// Boundary: the scan covers the live manager-holding set — the stable
// controller sources (root runtime plus live delegate runtimes), the stopper's
// own manager, and the live ordinary-subagent descendants of each
// (watchHolderSessions). A subtree member whose owning session is not live (a
// cold, idle descendant that no live runtime registers) is not scanned — a
// watch held only in that member's cold manager is not reported. The receiver
// key itself is durable, so watches held in any live manager (including the
// stopper's) that deliver to a cold member ARE reported.
func (s *Session) liveWatchesDeliveringToDelegate(delegateID string) []watchListEntry {
	if s == nil || delegateID == "" || s.delegateController == nil {
		return nil
	}
	receiverKeys := s.delegateController.subtreeReceiverKeysForDelegate(delegateID)
	if len(receiverKeys) == 0 {
		return nil
	}
	var entries []watchListEntry
	for _, holder := range s.watchHolderSessions() {
		for _, key := range receiverKeys {
			entries = append(entries, holder.jobManager.liveWatchSummariesForReceiver(key.sessionID, key.delegateID)...)
		}
	}
	slices.SortStableFunc(entries, compareWatchListEntries)
	return entries
}

func (s *Session) liveDescendantSessions() []*Session {
	if s == nil {
		return nil
	}
	var out []*Session
	for _, child := range s.liveSubagentSessions() {
		out = append(out, child)
		out = append(out, child.liveDescendantSessions()...)
	}
	return out
}
