package agent

import (
	"errors"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

func (jm *jobManager) observeWatchReceiptBoundary() {
	if jm.watchReceiptBoundary != nil {
		jm.watchReceiptBoundary()
	}
}

func (jm *jobManager) rememberStableWatchReceipt(receipt *delegateWatchReceipt) {
	if receipt == nil {
		return
	}
	jm.mu.Lock()
	jm.watchSends.RememberReceipt(receipt.deliveryID, receipt)
	jm.mu.Unlock()
}

func (jm *jobManager) stableWatchReceipt(deliveryID string) *delegateWatchReceipt {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.Receipt(deliveryID)
}

func (jm *jobManager) releaseStableWatchReceipt(deliveryID string) {
	jm.mu.Lock()
	receipt := jm.watchSends.ReleaseReceipt(deliveryID)
	jm.mu.Unlock()
	if receipt != nil {
		jm.observeWatchReceiptBoundary()
		_ = receipt.controller.CompleteWatchDelivery(receipt)
	}
}

func (jm *jobManager) rememberStableWatchSettlementRetry(cfg *watchConfig, state jobstore.WatchSendState) {
	if state.DeliveryID == "" {
		return
	}
	jm.mu.Lock()
	jm.watchSends.RememberRetry(watch.Settlement[*watchConfig]{Config: cfg, State: state})
	jm.mu.Unlock()
	jm.kick()
}

func (jm *jobManager) forgetStableWatchSettlementRetry(state jobstore.WatchSendState) {
	jm.mu.Lock()
	jm.watchSends.ForgetRetry(state)
	jm.mu.Unlock()
}

func (jm *jobManager) hasPendingStableWatchSettlementRetry() bool {
	if jm == nil {
		return false
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.HasPendingRetries()
}

func (jm *jobManager) retryStableWatchSettlements() (bool, error) {
	jm.mu.Lock()
	retries, claimed := jm.watchSends.ClaimRetries()
	jm.mu.Unlock()
	if !claimed {
		return false, nil
	}
	if len(retries) == 0 {
		return true, nil
	}
	releaseClaim := true
	defer func() {
		if releaseClaim {
			jm.mu.Lock()
			jm.watchSends.FinishRetry()
			jm.mu.Unlock()
		}
	}()
	for {
		for _, retry := range retries {
			controller := jm.delegateController
			if controller == nil {
				return true, errors.New("stable watch controller is unavailable")
			}
			receiver, err := controller.stableWatchReceiver(retry.State.ReceiverSessionID, retry.State.ReceiverDelegateID)
			if err != nil {
				return true, err
			}
			attentionID := watch.StableAttentionID(retry.State)
			// A frame whose arm failed is armed before it is acknowledged:
			// acknowledging releases its receipt and its retry, after which
			// nothing would arm it.
			if retry.Unarmed {
				if err := jm.armStableWatchFrame(controller, receiver, retry.State.ReceiverDelegateID, attentionID); err != nil {
					return true, err
				}
			}
			if err := jm.settleWatchSendDelivered(retry.Config, retry.State); err != nil {
				return true, err
			}
			jm.forgetStableWatchSettlementRetry(retry.State)
			if retry.Unarmed {
				continue
			}
			if err := jm.armStableWatchFrame(controller, receiver, retry.State.ReceiverDelegateID, attentionID); err != nil {
				return true, err
			}
		}
		jm.mu.Lock()
		var more bool
		retries, more = jm.watchSends.NextRetryBatch()
		jm.mu.Unlock()
		if !more {
			releaseClaim = false
			return true, nil
		}
	}
}
