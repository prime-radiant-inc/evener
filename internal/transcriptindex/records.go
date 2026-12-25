package transcriptindex

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

// Record sizes. Records are fixed-size so a record's slot names its offset,
// and an append can rewrite one in place.
const (
	itemRecordSize   = 148
	turnRecordSize   = 168
	contributorSize  = 32
	contextEntrySize = contributorSize + 12 // contributor + TurnID strRef
	updateRecordSize = 24
)

// recordBufferLimit is how much of a table's or the strings file's content a
// build keeps in memory before it writes records straight through instead. A
// whole production sidecar is a few megabytes (a 510MB transcript indexes to
// about 4MB of records), so the bound only ever binds a table far past
// anything real: it keeps a pathological one from pinning memory. A variable
// only so tests can shrink it.
var recordBufferLimit int64 = 64 << 20

var errCorrupt = errors.New("transcript index is corrupt")

// strRef names bytes in the strings file. Len 0 means absent.
type strRef struct {
	Off uint64
	Len uint32
}

// contributor is one transcript entry that contributes to an item: where its
// line sits, its entry ordinal, and the tool name the whole-file projection
// resolved for the item's call when it projected that entry. Name is absent
// unless the entry is a tool-results entry whose result for the call carried
// no name of its own and the projection knew one.
type contributor struct {
	Offset  int64
	Ordinal uint64
	Length  uint32
	Name    strRef
}

// itemRecord is one projected item. Records are sorted by position.
type itemRecord struct {
	Entry     uint64 // position.Entry: the opener's entry ordinal + 1
	Part      uint32 // position.Item: the opener's content part
	Turn      uint32 // turn summary slot
	Version   uint64 // highest contributing entry ordinal + 1
	Call      strRef // the call id, for an item that merges by call id
	Opener    contributor
	Completer contributor // Length 0 until a later entry contributes
	Middle    strRef      // contributors between opener and completer, encoded
	Flags     uint32
	// ItemIndex is the item's ordinal among its logical turn's items. A turn
	// that a later entry reopens keeps its summary slot, so its fragments are
	// not physically adjacent; the ordinal, not the neighbouring record, says
	// whether items of the same turn come before or after this one.
	ItemIndex uint32
	// Context is the entries whose ToolCallRegistry state (Names/CommRawArgs/
	// LastAssistantText/LastAssistantTurnID) the projection needs before
	// Opener projects the visible item, encoded as a []contextEntry, oldest
	// first. Empty for every item type but a deferred communicate result: a
	// communicate call's assistant entry never projects a visible item (the
	// whole-file projection defers to the paired result), so unlike an
	// ordinary tool call/result pair, the result entry's own Opener contains
	// no in-progress item and reg.CommRawArgs/LastAssistantText must be
	// replayed from elsewhere before it can be reconstructed.
	Context strRef
	// Outline names the item's stripped outline JSON in the outlines file.
	// Zero when no outline was stored (an unreadable item, or a build that
	// predates the file), in which case readers strip the projected item.
	Outline strRef
	// BodyBytes is the outline row's original body length, stored beside the
	// outline so a reader can answer without decoding it.
	BodyBytes uint32
}

// Item record flags.
const (
	// itemUnreadable marks the item standing for an entry that does not
	// decode: the reader projects it without decoding the opener.
	itemUnreadable uint32 = 1 << iota
	// itemIdentity marks an item whose opener entry is new-format. Such an
	// item's display identity stays its opener's across later contributors,
	// which carry only their own per-part ids.
	itemIdentity
	// itemUnpaired marks the message of a communicate call no result answered.
	// Its opener is the first entry of the turn that ended the wait, not an
	// entry of the item's own turn; Call names the call and Context the entries
	// that hold its message.
	itemUnpaired
	// itemCall marks a call its new-format entry announced: it runs until its
	// result, or the end of its turn's run, contributes to it.
	itemCall
)

// contextEntry is one entry a communicate result item's registry replay must
// visit before Opener: the assistant entry's position (reused from
// contributor, though its Name is unused here) plus the logical turn id the
// whole-file projection threaded it under, needed to reproduce
// LastAssistantTurnID exactly.
type contextEntry struct {
	contributor
	TurnID strRef
}

