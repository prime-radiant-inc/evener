// Package mcpauth owns MCP OAuth configuration, discovery, client
// registration, token protocols, the host-local credential/challenge store,
// the interactive login flow service, and the origin-scoped authenticator.
package mcpauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/fsatomic"
)

const (
	storeDirName = "mcp-oauth"
	// ChallengeRecordTTL is the lifetime of a stored endpoint challenge
	// observation before login and status treat it as expired.
	ChallengeRecordTTL = 15 * time.Minute
	// tokenLockWaitTimeout bounds AcquireTokenLock when the caller's context
	// carries no earlier deadline, so a wedged holder cannot wait forever.
	tokenLockWaitTimeout   = 30 * time.Second
	looseOwnerOnlyModeBits = os.FileMode(0o077) | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	maxRecordFileBytes     = 1 << 20
	maxGenerationFileBytes = 64
)

type unsafeStoreFileError struct {
	msg        string
	safeDetail string
	err        error
}

func (e *unsafeStoreFileError) Error() string { return e.msg }

func (e *unsafeStoreFileError) Unwrap() error { return e.err }

func isUnsafeStoreFileError(err error) bool {
	_, ok := errors.AsType[*unsafeStoreFileError](err)
	return ok
}

type corruptGenerationFileError struct {
	msg string
}

func (e *corruptGenerationFileError) Error() string { return e.msg }

func isCorruptGenerationFileError(err error) bool {
	_, ok := errors.AsType[*corruptGenerationFileError](err)
	return ok
}

type configValidationError struct {
	msg string
}

func (e *configValidationError) Error() string { return e.msg }

func newConfigValidationError(msg string) error {
	return &configValidationError{msg: msg}
}

type corruptRecordError struct {
	path   string
	detail string
}

func (e *corruptRecordError) Error() string {
	return fmt.Sprintf("mcpauth: decode record %s: %s", e.path, e.detail)
}

func safeStoreEntryName(path, label string) string {
	if label == "record" {
		return label
	}
	return label + " " + filepath.Base(path)
}

// SafeDiagnostic extracts an already-sanitized, actionable diagnostic for
// store safety, corrupt-record decode, and OAuth config/endpoint validation
// errors. It returns "" for network, authorization-server, token, and other
// causes so response bodies, tokens, secrets, and stored record paths never
// leak into CLI output.
func SafeDiagnostic(err error) string {
	if err == nil {
		return ""
	}
	if unsafeErr, ok := errors.AsType[*unsafeStoreFileError](err); ok && unsafeErr.safeDetail != "" {
		return unsafeErr.safeDetail
	}
	if cfgErr, ok := errors.AsType[*configValidationError](err); ok && cfgErr.msg != "" {
		return cfgErr.msg
	}
	if corruptErr, ok := errors.AsType[*corruptRecordError](err); ok && corruptErr.detail != "" {
		return corruptErr.detail
	}
	if _, ok := errors.AsType[*corruptGenerationFileError](err); ok {
		return "challenge generation file is corrupt"
	}
	return ""
}

// Store owns the on-disk credential, challenge, client, and lock tree. It is
// safe for concurrent use; callers coordinate record mutations through a
// TokenLock.
type Store struct {
	root string
	// onLockContention, when set by a test, runs once after the first
	// contended non-blocking lock attempt on this store. Production leaves it
	// nil.
	onLockContention func()
	// syncDir, when set by a test, replaces the directory sync record writes
	// perform after publishing. Production leaves it nil.
	syncDir func(string) error
	// lockWaitTimeout, when positive in a test, bounds flock wait attempts on
	// this store when the caller's context has no earlier deadline. Production
	// leaves it zero (using tokenLockWaitTimeout).
	lockWaitTimeout time.Duration
}

func (s *Store) effectiveLockWaitTimeout() time.Duration {
	if s != nil && s.lockWaitTimeout > 0 {
		return s.lockWaitTimeout
	}
	return tokenLockWaitTimeout
}

// StoreRootForStateDir resolves the MCP OAuth store root under an Evener state
// directory. An empty state directory preserves an unavailable root.
func StoreRootForStateDir(stateDir string) string {
	return userdirs.Subdir(stateDir, storeDirName)
}

// DefaultStoreRoot resolves the host's default store root from the process
// environment. It follows the Evener state root, not EVENER_STATE_DIR.
func DefaultStoreRoot() (string, error) {
	stateRoot, err := userdirs.DefaultStateRoot()
	if err != nil {
		return "", fmt.Errorf("mcpauth: resolve state root: %w", err)
	}
	root, err := filepath.Abs(StoreRootForStateDir(stateRoot))
	if err != nil {
		return "", fmt.Errorf("mcpauth: resolve default store root: %w", err)
	}
	return root, nil
}

// StoreRootFromEnv resolves the store root carried by the hub in
// EVENER_MCP_OAUTH_STORE_ROOT when it is absolute, falling back to the host's
// default store root otherwise.
func StoreRootFromEnv() (string, error) {
	if root := CleanStoreRoot(envvars.EVENERMCPOAuthStoreRoot.Getenv()); root != "" {
		return root, nil
	}
	return DefaultStoreRoot()
}

// CleanStoreRoot returns the absolute store root for raw, or "" when raw is
// blank or relative. It does not trim raw: whitespace is part of the path,
// matching the sandbox's mask for the same value.
func CleanStoreRoot(raw string) string {
	if strings.TrimSpace(raw) == "" || !filepath.IsAbs(raw) {
		return ""
	}
	return filepath.Clean(raw)
}

func validateOwnerOnlyDirInfo(info os.FileInfo, dir string) error {
	dirName := filepath.Base(dir)
	if !info.Mode().IsDir() {
		return &unsafeStoreFileError{
			msg:        fmt.Sprintf("mcpauth: store directory %s is not a directory", dir),
			safeDetail: fmt.Sprintf("store directory %s is not a directory", dirName),
		}
	}
	if !ownedByCurrentUser(info) {
		return &unsafeStoreFileError{
			msg:        fmt.Sprintf("mcpauth: store directory %s is not owned by the current user", dir),
			safeDetail: fmt.Sprintf("store directory %s is not owned by the current user", dirName),
		}
	}
	if info.Mode()&looseOwnerOnlyModeBits != 0 {
		return &unsafeStoreFileError{
			msg:        fmt.Sprintf("mcpauth: store directory %s has mode %04o; require owner-only permissions (0700)", dir, info.Mode().Perm()),
			safeDetail: fmt.Sprintf("store directory %s has mode %04o; require owner-only permissions (0700)", dirName, info.Mode().Perm()),
		}
	}
	return nil
}

func ensureOwnerOnlyDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("mcpauth: stat store directory %s: %w", dir, err)
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("mcpauth: create store directory: %w", err)
		}
		info, err = os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("mcpauth: stat store directory %s: %w", dir, err)
		}
	}
	dirName := filepath.Base(dir)
	if !info.Mode().IsDir() {
		return &unsafeStoreFileError{
			msg:        fmt.Sprintf("mcpauth: store directory %s is not a directory", dir),
			safeDetail: fmt.Sprintf("store directory %s is not a directory", dirName),
		}
	}
	if !ownedByCurrentUser(info) {
		return &unsafeStoreFileError{
			msg:        fmt.Sprintf("mcpauth: store directory %s is not owned by the current user", dir),
			safeDetail: fmt.Sprintf("store directory %s is not owned by the current user", dirName),
		}
	}
	if info.Mode()&looseOwnerOnlyModeBits != 0 {
		if err := os.Chmod(dir, info.Mode().Perm()&0o700); err != nil {
			return &unsafeStoreFileError{
				msg:        fmt.Sprintf("mcpauth: store directory %s has mode %04o; require owner-only permissions (0700)", dir, info.Mode().Perm()),
				safeDetail: fmt.Sprintf("store directory %s has mode %04o; require owner-only permissions (0700)", dirName, info.Mode().Perm()),
				err:        err,
			}
		}
		reInfo, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("mcpauth: stat store directory %s: %w", dir, err)
		}
		return validateOwnerOnlyDirInfo(reInfo, dir)
	}
	return nil
}

// OpenStore opens the store rooted at root, creating and enforcing its
// owner-only (0700) directory layout when needed.
func OpenStore(root string) (*Store, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("mcpauth: store root is required")
	}
	root = filepath.Clean(root)
	tokensDir := filepath.Join(root, "tokens")
	locksDir := filepath.Join(root, "locks")
	for _, dir := range []string{
		root,
		tokensDir,
		filepath.Join(root, "clients"),
		filepath.Join(root, "challenges"),
		locksDir,
	} {
		if err := ensureOwnerOnlyDir(dir); err != nil {
			return nil, err
		}
	}
	entries, err := os.ReadDir(tokensDir)
	if err != nil {
		return nil, fmt.Errorf("mcpauth: read token directory %s: %w", tokensDir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			if err := ensureOwnerOnlyDir(filepath.Join(tokensDir, entry.Name())); err != nil {
				return nil, err
			}
		}
	}
	lockEntries, err := os.ReadDir(locksDir)
	if err != nil {
		return nil, fmt.Errorf("mcpauth: read lock directory %s: %w", locksDir, err)
	}
	for _, entry := range lockEntries {
		path := filepath.Join(locksDir, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("mcpauth: stat lock entry %s: %w", path, err)
		}
		if err := validateOwnerOnlyRegularFile(info, path, "lock file"); err != nil {
			return nil, err
		}
	}
	return &Store{root: root}, nil
}

// EnsureStoreRootMountPoint ensures root exists as a path a sandbox mask can
// mount over. An absent root is created as an owner-only (0700) directory; an
// existing path, including a symlink to an existing directory, is left for the
// caller's resolved-path mask. It does not create or validate the credential
// layout: OpenStore owns that at OAuth entry points. A broken or unresolvable
// existing path is an error so the mask cannot be skipped.
func EnsureStoreRootMountPoint(root string) error {
	if strings.TrimSpace(root) == "" {
		return errors.New("mcpauth: store root is required")
	}
	root = filepath.Clean(root)
	_, err := os.Lstat(root)
	switch {
	case err == nil:
		if _, err := filepath.EvalSymlinks(root); err != nil {
			return fmt.Errorf("mcpauth: resolve store root %s: %w", root, err)
		}
		return nil
	case errors.Is(err, os.ErrNotExist):
		return ensureOwnerOnlyDir(root)
	default:
		return fmt.Errorf("mcpauth: stat store root %s: %w", root, err)
	}
}

// EndpointKey returns the SHA-256 hex digest of a canonical endpoint, used as
// the endpoint directory/file name so URL path text never appears in a path.
func EndpointKey(canonicalEndpoint string) string {
	sum := sha256.Sum256([]byte(canonicalEndpoint))
	return hex.EncodeToString(sum[:])
}

// CredentialKey returns the SHA-256 hex digest of the length-delimited issuer
// and canonical endpoint, naming one token record under its endpoint directory.
func CredentialKey(issuer, canonicalEndpoint string) string {
	return hashLengthDelimited(issuer, canonicalEndpoint)
}

// ClientKey returns the SHA-256 hex digest of the length-delimited issuer and
// redirect URI, naming one cached dynamic client registration.
func ClientKey(issuer, redirectURI string) string {
	return hashLengthDelimited(issuer, redirectURI)
}

// ManualClientKey returns the SHA-256 hex digest of the length-delimited
// issuer, canonical MCP endpoint, and redirect URI, naming one cached manual
// client registration.
func ManualClientKey(issuer, canonicalEndpoint, redirectURI string) string {
	return hashLengthDelimited(issuer, canonicalEndpoint, redirectURI)
}

