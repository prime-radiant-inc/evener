//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Plan decides everything about a run. The same plan on the same build gives
// the same run, event for event. A plan is generated from a seed, and a
// failing one is cut down to the steps that matter.
type Plan struct {
	Name     string       `json:"name,omitempty"`  // of the file it came from
	Seed     uint64       `json:"seed"`            // interleaving, delays and random bytes
	Yield    int          `json:"yield,omitempty"` // how often a goroutine is interrupted, in 1/1000
	Lag      int          `json:"lag,omitempty"`   // how often a goroutine gets no processor for a while, in 1/1000000
	Slow     int          `json:"slow,omitempty"`  // extra network delay, in ms
	Think    int          `json:"think,omitempty"` // the longest time the model takes to begin an answer, in ms
	Clients  []ClientPlan `json:"clients"`
	Steps    []Step       `json:"steps"`
	Uses     []string     `json:"uses,omitempty"`     // features, see Feature
	Settings string       `json:"settings,omitempty"` // how the owner has set up sessions, as a launch.toml
	Guards   string       `json:"guards,omitempty"`   // the problems that the plan is kept for, as a regular expression; other ones do not make it fail
	Undo     string       `json:"undo,omitempty"`     // what takes the repair out again that the plan guards: a patch in undo/ beside the plan, or a case of dst/recall; dstrecall -plans uses it
	Drawn    bool         `json:"drawn,omitempty"`    // from a seed, by chance: some of its steps may find nobody, which is no failure of the plan; to keep it, take this and those steps out
	Wake     bool         `json:"wake,omitempty"`     // at the end, the person goes on in every conversation whose daemon died
}

func (p Plan) title() string {
	if p.Name != "" {
		return p.Name
	}
	return "seed " + strconv.FormatUint(p.Seed, 10)
}

