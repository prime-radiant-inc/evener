// Package acpbridge records the local observations and send receipts of an ACP session owner.
package acpbridge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

var (
	ErrConflict = errors.New("mutation ID already identifies different input")
	ErrBusy     = errors.New("another ACP turn is active")
)

type ReceiptStatus string

const (
	statusAdmitted    ReceiptStatus = "admitted"
	statusDispatching ReceiptStatus = "dispatching"
	statusRejected    ReceiptStatus = "rejected"
	StatusUncertain   ReceiptStatus = "uncertain"
	StatusCompleted                 = ReceiptStatus(schema.TurnCompleted)
	StatusInterrupted               = ReceiptStatus(schema.TurnInterrupted)
	StatusFailed                    = ReceiptStatus(schema.TurnFailed)
)

type Receipt struct {
	Method string        `json:"method"`
	TurnID string        `json:"turn_id"`
	Status ReceiptStatus `json:"status"`
	Reason string        `json:"reason,omitempty"`
}

type admission struct {
	Receipt
	Digest string `json:"digest"`
}

type journal struct {
	ThreadID string                `json:"thread_id"`
	Profile  string                `json:"profile"`
	CWD      string                `json:"cwd"`
	VendorID string                `json:"vendor_id,omitempty"`
	Receipts map[string]*admission `json:"receipts"`
	Active   string                `json:"active,omitempty"`
	// Only an admitted user record crosses the two-file commit boundary here.
	// Once the native transcript holds it, receipts retain no prompt contents.
	PendingText string `json:"pending_text,omitempty"`
}

type Store struct {
	mu                      sync.Mutex
	disk                    journal
	journalPath, path, boot string
	stateDir                string
	release                 func()
	writer                  *transcript.Writer
	published               func(int64, *appwire.ConversationProvenanceState)
	// A failed write may already be visible but not proven durable. Only reopen,
	// under sole ownership, may decide what crossed the boundary.
	fault error
	// Turn progress is derived from the durable transcript, so a replacement
	// owner republishes the thread's real history instead of trusting a stale
	// metadata copy. Accepted inputs are counted per turn; responses are counted
	// per assistant record, the observation the native session counts as a model
	// response (a response that both speaks and calls a tool records two).
	acceptedCount, responseCount int
}

// ProfileForSession returns the saved owner even when its journal cannot be
// used. Readers may display that identity; mutations require a nil error.
func ProfileForSession(stateDir string, meta schema.SessionMeta) (string, error) {
	j, err := sessionJournal(stateDir, meta)
	if err != nil {
		return meta.ACPHarness, err
	}
	return j.Profile, nil
}

func sessionJournal(stateDir string, meta schema.SessionMeta) (journal, error) {
	dir, err := schema.SessionDir(stateDir, meta.ID)
	if err != nil {
		return journal{}, err
	}
	j, err := readJournal(stateDir, filepath.Join(dir, "acp.json"), meta.ID)
	if errors.Is(err, os.ErrNotExist) && meta.ACPHarness == "" {
		return journal{}, nil
	}
	return j, err
}

// ReadMutationStatus returns nil receipts only for a native session or an error.
func ReadMutationStatus(stateDir string, meta schema.SessionMeta, keys []string) ([]appwire.MutationReceipt, error) {
	j, err := sessionJournal(stateDir, meta)
	if err != nil || j.Profile == "" {
		return nil, err
	}
	return j.mutationStatus(keys), nil
}

