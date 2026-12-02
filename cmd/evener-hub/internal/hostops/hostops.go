// Package hostops owns the hub's durable operation store for host lifecycle
// operations: the controller-side record of every `deploy`/`restart` that must
// outlive the AppWire RPC that asked for it (component spec 08b §4), the
// durable per-store state-transition sequence race scans compare, and the boot
// pass that moves a record a crash left `pending`/`running` to `interrupted`
// (§7).
//
// Beyond the substrate, this package owns the custody-first quarantine of a
// corrupt store file (§4: quarantine.go and custody.go, driven by Open) and the
// live `quarantineEpoch` the quarantine advances; the per-host gate (§5) is the
// manager's. Its record schema, states, one atomic write discipline, one store
// mutex, and load are the substrate those paths stand on; dedup and the
// create-from-consume write (§6), the bounded operations read (§8, §10:
// operations.go), and retention and compaction with the dedup tombstones (§4)
// have landed on top of it.
//
// The confirmation token's durable half (§3) lives in token.go: the row schema,
// the mint write's supersede rule, the validate/consume pass, the lazy and boot
// reaps, live-remove revocation, and the wall-clock rollback guard. What deploy
// does with a consumed token — dedup, the probe epoch, the operation record —
// belongs to the slices that own those paths.
//
// The per-host boundary record — the registry's current
// {generation, incarnationId, presenceEpoch} triple per host name (§7), written
// by the same hub.toml writes that change the pair — lives in boundary.go. The
// store owns the record's shape and its one atomic mirror write; the boot
// reconciliation of a mirror that trails hub.toml (deploy-pipeline §4's commit
// marker rule) belongs to the slice that reads it.
//
// Corrupt or unreadable store: spec §4 quarantines a corrupt or schema-invalid
// store file in custody-first order, and §7 runs the operation store's load
// before anything else at boot. `Open` drives that custody path
// (resolveStoreFS in quarantine.go): a corrupt file quarantines through the
// custody snapshot and a replacement store opens from it, while a file this
// layer cannot read refuses to load (ErrStoreCorrupt for a file that parses
// wrong, the wrapped I/O error otherwise) and the caller must not serve hosts
// from it.
package hostops

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
)

// MaxClientOperationIDBytes is spec §1's bound on a client operation ID: an
// opaque, non-empty value of at most 128 bytes with no required structure.
const MaxClientOperationIDBytes = 128

// MaxHostNameBytes bounds a host name this store persists. 255 is the
// conventional host-name ceiling and is far above any operator-chosen name,
// while an unbounded name would let a malformed record or tombstone inflate
// the store file past its byte bound.
const MaxHostNameBytes = 255

// MaxOperationMessageBytes bounds one progress entry's message and a terminal
// result's message. 64 KiB is far above any progress line or outcome summary
// the worker paths emit, while an unbounded message would let a single record
// or tombstone dominate the store file.
const MaxOperationMessageBytes = 64 << 10

// MaxProvisionReportBytes bounds one provision report's marshaled JSON. The
// aggregate counts stay exact when the item list is trimmed to fit, so a long
// run still answers "how much work happened" without letting the per-item
// narrative dominate the store file.
const MaxProvisionReportBytes = 64 << 10

// Kind is the operation kind a record describes: spec §4's `deploy`/`restart`
// pair, plus the host-provisioning `provision` run. The kind is part of a
// record's dedup scope and never changes after creation.
type Kind string

const (
	// KindDeploy is a `deploy` operation: install/refresh the target's tree
	// under a confirmation token.
	KindDeploy Kind = "deploy"
	// KindRestart is a `restart` operation on an already-attached host.
	KindRestart Kind = "restart"
	// KindProvision is a host-provisioning run: reconcile the target's
	// providers, credentials, plugins and launch defaults without consuming a
	// deploy confirmation token.
	KindProvision Kind = "provision"
)

// Valid reports whether k is one of the kinds this store records.
func (k Kind) Valid() bool { return k == KindDeploy || k == KindRestart || k == KindProvision }

// State is a record's durable lifecycle state (spec §4). The set is closed and
// declared by the host operation machine in appwire, which the wire's
// OperationState also uses, so the store and the client cannot name different
// states. Valid, Terminal and InFlight come from that declaration.
type State = appwire.OperationState

