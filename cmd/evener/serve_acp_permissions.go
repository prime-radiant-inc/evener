package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/appwire"
)

type acpPendingPermission struct {
	card   appwire.ACPPermission
	ctx    context.Context
	answer chan string
}

func (w *acpWorker) publishPermissionsLocked() {
	cards := make([]appwire.ACPPermission, 0, len(w.pending))
	for _, pending := range w.pending {
		cards = append(cards, pending.card)
	}
	slices.SortFunc(cards, func(a, b appwire.ACPPermission) int {
		return strings.Compare(a.RequestID, b.RequestID)
	})
	w.srv.Load().SetACPPermissions(cards)
}

func (w *acpWorker) Permission(ctx context.Context, request acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	denied := acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}
	w.mu.Lock()
	if w.active == nil || w.active.internalCompaction || w.unavailableLocked() || ctx.Err() != nil || len(w.pending) >= 32 || len(request.Options) == 0 || len(request.Options) > 32 {
		w.mu.Unlock()
		return denied, nil
	}
	w.nextPermission++
	id := fmt.Sprintf("%s/%s/%d", w.id, w.store.BootGeneration(), w.nextPermission)
	title, _ := request.ToolCall.Title.Value()
	if title == "" {
		title = string(request.ToolCall.ToolCallId)
	}
	card := appwire.ACPPermission{RequestID: id, Title: title}
	seen := make(map[string]bool, len(request.Options))
	for _, opt := range request.Options {
		key := string(opt.OptionId)
		if key == "" || seen[key] || opt.Name == "" {
			w.mu.Unlock()
			return denied, nil
		}
		seen[key] = true
		card.Options = append(card.Options, appwire.ACPPermissionOption{OptionID: key, Name: opt.Name, Kind: string(opt.Kind)})
	}
	if w.autoApprovePermission != nil {
		if optID, ok := w.autoApprovePermission(request); ok && seen[string(optID)] {
			w.mu.Unlock()
			return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(optID)}, nil
		}
	}
	p := &acpPendingPermission{card: card, ctx: ctx, answer: make(chan string, 1)}
	if w.pending == nil {
		w.pending = map[string]*acpPendingPermission{}
	}
	w.pending[id] = p
	w.publishPermissionsLocked()
	turnDone := w.active.done
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.pending[id] == p {
			delete(w.pending, id)
			w.publishPermissionsLocked()
		}
	}()
	select {
	case <-ctx.Done():
		return denied, nil
	case <-w.ctx.Done():
		return denied, nil
	case <-turnDone:
		return denied, nil
	case choice := <-p.answer:
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(acp.PermissionOptionId(choice))}, nil
	}
}

func (w *acpWorker) resolvePermission(id, option string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.pending[id]
	if p == nil || p.ctx.Err() != nil || w.unavailableLocked() {
		return appwire.Conflict("permission request is no longer active")
	}
	for _, opt := range p.card.Options {
		if opt.OptionID == option {
			delete(w.pending, id)
			w.publishPermissionsLocked()
			p.answer <- option
			return nil
		}
	}
	return appwire.InvalidParams("option was not offered for this permission request")
}