func readJournal(stateDir, path, id string) (journal, error) {
	var j journal
	f, err := identifier.OpenRegularNoFollow(path)
	if err != nil {
		return j, err
	}
	b, err := io.ReadAll(f)
	if err := errors.Join(err, f.Close()); err != nil {
		return j, err
	}
	if err := json.Unmarshal(b, &j); err != nil {
		return j, err
	}
	if j.ThreadID != id || j.Profile == "" || j.CWD == "" || j.Receipts == nil || j.Active != "" && j.Receipts[j.Active] == nil {
		return j, errors.New("invalid ACP owner identity or active receipt")
	}
	for k, a := range j.Receipts {
		if k == "" || a == nil {
			return j, errors.New("invalid ACP turn identity")
		}
		switch a.Method {
		case appwire.MethodTurnStart:
			hash, err := hex.DecodeString(a.Digest)
			if err != nil || len(hash) != sha256.Size || (a.Status == statusDispatching || a.Status == statusAdmitted) && j.Active != k {
				return j, errors.New("invalid ACP send receipt")
			}
		case appwire.MethodTurnInterrupt:
			if k == j.Active || a.Status == statusAdmitted {
				return j, errors.New("invalid ACP stop receipt")
			}
			// A Stop first seen while idle has no turn and can never acquire one.
			if a.Status == statusRejected && a.TurnID == "" {
				continue
			}
		default:
			return j, errors.New("invalid ACP operation")
		}
		if identifier.ValidateTurnID(a.TurnID) != nil {
			return j, errors.New("invalid ACP turn identity")
		}
		switch a.Status {
		case statusAdmitted, statusDispatching, StatusFailed, StatusCompleted, StatusInterrupted, StatusUncertain:
		default:
			return j, errors.New("invalid ACP receipt status")
		}
	}
	meta, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return j, err
	}
	if err == nil && (meta.ID != id || meta.ACPHarness != j.Profile || meta.ProfileID != j.Profile || meta.EnvInfo.WorkingDir != j.CWD) {
		return j, errors.New("ACP metadata identity mismatch")
	}
	return j, nil
}