// Turn kinds. A legacy turn is today's adjacency group of legacy entries;
// the others are new-format turns, named by the TurnKind their first entry
// records.
const (
	turnKindLegacy uint32 = iota
	turnKindExecution
	turnKindGap
	turnKindDelivery
	turnKindPrelude
	// turnKindUnreadable holds one entry that does not decode.
	turnKindUnreadable
)

// Turn statuses. Only a new-format execution is ever open.
const (
	statusCompleted uint32 = iota
	statusFailed
	statusInterrupted
	statusOpen
)

// turnRecord summarizes one turn: everything needed to stamp the turn
// without reading its entries, and to apply the turn's next entry.
//
// A legacy turn's status is today's latch: failed once any TURN_FAILURE is in
// it, otherwise interrupted once an interrupted STEERING is in it. A
// new-format execution is open until a TURN_COMPLETION sets its status, and a
// TURN_REOPEN opens it again; every other new-format turn is completed. The
// latest TURN_FAILURE carries the diagnostic of a failed status either way.
//
// The Awaiting fields are the spec's "open round's call records"
// (Incremental use): the opener's offset and length only, never the calls'
// names or arguments, which extension reads back from the entry when its
// TOOL_RESULTS lands, outside any server lock. Memory stays bounded by the
// number of calls, not by their argument size.
type turnRecord struct {
	ID            strRef
	Kind          uint32
	FirstOffset   int64
	FirstOrdinal  uint64
	Status        uint32
	FailureOffset int64
	FailureLength uint32 // 0: no TURN_FAILURE
	CompletedAt   int64  // unix ms, from the latest completion entry; 0 when none
	DurationMS    int64
	HasCompletion bool
	Started       bool     // StartedAt is set
	StartedAt     int64    // unix ms of the first entry with a timestamp
	Usage         [4]int64 // input, output, cache read, total tokens
	// FailedToolCalls is the turn's failing tool results, counted at build time
	// by the shared failure rule (agent/transcript.FailureCounter) as it feeds
	// every entry in file order. It lets a reader derive the session's
	// failed-tool-call total from the records instead of rescanning the
	// transcript. A fold copy contributes nothing, matching the corrected
	// scans.
	FailedToolCalls uint32
	// FailedInexact records that this turn's failure count was computed with a
	// nameless result whose announcing call the build could not resolve, so the
	// count may not match a full scan. It rides in the same record as the count
	// it qualifies, so a crash between flushing the records and publishing meta
	// cannot leave the count authoritative without it.
	FailedInexact   bool
	Model           strRef // the latest entry's model, for cost at egress
	AwaitingOffset  int64  // the latest ASSISTANT entry with tool calls
	AwaitingLength  uint32 // 0: none
	AwaitingOrdinal uint64
	Version         uint64 // highest accounted entry ordinal + 1
	// ItemCount is how many items the turn has recorded, across every fragment.
	ItemCount uint32
}

// Update-log record kinds.
const (
	updatedItem uint32 = iota + 1
	updatedTurn
)

// updateRecord logs one in-place update: the record it changed and the offset
// of the entry that changed it. Records are in append order, so their offsets
// never decrease.
type updateRecord struct {
	Kind   uint32
	Slot   uint64
	Offset int64
}

func encodeUpdateInto(dst []byte, r updateRecord) []byte {
	c := codec{buf: dst}
	c.putU32(r.Kind)
	c.putU32(0)
	c.putU64(r.Slot)
	c.putI64(r.Offset)
	return c.buf
}

func decodeUpdate(buf []byte) updateRecord {
	var r updateRecord
	c := codec{buf: buf}
	c.u32(&r.Kind)
	c.at += 4 // padding
	c.u64(&r.Slot)
	c.i64(&r.Offset)
	return r
}

// codec reads and writes little-endian fields over a fixed buffer.
type codec struct {
	buf []byte
	at  int
}

func (c *codec) u64(v *uint64) {
	*v = binary.LittleEndian.Uint64(c.buf[c.at:])
	c.at += 8
}

