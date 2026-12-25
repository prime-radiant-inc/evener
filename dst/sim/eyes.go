//go:build dst

package sim

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// noticed is how long something wrong has to stay on a screen for a person to
// notice it, jump how long the rows of a list have to be away for it to be seen
// getting shorter and longer again, glance how often somebody looks.
const (
	noticed = time.Second
	jump    = 100 * time.Millisecond
	glance  = 250 * time.Millisecond
	overlap = 5 * time.Second // for how long a message that runs may be shown as waiting too
)

// eyes: somebody looks at every client all along, not only at the end.
var eyes = Register(&Feature{Name: "eyes", Asked: true})

// gaze is what one client has shown since its user opened a conversation.
type gaze struct {
	boot, did int
	at        time.Duration
	moved     time.Duration // when the client first did something after the last look, zero before that
	ref       string
	hub       *kernel.Proc             // the hub of the last look
	afar      map[string]bool          // the sessions of another machine that this hub has yet to hear of again
	shown     map[string]*sighting     // by what identifies it to a person: a message's marker, a tool call, a session in the list
	doubled   map[string]time.Duration // since when an answer has a piece of its text twice; 0 when that was told
	order     []string                 // the messages and calls of the last look, from the top
	asks      []string                 // the calls that asked the person something
	list      map[string]*sighting
	pages     map[string]map[string]*sighting // the rows of the pages that stand open
	lengths   map[string]*length              // how much of each of them was loaded
	away      time.Duration                   // when the client was last seen without its hub
}

// length is how many rows of an open list its user has loaded.
type length struct {
	of         string // the session it belongs to
	acts, most int
	short      time.Duration // since when it shows fewer; zero while it does not
	told       bool
}

// sighting is one thing on a screen. A time is zero while there is nothing wrong.
type sighting struct {
	gone  time.Duration // since when it is missing
	twice time.Duration // since when it is there more than once
	told  bool
	woke  bool // no daemon ran when it was first seen
	with  bool // it is a message that was steered together with others
	still bool // it is a message that runs and is shown as waiting too
	waits bool // it is a message that waited when it was last seen
	died  bool // no daemon ran when it went missing
}

// keepLooking has somebody look at every client all along. What was on a
// screen stays there until its user goes elsewhere or takes it away: it does
// not disappear to come back later, and it is not there twice.
func (r *Runner) keepLooking() {
	r.gazes = map[*Client]*gaze{}
	r.W.OnStill = func() {
		if r.gazes == nil {
			return
		}
		for _, c := range r.W.Clients {
			g := r.gazes[c]
			if g != nil && g.did != c.did && g.moved == 0 {
				g.moved = r.W.Now()
			}
			if !c.Running() || c.Hidden != "visible" || g != nil && (g.boot == c.Boot && g.did == c.did || len(g.pages) == 0 && r.W.Now()-g.at < glance) {
				continue
			}
			if g == nil || g.boot != c.Boot {
				g = &gaze{boot: c.Boot, shown: map[string]*sighting{}, list: map[string]*sighting{}}
				r.gazes[c] = g
			}
			g.at = r.W.Now()
			if v := c.Look(); v != nil {
				r.glanceAt(c, g, v)
			}
			g.did, g.moved = c.did, 0
		}
	}
}

// lookAway forgets what a client showed, since its user goes elsewhere.
func (r *Runner) lookAway(c *Client) {
	if g := r.gazes[c]; g != nil {
		g.ref, g.pages, g.lengths = "", nil, nil // a page that stays open beside it follows the conversation
	}
}

