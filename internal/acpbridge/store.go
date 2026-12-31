// Package acpbridge records the local observations and send receipts of an ACP session owner.
package acpbridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
	ThreadID string `json:"thread_id"`
	Profile  string `json:"profile"`
	CWD      string `json:"cwd"`
	VendorID string `json:"vendor_id,omitempty"`
	// SupportsResume records the harness's initialize advertisement for this
	// session. Omitted reads as false: a peer that advertised nothing is not
	// resumable, and a stored report never claims otherwise.
	SupportsResume bool                  `json:"supports_resume,omitempty"`
	Receipts       map[string]*admission `json:"receipts"`
	Active         string                `json:"active,omitempty"`
	// Only an admitted user record crosses the two-file commit boundary here.
	// Once the native transcript holds it, receipts retain no prompt contents.
	PendingText string `json:"pending_text,omitempty"`
}

type Store struct {
	mu                                sync.Mutex
	metaMu                            sync.Mutex
	disk                              journal
	stateDir, journalPath, path, boot string
	release                           func()
	writer                            *transcript.Writer
	published                         func(int64, *appwire.ConversationProvenanceState)
	// child is the lineage a hosted child archive records at creation and must
	// still carry on every reopen. Nil for an ordinary ACP root.
	child *ChildLineage
	// A failed write may already be visible but not proven durable. Only reopen,
	// under sole ownership, may decide what crossed the boundary.
	fault error
	// promptTurnID names the engine-owned prompt turn whose transcript rows
	// this store is currently recording. Legacy Begin/Finish admissions keep
	// using disk.Active; the two modes share one writer and never run together.
	promptTurnID    string
	transcriptIndex ClientMutationTranscriptIndex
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

func journalPath(dir string) string {
	return filepath.Join(dir, "acp.json")
}

func sessionJournal(stateDir string, meta schema.SessionMeta) (journal, error) {
	dir, err := schema.SessionDir(stateDir, meta.ID)
	if err != nil {
		return journal{}, err
	}
	j, err := readJournal(stateDir, journalPath(dir), meta.ID)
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

// ChildLineage is the creation-time lineage a hosted ACP child records in its
// archive: its parent session, the root of its job tree, and the harness and
// name the parent delegated it under. Writing it at creation keeps a hub scan
// from ever seeing the child unlabeled.
type ChildLineage struct {
	ParentSessionID      string
	JobTreeRootSessionID string
	ACPHarness           string
	Name                 string
}

type openOptions struct {
	child            *ChildLineage
	admissionContext context.Context
}

// Option configures an Open.
type Option func(*openOptions)

// WithChild opens the archive as a hosted child and pins its lineage.
func WithChild(lineage ChildLineage) Option {
	return func(opts *openOptions) { opts.child = &lineage }
}

// WithAdmissionContext lets a canceled launch stop waiting for publication.
// An opened store retains ownership until Close, independent of ctx.
func WithAdmissionContext(ctx context.Context) Option {
	return func(opts *openOptions) { opts.admissionContext = ctx }
}

func Open(stateDir, threadID, profile, cwd string, options ...Option) (*Store, error) {
	if stateDir == "" || profile == "" || cwd == "" {
		return nil, errors.New("ACP owner requires project state, profile and workspace")
	}
	opts := openOptions{admissionContext: context.Background()}
	for _, option := range options {
		option(&opts)
	}
	dir, err := schema.SessionDir(stateDir, threadID)
	if err != nil {
		return nil, err
	}
	if err := fsatomic.MkdirAll(schema.SessionsDir(stateDir), 0o700); err != nil {
		return nil, fmt.Errorf("ACP ownership lock for session %s: %w", threadID, err)
	}
	leave, _, err := schema.AdmitTranscript(opts.admissionContext, stateDir, threadID)
	if err != nil {
		return nil, fmt.Errorf("ACP transcript admission for session %s: %w", threadID, err)
	}
	unlock, applied, err := schema.AcquireSessionLivelock(stateDir, threadID)
	if err != nil {
		leave()
		// The refusal means another live process holds this session.
		return nil, fmt.Errorf("ACP ownership lock for session %s: %w", threadID, err)
	}
	if !applied {
		leave()
		return nil, errors.New("ACP ownership lock unavailable")
	}
	release := func() {
		unlock()
		leave()
	}
	s := &Store{path: schema.SessionTranscriptPath(stateDir, threadID), journalPath: journalPath(dir), stateDir: stateDir, release: release, child: opts.child}
	if err := s.open(stateDir, threadID, profile, cwd); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

func (s *Store) open(stateDir, id, profile, cwd string) error {
	j, journalErr := readJournal(stateDir, s.journalPath, id)
	if journalErr != nil && !errors.Is(journalErr, os.ErrNotExist) {
		return journalErr
	}
	// A hosted child rebuilds a journal its worker lost: the surviving
	// transcript and metadata are the child's own, and verifyChildLineage
	// proves it before the rebuilt journal is used. A root must never adopt
	// a session that already holds native history.
	if errors.Is(journalErr, os.ErrNotExist) && s.child == nil {
		for _, path := range []string{schema.SessionMetaPath(stateDir, id), s.path} {
			if _, err := os.Lstat(path); err == nil {
				return fmt.Errorf("session %s already has native history or metadata", id)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	var (
		entries    []transcript.Entry
		header     transcript.Header
		createMeta bool
	)
	err := schema.WithSessionMetaWriteLock(stateDir, id, func() error {
		tombstoned, err := schema.SessionMetaTombstoned(stateDir, id)
		if err != nil {
			return err
		}
		if tombstoned {
			return schema.ErrSessionDeleted
		}
		if errors.Is(journalErr, os.ErrNotExist) {
			if err := fsatomic.MkdirAll(filepath.Dir(s.journalPath), 0700); err != nil {
				return err
			}
			s.disk = journal{ThreadID: id, Profile: profile, CWD: cwd, Receipts: make(map[string]*admission)}
			if err := s.save(); err != nil {
				return err
			}
		} else {
			if j.Profile != profile || j.CWD != cwd {
				return errors.New("ACP session identity mismatch")
			}
			s.disk = j
		}
		gen, err := schema.NextBootGeneration(stateDir, id, 0)
		if err != nil {
			return err
		}
		s.boot = appwire.BootGeneration(gen)
		s.writer, entries, err = transcript.OpenWriterForSession(s.path, id)
		if errors.Is(err, os.ErrNotExist) && len(s.disk.Receipts) == 0 {
			h := transcript.Header{SessionID: id, ProfileID: profile, WorkingDir: cwd, CreatedAt: time.Now().UTC()}
			if s.child != nil {
				h.ParentSessionID = s.child.ParentSessionID
			}
			s.writer, err = transcript.NewWriter(s.path, h)
		}
		if err != nil {
			return err
		}
		if err := s.writer.EstablishDurability(); err != nil {
			return err
		}
		if err := fsatomic.SyncDir(schema.SessionsDir(stateDir)); err != nil {
			return err
		}
		header = s.writer.Header()
		if header.WorkingDir != cwd || header.ProfileID != profile {
			return errors.New("ACP transcript identity mismatch")
		}
		_, err = os.Lstat(schema.SessionMetaPath(stateDir, id))
		if errors.Is(err, os.ErrNotExist) {
			createMeta = true
			return nil
		}
		return err
	})
	if err != nil {
		return err
	}
	if createMeta {
		meta := schema.SessionMeta{ID: id, ProfileID: profile, ACPHarness: profile, EnvInfo: schema.EnvironmentInfo{WorkingDir: cwd}, CreatedAt: header.CreatedAt, UpdatedAt: time.Now().UTC()}
		if s.child != nil {
			meta.IsSubagent = true
			meta.ParentSessionID = s.child.ParentSessionID
			meta.JobTreeRootSessionID = s.child.JobTreeRootSessionID
			meta.Name = s.child.Name
		}
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			return err
		}
	}
	if s.child != nil {
		if _, err := verifyChildLineage(stateDir, id, header, *s.child); err != nil {
			return err
		}
	}
	if err := s.recover(entries); err != nil {
		return err
	}
	s.transcriptIndex = buildClientMutationTranscriptIndex(entries)
	return nil
}

// verifyChildLineage proves a hosted child's archive still carries the lineage
// it was created with. A reopen under a different parent or harness is a
// different child, and reporting it as this one would mislabel its rows.
func verifyChildLineage(stateDir, id string, header transcript.Header, lineage ChildLineage) (schema.SessionMeta, error) {
	meta, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		return schema.SessionMeta{}, fmt.Errorf("ACP child lineage: %w", err)
	}
	switch {
	case !meta.IsSubagent:
		return schema.SessionMeta{}, errors.New("ACP child session is not marked a subagent")
	case meta.ParentSessionID != lineage.ParentSessionID:
		return schema.SessionMeta{}, fmt.Errorf("ACP child parent %q does not match %q", meta.ParentSessionID, lineage.ParentSessionID)
	case meta.JobTreeRootSessionID != lineage.JobTreeRootSessionID:
		return schema.SessionMeta{}, fmt.Errorf("ACP child job tree root %q does not match %q", meta.JobTreeRootSessionID, lineage.JobTreeRootSessionID)
	case meta.ACPHarness != lineage.ACPHarness:
		return schema.SessionMeta{}, fmt.Errorf("ACP child harness %q does not match %q", meta.ACPHarness, lineage.ACPHarness)
	case meta.Name != lineage.Name:
		return schema.SessionMeta{}, fmt.Errorf("ACP child name %q does not match %q", meta.Name, lineage.Name)
	case header.ParentSessionID != lineage.ParentSessionID:
		return schema.SessionMeta{}, fmt.Errorf("ACP child transcript parent %q does not match %q", header.ParentSessionID, lineage.ParentSessionID)
	}
	return meta, nil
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

// SetSupportsResume records whether the harness advertised session resume on
// initialize. The fact belongs to the session, not to one turn, so a resumed
// worker can decide whether its vendor session may be resumed at all.
func (s *Store) SetSupportsResume(supported bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return s.fault
	}
	if s.disk.SupportsResume == supported {
		return nil
	}
	s.disk.SupportsResume = supported
	return s.save()
}

// SupportsResumeRecorded reports the recorded initialize advertisement, so a
// worker that restarted can tell whether its vendor session may be resumed.
func (s *Store) SupportsResumeRecorded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.disk.SupportsResume
}

// acpObservationBytes bounds one child transcript observation.
const acpObservationBytes = 4 << 10

// RecordSystemObservation appends one bounded SYSTEM row recording something
// the owner observed on the session's behalf, such as auto-cancelling a
// delegated child's permission request. The row is bookkeeping, never prompt
// content, and it is capped so one observation cannot grow the transcript.
func (s *Store) RecordSystemObservation(text string) error {
	if len(text) > acpObservationBytes {
		text = text[:acpObservationBytes]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return s.fault
	}
	turn := schema.NewTurn(schema.TurnSystem, llm.UserMachinery(text))
	return s.record(turn, transcript.PlaceSession)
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

// Fault reports the latched persistence failure that disabled this store.
func (s *Store) Fault() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fault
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
	projection := appwire.MutationProjectionReflected
	// Admission is durable before the user's transcript entry is.
	if r.Status == statusAdmitted {
		projection = appwire.MutationProjectionPending
	}
	return appwire.MutationReceipt{ClientMutationID: key, ThreadID: threadID, InstanceID: threadID, TurnID: r.TurnID, Disposition: disposition, ProjectionState: projection}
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
	s.recordTitleFallback(text)
	return a.Receipt, true, nil
}

// UpdateMeta applies mutate to the session's indexed metadata under one lock
// spanning the whole load-modify-save cycle, so two writers cannot interleave
// load-to-save and overwrite each other's fields with a stale copy.
// SaveSessionMeta preserves ObservedBy and Revision itself; a caller that
// leaves them untouched keeps their current values. A mutate that changes
// nothing performs no write and is not a failure. mutate must not call back
// into the Store.
//
// The returned error is the durable save failure, so a caller whose contract
// depends on the write can answer an error instead of a success the session
// meta does not hold. Callers with advisory semantics ignore it.
func (s *Store) UpdateMeta(mutate func(*schema.SessionMeta)) error {
	if s.stateDir == "" {
		return nil
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	meta, err := schema.LoadSessionMeta(s.stateDir, s.disk.ThreadID)
	if err != nil {
		// A session that has no metadata yet starts from the empty document;
		// the save below creates it. Any other read failure must reach the
		// caller: a caller whose contract depends on the write answers an
		// error instead of a success the session meta does not hold.
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read session meta: %w", err)
		}
	}
	updated := meta
	mutate(&updated)
	if reflect.DeepEqual(meta, updated) {
		return nil
	}
	return schema.SaveSessionMeta(s.stateDir, updated)
}

// recordTitleFallback saves the first durably recorded prompt as the
// session's OriginalPrompt — the display-name fallback the rail and archive
// lists share with native sessions, so an ACP thread is titled by its task
// instead of its opaque ID. The journal already holds the prompt when this
// runs, so the write is advisory like settleMeta's: a failure can only miss
// the title, never the turn. Only the first prompt defines the task; later
// turns never redefine it.
func (s *Store) recordTitleFallback(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	_ = s.UpdateMeta(func(meta *schema.SessionMeta) {
		if meta.OriginalPrompt == "" {
			meta.OriginalPrompt = text
		}
	})
}

func (s *Store) recordUser(a *admission) error {
	s.writer.BeginExecution(a.TurnID, false)
	turn := schema.NewTurn(schema.TurnUserInput, llm.User(s.disk.PendingText))
	turn.ClientMutationID = s.disk.Active
	turn.StableTurnID = a.TurnID
	if err := s.record(turn, transcript.PlaceSession); err != nil {
		return err
	}
	// The recorded user row licenses the admission's dispatch and the
	// PendingText repair copy its callers drop right after: it must be
	// durable, not merely recorded, or a crash that loses the row would
	// leave reopen nothing to re-write it from. Both callers -- Begin and
	// reopen's repair -- inherit the check here, where the row is written.
	return s.settleRecordDurabilityLocked()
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
	if retained, _ := errors.AsType[*transcript.RetainedUnsyncedError](err); retained != nil {
		// The whole row reached the file, so it is a record every returning
		// reader finds; the synced door requires adopting it rather than
		// re-appending, and the next successful fsync settles its durability
		// debt. Returning it as a store fault would strand the prompt turn
		// that owns it as if nothing was written.
		err = nil
	}
	if err == nil && !rec.Recorded {
		err = errors.New("ACP transcript entry not recorded")
	}
	if err != nil {
		s.fault = err
		return err
	}
	s.indexRecordedTurn(rec.Turn)
	if s.published != nil {
		s.published(rec.Offset+rec.Length, nil)
	}
	return nil
}

// settleRecordDurabilityLocked settles the writer's unsynced debt so a row
// that reached the file stops being page cache only. It latches nothing, and
// a writer whose rows already synced is durable with nothing to settle: the
// barrier would verify nothing over it and add only a fresh chance to fail.
// Its callers are the points where a recorded row licenses discarding the
// journal's recovery copy, and a row the barrier cannot settle must keep that
// copy for reopen reconciliation instead of wedging the store.
func (s *Store) settleRecordDurabilityLocked() error {
	return s.writer.SettleUnsyncedDebt()
}

// SettleDurability settles the writer's unsynced debt so a recovery pass may
// acknowledge an outcome only once the rows that settle it are durable: an
// acknowledged outcome is gone from the journal, and a crash that loses its
// unsynced rows would otherwise drop the turn from both the transcript and
// the journal. Rows that already synced are durable with nothing to settle. It
// latches nothing.
func (s *Store) SettleDurability() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return s.fault
	}
	return s.settleRecordDurabilityLocked()
}

// indexRecordedTurn keeps the open transcript's client-mutation index current
// with rows this owner writes, matching buildClientMutationTranscriptIndex so a
// same-open recovery retry never mistakes a row it already wrote for missing.
func (s *Store) indexRecordedTurn(turn schema.Turn) {
	if s.transcriptIndex.Turns == nil {
		s.transcriptIndex.Turns = make(map[string]TranscriptMutationMark)
	}
	if s.transcriptIndex.Completions == nil {
		s.transcriptIndex.Completions = make(map[string]TranscriptCompletionMark)
	}
	if turn.ClientMutationID != "" {
		mark := s.transcriptIndex.Turns[turn.ClientMutationID]
		mark.TurnID = turn.TurnID
		mark.StableTurnID = turn.StableTurnID
		switch turn.Kind {
		case schema.TurnUserInput:
			mark.User = true
		case schema.TurnFailure:
			mark.Failure = true
		case schema.TurnSteering:
			mark.Steering = true
		}
		s.transcriptIndex.Turns[turn.ClientMutationID] = mark
	}
	if turn.Kind == schema.TurnCompletion && turn.TurnID != "" && turn.Completion != nil {
		s.transcriptIndex.Completions[turn.TurnID] = TranscriptCompletionMark{
			Status:    turn.Completion.Status,
			Uncertain: turn.Message.Text() != "",
		}
	}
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
	if turnID == "" || turnID != s.promptTurnID {
		if _, err := s.active(turnID); err != nil {
			return err
		}
	} else if s.fault != nil {
		return s.fault
	}
	switch turn.Kind {
	case schema.TurnAssistant, schema.TurnTool, schema.TurnToolResults:
	default:
		return errors.New("not an ACP text or tool observation")
	}
	return s.record(turn, transcript.PlaceInTurn(turnID))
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
	// PendingText's row is durable -- recordUser's barrier wrote it, or
	// open's did for a row the file already holds -- so the repair copy
	// can go.
	s.disk.PendingText = ""
	if err := s.save(); err != nil {
		return err
	}
	if !terminal {
		status := schema.TurnCompletionStatus(a.Status)
		if a.Status == StatusUncertain {
			status = schema.TurnInterrupted
		}
		// Only an unconfirmed outcome records an explanation: the message is
		// what the transcript projects as the turn's uncertain-outcome row, so
		// a confirmed or a plainly refused outcome stays status-only like the
		// native completion record and renders nothing.
		turn := schema.Turn{Kind: schema.TurnCompletion, Timestamp: time.Now().UTC()}
		if a.Status == StatusUncertain {
			turn.Message = llm.System(a.Reason)
		}
		turn.Completion = &schema.TurnCompletionInfo{Status: status, CompletedAt: turn.Timestamp}
		if err := s.record(turn, transcript.PlaceInTurn(a.TurnID)); err != nil {
			return err
		}
	}
	// The recorded completion row licenses retiring the active admission; it
	// must be durable first, or a crash that loses the row would leave reopen
	// no admission to settle or repair from.
	if err := s.settleRecordDurabilityLocked(); err != nil {
		return err
	}
	s.disk.Active = ""
	if err := s.save(); err != nil {
		return err
	}
	s.settleMeta()
	return nil
}

// settleMeta advances the indexed session's turn count and activity time once
// its turn is durably settled, so the rail and archive order the thread by the
// history the journal and transcript record instead of its creation moment.
// Identity fields stay as written at creation; readJournal validates those,
// never the counters. Only settled turns are counted, because settle is the
// one caller and clears the active turn first.
//
// The index is advisory: the settlement above already made the turn durable,
// so a failed advance keeps the turn's real outcome — the native side holds
// the same warn-only contract for non-mutation meta saves. A meta file that
// is missing or unreadable stays as it is; open is what creates it.
func (s *Store) settleMeta() {
	_ = s.UpdateMeta(func(meta *schema.SessionMeta) {
		turns := 0
		for _, a := range s.disk.Receipts {
			if a.Method == appwire.MethodTurnStart {
				turns++
			}
		}
		meta.TurnCount = turns
		meta.AcceptedInputTurns = turns
		meta.UpdatedAt = time.Now().UTC()
	})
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