func (c *codec) u32(v *uint32) {
	*v = binary.LittleEndian.Uint32(c.buf[c.at:])
	c.at += 4
}

func (c *codec) i64(v *int64) {
	*v = int64(binary.LittleEndian.Uint64(c.buf[c.at:]))
	c.at += 8
}

func (c *codec) putU64(v uint64) {
	binary.LittleEndian.PutUint64(c.buf[c.at:], v)
	c.at += 8
}

func (c *codec) putU32(v uint32) {
	binary.LittleEndian.PutUint32(c.buf[c.at:], v)
	c.at += 4
}

func (c *codec) putI64(v int64) { c.putU64(uint64(v)) }

// bool and putBool keep a u32 slot, so the record layout stays aligned.
func (c *codec) bool(v *bool) {
	var u uint32
	c.u32(&u)
	*v = u != 0
}

func (c *codec) putBool(v bool) {
	var u uint32
	if v {
		u = 1
	}
	c.putU32(u)
}

func (c *codec) ref(r *strRef)   { c.u64(&r.Off); c.u32(&r.Len) }
func (c *codec) putRef(r strRef) { c.putU64(r.Off); c.putU32(r.Len) }

func (c *codec) contributor(v *contributor) {
	c.i64(&v.Offset)
	c.u64(&v.Ordinal)
	c.u32(&v.Length)
	c.ref(&v.Name)
}

func (c *codec) putContributor(v contributor) {
	c.putI64(v.Offset)
	c.putU64(v.Ordinal)
	c.putU32(v.Length)
	c.putRef(v.Name)
}

func encodeItemInto(dst []byte, r itemRecord) []byte {
	c := codec{buf: dst}
	c.putU64(r.Entry)
	c.putU32(r.Part)
	c.putU32(r.Turn)
	c.putU64(r.Version)
	c.putRef(r.Call)
	c.putContributor(r.Opener)
	c.putContributor(r.Completer)
	c.putRef(r.Middle)
	c.putU32(r.Flags)
	c.putU32(r.ItemIndex)
	c.putRef(r.Context)
	c.putRef(r.Outline)
	c.putU32(r.BodyBytes)
	return c.buf
}

func decodeItem(buf []byte) itemRecord {
	var r itemRecord
	c := codec{buf: buf}
	c.u64(&r.Entry)
	c.u32(&r.Part)
	c.u32(&r.Turn)
	c.u64(&r.Version)
	c.ref(&r.Call)
	c.contributor(&r.Opener)
	c.contributor(&r.Completer)
	c.ref(&r.Middle)
	c.u32(&r.Flags)
	c.u32(&r.ItemIndex)
	c.ref(&r.Context)
	c.ref(&r.Outline)
	c.u32(&r.BodyBytes)
	return r
}

func (c *codec) contextEntry(v *contextEntry) {
	c.contributor(&v.contributor)
	c.ref(&v.TurnID)
}

func (c *codec) putContextEntry(v contextEntry) {
	c.putContributor(v.contributor)
	c.putRef(v.TurnID)
}

func encodeContextEntries(list []contextEntry) []byte {
	c := codec{buf: make([]byte, len(list)*contextEntrySize)}
	for _, v := range list {
		c.putContextEntry(v)
	}
	return c.buf
}

func decodeContextEntries(buf []byte) ([]contextEntry, error) {
	if len(buf)%contextEntrySize != 0 {
		return nil, fmt.Errorf("%w: context entry list of %d bytes", errCorrupt, len(buf))
	}
	list := make([]contextEntry, len(buf)/contextEntrySize)
	c := codec{buf: buf}
	for i := range list {
		c.contextEntry(&list[i])
		if list[i].Length == 0 {
			return nil, fmt.Errorf("%w: a blank context entry", errCorrupt)
		}
	}
	return list, nil
}