func (r *Runner) glanceAt(c *Client, g *gaze, v *ViewState) {
	if v.Phase != "ready" {
		g.away = r.W.Now()
	}
	if c.Host.Kind == "web" && (v.Open == nil || len(v.Sessions) > 0) { // the Board of a phone folds sessions at rest away
		n := map[string]int{}
		for _, s := range v.Sessions {
			n[s.Ref]++
		}
		// A project folds itself once nothing in it works, and hides there what has no daemon.
		hidden := map[string]bool{}
		for _, p := range v.Projects {
			for ref := range g.list {
				if ch := r.chatOf(ref); p.Folded && n[ref] == 0 && (ch == nil || ch.Daemon == nil || ch.Daemon.Exited) {
					hidden[ref] = true
				}
			}
		}
		// What somebody archived stands in a fold of its own as soon as another session of its project works.
		for ref := range g.list {
			if ch := r.chatOf(ref); n[ref] == 0 && ch != nil {
				if d := r.W.decided("archived", ch.ID); d != nil && d.Value == "true" {
					hidden[ref] = true
				}
			}
		}
		// The hub lists the sessions of another machine as at rest, and a new hub not at all, until it is attached again.
		if g.hub != r.W.Hub || r.W.Far != nil && !r.W.Far.attached() {
			g.hub, g.afar = r.W.Hub, map[string]bool{}
			for ref := range g.list {
				g.afar[ref] = strings.HasPrefix(ref, farHost+":")
			}
		}
		for ref := range g.afar {
			if g.afar[ref] && n[ref] == 0 {
				hidden[ref] = true
				delete(g.afar, ref)
			}
		}
		r.compareSights(c, g, "a session in the list", g.list, n, hidden, false, noticed)
	}
	pages := map[string]map[string]*sighting{}
	for page, rows := range v.Listed {
		if v.Folded { // what ended moves in there
			continue
		}
		n := map[string]int{}
		for _, x := range rows {
			n[x] = 1
		}
		if pages[page] = g.pages[page]; pages[page] == nil {
			pages[page] = map[string]*sighting{}
		}
		r.compareSights(c, g, page, pages[page], n, nil, false, jump)
	}
	g.pages = pages
	r.compareLengths(c, g, v)
	if v.Open == nil || v.Open.Ref != g.ref {
		g.ref, g.shown, g.order, g.asks = "", map[string]*sighting{}, nil, nil
		if v.Open == nil {
			return
		}
		g.ref = v.Open.Ref
	}
	n, order, doubled := map[string]int{}, []string{}, map[string]time.Duration{}
	add := func(what string) {
		if n[what]++; n[what] == 1 {
			order = append(order, what)
		}
	}
	for _, x := range v.Open.Rows {
		switch {
		case x.Call != "":
			call := "tool call " + x.Call
			add(call)
			if (x.Text == "ask_user" || x.Tool == "ask_user") && !slices.Contains(g.asks, call) {
				g.asks = append(g.asks, call)
			}
		case x.Kind == "assistant":
			mark, twice := saysTwice(x.Text)
			if !twice {
				break
			}
			since, before := g.doubled[mark]
			if !before {
				since = r.W.Now()
			} else if since > 0 && r.W.Now()-since >= jump {
				r.W.fault("doubled", fmt.Sprintf("%s, chat %s: a part of the answer %s is written there twice: %.200q", c.ID, v.Open.Ref, mark, x.Text))
				since = 0 // told
			}
			doubled[mark] = since
		case x.Kind == "user" || x.Kind == "steering":
			if m := markerOf(x.Text); r.tookBy[m] != nil {
				add("message " + m)
				if s := g.shown["message "+m]; s != nil {
					s.with, s.waits = len(markersIn(x.Text)) > 1, s.waits && s.gone > 0
				}
			}
		}
	}
	for _, call := range g.asks {
		if len(v.Open.Questions) > 0 && n[call] == 0 {
			add(call) // the card of the question stands in its place
		}
	}
	for _, x := range v.Open.Pending {
		m := markerOf(x.Text)
		if c.Host.Kind == "expo" && x.State == "failed" && n["message "+m] > 0 {
			r.W.known("a message that Steer now came too late for is shown as failed beside the one that ran", c.ID+": "+m)
		} else if r.tookBy[m] != nil {
			add("message " + m)
			if s := g.shown["message "+m]; s != nil {
				s.waits = n["message "+m] == 1
				s.still = !s.waits && (x.State == "queued" || x.State == "held")
			}
		}
	}
	if m := markersIn(v.Open.Draft.Text); len(m) > 0 && g.shown["message "+m[0]] != nil && n["message "+m[0]] == 0 {
		add("message " + m[0]) // it is back in the box
	}
	r.causeOf(c, g, "the older part of chat "+g.ref, v.Open.OlderError)
	r.causeOf(c, g, "chat "+g.ref, v.Open.Error)
	above := map[string]bool{} // what a client that shows only the end of a conversation may have let go of
	if v.Open.HasOlder {
		for _, what := range g.order {
			if n[what] > 0 {
				break
			}
			above[what] = true
		}
		if len(above) == len(g.order) {
			clear(above)
		}
	}
	for _, x := range r.Sent {
		if x.Withdrawn != "" {
			above["message "+x.Marker] = true
		}
	}
	asleep := false
	for _, x := range r.Chats {
		if x.ID != "" && r.refOf(x) == g.ref {
			asleep = x.Daemon == nil || x.Daemon.Exited
		}
	}
	r.compareSights(c, g, "chat "+g.ref, g.shown, n, above, asleep, noticed)
	g.doubled = doubled
	for _, what := range g.order { // what is missing keeps its place at the top
		if n[what] == 0 && !above[what] {
			order = append([]string{what}, order...)
		}
	}
	g.order = order
}

// piece is what the model's answers are made of: their mark, and parts that
// are counted.
var piece = regexp.MustCompile(`<m\d+\.\d+#\d+>|part(\d+)`)

