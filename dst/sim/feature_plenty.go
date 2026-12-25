//go:build dst

package sim

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// plenty: the first conversation has more of something than a client loads at
// once, whatever else a plan is about: commands in the background, or things
// that were said and done. Somebody goes down the list or back in the
// conversation, and then everything happens that would have happened anyway.
var plenty = Register(&Feature{Name: "plenty", Asked: true})

// fill gives the first conversation of a finished plan plenty of something.
func (p *Plan) fill(r *rng) {
	i := slices.IndexFunc(p.Steps, func(s Step) bool { return s.Chat == 1 && (s.Do == "start" || s.Do == "send") })
	if i < 0 {
		return
	}
	first := &p.Steps[i]
	marker, rest, _ := strings.Cut(first.Text, " ")
	kind := first.On[:strings.LastIndex(first.On, "-")]
	look := Step{Do: "older", On: first.On, Chat: 1, N: r.in(1, 3)}
	work := fmt.Sprintf("[x%d run 0]", r.in(25, 50))
	if r.one(60) {
		work = fmt.Sprintf("[x%d crowd 10 %d]", r.in(6, 7), r.in(10000, 90000))
		if kind != "ios" {
			look = Step{Do: "visit", On: first.On, Chat: 1, Mode: "overview jobs", N: r.in(1, 3)}
		}
	}
	first.Text = marker + " " + work + " " + rest
	began, wait := first.At, int64(r.in(3000, 9000))
	for j := i + 1; j < len(p.Steps); j++ {
		p.Steps[j].At += wait
	}
	looks := []Step{look}
	looks[0].At = began + wait - int64(r.in(0, 2000))
	if look.Do == "visit" && kind != "web" { // it covers the conversation
		back := Step{At: looks[0].At + int64(r.in(500, 20000)), Do: "open", On: look.On, Chat: 1}
		looks = append(looks, back)
	}
	p.Steps = append(p.Steps, looks...)
	slices.SortStableFunc(p.Steps, func(a, b Step) int { return cmp.Compare(a.At, b.At) })
}