func encodeTurnInto(dst []byte, r turnRecord) []byte {
	c := codec{buf: dst}
	c.putRef(r.ID)
	c.putU32(r.Kind)
	c.putI64(r.FirstOffset)
	c.putU64(r.FirstOrdinal)
	c.putU32(r.Status)
	c.putI64(r.FailureOffset)
	c.putU32(r.FailureLength)
	c.putI64(r.CompletedAt)
	c.putI64(r.DurationMS)
	c.putBool(r.HasCompletion)
	c.putBool(r.Started)
	c.putI64(r.StartedAt)
	for _, v := range r.Usage {
		c.putI64(v)
	}
	c.putU32(r.FailedToolCalls)
	c.putBool(r.FailedInexact)
	c.putRef(r.Model)
	c.putI64(r.AwaitingOffset)
	c.putU32(r.AwaitingLength)
	c.putU64(r.AwaitingOrdinal)
	c.putU64(r.Version)
	c.putU32(r.ItemCount)
	return c.buf
}

func decodeTurn(buf []byte) turnRecord {
	var r turnRecord
	c := codec{buf: buf}
	c.ref(&r.ID)
	c.u32(&r.Kind)
	c.i64(&r.FirstOffset)
	c.u64(&r.FirstOrdinal)
	c.u32(&r.Status)
	c.i64(&r.FailureOffset)
	c.u32(&r.FailureLength)
	c.i64(&r.CompletedAt)
	c.i64(&r.DurationMS)
	c.bool(&r.HasCompletion)
	c.bool(&r.Started)
	c.i64(&r.StartedAt)
	for i := range r.Usage {
		c.i64(&r.Usage[i])
	}
	c.u32(&r.FailedToolCalls)
	c.bool(&r.FailedInexact)
	c.ref(&r.Model)
	c.i64(&r.AwaitingOffset)
	c.u32(&r.AwaitingLength)
	c.u64(&r.AwaitingOrdinal)
	c.u64(&r.Version)
	c.u32(&r.ItemCount)
	return r
}

func encodeContributors(list []contributor) []byte {
	c := codec{buf: make([]byte, len(list)*contributorSize)}
	for _, v := range list {
		c.putContributor(v)
	}
	return c.buf
}

func decodeContributors(buf []byte) ([]contributor, error) {
	if len(buf)%contributorSize != 0 {
		return nil, fmt.Errorf("%w: contributor list of %d bytes", errCorrupt, len(buf))
	}
	list := make([]contributor, len(buf)/contributorSize)
	c := codec{buf: buf}
	for i := range list {
		c.contributor(&list[i])
		if list[i].Length == 0 {
			return nil, fmt.Errorf("%w: a blank contributor", errCorrupt)
		}
	}
	return list, nil
}

// recordFile is the slice of *os.File the record stores run on, so a test
// can wrap the file and count the bytes a flush writes.
type recordFile interface {
	ReadAt(p []byte, off int64) (int, error)
	WriteAt(p []byte, off int64) (int, error)
	Stat() (os.FileInfo, error)
	Truncate(size int64) error
	Sync() error
	Close() error
}

// table is a file of fixed-size records.
//
// While buffering (buf non-nil), the file's whole content lives in buf: reads
// and writes go through memory, and flush writes the content back at the
// commit points where the meta that counts it is about to publish. The update
// log never buffers: its rows are the crash evidence a recovery reads from
// disk, so they must land as they are written, before any record they announce.
// A table whose content outgrows recordBufferLimit stops buffering and writes
// through, exactly as an unbuffered one — taking the strings its records name
// out of buffering with it (onWriteThrough), so no record can land naming a
// string that is still only buffered.
type table struct {
	file recordFile
	size int64 // record size
	n    uint64
	// epoch increments on every record appended or rewritten. A memo of
	// anything derived from these records keys on it, because a record's slot
	// and the table's count both stay put while its contents change: stampTurn
	// rewrites a turn's own slot as that turn's later entries arrive, so n
	// alone cannot tell a reader whether what it summed is still what is there.
	epoch uint64
	buf   []byte // nil: reads and writes go straight to the file
	// flushed is how much of buf the file already holds, as a floor an
	// in-place write below it lowers to its own offset: a flush writes only
	// from there — the appended tail plus any in-place rewrites above the
	// floor — so a live extension that touches the record it keeps open,
	// its turn, at the table's end, still commits a tail rather than the
	// whole file. Valid only while buf != nil.
	flushed int64
	// onWriteThrough runs when the table stops buffering, before its own
	// buffered records flush: the strings those records name must stop
	// buffering first (see Index.stopBufferingStrings). Nil on the update
	// log, which never buffers.
	onWriteThrough func() error
	// blank reports whether a record lacks what every written one starts with.
	// A power cut can leave zeros where the file counts records.
	blank func(record []byte) bool
}