func hashLengthDelimited(values ...string) string {
	hasher := sha256.New()
	var length [8]byte
	for _, value := range values {
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		hasher.Write(length[:])
		hasher.Write([]byte(value))
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

func (s *Store) tokenDir(canonicalEndpoint string) string {
	return filepath.Join(s.root, "tokens", EndpointKey(canonicalEndpoint))
}

func (s *Store) tokenPath(issuer, canonicalEndpoint string) string {
	return filepath.Join(s.tokenDir(canonicalEndpoint), CredentialKey(issuer, canonicalEndpoint)+".json")
}

func (s *Store) challengePath(canonicalEndpoint string) string {
	return filepath.Join(s.root, "challenges", EndpointKey(canonicalEndpoint)+".json")
}

func (s *Store) clientPath(issuer, redirectURI string) string {
	return filepath.Join(s.root, "clients", ClientKey(issuer, redirectURI)+".json")
}

func (s *Store) manualClientPath(issuer, canonicalEndpoint, redirectURI string) string {
	return filepath.Join(s.root, "clients", ManualClientKey(issuer, canonicalEndpoint, redirectURI)+".json")
}

func (s *Store) tokenLockPath(issuer, canonicalEndpoint string) (dir, path string) {
	dir = filepath.Join(s.root, "locks")
	path = filepath.Join(dir, "token-"+CredentialKey(issuer, canonicalEndpoint)+".lock")
	return dir, path
}

func (s *Store) tokenLockPathForKey(credentialKey string) (dir, path string) {
	dir = filepath.Join(s.root, "locks")
	path = filepath.Join(dir, "token-"+credentialKey+".lock")
	return dir, path
}

func (s *Store) clientLockPath(issuer, redirectURI string) (dir, path string) {
	return s.clientLockPathForKey(ClientKey(issuer, redirectURI))
}

func (s *Store) manualClientLockPath(issuer, canonicalEndpoint, redirectURI string) (dir, path string) {
	return s.clientLockPathForKey(ManualClientKey(issuer, canonicalEndpoint, redirectURI))
}

func (s *Store) clientLockPathForKey(clientKey string) (dir, path string) {
	dir = filepath.Join(s.root, "locks")
	path = filepath.Join(dir, "client-"+clientKey+".lock")
	return dir, path
}

func (s *Store) challengeLockPath(canonicalEndpoint string) (dir, path string) {
	return s.challengeLockPathForKey(EndpointKey(canonicalEndpoint))
}

func (s *Store) challengeLockPathForKey(endpointKey string) (dir, path string) {
	dir = filepath.Join(s.root, "locks")
	path = filepath.Join(dir, "challenge-"+endpointKey+".lock")
	return dir, path
}

func (s *Store) challengeGenPathForKey(endpointKey string) string {
	return filepath.Join(s.root, "locks", "challenge-"+endpointKey+".gen")
}

func (s *Store) globalChallengeLockPath() (dir, path string) {
	dir = filepath.Join(s.root, "locks")
	path = filepath.Join(dir, "challenge-global.lock")
	return dir, path
}

func (s *Store) globalChallengeGenPath() string {
	return filepath.Join(s.root, "locks", "challenge-global.gen")
}

func (s *Store) endpointLockPath(canonicalEndpoint string) (dir, path string) {
	dir = filepath.Join(s.root, "locks")
	path = filepath.Join(dir, "endpoint-"+EndpointKey(canonicalEndpoint)+".lock")
	return dir, path
}

func (s *Store) saveRecord(path string, record any) error {
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("mcpauth: encode record: %w", err)
	}
	if err := ensureOwnerOnlyDir(filepath.Dir(path)); err != nil {
		return err
	}
	syncDir := s.syncDir
	if syncDir == nil {
		syncDir = fsatomic.SyncDir
	}
	if err := fsatomic.WriteWithDirSync(path, data, 0o600, syncDir); err != nil {
		return fmt.Errorf("mcpauth: write record %s: %w", path, err)
	}
	return nil
}

func deleteRecord(path string) error {
	if err := fsatomic.Remove(path); err != nil {
		return fmt.Errorf("mcpauth: delete record %s: %w", path, err)
	}
	return nil
}

func validateOwnerOnlyRegularFile(info os.FileInfo, path, label string) error {
	entry := safeStoreEntryName(path, label)
	if !info.Mode().IsRegular() {
		return &unsafeStoreFileError{
			msg:        fmt.Sprintf("mcpauth: %s %s is not a regular file", label, path),
			safeDetail: entry + " is not a regular file",
		}
	}
	if !ownedByCurrentUser(info) {
		return &unsafeStoreFileError{
			msg:        fmt.Sprintf("mcpauth: %s %s is not owned by the current user", label, path),
			safeDetail: entry + " is not owned by the current user",
		}
	}
	if info.Mode()&looseOwnerOnlyModeBits != 0 {
		return &unsafeStoreFileError{
			msg:        fmt.Sprintf("mcpauth: %s %s has mode %04o; require owner-only permissions (0600)", label, path, info.Mode().Perm()),
			safeDetail: fmt.Sprintf("%s has mode %04o; require owner-only permissions (0600)", entry, info.Mode().Perm()),
		}
	}
	return nil
}

func openValidatedOwnerOnlyFile(path, label string) (*os.File, os.FileInfo, error) {
	f, err := openReadOnlyNoFollow(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, os.ErrNotExist
		}
		if isSymlinkOpenError(err) {
			return nil, nil, &unsafeStoreFileError{
				msg:        fmt.Sprintf("mcpauth: %s %s is not a regular file", label, path),
				safeDetail: safeStoreEntryName(path, label) + " is not a regular file",
				err:        err,
			}
		}
		return nil, nil, fmt.Errorf("mcpauth: open %s %s: %w", label, path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("mcpauth: stat %s %s: %w", label, path, err)
	}
	if err := validateOwnerOnlyRegularFile(info, path, label); err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func readOwnerOnlyFile(path string, maxBytes int64, label string) ([]byte, error) {
	f, info, err := openValidatedOwnerOnlyFile(path, label)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info.Size() > maxBytes {
		return nil, &unsafeStoreFileError{
			msg:        fmt.Sprintf("mcpauth: %s %s exceeds maximum size of %d bytes", label, path, maxBytes),
			safeDetail: fmt.Sprintf("%s exceeds maximum size of %d bytes", safeStoreEntryName(path, label), maxBytes),
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("mcpauth: read %s %s: %w", label, path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, &unsafeStoreFileError{
			msg:        fmt.Sprintf("mcpauth: %s %s exceeds maximum size of %d bytes", label, path, maxBytes),
			safeDetail: fmt.Sprintf("%s exceeds maximum size of %d bytes", safeStoreEntryName(path, label), maxBytes),
		}
	}
	return data, nil
}

func readRecordFile(path string) ([]byte, error) {
	return readOwnerOnlyFile(path, maxRecordFileBytes, "record")
}

func loadRecordFile(path string, dst any) (bool, error) {
	data, err := readRecordFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return false, &corruptRecordError{path: path, detail: sanitizedDecodeError(err)}
	}
	return true, nil
}

// sanitizedDecodeError describes a JSON decode failure without echoing record
// contents: syntax and type errors report only a byte offset, while other
// errors (such as timestamp parsing) report a generic invalid-record reason.
func sanitizedDecodeError(err error) string {
	if syntaxErr, ok := errors.AsType[*json.SyntaxError](err); ok {
		return fmt.Sprintf("invalid JSON syntax at byte offset %d", syntaxErr.Offset)
	}
	if typeErr, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return fmt.Sprintf("invalid JSON type at byte offset %d", typeErr.Offset)
	}
	return "invalid JSON record"
}

func isRecordFileName(name string) bool {
	return strings.HasSuffix(name, ".json") && !strings.Contains(name, ".tmp-")
}

func isRecordTempFileName(name string) bool {
	return strings.Contains(name, ".json.tmp-")
}

func recordKeyFromFileName(name string) (string, bool) {
	var stem string
	switch {
	case isRecordFileName(name):
		stem = strings.TrimSuffix(name, ".json")
	case isRecordTempFileName(name):
		stem, _, _ = strings.Cut(name, ".json.tmp-")
	default:
		return "", false
	}
	if len(stem) != 64 {
		return "", false
	}
	for i := 0; i < len(stem); i++ {
		c := stem[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return stem, true
}

func readRecordDir(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("mcpauth: read record directory %s: %w", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if name := entry.Name(); isRecordFileName(name) {
			names = append(names, name)
		}
	}
	return names, nil
}

func readRecordAndTempDir(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("mcpauth: read record directory %s: %w", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if isRecordFileName(name) || isRecordTempFileName(name) {
			names = append(names, name)
		}
	}
	return names, nil
}

// ListTokens returns every token record stored under canonicalEndpoint's
// endpoint directory. It needs no issuer, which lets status and logout work
// before protected-resource metadata resolves the issuer.
func (s *Store) ListTokens(canonicalEndpoint string) ([]TokenRecord, error) {
	return s.loadTokenDir(s.tokenDir(canonicalEndpoint), canonicalEndpoint)
}

func (s *Store) loadTokenDir(dir, canonicalEndpoint string) ([]TokenRecord, error) {
	names, err := readRecordDir(dir)
	if err != nil {
		return nil, err
	}
	records := make([]TokenRecord, 0, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		record, found, err := loadValidatedTokenFile(path, dir, canonicalEndpoint, name)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		records = append(records, record)
	}
	return records, nil
}

func loadValidatedTokenFile(path, dir, canonicalEndpoint, name string) (TokenRecord, bool, error) {
	var record TokenRecord
	found, err := loadRecordFile(path, &record)
	if err != nil || !found {
		return TokenRecord{}, false, err
	}
	if err := validateTokenRecord(record); err != nil {
		return TokenRecord{}, false, fmt.Errorf("mcpauth: invalid token record %s: %w", path, err)
	}
	if canonicalEndpoint != "" {
		if record.Endpoint != canonicalEndpoint {
			return TokenRecord{}, false, fmt.Errorf("mcpauth: token record %s endpoint does not match its index", path)
		}
	} else if EndpointKey(record.Endpoint) != filepath.Base(dir) {
		return TokenRecord{}, false, fmt.Errorf("mcpauth: token record %s endpoint does not match its index", path)
	}
	if CredentialKey(record.Issuer, record.Endpoint)+".json" != name {
		return TokenRecord{}, false, fmt.Errorf("mcpauth: token record %s identity does not match its index", path)
	}
	return record, true, nil
}

// LoadToken returns the exact (issuer, canonicalEndpoint) token record.
func (s *Store) LoadToken(issuer, canonicalEndpoint string) (TokenRecord, bool, error) {
	path := s.tokenPath(issuer, canonicalEndpoint)
	var record TokenRecord
	found, err := loadRecordFile(path, &record)
	if err != nil || !found {
		return TokenRecord{}, false, err
	}
	if err := validateTokenRecord(record); err != nil {
		return TokenRecord{}, false, fmt.Errorf("mcpauth: invalid token record %s: %w", path, err)
	}
	if record.Issuer != issuer || record.Endpoint != canonicalEndpoint {
		return TokenRecord{}, false, fmt.Errorf("mcpauth: token record %s identity does not match its index", path)
	}
	return record, true, nil
}

// TokenLock serializes read-modify-write operations and network refresh work
// for one (issuer, canonicalEndpoint) credential.
type TokenLock struct {
	store    *Store
	issuer   string
	endpoint string
	once     sync.Once
	release  func()
}

// AcquireTokenLock waits for the per-credential lock, honoring ctx cancellation
// and a finite wait deadline.
func (s *Store) AcquireTokenLock(ctx context.Context, issuer, canonicalEndpoint string) (*TokenLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, path := s.tokenLockPath(issuer, canonicalEndpoint)
	if err := ensureOwnerOnlyDir(dir); err != nil {
		return nil, err
	}
	release, err := acquireTokenLockFile(ctx, path, s.effectiveLockWaitTimeout(), s.onLockContention)
	if err != nil {
		return nil, err
	}
	return &TokenLock{store: s, issuer: issuer, endpoint: canonicalEndpoint, release: release}, nil
}

// TryTokenLock makes one non-blocking attempt at the per-credential lock.
func (s *Store) TryTokenLock(issuer, canonicalEndpoint string) (*TokenLock, bool, error) {
	dir, path := s.tokenLockPath(issuer, canonicalEndpoint)
	if err := ensureOwnerOnlyDir(dir); err != nil {
		return nil, false, err
	}
	release, acquired, err := tryTokenLockFile(path)
	if err != nil || !acquired {
		return nil, false, err
	}
	return &TokenLock{store: s, issuer: issuer, endpoint: canonicalEndpoint, release: release}, true, nil
}

// Load reads the locked credential record.
func (l *TokenLock) Load() (TokenRecord, bool, error) {
	return l.store.LoadToken(l.issuer, l.endpoint)
}

// Save validates and atomically writes the locked credential record.
func (l *TokenLock) Save(record TokenRecord) error {
	if record.Version == 0 {
		record.Version = recordVersion
	}
	if err := validateTokenRecord(record); err != nil {
		return fmt.Errorf("mcpauth: invalid token record: %w", err)
	}
	if record.Issuer != l.issuer || record.Endpoint != l.endpoint {
		return errors.New("mcpauth: token record identity does not match its lock")
	}
	return l.store.saveRecord(l.store.tokenPath(l.issuer, l.endpoint), record)
}

// Delete removes the locked credential record; absence is success.
func (l *TokenLock) Delete() error {
	return deleteRecord(l.store.tokenPath(l.issuer, l.endpoint))
}

// Unlock releases the lock. It is idempotent.
func (l *TokenLock) Unlock() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.release != nil {
			l.release()
		}
	})
}

func (s *Store) acquireLockPath(ctx context.Context, dir, path string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ensureOwnerOnlyDir(dir); err != nil {
		return nil, err
	}
	return acquireTokenLockFile(ctx, path, s.effectiveLockWaitTimeout(), s.onLockContention)
}

// ClientLock serializes cache lookups, expiry evictions, dynamic registration,
// and writes for one cached client registration. Dynamic registration locks are
// keyed by (issuer, redirectURI); manual registration locks also include the
// canonical MCP endpoint.
type ClientLock struct {
	store       *Store
	issuer      string
	redirectURI string
	endpoint    string
	once        sync.Once
	release     func()
}

// AcquireClientLock waits for the per-issuer client registration lock keyed by
// (issuer, redirectURI), honoring ctx cancellation and a finite wait deadline.
func (s *Store) AcquireClientLock(ctx context.Context, issuer, redirectURI string) (*ClientLock, error) {
	dir, path := s.clientLockPath(issuer, redirectURI)
	release, err := s.acquireLockPath(ctx, dir, path)
	if err != nil {
		return nil, err
	}
	return &ClientLock{store: s, issuer: issuer, redirectURI: redirectURI, release: release}, nil
}

// AcquireManualClientLock waits for the per-endpoint manual client
// registration lock keyed by (issuer, canonicalEndpoint, redirectURI), honoring
// ctx cancellation and a finite wait deadline.
func (s *Store) AcquireManualClientLock(ctx context.Context, issuer, canonicalEndpoint, redirectURI string) (*ClientLock, error) {
	dir, path := s.manualClientLockPath(issuer, canonicalEndpoint, redirectURI)
	release, err := s.acquireLockPath(ctx, dir, path)
	if err != nil {
		return nil, err
	}
	return &ClientLock{store: s, issuer: issuer, redirectURI: redirectURI, endpoint: canonicalEndpoint, release: release}, nil
}

func (s *Store) acquireClientLockByKey(ctx context.Context, clientKey string) (func(), error) {
	dir, path := s.clientLockPathForKey(clientKey)
	return s.acquireLockPath(ctx, dir, path)
}

// Load reads the locked client registration record.
func (l *ClientLock) Load() (ClientRecord, bool, error) {
	if l.endpoint != "" {
		return l.store.LoadManualClient(l.issuer, l.endpoint, l.redirectURI)
	}
	return l.store.LoadClient(l.issuer, l.redirectURI)
}

// Save validates and atomically writes the locked client registration record.
func (l *ClientLock) Save(record ClientRecord) error {
	if record.Issuer != l.issuer || record.RedirectURI != l.redirectURI {
		return errors.New("mcpauth: client record identity does not match its lock")
	}
	if l.endpoint != "" {
		if record.Source != ClientSourceManual || record.Endpoint != l.endpoint {
			return errors.New("mcpauth: manual client record identity does not match its lock")
		}
	} else if record.Source != ClientSourceDCR {
		return errors.New("mcpauth: dynamic client record identity does not match its lock")
	}
	return l.store.SaveClient(record)
}

// Delete removes the locked client registration record; absence is success.
func (l *ClientLock) Delete() error {
	if l.endpoint != "" {
		return l.store.DeleteManualClient(l.issuer, l.endpoint, l.redirectURI)
	}
	return l.store.DeleteClient(l.issuer, l.redirectURI)
}

// Unlock releases the client registration lock. It is idempotent.
func (l *ClientLock) Unlock() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.release != nil {
			l.release()
		}
	})
}

