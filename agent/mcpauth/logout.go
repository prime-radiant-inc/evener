package mcpauth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Logout removes every token record and the challenge record for
// canonicalEndpoint under the per-record locks. It attempts best-effort
// revocation of each refresh token before deleting local credentials: a
// revocation failure returns a sanitized Warning after local credentials are
// removed, while a local lock or deletion failure returns an error and does
// not report success. Cached client registrations are retained.
func (m *TokenManager) Logout(ctx context.Context, canonicalEndpoint string) (LogoutResult, error) {
	return m.LogoutWithConfig(ctx, canonicalEndpoint, Config{})
}

// LogoutWithConfig is Logout using cfg.ClientSecret for revocation when the
// stored credential names a client from config that matches cfg.ClientID.
// Cached manual and DCR registrations continue to use their stored secrets.
func (m *TokenManager) LogoutWithConfig(ctx context.Context, canonicalEndpoint string, cfg Config) (LogoutResult, error) {
	store, err := m.requireStore()
	if err != nil {
		return LogoutResult{}, err
	}
	var (
		result   LogoutResult
		warnings []string
		errs     []error
	)
	m.logoutTokenDir(ctx, store.tokenDir(canonicalEndpoint), canonicalEndpoint, func(string, string, string) Config {
		return cfg
	}, &result, &warnings, &errs)

	m.deleteEndpointChallengeAndTemps(ctx, store, canonicalEndpoint, &result, &errs)
	result.Warning = strings.Join(warnings, "; ")
	if err := joinLogoutErrors(errs); err != nil {
		return result, err
	}
	return result, nil
}

// LogoutAll removes every token record, challenge record, and cached client
// registration (including stored client secrets and registration tokens) with
// the same local-failure and best-effort revocation contract as Logout.
func (m *TokenManager) LogoutAll(ctx context.Context) (LogoutResult, error) {
	return m.LogoutAllWithConfigLookup(ctx, nil)
}

// LogoutAllWithConfigLookup is LogoutAll using lookup to resolve an OAuth
// Config (such as a configured confidential client secret) for each stored
// token record before revoking it. A nil lookup behaves like LogoutAll.
func (m *TokenManager) LogoutAllWithConfigLookup(
	ctx context.Context, lookup func(canonicalEndpoint, issuer, clientID string) Config,
) (LogoutResult, error) {
	store, err := m.requireStore()
	if err != nil {
		return LogoutResult{}, err
	}
	var (
		result   LogoutResult
		warnings []string
		errs     []error
	)
	tokensDir := filepath.Join(store.root, "tokens")
	entries, err := os.ReadDir(tokensDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, storageAuthError("", "", "stored credentials could not be read", err))
		}
	} else {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			m.logoutTokenDir(ctx, filepath.Join(tokensDir, entry.Name()), "", lookup, &result, &warnings, &errs)
		}
	}
	m.deleteAllChallengeFiles(ctx, store, &result, &errs)
	m.deleteAllClientFiles(ctx, store, &result, &errs)
	result.Warning = strings.Join(warnings, "; ")
	if err := joinLogoutErrors(errs); err != nil {
		return result, err
	}
	return result, nil
}

func (m *TokenManager) acquireChallengeLock(ctx context.Context, store *Store, canonicalEndpoint string) (*ChallengeLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, lockWaitAuthError("", canonicalEndpoint, err)
	}
	waitCtx := ctx
	if timeout := m.lockTimeout(); timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	lock, err := store.AcquireChallengeLock(waitCtx, canonicalEndpoint)
	if err != nil {
		return nil, lockWaitAuthError("", canonicalEndpoint, err)
	}
	return lock, nil
}

func (m *TokenManager) acquireGlobalChallengeLock(ctx context.Context, store *Store) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, lockWaitAuthError("", "", err)
	}
	waitCtx := ctx
	if timeout := m.lockTimeout(); timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	release, err := store.acquireGlobalChallengeLock(waitCtx)
	if err != nil {
		return nil, lockWaitAuthError("", "", err)
	}
	return release, nil
}