func (t *table) read(slot uint64, count int) ([]byte, error) {
	// Reject by subtraction — an additive slot+count check wraps around
	// MaxUint64 and lets a corrupt slot through to the slice below, panicking
	// the buffered read at a negative offset where the unbuffered ReadAt
	// answered an error — and a negative count before make can see it.
	if count < 0 || slot > t.n || uint64(count) > t.n-slot {
		return nil, fmt.Errorf("%w: records %d..%d past %d", errCorrupt, slot, slot+uint64(count), t.n)
	}
	buf := make([]byte, int64(count)*t.size)
	if t.buf != nil {
		copy(buf, t.buf[int64(slot)*t.size:])
	} else if _, err := t.file.ReadAt(buf, int64(slot)*t.size); err != nil {
		return nil, fmt.Errorf("%w: read records: %w", errCorrupt, err)
	}
	if t.blank == nil {
		return buf, nil
	}
	for record := range slices.Chunk(buf, int(t.size)) {
		if t.blank(record) {
			return nil, fmt.Errorf("%w: a blank record in %d..%d", errCorrupt, slot, slot+uint64(count))
		}
	}
	return buf, nil
}

func (t *table) write(slot uint64, record []byte) error {
	// Every record change passes through here, including the in-place rewrite
	// of a turn's own slot, so this is the one place a derived memo has to learn
	// that what it summed may have changed.
	t.epoch++
	if t.buf != nil {
		if err := t.buffer(slot); err != nil {
			return err
		}
		// nil now means buffer stopped at the limit: fall through and write
		// straight to the file.
		if t.buf != nil {
			off := int64(slot) * t.size
			if off < t.flushed {
				t.flushed = off
			}
			copy(t.buf[off:], record)
			return nil
		}
	}
	if _, err := t.file.WriteAt(record, int64(slot)*t.size); err != nil {
		return fmt.Errorf("write index record: %w", err)
	}
	return nil
}

// buffer makes buf cover the record at slot, growing it as appends need. A
// table past recordBufferLimit flushes what buffered and stops buffering,
// taking the strings its records name with it first.
func (t *table) buffer(slot uint64) error {
	end := (int64(slot) + 1) * t.size
	if end <= int64(len(t.buf)) {
		return nil
	}
	if end > recordBufferLimit && t.file != nil {
		if t.onWriteThrough != nil {
			if err := t.onWriteThrough(); err != nil {
				return err
			}
		}
		if err := t.flush(); err != nil {
			return err
		}
		t.buf = nil
		t.flushed = 0
		return nil
	}
	// Writes arrive one record at a time, so the shortfall here is a single
	// record: appending exactly that hands the growth factor to the runtime,
	// which grows a large slice by about a quarter of itself, so the copies sum
	// to several times the content and a cold rebuild pays them for every record
	// it writes. Grow to twice the current capacity in one allocation instead
	// (bounded by what the table may buffer, never short of end), which sums to
	// under twice the content.
	if end <= int64(cap(t.buf)) {
		// The capacity is already there, but its bytes past len are not
		// necessarily zeros: truncate shortens the buffer over records it
		// dropped, so clear the region this growth exposes. Those bytes would
		// otherwise reach the sidecar as records the rebuild never wrote.
		clear(t.buf[len(t.buf):end])
		t.buf = t.buf[:end]
		return nil
	}
	grown := max(end, 2*int64(cap(t.buf)))
	if t.file != nil {
		grown = min(grown, recordBufferLimit)
	}
	buf := make([]byte, end, grown)
	copy(buf, t.buf)
	t.buf = buf
	return nil
}

func (t *table) append(record []byte) (uint64, error) {
	slot := t.n
	if err := t.write(slot, record); err != nil {
		return 0, err
	}
	t.n++
	return slot, nil
}

