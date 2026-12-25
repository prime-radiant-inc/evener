//go:build dst

package sim

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"

	"primeradiant.com/evener/dst/kernel"
)

// Film is a recording of a run for people: what every client showed at every
// moment, which processes were up, what was done to them, and what was on
// disk. A filmed run goes as it does without the film. So nothing is parsed
// before the run is over: the library keeps what it learned of a type in memory
// that the programs of the run share, and they would take other turns.
type Film struct {
	Seed     uint64      `json:"seed"`
	Trace    string      `json:"trace"`
	End      int64       `json:"end"` // microseconds
	Lanes    []Lane      `json:"lanes"`
	Events   []FilmEvent `json:"events"`
	Frames   []Frame     `json:"frames"`
	Disk     []DiskLine  `json:"disk"`
	Problems []Problem   `json:"problems"`
	Plan     Plan        `json:"plan"`
	last     map[string][]byte
	lane     map[string]int
	written  []addition
}

// Lane is a process or client and when it was up.
type Lane struct {
	Name  string     `json:"name"`
	Kind  string     `json:"kind"`
	Spans [][2]int64 `json:"spans"` // an open span ends at -1
}

// FilmEvent is something that happened.
type FilmEvent struct {
	At   int64  `json:"at"`
	Who  string `json:"who"`
	What string `json:"what"`
	Kind string `json:"kind"`
}

// Frame is what a client shows from At on.
type Frame struct {
	At     int64           `json:"at"`
	Client string          `json:"client"`
	View   json.RawMessage `json:"view"`
}

// DiskLine is one line of a saved conversation.
type DiskLine struct {
	At   int64  `json:"at"`
	Chat int    `json:"chat"`
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// addition is what a program added to a file.
type addition struct {
	at   int64
	path string
	data []byte
}

func newFilm(p Plan) *Film {
	return &Film{Seed: p.Seed, Plan: p, last: map[string][]byte{}, lane: map[string]int{}}
}

func (f *Film) up(at int64, name, kind string) {
	i, ok := f.lane[name]
	if !ok {
		i = len(f.Lanes)
		f.lane[name] = i
		f.Lanes = append(f.Lanes, Lane{Name: name, Kind: kind})
	}
	f.Lanes[i].Spans = append(f.Lanes[i].Spans, [2]int64{at, -1})
}

func (f *Film) down(at int64, name string) {
	if i, ok := f.lane[name]; ok {
		s := f.Lanes[i].Spans
		if len(s) > 0 && s[len(s)-1][1] < 0 {
			s[len(s)-1][1] = at
		}
	}
}

// film records r while it runs.
func (r *Runner) film(f *Film) {
	w := r.W
	name := func(p *kernel.Proc) (string, string) {
		if p.Label == "hub" || p.Label == "provider" {
			return p.Label, p.Label
		}
		for _, c := range r.Plan.Clients {
			if c.ID == p.Label {
				return c.ID, "client"
			}
		}
		if len(p.Argv) > 1 && p.Argv[1] == "serve" {
			return p.Label, "daemon"
		}
		return "", ""
	}
	w.K.Trace.OnNote = func(at int64, who, kind, detail string) {
		switch kind {
		case "uncaught", "ran", "asked", "PROBLEM", "step", "sent", "act", "settle":
			f.Events = append(f.Events, FilmEvent{at, who, detail, kind})
		}
	}
	w.K.OnSpawn = func(p *kernel.Proc) {
		if n, kind := name(p); n != "" {
			f.up(w.Now().Microseconds(), n, kind)
		}
	}
	exit := w.K.OnExit
	w.K.OnExit = func(p *kernel.Proc) {
		if n, _ := name(p); n != "" {
			f.down(w.Now().Microseconds(), n)
			f.Events = append(f.Events, FilmEvent{w.Now().Microseconds(), n, p.Why, "end"})
		}
		if exit != nil {
			exit(p)
		}
	}
	write := w.K.Trace.OnWrite
	w.K.Trace.OnWrite = func(p *kernel.Proc, path string, data []byte) {
		if write != nil {
			write(p, path, data)
		}
		if strings.HasSuffix(path, ".transcript.jsonl") {
			f.written = append(f.written, addition{w.Now().Microseconds(), path, bytes.Clone(data)})
		}
	}
	look := w.OnStill
	w.OnStill = func() {
		if look != nil {
			look()
		}
		for _, c := range w.Clients {
			if !c.changed {
				continue
			}
			c.changed = false
			var v json.RawMessage
			if c.Running() {
				v = c.View()
				c.changed = false
			}
			if bytes.Equal(f.last[c.ID], v) {
				continue
			}
			f.last[c.ID] = append([]byte(nil), v...)
			f.Frames = append(f.Frames, Frame{w.Now().Microseconds(), c.ID, append(json.RawMessage(nil), v...)})
		}
	}
}

// read makes the lines on disk of what was added to the transcripts.
func (f *Film) read(r *Runner) {
	for _, x := range f.written {
		m := transcriptFile.FindStringSubmatch(x.path)
		if m == nil {
			continue
		}
		chat := 0
		for _, c := range r.Chats {
			if c.ID == m[1] {
				chat = c.Slot
			}
		}
		if chat == 0 {
			continue
		}
		for _, line := range bytes.Split(x.data, []byte("\n")) {
			if e, ok := parseEntry(line); ok {
				text := e.Text
				for _, c := range e.Calls {
					if c.Result {
						text += " result of " + c.ID + ": " + c.Text
					} else {
						text += " calls " + c.Name + " (" + c.ID + ")"
					}
				}
				if len(text) > 300 {
					text = text[:300]
				}
				f.Disk = append(f.Disk, DiskLine{x.at, chat, e.Kind, strings.TrimSpace(text)})
			}
		}
	}
}

func (f *Film) write(file string, r *Runner, trace string) error {
	f.End = r.W.Now().Microseconds()
	f.Trace = trace
	f.read(r)
	f.Problems = r.W.Problems
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return os.WriteFile(file, b, 0o644)
}
