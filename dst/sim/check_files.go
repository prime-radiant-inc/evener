//go:build dst

package sim

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/crc64"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// ledger follows every record file (*.jsonl) of the installation while the run
// goes on. Such a file only grows: a record that was in it when nobody was
// writing is still there at the end, in the same order.
type ledger struct {
	w     *World
	books map[string]*book
	gone  []string        // files that went with a deleted conversation
	hurt  []string        // records that somebody else has damaged
	taken map[string]bool // what was in them and went with the damage
}

// book is what is known of one record file.
type book struct {
	size  int64    // how much of the file has been read
	lines []uint64 // the records in that part
	whole map[written]bool
	sizes map[int]bool // of the records in whole
}

// written is a record that went to the disk in one piece.
type written struct {
	sum  uint64
	size int
}

var recordTable = crc64.MakeTable(crc64.ECMA)

func sum(line []byte) uint64 { return crc64.Checksum(line, recordTable) }

// wrote notes the records that a program handed to the disk in one piece.
func (l *ledger) wrote(path string, data []byte) {
	if !strings.HasSuffix(path, ".jsonl") {
		return
	}
	b := l.books[path]
	if b == nil {
		b = &book{whole: map[written]bool{}, sizes: map[int]bool{}}
		l.books[path] = b
	}
	for line := range bytes.Lines(data) {
		if n := len(line) - 1; n > 0 && line[n] == '\n' {
			b.whole[written{sum(line[:n]), n}], b.sizes[n] = true, true
		}
	}
}

// forget starts a file over that somebody else has changed.
func (l *ledger) forget(path string) {
	delete(l.books, path)
}

// damaged starts a record over that lost a part of its text.
func (l *ledger) damaged(path string, before, after []byte) {
	l.forget(path)
	if !strings.HasSuffix(path, ".transcript.jsonl") {
		return
	}
	l.hurt = append(l.hurt, path)
	left := map[string]bool{}
	for _, m := range said.FindAll(after, -1) {
		left[string(m)] = true
	}
	for _, m := range said.FindAll(before, -1) {
		if !left[string(m)] {
			l.taken[string(m)] = true
		}
	}
}

// dropped forgets the files that went with a deleted conversation, but not
// those of the conversations that are left.
func (l *ledger) dropped(left []string) {
	for path := range l.books {
		if _, err := os.Stat(path); os.IsNotExist(err) && !slices.ContainsFunc(left, func(id string) bool { return strings.Contains(path, id) }) {
			delete(l.books, path)
			l.gone = append(l.gone, path)
		}
	}
}

// unsynced is how long a daemon may leave the ordinary records of a transcript
// to the page cache (transcript.Writer.SyncInterval).
const unsynced = time.Second

// tookBack notes a power cut: the disk of the machine took back records that
// nobody had synced. A daemon that died before syncs nothing any more, so for
// its conversation the time counts from its death.
func (r *Runner) tookBack(m *kernel.Machine) {
	l := &r.files
	maps.DeleteFunc(l.w.Recorded, func(_ string, s Shown) bool { return l.w.Now()-s.At < unsynced })
	for _, c := range r.chats() {
		if c.fell != 0 && c.Daemon.On == m && !r.signedIn(c.Daemon) {
			c.fell = 0
		}
		if c.ID == "" || !strings.HasPrefix(c.File, m.Root+"/") {
			continue
		}
		var died time.Duration
		for _, d := range r.Ends {
			if d.Session == c.ID && d.Why == "died" {
				died = time.Duration(d.At) * time.Microsecond
			}
		}
		if died == 0 {
			continue
		}
		r.Ends = append(r.Ends, End{c.ID, died.Microseconds(), "unsynced", c, ""})
		maps.DeleteFunc(l.w.Recorded, func(_ string, s Shown) bool { return s.In == c.ID && (died-s.At).Abs() < unsynced })
	}
	for path, b := range l.books {
		if strings.HasPrefix(path, m.Root) {
			b.size, b.lines = 0, nil
		}
	}
}

// restful is how long a file must have been left alone before its records
// count as saved. A writer that fails takes its record back at once.
const restful = 5 * time.Second