// blob is the append-only strings file, buffered like a table (see table).
type blob struct {
	file recordFile
	n    uint64
	buf  []byte // nil: reads and writes go straight to the file
	// flushed is how much of buf the file already holds. Valid only while
	// buf != nil. The strings file only ever appends, so a flush never has to
	// rewrite what the file already holds.
	flushed int64
}

func (b *blob) put(data []byte) (strRef, error) {
	if len(data) == 0 {
		return strRef{}, nil
	}
	if err := b.reserve(len(data)); err != nil {
		return strRef{}, err
	}
	ref := strRef{Off: b.n, Len: uint32(len(data))}
	if b.buf != nil {
		b.buf = append(b.buf, data...)
		b.n += uint64(len(data))
		return ref, nil
	}
	if _, err := b.file.WriteAt(data, int64(b.n)); err != nil {
		return strRef{}, fmt.Errorf("write index strings: %w", err)
	}
	b.n += uint64(len(data))
	return ref, nil
}

// Stored text escapes a NUL, so a zero in it is always damage: a page that a
// power cut kept from the disk. Any text can be stored, valid UTF-8 or not.
var (
	escapeText   = strings.NewReplacer("\x00", "\xff0", "\xff", "\xff1")
	unescapeText = strings.NewReplacer("\xff0", "\x00", "\xff1", "\xff")
)

// putString is put for text (see blob.text).
func (b *blob) putString(s string) (strRef, error) {
	s = escapeText.Replace(s)
	if s == "" {
		return strRef{}, nil
	}
	if err := b.reserve(len(s)); err != nil {
		return strRef{}, err
	}
	ref := strRef{Off: b.n, Len: uint32(len(s))}
	if b.buf != nil {
		b.buf = append(b.buf, s...)
		b.n += uint64(len(s))
		return ref, nil
	}
	if _, err := b.file.WriteAt([]byte(s), int64(b.n)); err != nil {
		return strRef{}, fmt.Errorf("write index strings: %w", err)
	}
	b.n += uint64(len(s))
	return ref, nil
}

// reserve makes room for one more string of n bytes, flushing and giving up
// on buffering when it would carry the file past the limit.
func (b *blob) reserve(n int) error {
	if b.buf == nil || b.file == nil || b.n+uint64(n) <= uint64(recordBufferLimit) {
		return nil
	}
	if err := b.flush(); err != nil {
		return err
	}
	b.buf = nil
	b.flushed = 0
	return nil
}

func (b *blob) get(ref strRef) ([]byte, error) {
	if ref.Len == 0 {
		return nil, nil
	}
	// Reject by subtraction: an additive check (Off+Len > n) wraps around
	// MaxUint64 and lets a corrupt reference through to the slice below,
	// panicking the buffered read where the unbuffered one answered an
	// error. Off > n first, then Len against what is left, cannot wrap.
	if ref.Off > b.n || uint64(ref.Len) > b.n-ref.Off {
		return nil, fmt.Errorf("%w: string past the strings file", errCorrupt)
	}
	buf := make([]byte, ref.Len)
	if b.buf != nil {
		copy(buf, b.buf[ref.Off:])
		return buf, nil
	}
	if _, err := b.file.ReadAt(buf, int64(ref.Off)); err != nil {
		return nil, fmt.Errorf("%w: read strings: %w", errCorrupt, err)
	}
	return buf, nil
}

// text is the text putString stored at ref. A zero in it is damage.
func (b *blob) text(ref strRef) (string, error) {
	data, err := b.get(ref)
	if err != nil {
		return "", err
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("%w: a blank text in the strings file", errCorrupt)
	}
	return unescapeText.Replace(string(data)), nil
}

// truncate drops the bytes past n: whatever an extension that did not finish
// left past the count.
func (b *blob) truncate(n uint64) error {
	if b.buf != nil {
		b.buf = b.buf[:n]
		b.flushed = min(b.flushed, int64(n))
	} else if err := b.file.Truncate(int64(n)); err != nil {
		return fmt.Errorf("truncate index strings: %w", err)
	}
	b.n = n
	return nil
}