// ChallengeLock serializes read-modify-write merges, login clearing, and logout
// deletion for one canonicalEndpoint's challenge record.
type ChallengeLock struct {
	store    *Store
	endpoint string
	once     sync.Once
	release  func()
}

// AcquireChallengeLock waits for the per-endpoint challenge lock, honoring ctx
// cancellation and a finite wait deadline.
func (s *Store) AcquireChallengeLock(ctx context.Context, canonicalEndpoint string) (*ChallengeLock, error) {
	releaseGlobal, err := s.acquireGlobalChallengeSharedLock(ctx)
	if err != nil {
		return nil, err
	}
	dir, path := s.challengeLockPath(canonicalEndpoint)
	release, err := s.acquireLockPath(ctx, dir, path)
	if err != nil {
		releaseGlobal()
		return nil, err
	}
	return &ChallengeLock{
		store:    s,
		endpoint: canonicalEndpoint,
		release: func() {
			release()
			releaseGlobal()
		},
	}, nil
}

func (s *Store) acquireGlobalChallengeLock(ctx context.Context) (func(), error) {
	dir, path := s.globalChallengeLockPath()
	return s.acquireLockPath(ctx, dir, path)
}

func (s *Store) acquireGlobalChallengeSharedLock(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, path := s.globalChallengeLockPath()
	if err := ensureOwnerOnlyDir(dir); err != nil {
		return nil, err
	}
	return acquireSharedLockFile(ctx, path, s.effectiveLockWaitTimeout(), s.onLockContention)
}