const (
	// StatePending is a created record whose worker has not started: the
	// consume-and-create write lands here (§6 step 4).
	StatePending = appwire.OperationStatePending
	// StateRunning is a record whose worker was launched.
	StateRunning = appwire.OperationStateRunning
	// StateComplete is a terminal success.
	StateComplete = appwire.OperationStateComplete
	// StateFailed is a terminal failure.
	StateFailed = appwire.OperationStateFailed
	// StateInterrupted is a terminal unknown outcome: a crash left the record
	// pending/running and boot moved it here (§7).
	StateInterrupted = appwire.OperationStateInterrupted
	// StateOrphanUnverified is the durable per-record state prior fencing builds
	// left on an unresolved boundary (spec §7). This build neither creates nor
	// resolves it: it is carried as data so a prior-build record — or a
	// custody import — keeps its recorded state verbatim.
	StateOrphanUnverified = appwire.OperationStateOrphanUnverified
)

// ProgressEntry is one timestamped progress line on a record (spec §10). The
// per-record bound on the list is owned by the deploy slice, which is what
// appends them.
type ProgressEntry struct {
	TS      time.Time `json:"ts"`
	Message string    `json:"message"`
}

// Result is a record's terminal result (spec §10). Diagnostic is the
// structured classification of a failure; Message carries its Summary, so a
// reader that only knows Message still gets clean prose. The field is additive
// and omitempty: records written before it existed decode without one.
type Result struct {
	OK         bool                    `json:"ok"`
	Message    string                  `json:"message"`
	Diagnostic *appwire.HostDiagnostic `json:"diagnostic,omitempty"`
}

// Record is the durable controller-side record of one `deploy`/`restart`/
// `provision`, spec §4's record schema. `CreatedAt`/`UpdatedAt` are display-only
// and never decide a race: the state-transition sequence does.
//
// FencingEpoch carries data whose shape is defined by the deploy pipeline's
// probe protocol (§10) and never restated here, so the store keeps it verbatim:
// the worker's fencing epoch, persisted before the first `running` probe.
type Record struct {
	ID                string          `json:"id"`
	ClientOperationID string          `json:"clientOperationId"`
	Host              string          `json:"host"`
	Kind              Kind            `json:"kind"`
	State             State           `json:"state"`
	Generation        uint64          `json:"generation"`
	IncarnationID     string          `json:"incarnationId"`
	FencingEpoch      json.RawMessage `json:"fencingEpoch,omitempty"`
	Progress          []ProgressEntry `json:"progress,omitempty"`
	Result            *Result         `json:"result,omitempty"`
	CreatedAt         time.Time       `json:"createdAt"`
	UpdatedAt         time.Time       `json:"updatedAt"`
	HostRemoved       bool            `json:"hostRemoved"`
	// Sequence is the store's state-transition sequence value the record was
	// stamped with when it entered a terminal state; 0 until then.
	Sequence uint64 `json:"sequence,omitempty"`
	// Provision carries a provision operation's bounded report. The field is
	// additive and omitempty: records of every other kind, and provision
	// records before their first report, decode without one.
	Provision *appwire.ProvisionReport `json:"provision,omitempty"`
	// Compacted marks a read-only replay record rebuilt from a dedup tombstone
	// (§4's "`compacted: true`"): the operation completed and its terminal
	// record was compacted, and this value is the retained replay. It is never
	// a stored record — the file's schema carries no such field — so it is
	// excluded from every marshal.
	Compacted bool `json:"-"`
}

// ErrStoreReadableBeyondOwner reports a store file whose mode lets anyone but
// its owner read it. Spec §4: startup refuses to load a store readable beyond
// its owner.
var ErrStoreReadableBeyondOwner = errors.New("hostops: store is readable beyond its owner")

// ErrStoreCorrupt reports a store file that is unparseable or schema-invalid.
// The custody-first quarantine spec §4 defines for such a file is this store's
// own path (quarantine.go/custody.go); the load refuses and the caller must not
// serve past the corrupt file.
var ErrStoreCorrupt = errors.New("hostops: store is corrupt")

// ErrInvalidRecord reports a record that falls outside the store's schema.
var ErrInvalidRecord = errors.New("hostops: invalid record")