// load starts buffering an open file's content, when it fits the limit.
func (b *blob) load() error {
	info, err := b.file.Stat()
	if err != nil {
		return err
	}
	if info.Size() > recordBufferLimit {
		// Another handle grew the file past what this handle buffers, so
		// the buffered copy and its watermark are stale: reads through buf
		// would serve truncated bytes and a flush would truncate the file
		// down to buf. Stop buffering; reads and writes go to the file.
		b.buf = nil
		b.flushed = 0
		return nil
	}
	b.buf = make([]byte, info.Size())
	if _, err := b.file.ReadAt(b.buf, 0); err != nil {
		b.buf = nil
		return err
	}
	// The buffer mirrors the file it just read: everything is current.
	b.flushed = int64(len(b.buf))
	return nil
}

// flush writes buffered strings back to the file. Only the appended tail is
// written — the strings file never rewrites in place, so what the file
// already holds is current — and, as table.flush's, the truncate always runs.
func (b *blob) flush() error {
	if b.buf == nil {
		return nil
	}
	if b.flushed < int64(len(b.buf)) {
		if _, err := b.file.WriteAt(b.buf[b.flushed:], b.flushed); err != nil {
			return fmt.Errorf("write index strings: %w", err)
		}
	}
	if err := b.file.Truncate(int64(len(b.buf))); err != nil {
		return fmt.Errorf("truncate index strings: %w", err)
	}
	b.flushed = int64(len(b.buf))
	return nil
}

// available is how many whole records the file holds, counted or not.
func (t *table) available() (uint64, error) {
	info, err := t.file.Stat()
	if err != nil {
		return 0, err
	}
	return uint64(info.Size() / t.size), nil
}

// truncate drops records past n: whatever an extension that did not finish
// left past the counts.
func (t *table) truncate(n uint64) error {
	if t.buf != nil {
		t.buf = t.buf[:int64(n)*t.size]
		t.flushed = min(t.flushed, int64(n)*t.size)
		t.n = n
		return nil
	}
	if err := t.file.Truncate(int64(n) * t.size); err != nil {
		return fmt.Errorf("truncate index records: %w", err)
	}
	t.n = n
	return nil
}

// load starts buffering an open table's records, like blob.load.
func (t *table) load() error {
	info, err := t.file.Stat()
	if err != nil {
		return err
	}
	if info.Size() > recordBufferLimit {
		// As blob.load: the buffered copy is stale, so stop buffering.
		t.buf = nil
		t.flushed = 0
		return nil
	}
	t.buf = make([]byte, info.Size())
	if _, err := t.file.ReadAt(t.buf, 0); err != nil {
		t.buf = nil
		return err
	}
	// The buffer mirrors the file it just read: everything is current.
	t.flushed = int64(len(t.buf))
	return nil
}

// flush writes buffered records back to the file, at the commit points where
// the meta that counts them is about to publish. Only what the file does not
// already hold — the appended records, plus any in-place rewrites above the
// watermark floor — is written: a live writer commits one flush per
// extension, and rewriting the whole table every time would amplify a few
// appended records into megabytes of writes. The truncate always runs, so a
// shrink reaches the file and rows past the counts never survive a restart.
func (t *table) flush() error {
	if t.buf == nil {
		return nil
	}
	from := t.flushed
	if from < int64(len(t.buf)) {
		if _, err := t.file.WriteAt(t.buf[from:], from); err != nil {
			return fmt.Errorf("write index records: %w", err)
		}
	}
	if err := t.file.Truncate(int64(len(t.buf))); err != nil {
		return fmt.Errorf("truncate index records: %w", err)
	}
	t.flushed = int64(len(t.buf))
	return nil
}

// search returns the first slot whose record before rejects, as sort.Search
// does, reading one record per probe. before must hold for a prefix of the
// table and fail for the rest.
func (t *table) search(before func(record []byte) bool) (uint64, error) {
	lo, hi := uint64(0), t.n
	for lo < hi {
		mid := lo + (hi-lo)/2
		buf, err := t.read(mid, 1)
		if err != nil {
			return 0, err
		}
		if before(buf) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, nil
}