func (s *Store) acquireChallengeLockByKey(ctx context.Context, endpointKey string) (func(), error) {
	dir, path := s.challengeLockPathForKey(endpointKey)
	return s.acquireLockPath(ctx, dir, path)
}

func (s *Store) acquireTokenLockByKey(ctx context.Context, credentialKey string) (func(), error) {
	dir, path := s.tokenLockPathForKey(credentialKey)
	return s.acquireLockPath(ctx, dir, path)
}

func (s *Store) acquireEndpointLock(ctx context.Context, canonicalEndpoint string) (func(), error) {
	dir, path := s.endpointLockPath(canonicalEndpoint)
	return s.acquireLockPath(ctx, dir, path)
}

// Load reads the locked challenge record.
func (l *ChallengeLock) Load() (*ChallengeRecord, bool, error) {
	return l.store.LoadChallenge(l.endpoint)
}

// Save validates and atomically writes the locked challenge record.
func (l *ChallengeLock) Save(record ChallengeRecord) error {
	if record.Endpoint != l.endpoint {
		return errors.New("mcpauth: challenge record endpoint does not match its lock")
	}
	return l.store.SaveChallenge(record)
}

// Delete removes the locked challenge record; absence is success.
func (l *ChallengeLock) Delete() error {
	return l.store.DeleteChallenge(l.endpoint)
}

// bumpClearGeneration increments the endpoint's monotonic challenge clear
// generation while the caller holds the endpoint's ChallengeLock so late
// in-flight challenge writers cannot resurrect a cleared challenge.
type challengeClearGen struct {
	endpoint uint64
	global   uint64
	unusable bool
}

func (l *ChallengeLock) bumpClearGeneration() error {
	if l == nil || l.store == nil {
		return nil
	}
	return l.store.bumpChallengeClearGenerationByKey(EndpointKey(l.endpoint))
}

func (l *ChallengeLock) clearGeneration() (challengeClearGen, error) {
	if l == nil || l.store == nil {
		return challengeClearGen{unusable: true}, errors.New("mcpauth: challenge lock is not initialized")
	}
	return l.store.readChallengeClearGenerationUnlocked(l.endpoint)
}

func (s *Store) readChallengeClearGenerationUnlocked(canonicalEndpoint string) (challengeClearGen, error) {
	endpointGen, err := s.challengeClearGenerationByKey(EndpointKey(canonicalEndpoint))
	if err != nil {
		return challengeClearGen{unusable: true}, err
	}
	globalGen, err := s.globalChallengeClearGeneration()
	if err != nil {
		return challengeClearGen{unusable: true}, err
	}
	return challengeClearGen{
		endpoint: endpointGen,
		global:   globalGen,
	}, nil
}

