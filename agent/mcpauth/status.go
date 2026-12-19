package mcpauth

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/execsupport/fsatomic"
)

// Status returns a non-secret authentication summary for canonicalEndpoint.
// It never holds the record lock while reading: a refresh_pending record is
// probed with one non-blocking lock attempt, reporting refreshing while an
// active holder owns the lock or reauth_required (and marking it) when the
// lock is free after an interrupted rotation.
func (m *TokenManager) Status(ctx context.Context, canonicalEndpoint string) (Status, error) {
	return m.StatusForConfig(ctx, canonicalEndpoint, Config{})
}

// StatusForConfig returns a non-secret authentication summary for
// canonicalEndpoint filtered to credentials compatible with cfg. Records are
// selected deterministically by newest SignInGeneration, then state rank, then
// lexical issuer order.
func (m *TokenManager) StatusForConfig(ctx context.Context, canonicalEndpoint string, cfg Config) (Status, error) {
	store, err := m.requireStore()
	if err != nil {
		return Status{}, err
	}
	if err := ctx.Err(); err != nil {
		return Status{}, &AuthError{
			Kind:     ErrKindTransient,
			Resource: canonicalEndpoint,
			Message:  "status request interrupted",
			Err:      err,
		}
	}
	if err := ValidateConfig(&cfg); err != nil {
		return Status{}, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: canonicalEndpoint,
			Message:  "OAuth configuration is invalid",
			Err:      err,
		}
	}
	records, err := store.ListTokens(canonicalEndpoint)
	if err != nil {
		return Status{}, storageAuthError("", canonicalEndpoint, "stored credentials could not be read", err)
	}
	compatible := make([]TokenRecord, 0, len(records))
	for _, record := range records {
		if configuredClientMismatch(cfg, record) == nil {
			compatible = append(compatible, record)
		}
	}
	if len(compatible) == 0 {
		return Status{State: AuthStateUnsigned}, nil
	}
	now := m.nowTime()
	record := selectStatusRecord(compatible, now)
	return m.statusForRecord(record, cfg, now)
}

// StatusForIssuer returns a non-secret authentication summary for the exact
// (issuer, canonicalEndpoint) credential when present and compatible with cfg,
// or AuthStateUnsigned otherwise.
func (m *TokenManager) StatusForIssuer(ctx context.Context, canonicalEndpoint, issuer string, cfg Config) (Status, error) {
	store, err := m.requireStore()
	if err != nil {
		return Status{}, err
	}
	if err := ctx.Err(); err != nil {
		return Status{}, &AuthError{
			Kind:     ErrKindTransient,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "status request interrupted",
			Err:      err,
		}
	}
	if err := ValidateConfig(&cfg); err != nil {
		return Status{}, &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "OAuth configuration is invalid",
			Err:      err,
		}
	}
	if issuer == "" {
		return Status{State: AuthStateUnsigned}, nil
	}
	record, found, err := store.LoadToken(issuer, canonicalEndpoint)
	if err != nil {
		return Status{}, storageAuthError(issuer, canonicalEndpoint, "stored credential could not be read", err)
	}
	if !found || !configuredClientMatches(cfg, record) {
		return Status{State: AuthStateUnsigned}, nil
	}
	return m.statusForRecord(record, cfg, m.nowTime())
}

func (m *TokenManager) statusForRecord(record TokenRecord, cfg Config, now time.Time) (Status, error) {
	switch record.State {
	case TokenStateOK:
		if isExpiredNonRefreshable(record, now) {
			return statusFromRecord(record, AuthStateReauthRequired), nil
		}
		return statusFromRecord(record, AuthStateSignedIn), nil
	case TokenStateReauthRequired:
		return statusFromRecord(record, AuthStateReauthRequired), nil
	case TokenStateRefreshPending:
		return m.statusRefreshPending(record, cfg)
	default:
		return Status{State: AuthStateUnsigned}, nil
	}
}

func (m *TokenManager) statusRefreshPending(record TokenRecord, cfg Config) (Status, error) {
	store, err := m.requireStore()
	if err != nil {
		return Status{}, err
	}
	lock, acquired, err := store.TryTokenLock(record.Issuer, record.Endpoint)
	if err != nil {
		return Status{}, storageAuthError(record.Issuer, record.Endpoint, "token lock could not be probed", err)
	}
	if !acquired {
		return statusFromRecord(record, AuthStateRefreshing), nil
	}
	defer lock.Unlock()
	current, found, err := lock.Load()
	if err != nil {
		return Status{}, storageAuthError(record.Issuer, record.Endpoint, "stored credential could not be read", err)
	}
	if !found || configuredClientMismatch(cfg, current) != nil {
		return Status{State: AuthStateUnsigned}, nil
	}
	now := m.nowTime()
	switch current.State {
	case TokenStateOK:
		if isExpiredNonRefreshable(current, now) {
			return statusFromRecord(current, AuthStateReauthRequired), nil
		}
		return statusFromRecord(current, AuthStateSignedIn), nil
	case TokenStateReauthRequired:
		return statusFromRecord(current, AuthStateReauthRequired), nil
	case TokenStateRefreshPending:
		updated := current
		updated.State = TokenStateReauthRequired
		if err := lock.Save(updated); err != nil && !errors.Is(err, fsatomic.ErrPublished) {
			return statusFromRecord(current, AuthStateReauthRequired), storageAuthError(record.Issuer, record.Endpoint, "stored credential could not be updated", err)
		} else if errors.Is(err, fsatomic.ErrPublished) {
			warnRecordDurability(current)
		}
		return statusFromRecord(current, AuthStateReauthRequired), nil
	default:
		return Status{State: AuthStateUnsigned}, nil
	}
}

func isExpiredNonRefreshable(record TokenRecord, now time.Time) bool {
	return record.State == TokenStateOK && record.RefreshToken == "" && tokenRecordExpired(record, now)
}

func statusRecordRank(record TokenRecord, now time.Time) int {
	switch record.State {
	case TokenStateOK:
		if isExpiredNonRefreshable(record, now) {
			return 2
		}
		return 0
	case TokenStateRefreshPending:
		return 1
	case TokenStateReauthRequired:
		return 2
	default:
		return 3
	}
}

func compareStatusRecords(a, b TokenRecord, now time.Time) int {
	if c := cmp.Compare(b.SignInGeneration, a.SignInGeneration); c != 0 {
		return c
	}
	if c := cmp.Compare(statusRecordRank(a, now), statusRecordRank(b, now)); c != 0 {
		return c
	}
	return strings.Compare(a.Issuer, b.Issuer)
}

func selectStatusRecord(records []TokenRecord, now time.Time) TokenRecord {
	return slices.MinFunc(records, func(a, b TokenRecord) int {
		return compareStatusRecords(a, b, now)
	})
}

func statusFromRecord(record TokenRecord, state ServerAuthState) Status {
	var expiry *time.Time
	if record.Expiry != nil {
		copied := *record.Expiry
		expiry = &copied
	}
	var deniedScopeSets [][]string
	if len(record.DeniedScopeSets) > 0 {
		deniedScopeSets = cloneScopeSets(record.DeniedScopeSets)
	}
	return Status{
		State:                 state,
		Issuer:                record.Issuer,
		GrantedScopes:         slices.Clone(record.GrantedScopes),
		PendingRequiredScopes: slices.Clone(record.PendingRequiredScopes),
		DeniedScopeSets:       deniedScopeSets,
		Expiry:                expiry,
	}
}
