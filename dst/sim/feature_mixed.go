//go:build dst

package sim

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/dst/kernel"
)

// novelty is something that servers offer since some version. One without it
// does not name the feature when a connection opens, and has never heard of
// the methods. The code of older versions is not at hand, but this is all that
// the other side sees of it.
type novelty struct {
	feature string
	methods []string
	hub     bool // only hubs have it
}

var novelties = map[string]novelty{
	"history":  {methods: []string{"evener/thread/history/read", "evener/thread/history/turns/list"}},
	"outline":  {feature: "historyOutlineV1", methods: []string{"evener/thread/history/items/fetch"}},
	"status":   {feature: "mutationStatusV1", methods: []string{"evener/mutation/status"}},
	"files":    {feature: "fileInput"},
	"seen":     {methods: []string{"evener/session/seen/set"}, hub: true},
	"sort":     {feature: "navigationProjectSort", hub: true},
	"creation": {feature: "threadStartIdempotency", hub: true},
}

// mixed: programs of different versions work together. A hub that was replaced
// finds daemons that go on running as they were, and phones update themselves
// long before anybody updates the hub.
var _ = Register(&Feature{
	Name: "mixed",
	Settings: func(g *generator) string {
		r := g.r
		older := func(on string) {
			var lacks []string
			for _, name := range []string{"history", "outline", "status", "files", "seen", "sort", "creation"} {
				n := novelties[name]
				if n.hub && on == "daemon" || !r.one(60) {
					continue
				}
				if name == "history" { // outlines came with it
					lacks = append(lacks, "outline")
				}
				if !slices.Contains(lacks, name) {
					lacks = append(lacks, name)
				}
			}
			if lacks != nil {
				g.p.Steps = append(g.p.Steps, Step{Do: "version", On: on, Text: strings.Join(lacks, " ")})
			}
		}
		which := r.n(3)
		if which != 1 {
			older("daemon")
		}
		if which != 0 {
			older("hub")
		}
		if g.p.uses("machine") && r.one(60) {
			older("far-hub")
		}
		return ""
	},
	Fault: []Move{
		{60, func(g *generator, _ int) (Step, bool) {
			return Step{Do: "upgrade", For: int64(g.r.in(100, 4000))}, true
		}},
	},
	Setup: func(r *Runner) error {
		r.lacks, r.version = map[string][]string{}, map[*kernel.Proc][]string{}
		for _, s := range r.Plan.Steps {
			if s.Do == "version" {
				r.lacks[s.On] = strings.Fields(s.Text)
			}
		}
		r.W.K.Net.Pass = r.pass
		if far := r.W.Far; far != nil {
			r.W.K.First().Build, far.Build = "1f3a5c7e9b20", "8d6b4a2c0e13"
		}
		return nil
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"version": func(*Runner, *Client, Step) {}, // so from the start
		"upgrade": func(r *Runner, _ *Client, s Step) { // what starts from now on is new
			clear(r.lacks)
			r.disturb("upgrade")
			r.stopHub(s, func(p *kernel.Proc) { r.W.K.Kill(p, "replaced by a newer version") })
		},
	},
})

// lacksOf names what a server is too old for, from its first connection on.
func (r *Runner) lacksOf(p *kernel.Proc) []string {
	kind, _, _ := strings.Cut(p.Label, "[")
	if kind == farHost+":hub" {
		kind = "far-hub"
	}
	if kind != "hub" && kind != "far-hub" {
		if !slices.Contains(p.Argv, "serve") {
			return nil
		}
		kind = "daemon"
	}
	l, known := r.version[p]
	if !known {
		l = r.lacks[kind]
		r.version[p] = l
	}
	return l
}

// pass makes older servers of new ones: it changes what they send and get, in
// place.
func (r *Runner) pass(from, to *kernel.Proc, data []byte) {
	if lacks := r.lacksOf(from); lacks != nil && bytes.Contains(data, []byte(`"features":{`)) && bytes.Contains(data, []byte(`"protocolVersion"`)) {
		for _, name := range lacks {
			if f := novelties[name].feature; f != "" {
				if i := bytes.Index(data, fmt.Appendf(nil, `,%q:true`, f)); i > 0 {
					copy(data[i:], strings.Repeat(" ", len(f)+8))
				}
			}
		}
	}
	lacks := r.lacksOf(to)
	if lacks == nil || len(data) < 6 || data[1]&0x80 == 0 {
		return
	}
	at := 2 // where the mask of the frame begins
	switch data[1] & 0x7f {
	case 126:
		at = 4
	case 127:
		at = 10
	}
	if len(data) < at+4 {
		return
	}
	mask, body := binary.LittleEndian.Uint32(data[at:]), data[at+4:]
	plain := make([]byte, min(len(body), 200))
	for i := range plain {
		plain[i] = body[i] ^ byte(mask>>(8*(i%4)))
	}
	for _, name := range lacks {
		for _, m := range novelties[name].methods {
			if i := bytes.Index(plain, fmt.Appendf(nil, `"method":%q`, m)); i >= 0 {
				body[i+len(`"method":"`)] ^= 'e' ^ 'E' // a method that nobody knows
			}
		}
	}
}