func (s *Store) challengeClearGeneration(ctx context.Context, canonicalEndpoint string) (challengeClearGen, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	release, err := s.acquireGlobalChallengeSharedLock(ctx)
	if err != nil {
		return challengeClearGen{unusable: true}, err
	}
	endpointKey := EndpointKey(canonicalEndpoint)
	endpointGen, endpointErr := s.challengeClearGenerationByKey(endpointKey)
	globalGen, globalErr := s.globalChallengeClearGeneration()
	release()
	if endpointErr == nil && globalErr == nil {
		return challengeClearGen{endpoint: endpointGen, global: globalGen}, nil
	}
	if globalErr != nil && !isCorruptGenerationFileError(globalErr) {
		return challengeClearGen{unusable: true}, globalErr
	}
	if endpointErr != nil && !isCorruptGenerationFileError(endpointErr) {
		return challengeClearGen{unusable: true}, endpointErr
	}
	if isCorruptGenerationFileError(globalErr) {
		releaseGlobal, lockErr := s.acquireGlobalChallengeLock(ctx)
		if lockErr != nil {
			return challengeClearGen{unusable: true}, lockErr
		}
		_, recheckErr := s.globalChallengeClearGeneration()
		var resetErr error
		if isCorruptGenerationFileError(recheckErr) {
			_, resetErr = s.resetGenerationFile(s.globalChallengeGenPath())
		} else if recheckErr != nil {
			resetErr = recheckErr
		}
		releaseGlobal()
		if resetErr != nil {
			return challengeClearGen{unusable: true}, resetErr
		}
	}
	if isCorruptGenerationFileError(endpointErr) {
		lock, lockErr := s.AcquireChallengeLock(ctx, canonicalEndpoint)
		if lockErr != nil {
			return challengeClearGen{unusable: true}, lockErr
		}
		_, recheckErr := s.challengeClearGenerationByKey(endpointKey)
		var resetErr error
		if isCorruptGenerationFileError(recheckErr) {
			_, resetErr = s.resetGenerationFile(s.challengeGenPathForKey(endpointKey))
		} else if recheckErr != nil {
			resetErr = recheckErr
		}
		lock.Unlock()
		if resetErr != nil {
			return challengeClearGen{unusable: true}, resetErr
		}
	}
	release, err = s.acquireGlobalChallengeSharedLock(ctx)
	if err != nil {
		return challengeClearGen{unusable: true}, err
	}
	defer release()
	return s.readChallengeClearGenerationUnlocked(canonicalEndpoint)
}

func (s *Store) challengeClearGenerationMatches(ctx context.Context, canonicalEndpoint string, expected challengeClearGen) (bool, error) {
	if expected.unusable {
		return false, nil
	}
	current, err := s.challengeClearGeneration(ctx, canonicalEndpoint)
	if err != nil {
		return false, err
	}
	return !current.unusable && current == expected, nil
}

func (s *Store) challengeClearGenerationByKey(endpointKey string) (uint64, error) {
	return readGenerationFile(s.challengeGenPathForKey(endpointKey))
}

func (s *Store) globalChallengeClearGeneration() (uint64, error) {
	return readGenerationFile(s.globalChallengeGenPath())
}

func readGenerationFile(path string) (uint64, error) {
	f, info, err := openValidatedOwnerOnlyFile(path, "generation file")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	defer func() { _ = f.Close() }()
	if info.Size() > maxGenerationFileBytes {
		return 0, &corruptGenerationFileError{msg: fmt.Sprintf("mcpauth: generation file %s exceeds maximum size of %d bytes", path, maxGenerationFileBytes)}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGenerationFileBytes+1))
	if err != nil {
		return 0, fmt.Errorf("mcpauth: read generation file %s: %w", path, err)
	}
	if int64(len(data)) > maxGenerationFileBytes {
		return 0, &corruptGenerationFileError{msg: fmt.Sprintf("mcpauth: generation file %s exceeds maximum size of %d bytes", path, maxGenerationFileBytes)}
	}
	gen, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, &corruptGenerationFileError{msg: fmt.Sprintf("mcpauth: decode generation file %s: invalid generation", path)}
	}
	return gen, nil
}

func freshGenerationValue() (uint64, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0, fmt.Errorf("mcpauth: generate challenge generation: %w", err)
	}
	// Place reset values in [1<<62, 1<<63) so they never collide with 0 or small
	// sequential counters and keep ample headroom before uint64 overflow.
	return (binary.BigEndian.Uint64(buf[:]) & ((1 << 62) - 1)) | (1 << 62), nil
}

func (s *Store) writeGenerationFile(path string, value uint64) error {
	if err := ensureOwnerOnlyDir(filepath.Dir(path)); err != nil {
		return err
	}
	syncDir := s.syncDir
	if syncDir == nil {
		syncDir = fsatomic.SyncDir
	}
	err := fsatomic.WriteWithDirSync(path, []byte(strconv.FormatUint(value, 10)), 0o600, syncDir)
	if errors.Is(err, fsatomic.ErrPublished) {
		slog.Warn("MCP OAuth challenge generation published without confirmed durability")
		return nil
	}
	return err
}

func (s *Store) resetGenerationFile(path string) (uint64, error) {
	next, err := freshGenerationValue()
	if err != nil {
		return 0, err
	}
	if err := s.writeGenerationFile(path, next); err != nil {
		return 0, err
	}
	return next, nil
}

func (s *Store) bumpGenerationFile(path string) error {
	current, err := readGenerationFile(path)
	if err != nil {
		if isCorruptGenerationFileError(err) {
			_, resetErr := s.resetGenerationFile(path)
			return resetErr
		}
		return err
	}
	var next uint64
	if current == math.MaxUint64 {
		next, err = freshGenerationValue()
		if err != nil {
			return err
		}
	} else {
		next = current + 1
	}
	return s.writeGenerationFile(path, next)
}

func (s *Store) bumpChallengeClearGenerationByKey(endpointKey string) error {
	return s.bumpGenerationFile(s.challengeGenPathForKey(endpointKey))
}

func (s *Store) bumpGlobalChallengeClearGeneration() error {
	return s.bumpGenerationFile(s.globalChallengeGenPath())
}

// Unlock releases the challenge lock. It is idempotent.
func (l *ChallengeLock) Unlock() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.release != nil {
			l.release()
		}
	})
}

// LoadChallenge returns the challenge record for canonicalEndpoint.
func (s *Store) LoadChallenge(canonicalEndpoint string) (*ChallengeRecord, bool, error) {
	path := s.challengePath(canonicalEndpoint)
	var record ChallengeRecord
	found, err := loadRecordFile(path, &record)
	if err != nil || !found {
		return nil, false, err
	}
	if err := validateChallengeRecord(record); err != nil {
		return nil, false, fmt.Errorf("mcpauth: invalid challenge record %s: %w", path, err)
	}
	if record.Endpoint != canonicalEndpoint {
		return nil, false, fmt.Errorf("mcpauth: challenge record %s endpoint does not match its index", path)
	}
	return &record, true, nil
}

// LoadLiveChallenge returns the live challenge record for canonicalEndpoint
// when it matches configFingerprint and is within ChallengeRecordTTL of now.
// An invalid stored resource_metadata_url is cleared rather than failing the
// read so callers can probe or fall back to well-known discovery.
func (s *Store) LoadLiveChallenge(canonicalEndpoint, configFingerprint string, now time.Time) (*ChallengeRecord, error) {
	record, found, err := s.LoadChallenge(canonicalEndpoint)
	if err != nil || !found {
		return nil, err
	}
	if record.Endpoint != canonicalEndpoint || record.ConfigFingerprint != configFingerprint {
		return nil, nil
	}
	if now.Sub(record.ObservedAt) >= ChallengeRecordTTL {
		return nil, nil
	}
	record.ResourceMetadataURL = sanitizeChallengeResourceMetadataURL(record.ResourceMetadataURL, canonicalEndpoint)
	return record, nil
}

