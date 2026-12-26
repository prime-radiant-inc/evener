//go:build dst

package kernel

import (
	"fmt"
	"simrt"
	"time"
)

// Event is one line of a run's history.
type Event struct {
	At     int64  `json:"at"` // microseconds since the run began
	Who    string `json:"who"`
	Kind   string `json:"kind"`
	Detail string `json:"detail,omitempty"`
	Peer   string `json:"peer,omitempty"`
	Conn   int    `json:"conn,omitempty"`
	N      int    `json:"n,omitempty"`
}

// Trace records what happened. Nothing is kept unless On is set; the hash
// covers every event either way, so two runs can be compared cheaply.
type Trace struct {
	k      *Kernel
	On     bool
	Echo   bool
	Start  time.Time
	Events []Event
	Hash   uint64
	Count  int
	// Payload lets a listener see delivered bytes and written records.
	OnDeliver func(from, to *Proc, conn int, data []byte)
	OnWrite   func(p *Proc, path string, data []byte)
	OnNote    func(at int64, who, kind, detail string)
}

func (t *Trace) record(e Event) {
	t.Count++
	h := (t.Hash ^ uint64(e.At) ^ uint64(e.N)<<40 ^ uint64(e.Conn)<<20) * 0x100000001b3
	for _, s := range []string{e.Who, e.Kind, e.Detail} {
		for i := 0; i < len(s); i++ {
			h = (h ^ uint64(s[i])) * 0x100000001b3
		}
	}
	t.Hash = h
	if t.On {
		t.Events = append(t.Events, e)
	}
	if t.Echo {
		watch(func() { fmt.Printf("%10.3fms %-14s %-8s %s\n", float64(e.At)/1000, e.Who, e.Kind, e.Detail) })
	}
}

// watch runs f as the simulator itself, so that listening to a run takes
// nothing from the random numbers of the process that made the event.
func watch(f func()) {
	node := simrt.Node()
	simrt.SetNode(0)
	defer simrt.SetNode(node)
	f()
}

func (t *Trace) now() int64 { return time.Since(t.Start).Microseconds() }

func label(p *Proc) string {
	if p == nil {
		return "-"
	}
	return p.Label
}

func (t *Trace) add(p *Proc, kind, detail string) {
	t.record(Event{At: t.now(), Who: label(p), Kind: kind, Detail: detail})
}

// Note adds an event from the driver.
func (t *Trace) Note(who, kind, detail string) {
	t.record(Event{At: t.now(), Who: who, Kind: kind, Detail: detail})
	if t.OnNote != nil {
		watch(func() { t.OnNote(t.now(), who, kind, detail) })
	}
}

func (t *Trace) file(p *Proc, op, path string, n int) {
	t.record(Event{At: t.now(), Who: label(p), Kind: op, Detail: t.k.short(path), N: n})
}

func (t *Trace) write(p *Proc, path string, data []byte) {
	t.record(Event{At: t.now(), Who: label(p), Kind: "write", Detail: t.k.short(path), N: len(data)})
	if t.OnWrite != nil {
		watch(func() { t.OnWrite(p, path, data) })
	}
}

func (t *Trace) rename(p *Proc, from, to string) {
	t.record(Event{At: t.now(), Who: label(p), Kind: "rename", Detail: t.k.short(from) + " -> " + t.k.short(to)})
}

func (t *Trace) net(from, to *Proc, kind string, conn int, data []byte) {
	t.record(Event{At: t.now(), Who: label(from), Kind: kind, Peer: label(to), Conn: conn, N: len(data)})
	if kind == "deliver" && t.OnDeliver != nil {
		watch(func() { t.OnDeliver(from, to, conn, data) })
	}
}