func Open(stateDir, threadID, profile, cwd string) (*Store, error) {
	if stateDir == "" || profile == "" || cwd == "" {
		return nil, errors.New("ACP owner requires project state, profile and workspace")
	}
	dir, err := schema.SessionDir(stateDir, threadID)
	if err != nil {
		return nil, err
	}
	release, applied, err := schema.AcquireSessionLivelock(stateDir, threadID)
	if err != nil {
		return nil, err
	}
	if !applied {
		return nil, errors.New("ACP ownership lock unavailable")
	}
	s := &Store{path: schema.SessionTranscriptPath(stateDir, threadID), journalPath: filepath.Join(dir, "acp.json"), stateDir: stateDir, release: release}
	if err := s.open(stateDir, threadID, profile, cwd); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

func (s *Store) open(stateDir, id, profile, cwd string) error {
	j, err := readJournal(stateDir, s.journalPath, id)
	switch {
	case errors.Is(err, os.ErrNotExist):
		for _, path := range []string{schema.SessionMetaPath(stateDir, id), s.path} {
			if _, err := os.Lstat(path); err == nil {
				return fmt.Errorf("session %s already has native history or metadata", id)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := os.MkdirAll(filepath.Dir(s.journalPath), 0700); err != nil {
			return err
		}
		for _, d := range []string{schema.SessionsDir(stateDir), stateDir} {
			if err := fsatomic.SyncDir(d); err != nil {
				return err
			}
		}
		s.disk = journal{ThreadID: id, Profile: profile, CWD: cwd, Receipts: make(map[string]*admission)}
		if err := s.save(); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		s.disk = j
		if j.Profile != profile || j.CWD != cwd {
			return errors.New("ACP session identity mismatch")
		}
	}
	gen, err := schema.NextBootGeneration(stateDir, id, 0)
	if err != nil {
		return err
	}
	s.boot = appwire.BootGeneration(gen)
	var entries []transcript.Entry
	s.writer, entries, err = transcript.OpenWriterForSession(s.path, id)
	if errors.Is(err, os.ErrNotExist) && len(s.disk.Receipts) == 0 {
		s.writer, err = transcript.NewWriter(s.path, transcript.Header{SessionID: id, ProfileID: profile, WorkingDir: cwd, CreatedAt: time.Now().UTC()})
	}
	if err != nil {
		return err
	}
	if err := s.writer.EstablishDurability(); err != nil {
		return err
	}
	s.acceptedCount, s.responseCount = turnProgress(entries)
	if err := fsatomic.SyncDir(schema.SessionsDir(stateDir)); err != nil {
		return err
	}
	header := s.writer.Header()
	if header.WorkingDir != cwd || header.ProfileID != profile {
		return errors.New("ACP transcript identity mismatch")
	}
	_, err = os.Lstat(schema.SessionMetaPath(stateDir, id))
	if errors.Is(err, os.ErrNotExist) {
		err = schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: id, ProfileID: profile, ACPHarness: profile, EnvInfo: schema.EnvironmentInfo{WorkingDir: cwd}, CreatedAt: header.CreatedAt, UpdatedAt: time.Now().UTC()})
	}
	if err != nil {
		return err
	}
	_ = s.publishProgress()
	return s.recover(entries)
}

// turnProgress counts what the durable transcript already holds: the turns with
// a user record (an accepted input) and the assistant records (model responses
// the harness produced). A redelivered mutation replays its turn ID without
// recording again, so counting turns, not user records, keeps a replay from
// doubling the accepted-input count. The two counts mirror the native session's
// own fields (agent/session_state.go: AcceptedInputTurns from s.turns,
// TurnCount from s.modelResponses).
func turnProgress(entries []transcript.Entry) (accepted, responses int) {
	turns := make(map[string]bool)
	for _, e := range entries {
		switch e.Turn.Kind {
		case schema.TurnUserInput:
			if e.Turn.TurnID != "" {
				turns[e.Turn.TurnID] = true
			}
		case schema.TurnAssistant:
			responses++
		}
	}
	return len(turns), responses
}

// setTurnProgress is the session-metadata publication seam: tests fail a write
// to prove settlement republishes what the transcript already holds.
var setTurnProgress = schema.SetSessionTurnProgress

// publishProgress republishes this thread's turn counts into the session
// metadata the hub's rail reads to tell a thread that has answered from one
// that has never been prompted. A failed publication is not fatal: the
// transcript is the durable source, and the next record or the next owner
// republishes from it.
func (s *Store) publishProgress() error {
	return setTurnProgress(s.stateDir, s.disk.ThreadID, s.acceptedCount, s.responseCount)
}

func (s *Store) recover(entries []transcript.Entry) error {
	if s.disk.Active == "" {
		return nil
	}
	a := s.disk.Receipts[s.disk.Active]
	if a == nil {
		return errors.New("active ACP receipt is missing")
	}
	var user, terminal bool
	for _, e := range entries {
		if e.Turn.TurnID == a.TurnID {
			user = user || e.Turn.Kind == schema.TurnUserInput
			terminal = terminal || e.Turn.Kind == schema.TurnCompletion
		}
	}
	if !user {
		if a.Status != statusAdmitted {
			return errors.New("dispatched ACP receipt is missing its user record")
		}
		if err := s.recordUser(a); err != nil {
			return err
		}
	}
	switch a.Status {
	case statusAdmitted:
		a.Status, a.Reason = StatusInterrupted, "owner stopped before dispatch"
	case statusDispatching:
		a.Status, a.Reason = StatusUncertain, "owner stopped after dispatch became possible"
	}
	return s.settle(a, terminal)
}

func (s *Store) save() error {
	data, err := json.Marshal(s.disk)
	if err == nil {
		err = fsatomic.Write(s.journalPath, data, 0600)
	}
	s.fault = err
	return err
}

func (s *Store) TranscriptPath() string { return s.path }
func (s *Store) BootGeneration() string { return s.boot }
func (s *Store) RecordedLength() int64  { return s.writer.RecordedLength() }
func (s *Store) VendorID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.disk.VendorID
}