// SaveChallenge validates and atomically writes a challenge record.
func (s *Store) SaveChallenge(record ChallengeRecord) error {
	if record.Version == 0 {
		record.Version = recordVersion
	}
	if err := validateChallengeRecord(record); err != nil {
		return fmt.Errorf("mcpauth: invalid challenge record: %w", err)
	}
	if record.ResourceMetadataURL != "" {
		if err := validateChallengeResourceMetadataURL(record.ResourceMetadataURL, record.Endpoint); err != nil {
			return fmt.Errorf("mcpauth: invalid challenge record: %w", err)
		}
	}
	return s.saveRecord(s.challengePath(record.Endpoint), record)
}

// DeleteChallenge removes canonicalEndpoint's challenge record; absence is
// success.
func (s *Store) DeleteChallenge(canonicalEndpoint string) error {
	return deleteRecord(s.challengePath(canonicalEndpoint))
}

// LoadClient returns the cached dynamic client registration for (issuer,
// redirectURI).
func (s *Store) LoadClient(issuer, redirectURI string) (ClientRecord, bool, error) {
	path := s.clientPath(issuer, redirectURI)
	var record ClientRecord
	found, err := loadRecordFile(path, &record)
	if err != nil || !found {
		return ClientRecord{}, false, err
	}
	if err := validateClientRecord(record); err != nil {
		return ClientRecord{}, false, fmt.Errorf("mcpauth: invalid client record %s: %w", path, err)
	}
	if record.Source != ClientSourceDCR || record.Issuer != issuer || record.RedirectURI != redirectURI {
		return ClientRecord{}, false, fmt.Errorf("mcpauth: client record %s identity does not match its index", path)
	}
	return record, true, nil
}

// LoadManualClient returns the cached manual client registration for (issuer,
// canonicalEndpoint, redirectURI).
func (s *Store) LoadManualClient(issuer, canonicalEndpoint, redirectURI string) (ClientRecord, bool, error) {
	path := s.manualClientPath(issuer, canonicalEndpoint, redirectURI)
	var record ClientRecord
	found, err := loadRecordFile(path, &record)
	if err != nil || !found {
		return ClientRecord{}, false, err
	}
	if err := validateClientRecord(record); err != nil {
		return ClientRecord{}, false, fmt.Errorf("mcpauth: invalid client record %s: %w", path, err)
	}
	if record.Source != ClientSourceManual || record.Issuer != issuer ||
		record.Endpoint != canonicalEndpoint || record.RedirectURI != redirectURI {
		return ClientRecord{}, false, fmt.Errorf("mcpauth: client record %s identity does not match its index", path)
	}
	return record, true, nil
}

// SaveClient validates and atomically writes a cached client registration.
func (s *Store) SaveClient(record ClientRecord) error {
	if record.Version == 0 {
		record.Version = recordVersion
	}
	if err := validateClientRecord(record); err != nil {
		return fmt.Errorf("mcpauth: invalid client record: %w", err)
	}
	if record.Source == ClientSourceManual {
		return s.saveRecord(s.manualClientPath(record.Issuer, record.Endpoint, record.RedirectURI), record)
	}
	return s.saveRecord(s.clientPath(record.Issuer, record.RedirectURI), record)
}

// DeleteClient removes the cached dynamic client registration for (issuer,
// redirectURI); absence is success.
func (s *Store) DeleteClient(issuer, redirectURI string) error {
	return deleteRecord(s.clientPath(issuer, redirectURI))
}

// DeleteManualClient removes the cached manual client registration for
// (issuer, canonicalEndpoint, redirectURI); absence is success.
func (s *Store) DeleteManualClient(issuer, canonicalEndpoint, redirectURI string) error {
	return deleteRecord(s.manualClientPath(issuer, canonicalEndpoint, redirectURI))
}

// CredentialFingerprint hashes sorted (relative path, SHA-256 content) entries
// under canonicalEndpoint's token directory plus its challenge file. A missing
// endpoint directory and missing challenge produce a stable empty hash.
func (s *Store) CredentialFingerprint(canonicalEndpoint string) (string, error) {
	return s.fingerprintPaths(canonicalEndpoint, true)
}

func (s *Store) tokenDirectoryFingerprint(canonicalEndpoint string) (string, error) {
	return s.fingerprintPaths(canonicalEndpoint, false)
}

func (s *Store) fingerprintPaths(canonicalEndpoint string, includeChallenge bool) (string, error) {
	endpointKey := EndpointKey(canonicalEndpoint)
	snap, err := s.endpointSnapshotWithOptions(canonicalEndpoint, endpointKey, includeChallenge)
	if err != nil {
		return "", err
	}
	if includeChallenge {
		return snap.wholeFP, nil
	}
	return snap.allTokensFP, nil
}

type storeDigestEntry struct {
	rel    string
	name   string
	data   []byte
	digest [sha256.Size]byte
}

// endpointStoreSnapshot captures all token files and (optionally) the challenge
// file for one canonical endpoint in a single read pass so whole-endpoint
// fingerprints, other-issuer fingerprints, and individual token-record checks
// evaluate against the exact same bytes without a TOCTOU window.
type endpointStoreSnapshot struct {
	endpoint    string
	tokens      []storeDigestEntry
	challenge   *storeDigestEntry
	wholeFP     string
	allTokensFP string
}

func (s *Store) endpointSnapshot(canonicalEndpoint string) (endpointStoreSnapshot, error) {
	return s.endpointSnapshotWithOptions(canonicalEndpoint, EndpointKey(canonicalEndpoint), true)
}

func (s *Store) listTokensWithSnapshot(canonicalEndpoint string) ([]TokenRecord, endpointStoreSnapshot, error) {
	snap, err := s.endpointSnapshotWithOptions(canonicalEndpoint, EndpointKey(canonicalEndpoint), false)
	if err != nil {
		return nil, endpointStoreSnapshot{}, err
	}
	records := make([]TokenRecord, 0, len(snap.tokens))
	for _, item := range snap.tokens {
		var record TokenRecord
		if err := json.Unmarshal(item.data, &record); err != nil {
			return nil, endpointStoreSnapshot{}, &corruptRecordError{path: item.rel, detail: sanitizedDecodeError(err)}
		}
		if err := validateTokenRecord(record); err != nil {
			return nil, endpointStoreSnapshot{}, fmt.Errorf("mcpauth: invalid token record %s: %w", item.rel, err)
		}
		if record.Endpoint != canonicalEndpoint {
			return nil, endpointStoreSnapshot{}, fmt.Errorf("mcpauth: token record %s endpoint does not match its index", item.rel)
		}
		if CredentialKey(record.Issuer, record.Endpoint)+".json" != item.name {
			return nil, endpointStoreSnapshot{}, fmt.Errorf("mcpauth: token record %s identity does not match its index", item.rel)
		}
		records = append(records, record)
	}
	return records, snap, nil
}

