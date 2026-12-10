package hubcore

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/spf13/afero"
	"primeradiant.com/evener/identifier"
)

const (
	liveSessionsSnapshotVersion = 1
	liveSessionsStateSubdir     = "live-sessions"
	liveSessionsStateFilename   = "state.json"
)

// LiveSessionRow is one session the hub believed was served by a live daemon
// at the moment the row was recorded. The PID rides along so a later boot can
// tell that recorded daemon from a replacement the same session may have
// spawned since.
type LiveSessionRow struct {
	SessionID string `json:"session_id"`
	PID       int    `json:"pid"`
}

// SortLiveSessionRows orders rows by session ID: the canonical order the
// store records and every producer of rows follows, so a caller-derived set
// and the last written set compare equal element for element.
func SortLiveSessionRows(rows []LiveSessionRow) {
	slices.SortFunc(rows, func(a, b LiveSessionRow) int { return cmp.Compare(a.SessionID, b.SessionID) })
}

type liveSessionsSnapshot struct {
	Version uint64           `json:"version"`
	Rows    []LiveSessionRow `json:"rows"`
}

// LiveSessionsStore persists the hub's live-set: the sessions it currently
// believes are served by live daemons. It is a write-ahead record, not a
// shutdown dump — it is updated as the roster changes and read at the next
// boot, so it survives even a SIGKILL or a machine freeze. A boot compares it
// against the roster's own classification to resume the sessions whose
// daemons died with the previous hub instance, while sessions that crashed
// while a hub was watching stay crashed (their rows left the set when the
// running hub observed the death).
type LiveSessionsStore struct {
	mu   sync.Mutex
	fs   afero.Fs
	root string
	// lastWritten is the last set Replace durably recorded. Replace compares
	// against it and skips the write when the live-set did not change, so the
	// roster's change hook does not pay two fsyncs for every status
	// transition that leaves the live set itself alone.
	lastWritten []LiveSessionRow
	// lastWrittenHeld marks lastWritten as this instance's own recording. A
	// reopened store starts without it, so its first Replace — even of an
	// empty roster — persists: without the mark, that write would compare
	// equal to the zero lastWritten and skip, leaving the previous hub
	// instance's rows on disk for a later boot to resume.
	lastWrittenHeld bool
}

// NewLiveSessionsStore returns a store persisting under stateRoot. An empty
// stateRoot is a store that reads as empty and writes nothing.
func NewLiveSessionsStore(stateRoot string) *LiveSessionsStore {
	return newLiveSessionsStoreFS(afero.NewOsFs(), stateRoot)
}

func newLiveSessionsStoreFS(fs afero.Fs, stateRoot string) *LiveSessionsStore {
	return &LiveSessionsStore{fs: fs, root: stateRoot}
}

func liveSessionsStatePath(stateRoot string) string {
	return filepath.Join(stateRoot, liveSessionsStateSubdir, liveSessionsStateFilename)
}

// Snapshot returns the last recorded live-set. A missing state file is an
// empty set, not an error; a state file that cannot be decoded is an error,
// so the caller can say why it is falling back to no boot resume rather than
// silently treating corruption as "nothing was live".
func (s *LiveSessionsStore) Snapshot() ([]LiveSessionRow, error) {
	if s == nil || s.root == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok, err := readStateFile(s.fs, liveSessionsStatePath(s.root), "live-sessions")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	var state liveSessionsSnapshot
	if err := decodeStateFileStrict(data, "live-sessions", &state); err != nil {
		return nil, err
	}
	if err := validateLiveSessionsSnapshot(state); err != nil {
		return nil, fmt.Errorf("validate live-sessions state: %w", err)
	}
	return state.Rows, nil
}

// Replace validates rows and atomically records them as the whole live-set.
// Validation happens before any write, so a refused Replace leaves the
// previously recorded set intact. A set identical to the last recorded one
// skips the durable write: the roster's change hook fires for transitions
// that do not change the live set, and those owe no fsyncs.
func (s *LiveSessionsStore) Replace(rows []LiveSessionRow) error {
	if s == nil || s.root == "" {
		return nil
	}
	normalized := append([]LiveSessionRow(nil), rows...)
	SortLiveSessionRows(normalized)
	state := liveSessionsSnapshot{Version: liveSessionsSnapshotVersion, Rows: normalized}
	if err := validateLiveSessionsSnapshot(state); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastWrittenHeld && slices.Equal(normalized, s.lastWritten) {
		return nil
	}
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("marshal live-sessions state: %w", err)
	}
	if _, err := writeStateFileAtomic(s.fs, liveSessionsStatePath(s.root), s.root, "live-sessions", data, nil, nil); err != nil {
		return err
	}
	s.lastWritten, s.lastWrittenHeld = normalized, true
	return nil
}

// Discard removes the recorded live-set. A boot with the knob off calls it,
// so a set recorded by an earlier knob-on period cannot survive the toggle:
// the next knob-on boot would otherwise resume rows from a stale set nothing
// maintained while the knob was off. Removing an absent set is a no-op.
func (s *LiveSessionsStore) Discard() error {
	if s == nil || s.root == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fs.Remove(liveSessionsStatePath(s.root)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("discard live-sessions state: %w", err)
	}
	s.lastWritten, s.lastWrittenHeld = nil, false
	return nil
}

func validateLiveSessionsSnapshot(state liveSessionsSnapshot) error {
	if state.Version != liveSessionsSnapshotVersion {
		return fmt.Errorf("unsupported live-sessions state version %d", state.Version)
	}
	seen := make(map[string]struct{}, len(state.Rows))
	for _, row := range state.Rows {
		if err := identifier.ValidateSessionID(row.SessionID); err != nil {
			return fmt.Errorf("invalid live-sessions session ID %q: %w", row.SessionID, err)
		}
		if row.PID == 0 {
			return fmt.Errorf("live-sessions row for session %q has no daemon PID", row.SessionID)
		}
		if _, ok := seen[row.SessionID]; ok {
			return fmt.Errorf("duplicate live-sessions row for session %q", row.SessionID)
		}
		seen[row.SessionID] = struct{}{}
	}
	return nil
}

// LiveSessionRows derives the store's rows from a roster listing: one row per
// session the roster holds live, carrying the daemon PID that makes it live.
// A crashed row is a death the running hub observed, so it leaves the set —
// that exclusion is exactly what lets the next boot's resume sweep tell a
// daemon that died with the hub from one that crashed long before it.
func LiveSessionRows(live []LiveEntry) []LiveSessionRow {
	rows := make([]LiveSessionRow, 0, len(live))
	for _, entry := range live {
		if entry.Crashed || entry.SessionID == "" || entry.PID == 0 {
			continue
		}
		rows = append(rows, LiveSessionRow{SessionID: entry.SessionID, PID: entry.PID})
	}
	SortLiveSessionRows(rows)
	return rows
}
