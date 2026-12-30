package agent

import (
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
)

// watchSendDiagnosticNotification builds a send-rail diagnostic (a drop, a
// failed persist, an eviction) that names the watch whose delivery failed.
// The watch id rides the display-only OriginWatchID field — never WatchID,
// which would subject the diagnostic to the orphan-tick drop once its watch
// detaches (see OriginWatchID's doc comment in jobs.go).
func watchSendDiagnosticNotification(watchID, jobID, reason string) delivery.JobNotification {
	n := delivery.WatchNotification(jobID, reason)
	n.OriginWatchID = watchID
	return n
}

func (jm *jobManager) watchNotificationFromWatch(cfg *watchConfig, jobID, reason string, root *provenance.Causal) delivery.JobNotification {
	return jm.watchNotificationWithDelivery(cfg, jobID, reason, root, "")
}

// watchNotificationWithDelivery is watchNotificationFromWatch with a delivery id
// on the notification's own lineage entry. A no-send condition fire carries
// one, so the runaway guard can count how many of this watch's fires an
// event descends from (conditionFireNotificationLocked).
func (jm *jobManager) watchNotificationWithDelivery(cfg *watchConfig, jobID, reason string, root *provenance.Causal, deliveryID string) delivery.JobNotification {
	n := delivery.WatchNotification(jobID, reason)
	if cfg == nil {
		return n
	}
	// Keep the note raw until withNotificationNote applies the shared body
	// encoder, so notes and excerpts escape ampersands exactly once.
	n.Note = cfg.note
	// The originating watch rides a display-only field, never WatchID: the
	// session drops a non-terminal WatchID-bearing entry whose timer key no
	// longer resolves, and a condition watch's key slot is not its id — so a
	// stamped fire or teardown would vanish as an orphaned tick.
	n.OriginWatchID = cfg.watchID
	visibleSessionID := cfg.receiverSessionID
	if visibleSessionID == "" {
		visibleSessionID = jm.sessionID
	}
	n.Provenance = provenance.WithWatch(root, cfg.watchID, cfg.generation, deliveryID, visibleSessionID, jobID)
	if cfg.receiverSessionID != "" {
		n.ReceiverSessionID = cfg.receiverSessionID
		n.ReceiverNotify = cfg.receiverNotify
		n.ReceiverHoldWake = cfg.receiverHoldWake
	}
	return n
}

// Only watches with a send target need a delivery frame.
func (jm *jobManager) buildWatchFrame(cfg *watchConfig, jobID string, trigger string, deliveryID string, ev events.SessionEvent, p *provenance.Causal, observation *watch.HubObservation) string {
	if cfg == nil || cfg.send == nil {
		return ""
	}
	return watch.Frame(cfg.watchID, cfg.note, jobID, trigger, deliveryID, ev, p, observation)
}

func (jm *jobManager) enqueueWatchNotifications(notifications []delivery.JobNotification) {
	_ = jm.enqueueNotifications(jm.routeWatchNotifications(notifications))
}

// routeWatchNotifications delivers every watch notification addressed to
// another session and RETURNS the ones bound for this session's own rail,
// rather than queueing them. A caller that has more to say about the same
// event (armFinalizedJob, which also has the job's terminal status) can then
// queue the whole group with one wake; enqueueWatchNotifications is the
// nothing-else-to-add case.
func (jm *jobManager) routeWatchNotifications(notifications []delivery.JobNotification) []delivery.JobNotification {
	if len(notifications) == 0 {
		return nil
	}
	jm.watchNotifyMu.Lock()
	defer jm.watchNotifyMu.Unlock()
	jm.mu.Lock()
	closing := jm.closing
	jm.mu.Unlock()
	if closing {
		return nil
	}
	var own []delivery.JobNotification
	type receiverGroup struct {
		sessionID string
		notify    func(delivery.JobNotification)
		hold      func() func()
		notices   []delivery.JobNotification
	}
	var receiverGroups []receiverGroup
	groupBySession := make(map[string]int)
	for _, n := range notifications {
		if n.ReceiverNotify != nil {
			if n.ReceiverHoldWake == nil {
				enqueue := n.ReceiverNotify
				n.ReceiverNotify = nil
				n.ReceiverHoldWake = nil
				enqueue(n)
				continue
			}
			group, ok := groupBySession[n.ReceiverSessionID]
			if !ok {
				group = len(receiverGroups)
				groupBySession[n.ReceiverSessionID] = group
				receiverGroups = append(receiverGroups, receiverGroup{
					sessionID: n.ReceiverSessionID,
					notify:    n.ReceiverNotify,
					hold:      n.ReceiverHoldWake,
				})
			}
			n.ReceiverNotify = nil
			n.ReceiverHoldWake = nil
			receiverGroups[group].notices = append(receiverGroups[group].notices, n)
			continue
		}
		if n.ReceiverSessionID != "" && n.ReceiverSessionID != jm.sessionID {
			continue
		}
		own = append(own, n)
	}
	for _, group := range receiverGroups {
		release := group.hold()
		func() {
			defer release()
			for _, n := range group.notices {
				group.notify(n)
			}
		}()
	}
	return own
}