// look reads what the files at rest have gained.
func (l *ledger) look() {
	for path, b := range l.books {
		st, err := os.Stat(path)
		if err != nil || st.Size() <= b.size || time.Since(st.ModTime()) < restful {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		data := make([]byte, st.Size()-b.size)
		n, _ := f.ReadAt(data, b.size)
		f.Close()
		for line := range bytes.Lines(data[:n]) {
			if line[len(line)-1] != '\n' {
				break
			}
			b.size += int64(len(line))
			b.lines = append(b.lines, sum(line[:len(line)-1]))
		}
	}
}

// numbered holds the sequence numbers of a record.
type numbered struct {
	Kind   string `json:"kind"`
	Seq    *int   `json:"seq"`
	Events []struct {
		Seq *int `json:"seq"`
	} `json:"events"`
}

// check compares the files with what they once held and with what clients were
// told is in them, and reads every record. A power cut can take what clients
// were told of the turn that was going on.
func (l *ledger) check(r *Runner) {
	have := map[string]bool{}
	for _, path := range slices.Sorted(maps.Keys(l.books)) {
		b, name := l.books[path], l.w.K.Short(path)
		data, err := os.ReadFile(path)
		if err != nil {
			if len(b.lines) > 0 {
				l.w.fault("lost", fmt.Sprintf("%s with %d records is gone", name, len(b.lines)))
			}
			continue
		}
		l.compare(name, b, data)
		l.read(name, b, data)
		if strings.HasSuffix(path, ".transcript.jsonl") {
			for _, m := range said.FindAll(data, -1) {
				have[string(m)] = true
			}
		}
	}
	for _, path := range l.hurt { // no longer compared line by line, but what was left of it must still be there
		data, _ := os.ReadFile(path)
		for _, m := range said.FindAll(data, -1) {
			have[string(m)] = true
		}
	}
	for _, m := range slices.Sorted(maps.Keys(l.w.Recorded)) {
		s := l.w.Recorded[m]
		if l.taken[m] {
			continue
		}
		if deleted := slices.ContainsFunc(l.gone, func(path string) bool { return strings.Contains(path, s.In) }); !have[m] && !deleted && !r.cutInTurn(r.roundOf(s.In, m)) {
			l.w.fault("lost", fmt.Sprintf("%s was told at %.3fs that %s is recorded, but no record holds it", s.By, s.At.Seconds(), m))
		}
	}
}

func (l *ledger) compare(name string, b *book, data []byte) {
	var have []uint64
	for line := range bytes.Lines(data) {
		have = append(have, sum(bytes.TrimSuffix(line, []byte("\n"))))
	}
	missing, first := 0, 0
	for i, x := range b.lines {
		at := slices.Index(have, x)
		if at < 0 {
			if missing++; missing == 1 {
				first = i + 1
			}
			continue
		}
		have = have[at+1:]
	}
	if missing > 0 {
		l.w.fault("lost", fmt.Sprintf("%d of %d saved records are missing from %s, the first is record %d", missing, len(b.lines), name, first))
	}
}

func (l *ledger) read(name string, b *book, data []byte) {
	next, n := -1, 0
	for line := range bytes.Lines(data) {
		n++
		ended := line[len(line)-1] == '\n'
		line = bytes.TrimSuffix(line, []byte("\n"))
		if len(line) == 0 {
			continue
		}
		var x numbered
		if json.Unmarshal(line, &x) != nil {
			switch {
			case b.glued(line):
				l.w.fault("lost", fmt.Sprintf("line %d of %s holds a whole record behind the torn end of another, so nobody can read it: %.200q", n, name, line))
			case ended && !strings.HasSuffix(name, ".log.jsonl"): // the session log keeps a torn end on a line of its own
				l.w.fault("rewritten", fmt.Sprintf("line %d of %s is damaged: %.200q", n, name, line))
			}
			continue
		}
		seqs := []*int{x.Seq}
		for _, e := range x.Events {
			seqs = append(seqs, e.Seq)
		}
		for _, s := range seqs {
			if s == nil {
				continue
			}
			// What the disk refuses keeps its number, so a gap may follow.
			if gap := *s > next && l.w.hadBadDisk(0, l.w.Now()); next >= 0 && *s != next && !gap {
				l.w.fault("order", fmt.Sprintf("record %d follows record %d in line %d of %s", *s, next-1, n, name))
			}
			next = *s + 1
		}
	}
}

// glued reports whether a damaged line ends with a record that was written in
// one piece.
func (b *book) glued(line []byte) bool {
	for i := 1; i < len(line); i++ {
		if size := len(line) - i; line[i] == '{' && b.sizes[size] && b.whole[written{sum(line[i:]), size}] {
			return true
		}
	}
	return false
}

// checkState reads every JSON file that the product keeps. They are replaced
// as a whole, so no crash and no full disk may leave one unreadable.
func (r *Runner) checkState() {
	for _, root := range r.W.roots() {
		_ = filepath.WalkDir(filepath.Join(root, "home"), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".json") || r.isSpoiled(path) {
				return nil
			}
			if text, err := os.ReadFile(path); err == nil && !json.Valid(text) {
				r.W.fault("rewritten", fmt.Sprintf("%s is not readable any more: %d bytes, %.100q", r.W.K.Short(path), len(text), text))
			}
			return nil
		})
	}
}