// ErrRecordNotFound reports a transition target that names no stored record.
var ErrRecordNotFound = errors.New("hostops: record not found")

// ErrRecordTerminal reports a transition out of a terminal state. A terminal
// record is finished: allowing it to move again would let an operation's
// outcome be rewritten and its sequence stamp replaced.
var ErrRecordTerminal = errors.New("hostops: record is already terminal")

// ErrInvalidState reports a transition to a state outside the closed set.
var ErrInvalidState = errors.New("hostops: invalid state")

// ErrInvalidTransition reports a transition the spec's state graph forbids:
// today, resolving an `orphan-unverified` record to anything but `interrupted`.
var ErrInvalidTransition = errors.New("hostops: invalid state transition")

// InterruptedNote is the terminal note boot writes into every record it moves
// to StateInterrupted: spec §7's "note naming the crash".
const InterruptedNote = "interrupted: the hub crashed or restarted while this operation was in flight"

// validateRecord checks one record against the store's schema. Records reach
// the store only through Create and Transition, so this is the single place the
// schema's field-level rules live; validateSnapshot adds the cross-record ones.
func validateRecord(record Record) error {
	if record.ID == "" {
		return fmt.Errorf("%w: empty record id", ErrInvalidRecord)
	}
	if _, err := parseAllocatorID(record.ID); err != nil {
		return fmt.Errorf("%w: record id %q is not a controller-assigned id", ErrInvalidRecord, record.ID)
	}
	if record.ClientOperationID == "" {
		return fmt.Errorf("%w: record %q carries no client operation id", ErrInvalidRecord, record.ID)
	}
	if len(record.ClientOperationID) > MaxClientOperationIDBytes {
		return fmt.Errorf("%w: record %q client operation id is %d bytes, over the %d-byte bound",
			ErrInvalidRecord, record.ID, len(record.ClientOperationID), MaxClientOperationIDBytes)
	}
	if record.Host == "" {
		return fmt.Errorf("%w: record %q names no host", ErrInvalidRecord, record.ID)
	}
	if len(record.Host) > MaxHostNameBytes {
		return fmt.Errorf("%w: record %q carries a %d-byte host name, over the %d-byte bound",
			ErrInvalidRecord, record.ID, len(record.Host), MaxHostNameBytes)
	}
	// Every string this store persists must be valid UTF-8: encoding/json
	// replaces invalid bytes with U+FFFD on the way out, so a value the store
	// accepted would come back changed after a reload, and the file would hold
	// something the adopted state never had. Identities are the sharpest case —
	// §4 keys dedup on the client operation ID and pins the host name.
	for _, text := range []struct {
		value string
		what  string
	}{
		{record.ClientOperationID, "client operation id"},
		{record.Host, "host"},
		{record.IncarnationID, "incarnation id"},
	} {
		if !utf8.ValidString(text.value) {
			return fmt.Errorf("%w: record %q %s is not valid UTF-8", ErrInvalidRecord, record.ID, text.what)
		}
	}
	if !record.Kind.Valid() {
		return fmt.Errorf("%w: record %q has kind %q", ErrInvalidRecord, record.ID, record.Kind)
	}
	if !record.State.Valid() {
		return fmt.Errorf("%w: record %q has state %q", ErrInvalidRecord, record.ID, record.State)
	}
	if record.Generation == 0 {
		return fmt.Errorf("%w: record %q pins no generation", ErrInvalidRecord, record.ID)
	}
	if record.IncarnationID == "" {
		return fmt.Errorf("%w: record %q pins no incarnation id", ErrInvalidRecord, record.ID)
	}
	if record.CreatedAt.IsZero() || record.UpdatedAt.IsZero() {
		return fmt.Errorf("%w: record %q carries no timestamps", ErrInvalidRecord, record.ID)
	}
	// The raw fields are written verbatim, so they carry the same UTF-8 rule as
	// every other persisted string: invalid bytes in one would land in the file
	// and the next load would refuse the store this call just wrote.
	if !utf8.Valid(record.FencingEpoch) {
		return fmt.Errorf("%w: record %q carries a fencing epoch that is not valid UTF-8", ErrInvalidRecord, record.ID)
	}
	// The loader refuses a file that names any key twice, so the write path must
	// refuse a raw field that does: writing one would brick the store on the next
	// boot — the file the store just committed would fail its own load.
	if err := validateRawFieldKeys(record.FencingEpoch); err != nil {
		return fmt.Errorf("%w: record %q carries a fencing epoch that names a key twice: %w",
			ErrInvalidRecord, record.ID, err)
	}
	if len(record.FencingEpoch) > 0 && !jsonFieldIsObject(record.FencingEpoch) {
		return fmt.Errorf("%w: record %q carries a fencing epoch that is not an object", ErrInvalidRecord, record.ID)
	}
	for _, entry := range record.Progress {
		if entry.TS.IsZero() || entry.Message == "" {
			return fmt.Errorf("%w: record %q carries an empty progress entry", ErrInvalidRecord, record.ID)
		}
		if len(entry.Message) > MaxOperationMessageBytes {
			return fmt.Errorf("%w: record %q carries a %d-byte progress message, over the %d-byte bound",
				ErrInvalidRecord, record.ID, len(entry.Message), MaxOperationMessageBytes)
		}
		if !utf8.ValidString(entry.Message) {
			return fmt.Errorf("%w: record %q carries a progress entry that is not valid UTF-8", ErrInvalidRecord, record.ID)
		}
	}
	if len(record.Progress) > MaxProgressEntries {
		return fmt.Errorf("%w: record %q carries %d progress entries, over the %d-entry bound",
			ErrInvalidRecord, record.ID, len(record.Progress), MaxProgressEntries)
	}
	// A result is terminal data: it belongs to a record that has finished — and
	// every terminal record carries one (spec §10: "`result` is present exactly
	// on terminal records"), so a terminal record without its outcome is not a
	// value this store writes and never enters the file. A running or pending
	// record carrying one would render a finished outcome for an operation
	// still in flight.
	if record.State.Terminal() && record.Result == nil {
		return fmt.Errorf("%w: terminal record %q carries no terminal result", ErrInvalidRecord, record.ID)
	}
	if record.Result != nil {
		if !record.State.Terminal() {
			return fmt.Errorf("%w: record %q carries a terminal result in state %q",
				ErrInvalidRecord, record.ID, record.State)
		}
		if record.Result.Message == "" {
			return fmt.Errorf("%w: record %q carries an empty terminal result", ErrInvalidRecord, record.ID)
		}
		if len(record.Result.Message) > MaxOperationMessageBytes {
			return fmt.Errorf("%w: record %q carries a %d-byte terminal result message, over the %d-byte bound",
				ErrInvalidRecord, record.ID, len(record.Result.Message), MaxOperationMessageBytes)
		}
		if !utf8.ValidString(record.Result.Message) {
			return fmt.Errorf("%w: record %q carries a terminal result that is not valid UTF-8", ErrInvalidRecord, record.ID)
		}
		if err := validateResult(record.Result, fmt.Sprintf("record %q", record.ID)); err != nil {
			return err
		}
	}
	if record.Provision != nil {
		if record.Kind != KindProvision {
			return fmt.Errorf("%w: record %q carries a provision report with kind %q",
				ErrInvalidRecord, record.ID, record.Kind)
		}
		if err := validateProvisionReport(record.ID, record.Provision); err != nil {
			return err
		}
	}
	switch {
	case record.Sequence > 0 && !record.State.Terminal():
		return fmt.Errorf("%w: record %q carries sequence %d in non-terminal state %q",
			ErrInvalidRecord, record.ID, record.Sequence, record.State)
	case record.Sequence == 0 && record.State.Terminal():
		return fmt.Errorf("%w: terminal record %q carries no sequence stamp", ErrInvalidRecord, record.ID)
	}
	return nil
}