func (s *Store) endpointSnapshotWithOptions(canonicalEndpoint, endpointKey string, includeChallenge bool) (endpointStoreSnapshot, error) {
	readEntry := func(path, name string) (storeDigestEntry, bool, error) {
		data, err := readRecordFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return storeDigestEntry{}, false, nil
			}
			return storeDigestEntry{}, false, err
		}
		rel, err := filepath.Rel(s.root, path)
		if err != nil {
			return storeDigestEntry{}, false, fmt.Errorf("mcpauth: fingerprint relative path: %w", err)
		}
		return storeDigestEntry{
			rel:    filepath.ToSlash(rel),
			name:   name,
			data:   data,
			digest: sha256.Sum256(data),
		}, true, nil
	}

	tokenDir := filepath.Join(s.root, "tokens", endpointKey)
	names, err := readRecordDir(tokenDir)
	if err != nil {
		return endpointStoreSnapshot{}, err
	}
	tokens := make([]storeDigestEntry, 0, len(names))
	for _, name := range names {
		item, found, err := readEntry(filepath.Join(tokenDir, name), name)
		if err != nil {
			return endpointStoreSnapshot{}, err
		}
		if found {
			tokens = append(tokens, item)
		}
	}
	slices.SortFunc(tokens, func(a, b storeDigestEntry) int {
		return strings.Compare(a.rel, b.rel)
	})

	var challenge *storeDigestEntry
	if includeChallenge {
		item, found, err := readEntry(s.challengePath(canonicalEndpoint), endpointKey+".json")
		if err != nil {
			return endpointStoreSnapshot{}, err
		}
		if found {
			challenge = &item
		}
	}

	snap := endpointStoreSnapshot{
		endpoint:    canonicalEndpoint,
		tokens:      tokens,
		challenge:   challenge,
		allTokensFP: hashDigestEntries(tokens, nil, ""),
	}
	if includeChallenge {
		snap.wholeFP = hashDigestEntries(tokens, challenge, "")
	}
	return snap, nil
}

func hashDigestEntries(tokens []storeDigestEntry, challenge *storeDigestEntry, excludeTokenName string) string {
	all := make([]storeDigestEntry, 0, len(tokens)+1)
	for _, item := range tokens {
		if excludeTokenName != "" && item.name == excludeTokenName {
			continue
		}
		all = append(all, item)
	}
	if challenge != nil {
		all = append(all, *challenge)
	}
	slices.SortFunc(all, func(a, b storeDigestEntry) int {
		return strings.Compare(a.rel, b.rel)
	})
	hasher := sha256.New()
	var length [8]byte
	for _, item := range all {
		binary.BigEndian.PutUint64(length[:], uint64(len(item.rel)))
		hasher.Write(length[:])
		hasher.Write([]byte(item.rel))
		hasher.Write(item.digest[:])
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

func (snap endpointStoreSnapshot) otherTokensFP(excludeIssuer string) string {
	excludeName := ""
	if excludeIssuer != "" {
		excludeName = CredentialKey(excludeIssuer, snap.endpoint) + ".json"
	}
	return hashDigestEntries(snap.tokens, nil, excludeName)
}

func (snap endpointStoreSnapshot) tokenRecord(issuer string) (TokenRecord, bool, error) {
	wantName := CredentialKey(issuer, snap.endpoint) + ".json"
	for _, item := range snap.tokens {
		if item.name != wantName {
			continue
		}
		var record TokenRecord
		if err := json.Unmarshal(item.data, &record); err != nil {
			return TokenRecord{}, false, &corruptRecordError{path: item.rel, detail: sanitizedDecodeError(err)}
		}
		if err := validateTokenRecord(record); err != nil {
			return TokenRecord{}, false, fmt.Errorf("mcpauth: invalid token record %s: %w", item.rel, err)
		}
		if record.Issuer != issuer || record.Endpoint != snap.endpoint {
			return TokenRecord{}, false, fmt.Errorf("mcpauth: token record %s identity does not match its index", item.rel)
		}
		return record, true, nil
	}
	return TokenRecord{}, false, nil
}

func (snap endpointStoreSnapshot) matchesTokenSnapshot(expected map[string]TokenRecord) bool {
	if len(snap.tokens) != len(expected) {
		return false
	}
	for _, item := range snap.tokens {
		var rec TokenRecord
		if err := json.Unmarshal(item.data, &rec); err != nil {
			return false
		}
		if err := validateTokenRecord(rec); err != nil {
			return false
		}
		if rec.Endpoint != snap.endpoint || CredentialKey(rec.Issuer, snap.endpoint)+".json" != item.name {
			return false
		}
		want, ok := expected[rec.Issuer]
		if !ok || !sameTokenSnapshotRecord(want, rec) {
			return false
		}
	}
	return true
}

func (snap endpointStoreSnapshot) matchesPresentedSignIn(credential *authCredential, requireExactToken bool) bool {
	if credential == nil {
		return false
	}
	record, found, err := snap.tokenRecord(credential.issuer)
	if err != nil || !found || !sameSignInRecord(credential, record) {
		return false
	}
	if requireExactToken && credential.accessToken != "" && record.AccessToken != credential.accessToken {
		return false
	}
	return true
}

// refreshSnapshotIssuer updates one issuer's entry in snap from disk after
// this transport modified that issuer's record (e.g., refresh_pending reconcile).
func (s *Store) refreshSnapshotIssuer(snap *endpointStoreSnapshot, issuer string) {
	if snap == nil || issuer == "" {
		return
	}
	name := CredentialKey(issuer, snap.endpoint) + ".json"
	path := s.tokenPath(issuer, snap.endpoint)
	filtered := make([]storeDigestEntry, 0, len(snap.tokens)+1)
	for _, item := range snap.tokens {
		if item.name != name {
			filtered = append(filtered, item)
		}
	}
	if data, err := readRecordFile(path); err == nil {
		if rel, relErr := filepath.Rel(s.root, path); relErr == nil {
			filtered = append(filtered, storeDigestEntry{
				rel:    filepath.ToSlash(rel),
				name:   name,
				data:   data,
				digest: sha256.Sum256(data),
			})
		}
	}
	slices.SortFunc(filtered, func(a, b storeDigestEntry) int {
		return strings.Compare(a.rel, b.rel)
	})
	snap.tokens = filtered
	snap.allTokensFP = hashDigestEntries(snap.tokens, nil, "")
}
