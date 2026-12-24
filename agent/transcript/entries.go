package transcript

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"iter"
	"reflect"
	"slices"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Entries is a transcript's decoded entries in file order. A long session is
// mostly entries a compaction replaced, and a restore scan keeps those in a
// smaller form (see supersededEntry). A nil *Entries is empty.
type Entries struct {
	superseded []supersededEntry
	retained   []Entry
	// end is the file offset the entries were read through, 0 when they were
	// not read from a file.
	end int64
}

// EntriesOf returns entries as they are, sharing the slice.
func EntriesOf(entries []Entry) *Entries { return &Entries{retained: entries} }

// Len is the number of entries.
func (e *Entries) Len() int {
	if e == nil {
		return 0
	}
	return len(e.superseded) + len(e.retained)
}

// At returns entry i. What it points to is shared with every other reader.
func (e *Entries) At(i int) Entry {
	if i < len(e.superseded) {
		return e.superseded[i].entry()
	}
	return e.retained[i-len(e.superseded)]
}

// SetStored records the range entry i was read from. Only an entry no
// compaction replaced has one.
func (e *Entries) SetStored(i int, stored *schema.TurnStored) {
	e.retained[i-len(e.superseded)].Turn.Stored = stored
}

// From yields the entries from index start on, each with its index.
func (e *Entries) From(start int) iter.Seq2[int, Entry] {
	return func(yield func(int, Entry) bool) {
		for i := start; i < e.Len(); i++ {
			if !yield(i, e.At(i)) {
				return
			}
		}
	}
}

// All yields every entry with its index.
func (e *Entries) All() iter.Seq2[int, Entry] { return e.From(0) }

// Backward yields every entry with its index, last first.
func (e *Entries) Backward() iter.Seq2[int, Entry] {
	return func(yield func(int, Entry) bool) {
		for i := e.Len() - 1; i >= 0; i-- {
			if !yield(i, e.At(i)) {
				return
			}
		}
	}
}

// Retained returns the entries no compaction replaced, which is all of them when
// the scan was given nothing to supersede with.
func (e *Entries) Retained() []Entry {
	if e == nil {
		return nil
	}
	return e.retained
}

// End is the file offset the entries were read through: every record before it
// is here, and ReadAppended continues from it.
func (e *Entries) End() int64 {
	if e == nil {
		return 0
	}
	return e.end
}

// ReadAppended adds the complete records of r, which starts at End. It leaves an
// unterminated final line for the next read.
func (e *Entries) ReadAppended(r io.Reader) error {
	reader := bufio.NewReaderSize(r, 64*1024)
	header := e.end == 0
	for {
		line, complete, bytesRead, err := ReadLine(reader, DefaultMaxLineBytes)
		if err != nil {
			return fmt.Errorf("read transcript at %d: %w", e.end, err)
		}
		if !complete {
			return nil
		}
		if line = bytes.TrimSpace(line); len(line) != 0 {
			if header {
				_, err = DecodeHeader(line)
				header = false
			} else {
				var entry Entry
				if entry, err = DecodeEntry(line); err == nil {
					e.retained = append(e.retained, entry)
				}
			}
			if err != nil {
				return fmt.Errorf("parse transcript at %d: %w", e.end, err)
			}
		}
		e.end += bytesRead
	}
}

// supersede passes every retained entry to release and keeps what it leaves in
// the smaller form. The retained slice is reused for the entries that follow.
func (e *Entries) supersede(release func(*Entry)) {
	for i := range e.retained {
		release(&e.retained[i])
		e.superseded = append(e.superseded, takeSupersededEntry(&e.retained[i]))
	}
	clear(e.retained)
	e.retained = e.retained[:0]
}

// trim drops the capacity the retained slice reached before the last supersede.
func (e *Entries) trim() {
	if len(e.superseded) != 0 {
		e.retained = slices.Clone(e.retained)
	}
}

// supersededEntry is an entry a compaction replaced. Nearly all of them are
// assistant and tool-results turns that a restore released down to the facts
// named here, and an Entry is ten times the size of those. rest holds the
// remainder of an entry that has more, and is nil otherwise. Every decoded
// record is of kind "entry", so that is not kept.
type supersededEntry struct {
	seq              int
	machineryFlagged bool
	kind             schema.TurnKind
	format           int
	turnID           string
	provenance       *schema.ConversationOutputProvenance
	role             llm.Role
	rest             *Entry
}

// takeSupersededEntry moves entry into its smaller form, leaving entry with
// whatever that form does not name.
func takeSupersededEntry(entry *Entry) supersededEntry {
	turn := &entry.Turn
	taken := supersededEntry{
		seq: entry.Seq, machineryFlagged: entry.MachineryFlagged,
		kind: turn.Kind, format: turn.Format, turnID: turn.TurnID,
		provenance: turn.ConversationProvenance, role: turn.Message.Role,
	}
	entry.Kind, entry.Seq, entry.MachineryFlagged = "", 0, false
	turn.Kind, turn.Format, turn.TurnID, turn.ConversationProvenance, turn.Message.Role = "", 0, "", nil, ""
	if !reflect.ValueOf(entry).Elem().IsZero() {
		rest := *entry
		taken.rest = &rest
	}
	return taken
}

func (s supersededEntry) entry() Entry {
	var entry Entry
	if s.rest != nil {
		entry = *s.rest
	}
	entry.Kind, entry.Seq, entry.MachineryFlagged = "entry", s.seq, s.machineryFlagged
	turn := &entry.Turn
	turn.Kind, turn.Format, turn.TurnID = s.kind, s.format, s.turnID
	turn.ConversationProvenance, turn.Message.Role = s.provenance, s.role
	return entry
}