// validateResult checks a terminal result's structured diagnostic against the
// store's schema: the published Summary and Detail are bounded like the result
// message and must be valid UTF-8, because encoding/json would replace invalid
// bytes on the way out and a reload would silently change what the store
// accepted.
func validateResult(result *Result, what string) error {
	if result.Diagnostic == nil {
		return nil
	}
	for _, text := range []struct {
		value string
		field string
	}{
		{result.Diagnostic.Summary, "summary"},
		{result.Diagnostic.Detail, "detail"},
	} {
		if !utf8.ValidString(text.value) {
			return fmt.Errorf("%w: %s carries a diagnostic %s that is not valid UTF-8",
				ErrInvalidRecord, what, text.field)
		}
		if len(text.value) > MaxOperationMessageBytes {
			return fmt.Errorf("%w: %s carries a %d-byte diagnostic %s, over the %d-byte bound",
				ErrInvalidRecord, what, len(text.value), text.field, MaxOperationMessageBytes)
		}
	}
	if heal := result.Diagnostic.Heal; heal != nil {
		for _, text := range []struct {
			value string
			field string
		}{
			{heal.Kind, "heal.kind"},
			{heal.TargetPath, "heal.targetPath"},
		} {
			if !utf8.ValidString(text.value) {
				return fmt.Errorf("%w: %s carries a diagnostic %s that is not valid UTF-8",
					ErrInvalidRecord, what, text.field)
			}
			if len(text.value) > MaxOperationMessageBytes {
				return fmt.Errorf("%w: %s carries a %d-byte diagnostic %s, over the %d-byte bound",
					ErrInvalidRecord, what, len(text.value), text.field, MaxOperationMessageBytes)
			}
		}
	}
	return nil
}

