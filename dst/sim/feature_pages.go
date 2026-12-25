//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// pages: people open a page of the app beside a conversation or in its place
// and leave it open while things happen. It must go on saying what is true.
var _ = Register(&Feature{
	Name: "pages",
	User: []Move{
		{30, func(g *generator, c int) (Step, bool) { return g.visit(c) }},
	},
	Fault: []Move{
		{40, func(g *generator, c int) (Step, bool) { // the page is what the person looks at when it happens
			s, ok := g.visit(c)
			if !ok {
				return s, false
			}
			g.add(s)
			g.at += int64(g.r.in(0, 4000))
			id := s.On
			switch g.r.n(4) {
			case 0:
				return Step{Do: "kill", On: "hub", For: g.hold()}, true
			case 1:
				return Step{Do: "cut", On: id, Mode: g.r.pick("reset", "silent"), For: g.hold()}, true
			case 2:
				return Step{Do: "hide", On: id, Mode: g.r.pick("hidden", "frozen", "offline"), For: g.hold()}, true
			}
			return Step{Do: "stall", On: id, For: g.hold()}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"visit": func(r *Runner, c *Client, s Step) {
			// A visit that something else cut short left the page folded.
			done := func(taken bool, _ string) {
				if taken {
					r.more[c] = unfolded{s.N, c.Boot, r.onScreen(c, 0)}
				}
			}
			r.more[c] = unfolded{}
			if taken, _ := r.actThen(c, map[string]any{"do": "visit", "page": s.Mode, "more": s.N}, done); taken {
				done(true, "")
			}
		},
	},
})

// unfolded is how much of a page somebody unfolded, and in which start of the
// client. A page beside a conversation follows the client to the next one, whose
// rows nobody has unfolded.
type unfolded struct{ n, boot, chat int }

// pagesOf are the pages people look at, those of a conversation first.
var pagesOf = map[string][2][]string{
	"web": {
		{"overview about", "overview links", "overview agents", "overview agents", "overview jobs", "overview jobs", "overview watches", "overview tasks", "session notes"},
		{"schedules", "settings hub", "settings hosts", "settings credentials", "settings credentials", "settings agents", "settings external-harnesses", "settings agents-md",
			"settings launch-evener", "settings plugins-manager", "settings skills", "settings mcp"},
	},
	"expo": {
		{"overview agents", "overview agents", "overview jobs", "overview jobs", "overview tasks", "overview files", "overview notes and links", "overview session info"},
		{"sessions", "settings hub", "settings hosts", "settings providers", "settings plugins", "settings launch defaults", "settings hub settings"},
	},
}

func (g *generator) visit(c int) (Step, bool) {
	r, p := g.r, g.p.Clients[c]
	pages, ok := pagesOf[p.Kind]
	if !ok {
		return Step{}, false
	}
	of := 0
	if g.open[c] == 0 || r.one(35) {
		of = 1
	}
	s := Step{Do: "visit", On: p.ID, Chat: g.open[c], Mode: r.pick(pages[of]...)}
	if of == 0 && r.one(50) {
		s.N = r.in(1, 3)
	}
	if of == 1 || p.Kind != "web" { // it covers the conversation
		g.open[c] = 0
	}
	return s, true
}

// checkPages compares each page that stands open with the same page opened a
// moment ago by a client that was never used, with as much of it unfolded.
func (r *Runner) checkPages() {
	w := r.W
	for _, c := range slices.Clone(w.Clients) {
		v := c.Look()
		if c.Host.Kind == "ios" || c.ID == freshOf(c) || v == nil || len(v.Pages) == 0 {
			continue
		}
		fresh := r.client(freshOf(c))
		for _, page := range v.Pages {
			chat := r.Chats[r.onScreen(c, 0)]
			if chat != nil {
				r.act(fresh, map[string]any{"do": "open", "session": r.refOf(chat)})
				w.Run(3*time.Second, nil)
			}
			more := r.more[c]
			if more.boot != c.Boot || strings.HasPrefix(page, "overview ") && more.chat != r.onScreen(c, 0) { // a page that is loaded anew comes back folded
				more.n = 0
			}
			r.act(fresh, map[string]any{"do": "visit", "page": page, "more": more.n})
			w.Run(5*time.Second, nil)
			region := "page " + page
			want, own := r.standing(fresh, region), r.standing(c, region)
			if want == nil || own == nil || r.showsWaiting(c, r.onScreen(c, 0), page, own) {
				continue
			}
			old := r.versions.lacked("meters")
			d := diff(shared(want, old), r.impersonal(c, chat, shared(own, old)))
			// What came after the visit stands folded, and so does what ended
			// since a person looked there. All of both pages has to agree.
			if d != "" && (more.n > 0 || folds(c) != folds(fresh)) {
				for _, x := range []*Client{c, fresh} {
					r.act(x, map[string]any{"do": "visit", "page": page, "more": everything})
				}
				w.Run(5*time.Second, nil)
				if want, own = r.standing(fresh, region), r.standing(c, region); want == nil || own == nil {
					continue
				}
				d = diff(shared(want, old), r.impersonal(c, chat, shared(own, old)))
			}
			if d != "" {
				w.K.Trace.Note(fresh.ID, "screen", fmt.Sprintf("%s: %.4000s", region, strings.Join(want, " / ")))
				w.K.Trace.Note(c.ID, "screen", fmt.Sprintf("%s: %.4000s", region, strings.Join(own, " / ")))
				w.fault("disagree", fmt.Sprintf("%s has %q open, and a fresh client says otherwise: %s", c.ID, page, d))
			}
		}
	}
}

// everything unfolds a page as far as it goes.
const everything = 10

// folds reports whether a part of the page that a client shows stands closed.
func folds(c *Client) bool {
	v := c.Look()
	return v != nil && v.Folded
}

// standing reads a page of a client as it stands, without touching it.
func (r *Runner) standing(c *Client, region string) []string {
	if _, why := r.act(c, map[string]any{"do": "survey", "of": []string{region}}); why != "" && why != "pending" {
		return nil
	}
	r.W.Run(time.Second, nil)
	var s map[string][]string
	_ = json.Unmarshal(c.do(map[string]any{"op": "screen"}), &s)
	return s[region]
}

// standsOpen reports whether a region of a survey is a page that a client had
// open, which checkPages compares.
func standsOpen(region string) bool { return strings.HasPrefix(region, "page ") }