func (m *TokenManager) deleteEndpointChallengeAndTemps(ctx context.Context, store *Store, canonicalEndpoint string, result *LogoutResult, errs *[]error) {
	lock, err := m.acquireChallengeLock(ctx, store, canonicalEndpoint)
	if err != nil {
		*errs = append(*errs, err)
		return
	}
	defer lock.Unlock()

	challengePath := store.challengePath(canonicalEndpoint)
	if _, statErr := os.Lstat(challengePath); statErr != nil {
		if !errors.Is(statErr, os.ErrNotExist) {
			*errs = append(*errs, storageAuthError("", canonicalEndpoint, "challenge record could not be read", statErr))
		}
	} else if err := lock.Delete(); err != nil {
		*errs = append(*errs, storageAuthError("", canonicalEndpoint, "challenge record could not be deleted", err))
	} else {
		result.Removed = true
	}

	if bumpErr := lock.bumpClearGeneration(); bumpErr != nil {
		*errs = append(*errs, challengeGenUpdateAuthError(canonicalEndpoint, bumpErr))
	}
	challengesDir := filepath.Join(store.root, "challenges")
	prefix := EndpointKey(canonicalEndpoint) + ".json.tmp-"
	deleteMatchingTempFiles(challengesDir, prefix, canonicalEndpoint, "challenge records could not be read", "challenge record could not be deleted", result, errs)
}

func (m *TokenManager) logoutTokenDir(ctx context.Context, dir, canonicalEndpoint string, lookup func(canonicalEndpoint, issuer, clientID string) Config, result *LogoutResult, warnings *[]string, errs *[]error) {
	store, err := m.requireStore()
	if err != nil {
		*errs = append(*errs, err)
		return
	}
	names, err := readRecordAndTempDir(dir)
	if err != nil {
		*errs = append(*errs, storageAuthError("", canonicalEndpoint, "stored credentials could not be read", err))
		return
	}
	for _, name := range names {
		path := filepath.Join(dir, name)
		if isRecordTempFileName(name) {
			m.deleteFileWithKeyLock(ctx, path, name, canonicalEndpoint, "stored credential could not be deleted", store.acquireTokenLockByKey, result, errs)
			continue
		}
		record, found, loadErr := loadValidatedTokenFile(path, dir, canonicalEndpoint, name)
		if loadErr == nil {
			if !found {
				continue
			}
			deleted, warning, deleteErr := m.deleteTokenRecord(ctx, record, lookup)
			if warning != "" {
				*warnings = appendUniqueString(*warnings, warning)
			}
			if deleted {
				result.Removed = true
			}
			if deleteErr != nil {
				*errs = append(*errs, deleteErr)
			}
			continue
		}
		m.deleteFileWithKeyLock(ctx, path, name, canonicalEndpoint, "stored credential could not be deleted", store.acquireTokenLockByKey, result, errs)
	}
}

func (m *TokenManager) deleteAllChallengeFiles(ctx context.Context, store *Store, result *LogoutResult, errs *[]error) {
	releaseGlobal, lockErr := m.acquireGlobalChallengeLock(ctx, store)
	if lockErr != nil {
		*errs = append(*errs, lockErr)
		return
	}
	defer releaseGlobal()

	dir := filepath.Join(store.root, "challenges")
	names, err := readRecordAndTempDir(dir)
	if err != nil {
		*errs = append(*errs, storageAuthError("", "", "challenge records could not be read", err))
	} else {
		for _, name := range names {
			path := filepath.Join(dir, name)
			m.deleteFileWithKeyLock(ctx, path, name, "", "challenge record could not be deleted", func(lockCtx context.Context, key string) (func(), error) {
				release, lockErr := store.acquireChallengeLockByKey(lockCtx, key)
				if lockErr != nil {
					return nil, lockErr
				}
				return func() {
					if bumpErr := store.bumpChallengeClearGenerationByKey(key); bumpErr != nil {
						*errs = append(*errs, challengeGenUpdateAuthError("", bumpErr))
					}
					release()
				}, nil
			}, result, errs)
		}
	}
	if bumpErr := store.bumpGlobalChallengeClearGeneration(); bumpErr != nil {
		*errs = append(*errs, challengeGenUpdateAuthError("", bumpErr))
	}
}

func (m *TokenManager) deleteAllClientFiles(ctx context.Context, store *Store, result *LogoutResult, errs *[]error) {
	m.deleteAllFilesLocked(ctx, filepath.Join(store.root, "clients"), "client registrations could not be read", "client registration could not be deleted", store.acquireClientLockByKey, result, errs)
}

func (m *TokenManager) deleteAllFilesLocked(ctx context.Context, dir, readMessage, deleteMessage string, acquire func(context.Context, string) (func(), error), result *LogoutResult, errs *[]error) {
	names, err := readRecordAndTempDir(dir)
	if err != nil {
		*errs = append(*errs, storageAuthError("", "", readMessage, err))
		return
	}
	for _, name := range names {
		path := filepath.Join(dir, name)
		m.deleteFileWithKeyLock(ctx, path, name, "", deleteMessage, acquire, result, errs)
	}
}