// ClientPlan is a device that takes part.
type ClientPlan struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`              // web or ios
	Profile string `json:"profile,omitempty"` // tabs of one browser share a profile
}

// Step is one thing that happens.
type Step struct {
	At   int64  `json:"at"` // milliseconds after the installation is up
	Do   string `json:"do"`
	On   string `json:"on,omitempty"`   // client, or process: hub, provider, daemon
	Chat int    `json:"chat,omitempty"` // which conversation, from 1
	Host string `json:"host,omitempty"` // the machine a new conversation runs on; "" is the hub's own
	Text string `json:"text,omitempty"`
	Mode string `json:"mode,omitempty"`
	Line string `json:"line,omitempty"` // of a write that is to fail: what stands in it
	N    int    `json:"n,omitempty"`
	For  int64  `json:"for,omitempty"` // how long a fault lasts, in ms
	When *When  `json:"when,omitempty"`

	Hasty bool `json:"hasty,omitempty"` // the person does not wait until the conversation they started stands open
}

// hurry makes some people go on before the conversation they started stands
// open.
func (p *Plan) hurry(r *rng) {
	opens := map[string]bool{}
	for i := range p.Steps {
		s := &p.Steps[i]
		switch {
		case s.Do == "start":
			opens[s.On] = true
		case !opens[s.On] || faultSteps[s.Do]:
		case r.one(30):
			s.Hasty = true
		default:
			delete(opens, s.On)
		}
	}
}

// When makes a step wait, not for a time, but for a process to be half way
// through its work: it is held inside one of its next writes while the step
// happens. Races that take microseconds are met this way.
type When struct {
	On    string `json:"on"` // hub, the daemon of the step's conversation, or a client
	Op    int    `json:"op"` // the write to stop in; for a client, how many messages reach it first
	File  string `json:"file,omitempty"`
	Line  string `json:"line,omitempty"`  // count only writes, or messages to the client, in which this stands
	Quiet int64  `json:"quiet,omitempty"` // count only after it has been idle for so many ms
	Owed  int    `json:"owed,omitempty"`  // count only from when so many helpers of the conversation are still to be told something. With op 0 the step comes For ms after that, and nothing is held
	From  string `json:"from,omitempty"`  // count only from the next: "said" last word of the model in a turn, "helper" the same of a helper, "called" the model wants tools, there or in a helper, "exit" end of a command. With op 0 the step comes For ms after that, and nothing is held
	Skip  int    `json:"skip,omitempty"`  // how many of these to let pass first
	After bool   `json:"after,omitempty"`
	For   int64  `json:"for,omitempty"`
	Locks int    `json:"locks,omitempty"` // stop its goroutine only after so many more locks
	Any   bool   `json:"any,omitempty"`   // or whichever goroutine takes the last of them
	Ask   bool   `json:"ask,omitempty"`   // for a client: until it shows a question
	At    string `json:"at,omitempty"`    // not a write but the Op-th time that the process comes to this point of its life since the step before, see lives. Nothing is held: the step happens For ms after that
	Limit int64  `json:"limit"`           // take the step anyway after so many ms
}

func (s Step) String() string {
	b, _ := json.Marshal(s)
	return string(b)
}

// rng is a small seeded generator that belongs to plan making, so plans do not
// depend on the Go version.
type rng uint64

func (r *rng) next() uint64 {
	*r += 0x9e3779b97f4a7c15
	z := uint64(*r)
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}
func (r *rng) n(n int) int             { return int(r.next() % uint64(n)) }
func (r *rng) in(lo, hi int) int       { return lo + r.n(hi-lo+1) }
func (r *rng) one(percent int) bool    { return r.n(100) < percent }
func (r *rng) pick(s ...string) string { return s[r.n(len(s))] }
func (r *rng) pickInt(s ...int) int    { return s[r.n(len(s))] }

// weighted picks an index with the given weights.
func (r *rng) weighted(w []int) int {
	sum := 0
	for _, x := range w {
		sum += x
	}
	at := r.n(sum)
	for i, x := range w {
		if at -= x; at < 0 {
			return i
		}
	}
	return len(w) - 1
}

// Kinds lists the client kinds a generated plan may use.
type Kinds []string

// clientKinds are the kinds of clients that have a host in ../clients.
var clientKinds = Kinds{"ios", "web"}

// known returns an error if there is no host for one of the kinds.
func (k Kinds) known() error {
	for _, kind := range k {
		if !slices.Contains(clientKinds, kind) {
			return fmt.Errorf("there is no client of the kind %q, only %s", kind, strings.Join(clientKinds, " and "))
		}
	}
	return nil
}

// only limits generated plans to these features, for work on one of them.
var only []string

// with lists features that every generated plan uses beside its own.
var with []string

// Generate makes the plan of a seed.
func Generate(seed uint64, kinds Kinds) Plan {
	r := rng(mix(seed ^ 0x9e11))
	p := Plan{Seed: seed, Drawn: true}
	var uses []*Feature
	// One or two features find the most in the same computing time: every
	// further one makes a run dearer and seldom matters to the same failure.
	drawn := slices.DeleteFunc(slices.Clone(features), func(f *Feature) bool { return f.Asked })
	want := []int{0, 1, 2, 3, r.in(4, 7), len(drawn)}[r.weighted([]int{12, 33, 30, 13, 10, 2})]
	shares := make([]int, len(drawn))
	for i, f := range drawn {
		shares[i] = max(f.Share, 1)
	}
	if len(only) == 0 {
		for range want {
			shares[r.weighted(shares)] = 0
		}
	}
	for i, f := range drawn {
		if shares[i] == 0 || slices.Contains(only, f.Name) || slices.Contains(with, f.Name) {
			uses = append(uses, f)
			p.Uses = append(p.Uses, f.Name)
		}
	}
	if len(only) == 0 && !slices.Contains(p.Uses, "lone") && r.one(10) { // they are cheap, and nothing hides what they find
		p.Uses = append(p.Uses, "lone")
	}
	fills := rng(mix(seed ^ 0xf111))
	full := fills.one(12) && len(only) == 0 && !slices.Contains(p.Uses, "lone")
	for _, f := range features {
		if f.Asked && (slices.Contains(only, f.Name) || slices.Contains(with, f.Name) || f == plenty && full) {
			p.Uses = append(p.Uses, f.Name)
		}
	}
	if r.one(60) {
		p.Yield = []int{1, 5, 20, 100, 1000}[r.n(5)]
	}
	if own := rng(mix(seed ^ 0x1a6)); own.one(35) {
		p.Lag = []int{50, 200, 800, 2500}[own.n(4)]
	}
	if r.one(30) {
		p.Slow = r.in(5, 400)
	}
	p.Think = r.pickInt(0, 0, 200, 3000, 20000)
	g := &generator{r: &r, p: &p, features: uses, down: map[string]int64{}, came: map[string]bool{}}
	for _, f := range uses {
		if f.Settings != nil {
			p.Settings += f.Settings(g)
		}
	}
	n := []int{1, 2, 2, 3}[r.n(4)]
	for i := range n {
		c := ClientPlan{Kind: kinds[r.n(len(kinds))]}
		c.ID = fmt.Sprintf("%s-%d", c.Kind, i+1)
		if i > 0 && c.Kind == "web" && p.Clients[0].Kind == "web" && r.one(40) {
			c.Profile = p.Clients[0].profile()
		}
		p.Clients = append(p.Clients, c)
	}
	g.open, g.races = make([]int, n), r.pickInt(0, 0, 10, 50)
	if slices.Contains(p.Uses, "lone") {
		g.lone()
	} else {
		g.run()
	}
	p.Wake = r.one(50)
	if p.uses(plenty.Name) {
		p.fill(&fills)
	}
	haste := rng(mix(seed ^ 0x4a57e))
	p.hurry(&haste)
	stalls := rng(mix(seed ^ 0x57a11))
	for i := range p.Steps {
		if w := p.Steps[i].When; w != nil && w.For > 0 && w.Op > 0 && w.Locks == 0 && !w.Ask && w.At == "" && !strings.Contains(w.On, "-") && stalls.one(45) {
			w.Locks, w.Any = stalls.in(1, 2<<stalls.n(8)), stalls.one(40)
			w.For = max(w.For, int64(stalls.in(30, 900)))
		}
		p.Steps[i] = p.Steps[i].only()
	}
	return p
}

func (c ClientPlan) profile() string {
	if c.Profile != "" {
		return c.Profile
	}
	return "p-" + c.ID
}

type generator struct {
	r        *rng
	p        *Plan
	features []*Feature      // the ones this plan uses
	came     map[string]bool // of these, the ones that made a step
	at       int64
	rest     int64 // how long nothing happens before the next step
	marker   int
	chats    int
	open     []int // chat open in each client
	helpers  int
	staff    int // the helpers of helpers included
	down     map[string]int64
	races    int // how many steps wait for a process to be busy, in percent
	last     int // the conversation that somebody spoke in last
	lastBy   int // and the client they used
}

// provoke does something just before a fault, so that the fault finds it half
// done.
func (g *generator) provoke() {
	if g.r.one(50) {
		return
	}
	g.user()
	switch g.r.n(3) {
	case 0:
		g.at += int64(g.r.in(0, 10))
	case 1:
		g.at += int64(g.r.in(10, 150))
	default:
		g.at += int64(g.r.in(150, 2500))
	}
}

// victim picks the client a fault hits: mostly the one in use.
func (g *generator) victim() int {
	if g.r.one(70) {
		return g.lastBy
	}
	return g.r.n(len(g.p.Clients))
}

// target picks the conversation a fault hits: mostly the one in use.
func (g *generator) target() int {
	if g.last > 0 && g.r.one(70) {
		return g.last
	}
	return 1 + g.r.n(g.chats)
}

// react lets somebody go on using the conversation while the fault is fresh.
func (g *generator) react() {
	r := g.r
	switch r.n(3) {
	case 0:
		g.at += int64(r.in(0, 20))
	case 1:
		g.at += int64(r.in(20, 300))
	default:
		g.at += int64(r.in(300, 4000))
	}
	c := g.lastBy
	if r.one(35) {
		c = r.n(len(g.p.Clients))
	}
	if g.open[c] == 0 {
		g.user()
		return
	}
	id, chat := g.p.Clients[c].ID, g.open[c]
	switch r.weighted([]int{50, 10, 12, 8, 20}) {
	case 0:
		g.send(c, chat, r.pick("", "", "queue"))
	case 1:
		g.send(c, chat, "steer")
	case 2:
		g.add(Step{Do: "answer", On: id, Chat: chat, N: r.n(2)})
	case 3:
		g.add(Step{Do: "stop", On: id, Chat: chat})
	default:
		if g.feature(c, func(f *Feature) []Move { return f.User }) {
			return
		}
		g.user()
	}
}

func (g *generator) send(c, chat int, mode string) {
	g.last, g.lastBy = chat, c
	g.add(Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: g.text(), Mode: mode})
}

func (g *generator) add(s Step) {
	s.At = g.at
	if g.races > 0 && s.When == nil && g.r.one(g.races) {
		w := &When{On: g.r.pick("daemon", "daemon", "hub", "client"), Op: g.r.in(1, 12), Limit: 1500}
		if w.On == "client" {
			w.On = g.p.Clients[g.r.n(len(g.p.Clients))].ID
		} else {
			w.After, w.For = g.r.one(50), int64(g.r.in(1, 900))
			if g.r.one(50) {
				w.File, w.Op = savedFiles[g.r.n(len(savedFiles))], g.r.in(1, 4)
			}
			if w.On == "daemon" && g.r.one(35) {
				w = g.brink(g.r.pick("said", "said", "helper", "exit"))
			}
		}
		s.When = w
	}
	g.p.Steps = append(g.p.Steps, s)
}

// brink is the time in which the daemon deals with the end of something, see
// When.From. Much is decided then, and what comes in between may be missed.
func (g *generator) brink(from string) *When {
	w := &When{On: "daemon", From: from, Op: g.r.in(1, 10<<g.r.n(3)), After: g.r.one(50), For: int64(g.r.in(30, 1500)), Limit: 5000}
	if from != "said" && g.r.one(50) { // several commands and helpers are at work at the same time
		w.Skip = g.r.in(1, 6)
	}
	if g.r.one(25) { // before those who look at it have heard
		w.Op, w.After, w.For = 0, false, int64(g.r.in(0, 40+g.p.Slow))
		return w
	}
	file := map[string]string{"said": "mutations/", "helper": "delegates.jsonl", "exit": "jobs.jsonl", "called": g.r.pick("transcript.jsonl$", "transcript.jsonl$", "delegates.jsonl")}[from]
	if g.r.one(60) {
		// The first save says that it is over, the next ones what comes then.
		// A record takes a line and a sync, a journal is written anew.
		calls := 2
		if file == "mutations/" {
			calls = 4
		}
		save := 1 + g.r.weighted([]int{45, 30, 15, 10})
		w.File, w.Op, w.After = file, calls*(save-1)+1, false
		if g.r.one(50) { // it is on the disk, but not in the daemon's own books
			w.Op, w.After, w.Locks = calls*save, true, g.r.in(1, 1<<g.r.in(1, 5))
		} else if g.r.one(50) {
			if w.Line = g.lineOf(file); w.Line != "" {
				w.Op, w.After = 1, g.r.one(50)
			}
		}
	}
	return w
}

func (g *generator) gap() {
	r := g.r
	g.at, g.rest = g.at+g.rest, 0
	switch r.weighted([]int{25, 45, 25, 5}) {
	case 0:
		g.at += int64(r.in(0, 20))
	case 1:
		g.at += int64(r.in(20, 600))
	case 2:
		g.at += int64(r.in(600, 4000))
	default:
		g.at += int64(r.in(4000, 40000))
	}
}

// text writes a user message with the script the model will follow.
func (g *generator) text() string {
	r := g.r
	g.marker++
	var b strings.Builder
	fmt.Fprintf(&b, "m%d", g.marker)
	weights := []int{100}
	for _, f := range g.features {
		weights = append(weights, f.ScriptWeight)
	}
	for range r.weighted([]int{45, 35, 15, 5}) {
		if i := r.weighted(weights); i > 0 {
			fmt.Fprintf(&b, " [%s]", g.features[i-1].Script(g))
			continue
		}
		switch r.weighted([]int{34, 14, 10, 8, 12, 6, 5, 5, 6}) {
		case 0:
			fmt.Fprintf(&b, " [run %d]", r.in(0, 1500))
		case 1:
			fmt.Fprintf(&b, " [many %d %d]", r.in(2, 4), r.in(5, 300))
		case 2:
			fmt.Fprintf(&b, " [job %d]", r.in(50, 4000))
		case 3:
			b.WriteString(" [write]")
		case 4:
			b.WriteString(" [ask]")
		case 5:
			fmt.Fprintf(&b, " [limit %d]", r.in(1, 2))
		case 6:
			fmt.Fprintf(&b, " [broken %d]", r.in(1, 2))
		case 7:
			fmt.Fprintf(&b, " [cut %d %d]", r.in(2, 5), r.in(1, 100))
		case 8:
			g.helpers++
			fmt.Fprintf(&b, " [delegate %d %d]", g.helpers, r.in(20, 1500))
		}
	}
	switch r.weighted([]int{38, 38, 19, 5}) {
	case 3:
		fmt.Fprintf(&b, " [fail %d]", r.in(1, 900))
	case 0:
		b.WriteString(" [say]")
	case 1:
		fmt.Fprintf(&b, " [say %d %d]", r.in(2, 8), r.in(1, 250))
	default:
		fmt.Fprintf(&b, " [wait %d]", r.in(100, 3000))
	}
	return b.String()
}

func (g *generator) run() {
	r := g.r
	g.at = int64(r.in(0, 300))
	first := r.n(len(g.p.Clients))
	g.start(first)
	// Longer plans reach more states for the same start-up cost, shorter ones
	// hide less behind the first failure.
	steps := []int{r.in(3, 14), r.in(12, 30), r.in(30, 45)}[r.weighted([]int{74, 23, 3})]
	faults := r.weighted([]int{8, 30, 30, 20, 12}) * (1 + steps/20)
	for i := range steps {
		g.gap()
		left := steps - i
		if faults > 0 && r.n(left) < faults {
			faults--
			if r.one(35) {
				g.amid()
				g.leave()
				continue
			}
			g.provoke()
			g.fault()
			for r.one(45) {
				g.react()
			}
			g.leave()
			continue
		}
		g.user()
	}
}

// leave has nobody do anything for a while, now and then: whatever is missed
// then stays missed, and nothing that comes later hides it.
func (g *generator) leave() {
	if g.r.one(30) {
		g.rest = int64(g.r.in(int((recovery+standstill)/time.Millisecond), 45_000))
	}
}

// amid lets somebody do something that takes several steps, with a fault among
// them: what waits for its turn is met by it too.
func (g *generator) amid() {
	from := len(g.p.Steps)
	g.user()
	n := len(g.p.Steps)
	i := from + 1 + g.r.n(max(n-from, 1))
	end := g.at
	if i < n {
		g.at = g.p.Steps[i].At
	}
	i = min(i, n)
	g.fault()
	g.p.Steps = slices.Concat(g.p.Steps[:i], g.p.Steps[n:], g.p.Steps[i:n])
	g.at = max(g.at, end)
}

func (g *generator) start(c int) { g.begin(c, g.text()) }

// begin starts a conversation with a message.
func (g *generator) begin(c int, text string) {
	g.chats++
	s := Step{Do: "start", On: g.p.Clients[c].ID, Chat: g.chats, Text: text}
	wait := int64(0)
	for _, f := range g.features {
		if f.Begin != nil {
			wait += f.Begin(g, &s)
		}
	}
	g.add(s)
	g.at += wait
	g.open[c] = g.chats
	g.last, g.lastBy = g.chats, c
}

// work has a person order some work: mostly in a conversation of its own,
// where nothing goes before it. It returns the conversation.
func (g *generator) work(c int, script string) int {
	g.marker++
	text := fmt.Sprintf("m%d [%s] [say]", g.marker, script)
	if g.open[c] == 0 || g.chats < 4 && g.r.one(70) {
		g.begin(c, text)
	} else {
		g.add(Step{Do: "send", On: g.p.Clients[c].ID, Chat: g.open[c], Text: text})
		g.last, g.lastBy = g.open[c], c
	}
	return g.open[c]
}

func (g *generator) user() {
	r := g.r
	c := r.n(len(g.p.Clients))
	id := g.p.Clients[c].ID
	if g.open[c] == 0 {
		g.open[c] = 1 + r.n(g.chats)
		g.add(Step{Do: "open", On: id, Chat: g.open[c]})
		return
	}
	if g.feature(c, func(f *Feature) []Move { return f.User }) {
		return
	}
	chat := g.open[c]
	switch r.weighted([]int{34, 8, 6, 7, 12, 7, 3, 3, 2, 4, 4, 7, 3}) {
	case 0:
		g.send(c, chat, r.pick("", "", "", "queue"))
	case 1:
		g.send(c, chat, "steer")
	case 2:
		g.add(Step{Do: "stop", On: id, Chat: chat})
	case 3:
		if g.chats < 3 {
			g.start(c)
		} else {
			g.send(c, chat, "")
		}
	case 4:
		if r.one(50) {
			g.add(Step{Do: "answer", On: id, Chat: chat, N: r.n(2)})
			return
		}
		g.marker++
		g.last, g.lastBy = chat, c
		g.add(Step{Do: "send", On: id, Chat: chat, Text: fmt.Sprintf("m%d [ask] [say]", g.marker)})
		w := &When{On: id, Ask: true, Limit: 8000}
		if r.one(50) { // the question appears while the daemon is still busy with it
			w = &When{On: "daemon", Op: r.in(1, 25), After: r.one(50), For: int64(r.in(20, 900)), Limit: 8000}
			if r.one(60) {
				w = g.brink("said")
			}
		}
		g.add(Step{Do: "answer", On: id, Chat: chat, N: r.n(2), When: w})
	case 5:
		if g.chats > 1 {
			g.open[c] = 1 + r.n(g.chats)
		}
		g.add(Step{Do: "open", On: id, Chat: g.open[c]})
	case 6:
		g.add(Step{Do: "rename", On: id, Chat: chat, Text: fmt.Sprintf("title %d", r.n(1000))})
	case 7:
		g.open[c] = 0
		g.add(Step{Do: "leave", On: id})
	case 8:
		g.open[c] = 0 // it leaves the screen
		g.add(Step{Do: "archive", On: id, Chat: chat})
	case 9:
		g.add(Step{Do: "remove", On: id, Chat: chat})
	case 10:
		g.add(Step{Do: "edit", On: id, Chat: chat, Text: g.text()})
	case 11:
		g.add(g.hurried(c))
		g.leave()
	case 12:
		g.add(g.foreign(c))
		g.leave()
	}
}

// cuts are the ways in which connections break: both ends hear of it, only the
// client, or only the hub.
var cuts = []string{"reset", "silent", "deaf"}

// hold is how long a fault lasts, in ms.
func (g *generator) hold() int64 {
	switch g.r.n(3) {
	case 0:
		return int64(g.r.in(1, 200))
	case 1:
		return int64(g.r.in(200, 3000))
	}
	return int64(g.r.in(3000, 60000))
}

func (g *generator) fault() {
	r := g.r
	i := g.victim()
	if g.feature(i, func(f *Feature) []Move { return f.Fault }) {
		return
	}
	c, hold := g.p.Clients[i].ID, g.hold
	switch r.weighted([]int{14, 10, 6, 12, 8, 6, 10, 8, 8, 4, 4, 3, 5, 10, 8, 6}) {
	case 0:
		g.add(Step{Do: "kill", On: "hub", For: hold()})
	case 1: // crash inside one of the next writes
		g.add(Step{Do: "crash", On: "hub", N: r.in(1, 60), Mode: r.pick("before", "during", "after"), For: hold()})
	case 2:
		g.add(Step{Do: "term", On: "hub", For: hold()})
	case 3:
		g.add(Step{Do: "crash", On: "daemon", Chat: g.target(), N: r.in(1, 60), Mode: r.pick("before", "during", "after")})
	case 4:
		g.add(Step{Do: "kill", On: "daemon", Chat: g.target()})
	case 5:
		g.add(Step{Do: "restart", On: "hub"})
	case 6:
		g.add(Step{Do: "cut", On: c, Mode: r.pick(cuts...), For: hold()})
	case 7:
		g.add(Step{Do: "stall", On: c, For: hold()})
	case 8:
		g.add(Step{Do: "reload", On: c, Mode: r.pick("close", "crash"), For: hold()})
	case 9:
		g.add(Step{Do: "stall", On: "daemons", For: hold()})
	case 10:
		g.add(Step{Do: "full", For: hold(), N: r.n(4000)})
	case 11:
		g.add(Step{Do: "slowdisk", For: hold(), N: r.in(5, 500)})
	case 12:
		g.add(Step{Do: "hide", On: c, Mode: r.pick("hidden", "frozen", "offline"), For: hold()})
	case 13: // a machine that slept or changed networks: nobody tells the client
		g.add(Step{Do: "vanish", On: c})
	case 14:
		g.add(g.storageFails(i))
	case 15:
		g.add(g.unsaved())
	}
}