// jsonFieldIsObject reports whether a raw field carries a JSON object: present,
// not the literal null, and an object. The epoch's shape is the probe path's
// own (§10), so this checks the outer form only.
func jsonFieldIsObject(raw json.RawMessage) bool {
	return !jsonFieldIsNull(raw) && json.Unmarshal(raw, &map[string]json.RawMessage{}) == nil
}

// jsonFieldIsNull reports whether a raw field is the JSON literal null. An
// omitted field is empty raw bytes, which is a different thing: absent means
// absent, and present-null is a value no writer of this store emits.
func jsonFieldIsNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// cloneRecord copies a record deeply enough that a caller holding the returned
// value cannot reach into the store's in-memory record.
func cloneRecord(record Record) Record {
	out := record
	if record.FencingEpoch != nil {
		out.FencingEpoch = append(json.RawMessage(nil), record.FencingEpoch...)
	}
	if record.Progress != nil {
		out.Progress = append([]ProgressEntry(nil), record.Progress...)
	}
	if record.Result != nil {
		out.Result = cloneResult(record.Result)
	}
	out.Provision = cloneProvisionReport(record.Provision)
	return out
}

// validateProvisionReport checks one provision report against the store's
// schema: every item names a category and action from the closed wire
// vocabularies, every item string is valid UTF-8 (encoding/json would replace
// invalid bytes on the way out and a reload would change what the store
// accepted), every aggregate count is non-negative, and the marshaled report
// stays under MaxProvisionReportBytes.
func validateProvisionReport(recordID string, report *appwire.ProvisionReport) error {
	for _, count := range []struct {
		value int
		field string
	}{
		{report.Added, "added"},
		{report.Updated, "updated"},
		{report.Unchanged, "unchanged"},
		{report.Skipped, "skipped"},
		{report.Failed, "failed"},
		{report.ActionNeeded, "actionNeeded"},
	} {
		if count.value < 0 {
			return fmt.Errorf("%w: record %q carries a negative provision %s count",
				ErrInvalidRecord, recordID, count.field)
		}
	}
	for _, item := range report.Items {
		if !item.Category.Valid() {
			return fmt.Errorf("%w: record %q provision item %q carries category %q",
				ErrInvalidRecord, recordID, item.ID, item.Category)
		}
		if !item.Action.Valid() {
			return fmt.Errorf("%w: record %q provision item %q carries action %q",
				ErrInvalidRecord, recordID, item.ID, item.Action)
		}
		for _, text := range []struct {
			value string
			field string
		}{
			{item.ID, "id"},
			{item.Label, "label"},
			{item.Reason, "reason"},
			{item.InstanceName, "instance name"},
		} {
			if !utf8.ValidString(text.value) {
				return fmt.Errorf("%w: record %q provision item %q carries a %s that is not valid UTF-8",
					ErrInvalidRecord, recordID, item.ID, text.field)
			}
		}
	}
	if size := provisionReportSize(report); size > MaxProvisionReportBytes {
		return fmt.Errorf("%w: record %q carries a %d-byte provision report, over the %d-byte bound",
			ErrInvalidRecord, recordID, size, MaxProvisionReportBytes)
	}
	return nil
}

