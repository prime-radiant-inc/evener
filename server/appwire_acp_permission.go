package server

import (
	"context"
	"slices"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
)

func (s *Server) SetACPPermissionResolver(resolve func(requestID, optionID string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acpPermissionResolver = resolve
}

// SetACPPermissions publishes a replacement set at the same cut as thread/read.
func (s *Server) SetACPPermissions(cards []appwire.ACPPermission) {
	cards = slices.Clone(cards)
	for i := range cards {
		cards[i].Options = slices.Clone(cards[i].Options)
	}
	s.appServer.CommitProjection(func() []appserver.SequencedNotification {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.acpPermissions = cards
		if s.appRef == "" {
			return nil
		}
		change := appwire.ACPPermissionsChangedParams{Permissions: cards}.WithNotificationTarget(s.appThreadID, s.appRef)
		return []appserver.SequencedNotification{s.appNotifier.Record(s.appRef, appwire.NotifyEvenerACPPermissionsChanged, change)}
	})
}

func (s *Server) handleAppACPPermissionResolve(ctx context.Context, p appwire.ACPPermissionResolveParams) (appwire.EmptyResponse, error) {
	var out appwire.EmptyResponse
	if p.ActorProof == nil {
		return out, appwire.InvalidRequest("human authorization is required for ACP permissions")
	}
	if _, manager, err := s.inputActor(ctx, p.ActorProof); err != nil || manager {
		return out, appwire.InvalidRequest("only a human can decide ACP permissions")
	}
	if p.Ref == "" || p.RequestID == "" || p.OptionID == "" {
		return out, appwire.InvalidParams("ref, requestId and optionId are required")
	}
	s.mu.RLock()
	ref, cards, resolve := s.appRef, s.acpPermissions, s.acpPermissionResolver
	s.mu.RUnlock()
	if ref != p.Ref {
		return out, appwire.SessionUnavailable("permission belongs to another thread")
	}
	if resolve == nil {
		return out, appwire.Unavailable("ACP permission resolver unavailable")
	}
	for _, card := range cards {
		if card.RequestID == p.RequestID {
			for _, option := range card.Options {
				if option.OptionID == p.OptionID {
					if err := resolve(p.RequestID, p.OptionID); err != nil {
						return out, appwire.Conflict(err.Error())
					}
					return out, nil
				}
			}
		}
	}
	return out, appwire.Conflict("this permission choice is no longer available")
}