func (s *Store) SetVendorID(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return s.fault
	}
	if id == "" || s.disk.VendorID != "" && s.disk.VendorID != id {
		return errors.New("cannot replace ACP conversation identity")
	}
	s.disk.VendorID = id
	return s.save()
}
func (s *Store) Lookup(id string) (Receipt, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.disk.Receipts[id]
	if !a.accepted() || s.fault != nil {
		return Receipt{}, false
	}
	return a.Receipt, true
}

func (a *admission) accepted() bool { return a != nil && a.Status != statusRejected }

func (s *Store) MutationStatus(keys []string) []appwire.MutationReceipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return nil
	}
	return s.disk.mutationStatus(keys)
}

func (j *journal) mutationStatus(keys []string) []appwire.MutationReceipt {
	out := make([]appwire.MutationReceipt, 0, len(keys))
	for _, key := range keys {
		if a := j.Receipts[key]; a.accepted() {
			out = append(out, a.MutationReceipt(j.ThreadID, key, true))
		}
	}
	return out
}

func (r Receipt) MutationReceipt(threadID, key string, replay bool) appwire.MutationReceipt {
	disposition := appwire.MutationDispositionApplied
	if replay {
		disposition = appwire.MutationDispositionReplayed
	}
	return appwire.MutationReceipt{ClientMutationID: key, ThreadID: threadID, InstanceID: threadID, TurnID: r.TurnID, Disposition: disposition, ProjectionState: appwire.MutationProjectionReflected}
}

// SetHistoryHooks installs the native append-lock observer and the durable byte
// watermark handoff. Neither callback may enter a mutating Store method.
func (s *Store) SetHistoryHooks(recorded func(transcript.Record), published func(int64, *appwire.ConversationProvenanceState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writer.OnRecorded(recorded)
	s.published = published
	if published != nil {
		published(s.RecordedLength(), nil)
	}
}

// Begin grants exactly one caller permission to hand the prompt to ACP. payload
// is the caller's canonical representation of the semantic AppWire input.
func (s *Store) Begin(id, text string, payload []byte) (Receipt, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return Receipt{}, false, s.fault
	}
	if id == "" {
		return Receipt{}, false, errors.New("missing mutation ID")
	}
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%d:%s", len(text), text)
	hash.Write(payload)
	digest := hex.EncodeToString(hash.Sum(nil))
	if a := s.disk.Receipts[id]; a != nil {
		if a.Method != appwire.MethodTurnStart || digest != a.Digest {
			return Receipt{}, false, ErrConflict
		}
		return a.Receipt, false, nil
	}
	if s.disk.Active != "" {
		return Receipt{}, false, ErrBusy
	}
	tid, err := identifier.NewTurnID()
	if err != nil {
		return Receipt{}, false, err
	}
	a := &admission{Method: appwire.MethodTurnStart, TurnID: tid, Status: statusAdmitted, Digest: digest}
	s.disk.Receipts[id] = a
	s.disk.Active = id
	s.disk.PendingText = text
	if err := s.save(); err != nil {
		return Receipt{}, false, err
	}
	if err := s.recordUser(a); err != nil {
		return Receipt{}, false, err
	}
	a.Status = statusDispatching
	s.disk.PendingText = ""
	if err := s.save(); err != nil {
		return Receipt{}, false, err
	}
	return a.Receipt, true, nil
}

func (s *Store) recordUser(a *admission) error {
	s.writer.BeginExecution(a.TurnID, false)
	turn := schema.NewTurn(schema.TurnUserInput, llm.User(s.disk.PendingText))
	turn.ClientMutationID = s.disk.Active
	turn.StableTurnID = a.TurnID
	if err := s.record(turn, transcript.PlaceSession); err != nil {
		return err
	}
	s.acceptedCount++
	_ = s.publishProgress()
	return nil
}