// saysTwice reports the answer in a text that has a piece of it more than once.
func saysTwice(text string) (mark string, twice bool) {
	last := 0
	for _, m := range piece.FindAllStringSubmatch(text, -1) {
		n, err := strconv.Atoi(m[1])
		switch {
		case err != nil && strings.Count(text, m[0]) > 1:
			return m[0], true
		case err != nil:
			mark, last = m[0], 0
		case n <= last:
			return mark, true
		default:
			last = n
		}
	}
	return "", false
}

// causeOf looks for the reason of an error that has just come up on a screen.
// There is none while the hub is there and answers whatever is asked about
// conversations, the disk takes what is written and the client's own storage
// works: what is not known yet is no error.
func (r *Runner) causeOf(c *Client, g *gaze, what, says string) {
	const recent = 3 * time.Second
	if says == "" || g.shown[what+says] != nil {
		return
	}
	g.shown[what+says] = &sighting{told: true}
	if r.W.Now()-g.away < recent || c.letDown("thread/", recent) || c.letDown("evener/thread/", recent) || r.W.hadBadDisk(r.W.Now()-recent, r.W.Now()) {
		return
	}
	if slices.ContainsFunc(r.W.troubles, func(t *trouble) bool {
		return t.what == "storage" && t.client == c && t.within(r.W.Now()-recent, r.W.Now())
	}) {
		return
	}
	r.W.fault("error", fmt.Sprintf("%s says about %s, though nothing failed: %s", c.ID, what, says))
}

// compareLengths looks for a list that forgets what its user had loaded of it.
// Nothing that is listed there goes away while all of the list stands open and
// nobody touches the client.
func (r *Runner) compareLengths(c *Client, g *gaze, v *ViewState) {
	lengths, of := map[string]*length{}, ""
	if v.Open != nil {
		of = v.Open.Ref
	}
	for page, rows := range v.Listed {
		if v.Folded {
			continue
		}
		l := g.lengths[page]
		if l == nil || l.acts != c.acts || l.of != of || v.Phase != "ready" {
			l = &length{acts: c.acts, of: of}
		}
		lengths[page] = l
		switch now := r.W.Now(); {
		case len(rows) >= l.most:
			l.most, l.short = len(rows), 0
		case l.short == 0:
			l.short = now
		case now-l.short >= 3*noticed && !l.told:
			l.told = true
			r.W.fault("shorter", fmt.Sprintf("%s, %s: the open list had %d rows and shows %d since %v", c.ID, page, l.most, len(rows), l.short))
		}
	}
	g.lengths = lengths
}

func (r *Runner) compareSights(c *Client, g *gaze, where string, shown map[string]*sighting, n map[string]int, excused map[string]bool, asleep bool, least time.Duration) {
	now := r.W.Now()
	tell := func(x *sighting, what string) {
		phone, away := c.Host.Kind == "ios", strings.Contains(what, " disappeared ")
		switch {
		case x.woke && strings.HasPrefix(what, "message ") && away:
			r.W.known("a message that wakes its session is out of sight until that runs", c.ID+", "+where+": "+what)
		case x.waits && x.died && away:
			r.W.known("a message that was about to run as its daemon died is out of sight until the next one runs", c.ID+", "+where+": "+what)
		case phone && x.with && away:
			r.W.known("an iPhone hides waiting messages that are steered together until the model has them", c.ID+", "+where+": "+what)
		case away && r.W.hadBadDisk(x.gone, x.gone): // what could not be written comes back once it can
		case !x.told:
			x.told = true
			r.W.fault("flicker", fmt.Sprintf("%s, %s: %s", c.ID, where, what))
		}
	}
	for what := range n {
		if shown[what] == nil {
			shown[what] = &sighting{woke: asleep}
		}
	}
	for _, what := range slices.Sorted(maps.Keys(shown)) {
		x := shown[what]
		switch {
		case excused[what]:
			delete(shown, what)
			continue
		case n[what] == 0 && x.gone == 0:
			x.gone, x.died = now, asleep
		case n[what] > 0 && x.gone > 0:
			if g.moved-x.gone >= least {
				tell(x, fmt.Sprintf("%s disappeared for %v", what, g.moved-x.gone))
			}
			x.gone = 0
		}
		switch {
		case n[what] > 1 && x.twice == 0:
			x.twice = now
		case x.twice > 0:
			until := now
			if n[what] < 2 {
				until = g.moved
			}
			if until-x.twice >= least && (!x.still || until-x.twice >= overlap) {
				tell(x, fmt.Sprintf("%s was there twice for %v", what, until-x.twice))
			}
			if n[what] < 2 {
				x.twice = 0
			}
		}
	}
}