// provisionReportSize is the report's marshaled byte length. A struct of
// integers and strings cannot fail to marshal, so an error would mean the
// report is not a value this store can write; report it as over the bound.
func provisionReportSize(report *appwire.ProvisionReport) int {
	raw, err := json.Marshal(report)
	if err != nil {
		return MaxProvisionReportBytes + 1
	}
	return len(raw)
}

// BoundProvisionReport returns a copy of report that fits
// MaxProvisionReportBytes. The aggregate counts always describe every item the
// caller supplied, even when the item list is trimmed, so a long run's report
// still answers how much work happened. When the report is over the bound the
// item list keeps the largest prefix of a stable priority order — failed,
// action-needed, skipped, added/updated, unchanged — so the items an operator
// most needs survive longest. Invalid UTF-8 is repaired and items carrying a
// category or action outside the wire vocabulary are dropped, because the
// store must be able to load back exactly what it accepted.
func BoundProvisionReport(report appwire.ProvisionReport) appwire.ProvisionReport {
	var out appwire.ProvisionReport
	valid := make([]appwire.ProvisionItemResult, 0, len(report.Items))
	for _, item := range report.Items {
		if !item.Category.Valid() || !item.Action.Valid() {
			continue
		}
		item.ID = strings.ToValidUTF8(item.ID, "\uFFFD")
		item.Label = strings.ToValidUTF8(item.Label, "\uFFFD")
		item.Reason = strings.ToValidUTF8(item.Reason, "\uFFFD")
		item.InstanceName = strings.ToValidUTF8(item.InstanceName, "\uFFFD")
		valid = append(valid, item)
		switch item.Action {
		case appwire.ProvisionResultAdded:
			out.Added++
		case appwire.ProvisionResultUpdated:
			out.Updated++
		case appwire.ProvisionResultUnchanged:
			out.Unchanged++
		case appwire.ProvisionResultSkipped:
			out.Skipped++
		case appwire.ProvisionResultFailed:
			out.Failed++
		case appwire.ProvisionResultActionNeeded:
			out.ActionNeeded++
		}
	}
	out.Items = valid
	if provisionReportSize(&out) <= MaxProvisionReportBytes {
		out.ItemsTruncated = false
		return out
	}

	ranked := make([]appwire.ProvisionItemResult, 0, len(valid))
	for priority := 0; priority <= 4; priority++ {
		for _, item := range valid {
			if provisionActionRank(item.Action) == priority {
				ranked = append(ranked, item)
			}
		}
	}
	out.ItemsTruncated = true
	out.Items = ranked
	if provisionReportSize(&out) <= MaxProvisionReportBytes {
		// The truncation marker fits in the remaining headroom: keep every item.
		out.ItemsTruncated = false
		return out
	}
	// The marshaled size grows with the prefix length, so the first prefix
	// that is too large names the largest prefix that still fits, one item
	// earlier.
	n := sort.Search(len(ranked), func(length int) bool {
		out.Items = ranked[:length]
		return provisionReportSize(&out) > MaxProvisionReportBytes
	})
	if n > 0 {
		n--
	}
	out.Items = append([]appwire.ProvisionItemResult(nil), ranked[:n]...)
	return out
}

// provisionActionRank orders item actions by how much an operator reading a
// trimmed report needs them.
func provisionActionRank(action appwire.ProvisionResultAction) int {
	switch action {
	case appwire.ProvisionResultFailed:
		return 0
	case appwire.ProvisionResultActionNeeded:
		return 1
	case appwire.ProvisionResultSkipped:
		return 2
	case appwire.ProvisionResultAdded, appwire.ProvisionResultUpdated:
		return 3
	default:
		return 4
	}
}

// cloneProvisionReport copies a report and its item slice so a caller holding
// one cannot reach into store memory.
func cloneProvisionReport(report *appwire.ProvisionReport) *appwire.ProvisionReport {
	if report == nil {
		return nil
	}
	copied := *report
	copied.Items = append([]appwire.ProvisionItemResult(nil), report.Items...)
	return &copied
}