// Interrupt binds a session-scoped stop to the turn that was running when
// the mutation first arrived. Redelivery never acquires a new target.
func (s *Store) Interrupt(id, turnID string) (Receipt, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return Receipt{}, false, s.fault
	}
	if a := s.disk.Receipts[id]; a != nil {
		if a.Method != appwire.MethodTurnInterrupt || a.Status == statusRejected {
			return Receipt{}, false, ErrConflict
		}
		return a.Receipt, false, nil
	}
	if id == "" {
		return Receipt{}, false, ErrConflict
	}
	r := Receipt{Method: appwire.MethodTurnInterrupt, TurnID: turnID, Status: statusDispatching}
	if turnID == "" && s.disk.Active == "" {
		r.Status = statusRejected
	} else if _, err := s.active(turnID); err != nil {
		return Receipt{}, false, ErrConflict
	}
	s.disk.Receipts[id] = &admission{Receipt: r}
	if err := s.save(); err != nil {
		return Receipt{}, false, err
	}
	if r.Status == statusRejected {
		return Receipt{}, false, ErrConflict
	}
	return r, true, nil
}

func (s *Store) record(turn schema.Turn, p transcript.Placement) error {
	rec, err := s.writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorSynced, Place: p})
	if err == nil && !rec.Recorded {
		err = errors.New("ACP transcript entry not recorded")
	}
	if err != nil {
		s.fault = err
		return err
	}
	if s.published != nil {
		s.published(rec.Offset+rec.Length, nil)
	}
	return nil
}

func (s *Store) active(turnID string) (*admission, error) {
	if s.fault != nil {
		return nil, s.fault
	}
	a := s.disk.Receipts[s.disk.Active]
	if a == nil || a.TurnID != turnID || a.Status != statusDispatching {
		return nil, errors.New("no matching active ACP prompt")
	}
	return a, nil
}

func (s *Store) Append(turnID string, turn schema.Turn) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.active(turnID); err != nil {
		return err
	}
	switch turn.Kind {
	case schema.TurnAssistant, schema.TurnTool, schema.TurnToolResults:
	default:
		return errors.New("not an ACP text or tool observation")
	}
	if err := s.record(turn, transcript.PlaceInTurn(turnID)); err != nil {
		return err
	}
	if turn.Kind == schema.TurnAssistant {
		s.responseCount++
		_ = s.publishProgress()
	}
	return nil
}

func (s *Store) Finish(turnID string, status ReceiptStatus, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.active(turnID)
	if err != nil {
		return err
	}
	switch status {
	case StatusUncertain, StatusCompleted, StatusInterrupted, StatusFailed:
	default:
		return errors.New("invalid ACP terminal status")
	}
	a.Status, a.Reason = status, reason
	return s.settle(a, false)
}

// The terminal intent is durable before its transcript marker. A replacement
// owner can finish either half without appending a second marker.
func (s *Store) settle(a *admission, terminal bool) error {
	for _, cancel := range s.disk.Receipts {
		if cancel.Method == appwire.MethodTurnInterrupt && cancel.TurnID == a.TurnID {
			cancel.Status, cancel.Reason = StatusUncertain, a.Reason
			if a.Status == StatusInterrupted {
				cancel.Status = StatusCompleted
			}
		}
	}
	s.disk.PendingText = ""
	if err := s.save(); err != nil {
		return err
	}
	if !terminal {
		status := schema.TurnCompletionStatus(a.Status)
		if a.Status == StatusUncertain {
			status = schema.TurnInterrupted
		}
		turn := schema.NewTurn(schema.TurnCompletion, llm.System(a.Reason))
		turn.Completion = &schema.TurnCompletionInfo{Status: status, CompletedAt: turn.Timestamp}
		if err := s.record(turn, transcript.PlaceInTurn(a.TurnID)); err != nil {
			return err
		}
	}
	s.disk.Active = ""
	if err := s.save(); err != nil {
		return err
	}
	// Last chance to publish a count whose earlier write failed: the thread is
	// idle now, so no later record will republish it.
	_ = s.publishProgress()
	return nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.release == nil {
		return nil
	}
	var err error
	if s.writer != nil && !s.writer.Closed() {
		err = s.writer.Close()
	}
	s.fault = os.ErrClosed
	s.release()
	s.release = nil
	return err
}
