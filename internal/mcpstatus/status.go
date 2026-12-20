// Package mcpstatus resolves the displayed OAuth state and required scopes
// shared by the CLI status command and the hub settings overview.
package mcpstatus

import (
	"context"

	"primeradiant.com/evener/agent/mcpauth"
)

// ProbeResult is the probe outcome subset that affects OAuth state.
type ProbeResult struct {
	Status        string
	AuthErrorKind mcpauth.AuthErrorKind
	AuthIssuer    string
}

// StatusReader reads stored OAuth status for a canonical endpoint.
type StatusReader interface {
	StatusForConfig(ctx context.Context, canonicalEndpoint string, cfg mcpauth.Config) (mcpauth.Status, error)
	StatusForIssuer(ctx context.Context, canonicalEndpoint, issuer string, cfg mcpauth.Config) (mcpauth.Status, error)
}

// Selection is the resolved OAuth state and status for one server row.
type Selection struct {
	State  mcpauth.ServerAuthState
	Status mcpauth.Status
	// StatusErr is the error reading the configured client's status.
	StatusErr error
	// IssuerErr is the error reading the probe issuer's status after an
	// issuer change.
	IssuerErr error
}

// Err returns the status read error from either read, if any.
func (s Selection) Err() error {
	if s.StatusErr != nil {
		return s.StatusErr
	}
	return s.IssuerErr
}

// Select combines a stored OAuth status read with the probe outcome and a live
// challenge record into the displayed OAuth state and effective status.
func Select(ctx context.Context, tokens StatusReader, endpoint string, cfg mcpauth.Config, probe ProbeResult, challenge *mcpauth.ChallengeRecord) Selection {
	status, statusErr := tokens.StatusForConfig(ctx, endpoint, cfg)
	if statusErr != nil {
		return Selection{
			State:     mcpauth.AuthStateNeedsAuth,
			Status:    mcpauth.Status{State: mcpauth.AuthStateNeedsAuth, Issuer: probe.AuthIssuer},
			StatusErr: statusErr,
		}
	}
	state := status.State
	effectiveStatus := status
	probeNeedsAuth := probe.Status == "needs_auth" && probe.AuthErrorKind != mcpauth.ErrKindInsufficientScope
	issuerChanged := probe.Status == "needs_auth" && probe.AuthIssuer != "" && status.Issuer != "" && probe.AuthIssuer != status.Issuer
	insufficientScopeIssuerChanged := issuerChanged && probe.AuthErrorKind == mcpauth.ErrKindInsufficientScope
	staleStatus := probeNeedsAuth && (issuerChanged || (status.State != mcpauth.AuthStateUnsigned && probe.AuthErrorKind == mcpauth.ErrKindNeedsAuth))
	switch {
	case insufficientScopeIssuerChanged:
		issuerStatus, issuerErr := tokens.StatusForIssuer(ctx, endpoint, probe.AuthIssuer, cfg)
		if issuerErr != nil {
			return Selection{
				State:     mcpauth.AuthStateNeedsAuth,
				Status:    mcpauth.Status{State: mcpauth.AuthStateNeedsAuth, Issuer: probe.AuthIssuer},
				IssuerErr: issuerErr,
			}
		}
		if issuerStatus.Issuer == probe.AuthIssuer {
			effectiveStatus = issuerStatus
			state = issuerStatus.State
		} else {
			state = mcpauth.AuthStateNeedsAuth
			effectiveStatus = mcpauth.Status{State: state, Issuer: probe.AuthIssuer}
		}
	case staleStatus:
		if issuerChanged && probe.AuthErrorKind == mcpauth.ErrKindReauthRequired {
			state = mcpauth.AuthStateReauthRequired
			issuerStatus, issuerErr := tokens.StatusForIssuer(ctx, endpoint, probe.AuthIssuer, cfg)
			if issuerErr != nil {
				return Selection{
					State:     state,
					Status:    mcpauth.Status{State: state, Issuer: probe.AuthIssuer},
					IssuerErr: issuerErr,
				}
			}
			if issuerStatus.Issuer == probe.AuthIssuer {
				effectiveStatus = issuerStatus
				effectiveStatus.State = state
			} else {
				effectiveStatus = mcpauth.Status{State: state, Issuer: probe.AuthIssuer}
			}
		} else {
			state = mcpauth.AuthStateNeedsAuth
			effectiveStatus = mcpauth.Status{State: state, Issuer: probe.AuthIssuer}
		}
	case state == mcpauth.AuthStateSignedIn && probeNeedsAuth && probe.AuthErrorKind == mcpauth.ErrKindReauthRequired:
		state = mcpauth.AuthStateReauthRequired
	case state == mcpauth.AuthStateUnsigned && (probe.Status == "needs_auth" || challenge != nil):
		state = mcpauth.AuthStateNeedsAuth
		if effectiveStatus.Issuer == "" && probe.AuthIssuer != "" {
			effectiveStatus.Issuer = probe.AuthIssuer
		}
	}
	return Selection{State: state, Status: effectiveStatus}
}

// RequiredScopes returns the scopes a challenge asks for that the current
// grant does not cover and the server has not persistently denied.
func RequiredScopes(status mcpauth.Status, state mcpauth.ServerAuthState, challenge *mcpauth.ChallengeRecord) []string {
	granted := make(map[string]bool, len(status.GrantedScopes))
	for _, scope := range status.GrantedScopes {
		granted[scope] = true
	}
	denied := make(map[string]bool)
	for _, set := range status.DeniedScopeSets {
		for _, scope := range set {
			denied[scope] = true
		}
	}
	seen := make(map[string]bool)
	var required []string
	add := func(scope string) {
		if scope == "" || granted[scope] || denied[scope] || seen[scope] {
			return
		}
		seen[scope] = true
		required = append(required, scope)
	}
	for _, scope := range status.PendingRequiredScopes {
		add(scope)
	}
	if challenge != nil {
		if state != mcpauth.AuthStateSignedIn {
			for _, scope := range challenge.Scopes {
				add(scope)
			}
		}
		for _, scope := range challenge.RequiredScopes {
			add(scope)
		}
	}
	return required
}