func (m *TokenManager) deleteFileWithKeyLock(ctx context.Context, path, name, endpoint, deleteMessage string, acquire func(context.Context, string) (func(), error), result *LogoutResult, errs *[]error) {
	if key, ok := recordKeyFromFileName(name); ok && acquire != nil {
		waitCtx := ctx
		var cancel context.CancelFunc
		if timeout := m.lockTimeout(); timeout > 0 {
			waitCtx, cancel = context.WithTimeout(ctx, timeout)
		}
		release, lockErr := acquire(waitCtx, key)
		if cancel != nil {
			cancel()
		}
		if lockErr != nil {
			*errs = append(*errs, lockWaitAuthError("", endpoint, lockErr))
			return
		}
		defer release()
	}
	if _, statErr := os.Lstat(path); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return
		}
		*errs = append(*errs, storageAuthError("", endpoint, deleteMessage, statErr))
		return
	}
	if delErr := deleteRecord(path); delErr != nil {
		*errs = append(*errs, storageAuthError("", endpoint, deleteMessage, delErr))
		return
	}
	result.Removed = true
}

func deleteMatchingTempFiles(dir, prefix, endpoint, readMessage, deleteMessage string, result *LogoutResult, errs *[]error) {
	names, err := readRecordAndTempDir(dir)
	if err != nil {
		*errs = append(*errs, storageAuthError("", endpoint, readMessage, err))
		return
	}
	for _, name := range names {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if delErr := deleteRecord(filepath.Join(dir, name)); delErr != nil {
			*errs = append(*errs, storageAuthError("", "", deleteMessage, delErr))
			continue
		}
		result.Removed = true
	}
}

func joinLogoutErrors(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	default:
		return errors.Join(errs...)
	}
}

func (m *TokenManager) deleteTokenRecord(ctx context.Context, record TokenRecord, lookup func(canonicalEndpoint, issuer, clientID string) Config) (bool, string, error) {
	store, err := m.requireStore()
	if err != nil {
		return false, "", err
	}
	lock, err := m.acquireLock(ctx, store, record.Issuer, record.Endpoint)
	if err != nil {
		return false, "", err
	}
	defer lock.Unlock()
	current, found, err := lock.Load()
	if err != nil {
		if delErr := lock.Delete(); delErr != nil {
			return false, "", storageAuthError(record.Issuer, record.Endpoint, "stored credential could not be deleted", delErr)
		}
		return true, "", nil
	}
	if !found {
		return false, "", nil
	}
	var cfg Config
	if lookup != nil {
		cfg = lookup(current.Endpoint, current.Issuer, current.ClientID)
	}
	warning := m.revokeStoredToken(ctx, current, cfg)
	if err := lock.Delete(); err != nil {
		return false, warning, storageAuthError(record.Issuer, record.Endpoint, "stored credential could not be deleted", err)
	}
	return true, warning, nil
}

func (m *TokenManager) revokeStoredToken(ctx context.Context, record TokenRecord, cfg Config) string {
	if record.RevocationEndpoint == "" {
		return ""
	}
	token := record.RefreshToken
	tokenHint := "refresh_token"
	if token == "" {
		token = record.AccessToken
		tokenHint = "access_token"
	}
	if token == "" {
		return ""
	}
	clientRecord, _, expired, err := m.storedClientRecord(ctx, record, &cfg)
	if err != nil {
		return revocationWarning(err)
	}
	if expired {
		return revocationWarning(&AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  record.Issuer,
			Message: "cached client registration secret has expired",
		})
	}
	method := clientRecord.RevocationAuthMethod
	if !supportedClientAuthMethod(method) {
		return revocationWarning(&AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  record.Issuer,
			Message: "revocation endpoint client authentication method is unsupported",
		})
	}
	auth := ClientAuth{
		ClientID:             record.ClientID,
		ClientSecret:         clientRecord.ClientSecret,
		RevocationAuthMethod: method,
	}
	revokeCtx, cancel := context.WithTimeout(ctx, m.requestTimeout())
	defer cancel()
	if err := RevokeToken(revokeCtx, m.client(), record.RevocationEndpoint, token, tokenHint, auth); err != nil {
		return revocationWarning(err)
	}
	return ""
}

func revocationWarning(err error) string {
	if authErr, ok := errors.AsType[*AuthError](err); ok && authErr.Message != "" {
		return authErr.Message
	}
	return "token revocation failed"
}

func appendUniqueString(values []string, value string) []string {
	if value == "" || slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}
