//go:build dst

package sim

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"simrt"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// Submission is one message a user handed to a client.
type Submission struct {
	Marker string `json:"marker"`
	Client string `json:"client"`
	Chat   int    `json:"chat"`
	Mode   string `json:"mode,omitempty"`
	At     int64  `json:"at"`
	Taken  bool   `json:"taken"`
	Why    string `json:"why,omitempty"` // why the client refused it
	// Withdrawn is set when the user took the message back or replaced it.
	Withdrawn string `json:"withdrawn,omitempty"`
	starting  bool   // the first message of a new session
	again     bool   // it came back to the box and was sent anew
	blind     bool   // it started a session at a hub that cannot tell a repeated start from a new one
	text      string // as planned
	boot      int    // which start of the client took it
	done      int64  // when the hub had answered the program that sent it
	step      *due   // the step that sends it
}

// Chat is one conversation of the plan.
type Chat struct {
	Slot    int
	First   string // marker of its first message
	ID      string // session id, once the daemon has written it
	early   string // what the ID was before there was a record
	File    string
	Daemon  *kernel.Proc
	daemons []*kernel.Proc // all of them; one may still be ending when the next begins
	Host    string         // the machine it runs on; "" is the hub's own
	Cut     bool           // an older version ended while a call of a tool had no result yet
	Ref     string         // its address, if that is not made of the session id
	From    *Chat          // what it is a copy of
	Of      int            // the conversation that this was, before it was cleared
	Gone    string         // cleared or deleted: no client can open it
	Born    time.Duration  // when somebody asked for the copy or to clear it, or when it was gone
	undone  bool           // a crash undid a Clear, and what was done to the new conversation is out of reach
	past    bool           // it, or what it is a copy of, began under an older version, with the settings of then
	copying *copying       // what it was copied by

	instead  int     // the chat whose unfinished start the person finished in place of this one
	starting *Client // the client whose form for it is not through yet
	opening  *Client // the client that has started it and may not show it yet
	owed     int     // helpers that are still to be told something
	owedAt   int64   // when the file that says so had this size

	fell  time.Duration // when its program crashed, or was last started again in vain; 0 while nothing is to be made good
	falls int           // how many of its programs came up and crashed
}

// Runner carries out a plan.
type Runner struct {
	W          *World
	Plan       Plan
	Sent       []*Submission
	Chats      map[int]*Chat
	links      map[string]*kernel.Link
	restores   []*restore
	going      map[string]int // by fault: how many steps have it go on
	dues       []*due
	step       *due // the step that is being carried out
	Restarts   int
	Phases     []Phase
	Film       *Film
	Ends       []End
	asked      []End                       // every Stop of a program, whether or not it was answered
	cuts       []cut                       // when the power went
	acting     map[string]func(end ActEnd) // actions a client has yet to finish
	editing    map[*Client]bool            // who has a waiting message on the way back to the box
	unsure     map[string]bool             // by marker: messages opened for editing that may still wait in the queue, as the client said
	noise      *Noise                      // counts while the runner listens
	answered   map[string]time.Duration    // by client and batch: when a question was answered
	picked     []pickedAnswer              // the answers that people gave
	settling   bool                        // the disturbances are over
	leaving    *kernel.Proc                // the hub that was last asked to end
	vanished   time.Duration               // when connections last led nowhere
	stale      []staleSend                 // messages refused because a Clear came first
	inForm     map[string]string           // message → client whose new-session form still holds it
	left       map[*Client]int64           // when the person last opened a conversation or left one
	tookBy     map[string]*Client          // by marker: the client that last took it
	files      ledger
	spoils     []spoiled
	without    string                // the account that some daemon may not know
	complained map[string]bool       // Stops shown as failed that this look has reported, by the name of their request
	excuses    []*regexp.Regexp      // complaints that are true because of what the plan did
	more       map[*Client]unfolded  // how much more of the last page it opened a client has unfolded
	retries    bool                  // the person tries once more if this does not work
	spare      bool                  // if the client has no control for this, a program of the person does it
	copies     map[string][]*copying // by source: copies that nobody has confirmed
	peer       *Client               // a program that talks to the hub by itself
	calls      int                   // requests of the peer without an answer
	scripts    int                   // requests that the program has made up
	versions   *versions             // nil when every program is of one version
	armed      map[*kernel.Proc]int  // how often a crash was armed
	stopping   *kernel.Proc          // the hub that a step ends, which also says when it comes back
	turns      []turn                // what happened to processes since the step before the last
	died       map[*kernel.Proc]int64
	signed     map[*kernel.Proc]bool  // daemons that the hub could find
	trying     map[*kernel.Proc]int64 // when a hub looked whether a daemon can start, which it does just before it starts one
	hubBorn    int64                  // when the hub's program was last started
	recitals   []*recital             // what scripts asked for
	wanted     []wanted               // which waiting messages somebody wanted back
	downs      []turndown
	forced     []forced
	notes      []*note
	gazes      map[*Client]*gaze
	favors     []favor
}

type restore struct {
	name string
	f    func()
	done bool
}

func (r *Runner) client(id string) *Client {
	for _, c := range r.W.Clients {
		if c.ID == id {
			return c
		}
	}
	return nil
}

// later undoes a fault after d, or when the run settles.
func (r *Runner) later(name string, d int64, f func()) {
	t := r.disturb(name)
	t.to = lasting
	if r.settling { // what ends only now comes back at once
		d = 0
	}
	x := &restore{name: name, f: func() {
		t.to = r.W.Now()
		f()
	}}
	r.restores = append(r.restores, x)
	r.W.After(ms2(int(d)), func() {
		if !x.done {
			x.done = true
			x.f()
		}
	})
}

// lasts has a fault that other steps may bring about as well go on for d. off
// ends it when the last of them is over, and over is told of each.
func (r *Runner) lasts(fault, name string, d int64, over, off func()) {
	r.going[fault]++
	r.later(name, d, func() {
		if over != nil {
			over()
		}
		if r.going[fault]--; r.going[fault] == 0 {
			off()
		}
	})
}

// strikes adds a step to those that hear of it when a fault strikes somebody,
// until gone is called.
func strikes(heard *func(), came func()) (gone func()) {
	others, over := *heard, false
	*heard = func() {
		if others != nil {
			others()
		}
		if !over {
			came()
		}
	}
	return func() { over = true }
}

// due is something that a step counts on: that its fault strikes somebody, that
// the moment it waits for comes.
type due struct {
	step   Step
	missed string
	came   bool
	whole  bool // the step itself
	of     *due // the step that counts on this
}

// due notes what a step counts on, and what it means if that never happens. The
// caller calls came when it does.
func (r *Runner) due(s Step, otherwise string) (came func()) {
	x := &due{step: s, missed: otherwise, of: r.step}
	r.dues = append(r.dues, x)
	r.step.did(true) // from now on this says what came of it
	return func() { x.came = true }
}

// did notes that a step was carried out, if it was. Whoever carries out a step
// says so with this or with due; else the step has come to nothing. What ends
// only later must keep the step that it belongs to.
func (x *due) did(yes bool) {
	if x != nil && yes {
		x.came = true
	}
}

// heard returns what notes how a request of the peer for a step ended. One that
// lost its connection may have been carried out.
func (x *due) heard() func(outcome string, _ json.RawMessage) {
	return func(outcome string, _ json.RawMessage) { x.did(outcome != refused) }
}

// missed reports a step that came to nothing. That fails a plan which somebody
// wrote or kept. With a plan that a seed has drawn it is said beside the
// problems.
func (r *Runner) missed(what string) {
	if r.Plan.Drawn {
		r.W.Asides = append(r.W.Asides, Problem{Kind: "missed", Detail: what, At: r.W.Now().Microseconds()})
	} else {
		r.W.fault("missed", what)
	}
}

// checkDues has a plan that somebody wrote or kept fail when one of its steps
// came to nothing: it goes past what it is for, and shows nothing.
func (r *Runner) checkDues() {
	moved := r.moved()
	for _, x := range r.dues {
		if !x.came {
			r.missed(fmt.Sprintf("a step of this plan came to nothing: %s: %s", x.missed, x.step))
			if x == moved && !r.Plan.Drawn {
				r.W.Problems[len(r.W.Problems)-1].Moved = true
			}
		}
	}
}

// did counts the steps of each kind that were carried out, with all that they
// count on. A kind that never was has 0.
func (r *Runner) did() map[string]int {
	n := map[string]int{}
	for _, x := range r.dues {
		if x.whole {
			ok := x.came && !slices.ContainsFunc(r.dues, func(d *due) bool { return d.of == x && !d.came })
			n[strings.TrimRight(x.step.Do+" "+x.step.On, " -0123456789")] += btoi(ok)
		}
	}
	return n
}

// moved returns what notes whether the step that -sweep moves came to its write,
// or nil. It is the first with that step: what the step does then may count on
// more.
func (r *Runner) moved() *due {
	s := r.Plan.lonely()
	i := slices.IndexFunc(r.dues, func(x *due) bool { return s != nil && !x.whole && x.step == *s })
	if i < 0 {
		return nil
	}
	return r.dues[i]
}

// swept reports whether the step that -sweep moves came to its write.
func (r *Runner) swept() bool {
	x := r.moved()
	return x != nil && x.came
}

func (r *Runner) heal() {
	for i := 0; i < len(r.restores); i++ { // what is undone may leave more to undo
		if x := r.restores[i]; !x.done {
			x.done = true
			x.f()
		}
	}
}

// Begin brings the installation up and connects the clients.
func (r *Runner) Begin(hosts map[string]*Host) error {
	w := r.W
	r.Chats = map[int]*Chat{}
	r.links = map[string]*kernel.Link{}
	r.going = map[string]int{}
	r.setupNetwork()
	if r.Plan.Settings != "" {
		if err := w.file("home/.config/evener/launch.toml", r.Plan.Settings, 0o600); err != nil {
			return err
		}
	}
	var err error
	r.each(func(f *Feature) {
		if f.Setup != nil && err == nil {
			err = f.Setup(r)
		}
	})
	if err != nil {
		return err
	}
	r.watch()
	r.watchProcesses()
	r.watchLives()
	if r.Plan.uses(eyes.Name) {
		r.keepLooking()
	}
	if r.Film != nil {
		r.film(r.Film)
	}
	r.armed = map[*kernel.Proc]int{}
	r.acting, r.editing, r.more = map[string]func(ActEnd){}, map[*Client]bool{}, map[*Client]unfolded{}
	r.tookBy = map[string]*Client{}
	r.left = map[*Client]int64{}
	r.unsure = map[string]bool{}
	r.answered = map[string]time.Duration{}
	r.copies = map[string][]*copying{}
	w.OnReply = r.replied
	w.OnTold = r.told
	w.Serves = func(ref string) string {
		if c := r.chatOf(ref); c != nil {
			return c.ID
		}
		return ref[strings.LastIndex(ref, ":")+1:]
	}
	w.OnAct = func(id string, end ActEnd) {
		if f := r.acting[id]; f != nil {
			delete(r.acting, id)
			f(end)
		}
	}
	if err := w.StartProvider(); err != nil {
		return err
	}
	if err := w.StartHub(); err != nil {
		return err
	}
	hub := func() bool { return w.K.Net.Listening(w.HubPort) }
	if !w.Run(30*time.Second, hub) {
		w.fault("start", "the hub did not start within 30 s")
		return nil
	}
	for _, c := range r.Plan.Clients {
		h := hosts[c.Kind]
		if h == nil {
			return fmt.Errorf("no %s client host", c.Kind)
		}
		if err := w.NewClient(h, c.ID, c.profile()).Start(); err != nil {
			return err
		}
	}
	w.Run(2*time.Second, nil)
	r.each(func(f *Feature) {
		if f.Ready != nil {
			f.Ready(r)
		}
	})
	return nil
}

func (r *Runner) setupNetwork() {
	n := r.W.K.Net
	lo, hi := 20*time.Microsecond, 400*time.Microsecond
	slow := ms2(r.Plan.Slow)
	r.links["daemons"] = n.NewLink("daemons", lo, hi)
	r.links["model"] = n.NewLink("model", lo, hi)
	for _, c := range r.Plan.Clients {
		r.links[c.ID] = n.NewLink(c.ID, lo+slow/2, hi+slow)
	}
	n.LinkOf = func(from, to *kernel.Proc) *kernel.Link {
		if l := r.links[from.Label]; l != nil {
			return l
		}
		if to.Label == "provider" {
			return r.links["model"]
		}
		if from.Label == "hub" && to.Label != "hub" {
			return r.links["daemons"]
		}
		return nil
	}
}

var (
	transcriptFile = regexp.MustCompile(`/sessions/([0-9A-Za-z]+)\.transcript\.jsonl$`)
	journalFile    = regexp.MustCompile(`/mutations/([0-9A-Za-z]+)\.json`)
)

// watch learns which session and daemon belong to each conversation.
func (r *Runner) watch() {
	r.files = ledger{w: r.W, taken: map[string]bool{}, books: map[string]*book{}}
	r.W.K.Trace.OnWrite = func(p *kernel.Proc, path string, data []byte) {
		r.files.wrote(path, data)
		if serves(p) && filepath.Base(filepath.Dir(path)) == "run" {
			r.signed[p] = true
		}
		if r.noise != nil {
			r.noise.Writes++
			r.noise.Files[r.W.K.Short(path)]++
		}
		if m := journalFile.FindStringSubmatch(path); m != nil {
			r.begins(p, m[1], data)
			return
		}
		m := transcriptFile.FindStringSubmatch(path)
		if m == nil {
			return
		}
		r.W.saved++
		for _, c := range r.Chats {
			if c.ID == m[1] {
				c.File = path
				c.runsIn(p)
				return
			}
			if (c.ID == "" || c.unborn()) && strings.Contains(string(data), c.First+" [") {
				for _, x := range r.Chats {
					if x.ID == "" && x.Daemon == p { // it was only thought to be for that one
						x.Daemon = nil
					}
				}
				c.ID, c.File = m[1], path
				c.runsIn(p)
				if c.Host != "" && !r.W.remote(p) {
					r.W.fault("disagree", fmt.Sprintf("chat %d was asked for on %s and runs on the machine of the hub", c.Slot, c.Host))
					c.Host = ""
				}
				return
			}
		}
	}
}

// begins hears of a write to the journal of a session. The first message of a
// conversation stands there before it stands in the record, and for good if the
// daemon dies in between.
func (r *Runner) begins(p *kernel.Proc, id string, data []byte) {
	for _, c := range r.Chats {
		if c.ID != id && (c.ID == "" || c.unborn()) && strings.Contains(string(data), c.First+" [") {
			c.ID, c.early = id, id
			c.runsIn(p)
		}
	}
}

// runsIn notes the daemon that has the conversation now.
func (c *Chat) runsIn(p *kernel.Proc) {
	c.Daemon = p
	if !slices.Contains(c.daemons, p) {
		c.daemons = append(c.daemons, p)
	}
}

// unborn reports whether a conversation has a name but no record yet. If its
// daemon dies now, the message may begin another one.
func (c *Chat) unborn() bool { return c.File == "" && c.ID == c.early }

func markerOf(text string) string {
	if m := markersIn(text); len(m) > 0 { // a picture may be named in front of it
		return m[0]
	}
	m, _, _ := strings.Cut(text, " ")
	return m
}

// onScreen is the conversation that a client shows, or planned if none.
func (r *Runner) onScreen(c *Client, planned int) int {
	if c != nil {
		if v := c.Look(); v != nil && v.Open != nil {
			for _, x := range r.chats() { // the client has just begun it, and no record names it yet
				if x.ID == "" && x.Gone == "" && x.First != "" && r.tookBy[x.First] == c {
					planned = x.Slot
				}
			}
			return r.slotOf(v.Open.Ref, planned)
		}
	}
	return planned
}

// slotOf is the conversation with this address, or planned if none.
func (r *Runner) slotOf(ref string, planned int) int {
	if x := r.chatOf(ref); x != nil {
		return x.Slot
	}
	for _, x := range r.chats() { // it may have been deleted elsewhere
		if x.ID != "" && x.Gone == "deleted" && ref == r.refOf(x) {
			return x.Slot
		}
	}
	return planned
}

// Do carries out one step.
func (r *Runner) Do(s Step) {
	w := r.W
	w.K.Trace.Note("plan", "step", s.String())
	x, outer := &due{step: s, missed: "it found nobody, or was turned down", whole: true}, r.step
	for _, d := range r.dues {
		if d.of == nil && !d.whole {
			d.of = x // Play awaited the moment of this step before the step began
		}
	}
	if !r.settling { // what brings everything back is no step of the plan
		r.dues = append(r.dues, x)
	}
	r.step = x
	defer func() { r.step = outer }()
	if s.On == scripted {
		r.program(s)
		return
	}
	c := r.client(s.On)
	if c != nil && (s.Do == "send" || s.Do == "edit") { // the box is taken until the edited text is in it and sent again
		w.Run(5*time.Second, func() bool { return !r.editing[c] })
	}
	if c != nil && (s.Do == "open" || s.Do == "leave") {
		r.left[c] = w.Now().Microseconds()
	}
	switch s.Do {
	case "send", "stop", "edit", "remove": // these go to whatever is on the screen
		s.Chat = r.onScreen(c, s.Chat)
	}
	chat := r.Chats[s.Chat]
	if faultSteps[s.Do] {
		t := r.disturb(s.Do)
		t.client, t.daemon = c, s.On == "daemon"
	}
	switch s.Do {
	case "start":
		r.Chats[s.Chat] = &Chat{Slot: s.Chat, First: markerOf(s.Text), Host: s.Host}
		form := map[string]any{"do": "start", "text": s.Text, "cwd": w.path("home/work")}
		maps.Copy(form, w.machineOf(s.Host))
		r.submit(x, c, s, form)
	case "send":
		if chat != nil && chat.instead != 0 {
			s.Chat = chat.instead
		}
		r.submit(x, c, s, map[string]any{"do": "send", "text": s.Text, "mode": orAuto(s.Mode)})
	case "open":
		if chat != nil && chat.ID != "" {
			r.perform(c, map[string]any{"do": "open", "session": r.refOf(chat)})
		}
	case "leave":
		r.perform(c, map[string]any{"do": s.Do})
	case "stop":
		tries := 0
		if s.When != nil {
			tries = 30
		}
		r.pressStop(c, chat, map[string]any{"do": "stop"}, tries)
	case "rename":
		if chat != nil && chat.ID != "" {
			r.perform(c, map[string]any{"do": "rename", "session": r.refOf(chat), "title": s.Text})
		}
	case "archive":
		if chat != nil && chat.ID != "" {
			r.perform(c, map[string]any{"do": "archive", "session": r.refOf(chat)})
		}
	case "answer":
		if s.When == nil || s.When.For == 0 {
			r.answer(c, s.N)
			break
		}
		// The question may still be on its way, and be there before the client
		// lets anybody answer it.
		for end := w.Now() + ms2(int(s.When.For)) + time.Second; w.Now() < end && !w.stopped(); w.Run(50*time.Millisecond, nil) {
			if r.asks(c, end-w.Now()); r.answer(c, s.N) {
				break
			}
		}
	case "remove", "edit":
		r.pending(c, s)
	case "kill":
		if s.On == "hub" {
			r.stopHub(s, func(p *kernel.Proc) { x.did(true); w.K.Kill(p, "killed by the plan") })
		} else if chat != nil && alive(chat.Daemon) {
			x.did(true)
			w.K.Kill(chat.Daemon, "killed by the plan")
		}
	case "term":
		r.leaving = w.Hub
		r.stopHub(s, func(p *kernel.Proc) { r.terminate(p, x) })
	case "hold": // what goes on meanwhile is the model's
		x.did(true)
	case "crash":
		at := map[string]kernel.CrashPoint{"during": kernel.During, "after": kernel.After}[s.Mode]
		if s.On == "hub" {
			r.stopHub(s, func(p *kernel.Proc) { r.arm(p, s, at) })
		} else if chat != nil && alive(chat.Daemon) {
			r.arm(chat.Daemon, s, at)
		}
	case "fail": // one write and what follows it on the same file
		p := w.Hub
		if s.On == "daemon" {
			if p = nil; chat != nil {
				p = chat.Daemon
			}
		}
		if !alive(p) {
			break
		}
		came := r.due(s, "the program did not write so often")
		errno := map[string]syscall.Errno{"space": syscall.ENOSPC}[s.Mode]
		p.FailAt(&kernel.Failure{Op: s.N, File: s.Text, Line: s.Line, Errno: cmp.Or(errno, syscall.EIO), For: ms2(int(s.For)), Begin: func() {
			r.disturb("bad file").to = w.Now() + ms2(int(s.For))
			came()
		}})
	case "restart":
		p, err := w.K.Start(kernel.Spec{Label: "restarter", Exe: w.path("bin/evener"), Argv: []string{w.path("bin/evener"), "hub", "restart"},
			Env: w.env(), Cwd: w.path("home"), Stdout: w.path("log/restart.log")})
		if err != nil {
			w.fault("harness", err.Error())
			break
		}
		p.Then(func() { x.did(p.WaitStatus == 0) })
	case "cut":
		l := r.links[s.On]
		refused := l.Refused
		l.Refuse = true
		x.did(l.Reset(map[string]kernel.Told{"silent": kernel.Dialler, "deaf": kernel.Accepter}[s.Mode]) > 0)
		r.lasts("refuse "+s.On, "cut "+s.On, s.For, func() { x.did(l.Refused > refused) }, func() { l.Refuse = false })
	case "vanish":
		x.did(r.links[s.On].Vanish() > 0)
		r.vanished = w.Now()
	case "stall":
		l := r.links[s.On]
		held := l.Held
		l.Down = true
		r.lasts("down "+s.On, "stall "+s.On, s.For, func() { x.did(l.Held > held) }, l.Heal)
	case "reload":
		if c.Running() {
			x.did(true)
			c.Stop(s.Mode == "crash")
			r.later("reload "+s.On, s.For, func() { _ = c.Start() })
		}
	case "hide":
		if c.Running() {
			c.do(map[string]any{"op": "visibility", "state": s.Mode})
			back := "visible"
			if l := r.links[s.On]; s.Mode == "offline" {
				back = "online"
				refused := l.Refused
				l.Refuse = true
				x.did(l.Reset(kernel.Dialler) > 0 || c.Host.Kind == "web") // a page is told, and a phone only finds its connections gone
				r.lasts("refuse "+s.On, "hide "+s.On, s.For, func() { x.did(l.Refused > refused) }, func() { l.Refuse = false })
			} else {
				x.did(true)
			}
			r.lasts(back+" "+s.On, "hide "+s.On, s.For, nil, func() {
				if c.Running() {
					c.do(map[string]any{"op": "visibility", "state": back})
				}
			})
		}
	case "full":
		d := &w.K.Disk
		if !d.Full && (d.FullAfter < 0 || int64(s.N) < d.FullAfter) {
			d.FullAfter = int64(s.N)
		}
		r.lasts("full", "full disk", s.For, strikes(&d.Short, r.due(s, "nobody missed the room")), func() { d.Full, d.FullAfter = false, -1 })
	case "slowdisk":
		d := &w.K.Disk
		d.SyncDelay = max(d.SyncDelay, ms2(s.N))
		r.lasts("slow", "slow disk", s.For, strikes(&d.Slowed, r.due(s, "nobody waited for the disk")), func() { d.SyncDelay = 0 })
	default:
		if do := stepVerb(s.Do); do != nil {
			do(r, c, s)
			return
		}
		w.fault("harness", "unknown step "+s.Do)
	}
}

// pressStop stops a conversation. The button may not be there yet, or be
// asleep because it has just come up: then the person tries again.
func (r *Runner) pressStop(c *Client, chat *Chat, action map[string]any, tries int) {
	step := r.step
	stopped := func(taken bool, _ string) {
		step.did(taken)
		if taken && chat != nil {
			r.Ends = append(r.Ends, End{chat.ID, r.W.Now().Microseconds(), "stopped", chat, c.ID})
		}
	}
	for {
		r.retries = tries > 1
		ok, why := r.actThen(c, action, stopped)
		r.retries = false
		if ok || why == "pending" {
			stopped(ok, why)
			return
		}
		if tries--; tries <= 0 {
			return
		}
		r.W.Run(50*time.Millisecond, nil)
	}
}

// faultSteps are the steps that disturb the installation.
var faultSteps = map[string]bool{
	"kill": true, "term": true, "crash": true, "restart": true, "cut": true, "vanish": true, "stall": true, "reload": true, "hide": true,
	"full": true, "slowdisk": true, "power": true, "dismiss": true, "shutdown": true,
}

func (r *Runner) arm(p *kernel.Proc, s Step, at kernel.CrashPoint) {
	came := r.due(s, "the program did not write so often")
	r.armed[p]++ // which takes the place of an earlier one
	n := r.armed[p]
	p.Then(func() {
		if p.Crashed && r.armed[p] == n {
			came()
		}
	})
	if s.Text != "" {
		p.CrashAtFile(s.Text, s.N, at)
		return
	}
	p.CrashAt(s.N, at)
}

// alive reports whether a process is there and has not begun to end.
func alive(p *kernel.Proc) bool { return p != nil && !p.Exited && !p.Ending }

func orAuto(mode string) string {
	if mode == "" {
		return "auto"
	}
	return mode
}

// startHub starts the hub again, if there is a machine to run it.
func (r *Runner) startHub() {
	if r.W.Hub.Exited && !r.W.Off {
		r.Restarts++
		_ = r.W.StartHub()
	}
}

// terminate asks a program to end for a step, which counts once it has.
func (r *Runner) terminate(p *kernel.Proc, step *due) {
	p.Then(func() { step.did(true) })
	r.W.K.Signal(p, syscall.SIGTERM)
}

// stopHub ends the hub some way and starts it again later, as its service
// manager would.
func (r *Runner) stopHub(s Step, stop func(p *kernel.Proc)) {
	w := r.W
	p := w.Hub
	if !alive(p) {
		return
	}
	r.stopping = p
	prev := w.K.OnExit
	w.K.OnExit = func(x *kernel.Proc) {
		if prev != nil {
			prev(x)
		}
		if x == p {
			w.K.OnExit = prev
			r.later("start hub", s.For, r.startHub)
		}
	}
	stop(p)
}

// restartPause is how long the service manager waits before it starts a hub
// again that failed by itself.
const restartPause = 5000

func (r *Runner) act(c *Client, action map[string]any) (bool, string) {
	return r.actThen(c, action, nil)
}

// perform performs the action that a step asks for.
func (r *Runner) perform(c *Client, action map[string]any) (bool, string) {
	step := r.step
	taken, why := r.actThen(c, action, func(taken bool, _ string) { step.did(taken) })
	step.did(taken)
	return taken, why
}

// actThen performs an action. If the client can only finish it later, done
// hears how it ended; otherwise the result says so at once.
func (r *Runner) actThen(c *Client, action map[string]any, done func(taken bool, why string)) (bool, string) {
	if c == nil || !c.Running() {
		return false, "the client is not running"
	}
	switch action["do"] {
	case "open", "leave", "start", "visit":
		r.lookAway(c)
	}
	taken, why, pending := c.Act(action)
	if pending != "" {
		why = "pending"
		if done != nil {
			r.acting[pending] = func(end ActEnd) { done(end.Taken, end.Reason) }
		}
	}
	r.W.K.Trace.Note(c.ID, "act", fmt.Sprintf("%v taken=%v %s", action["do"], taken, why))
	if !taken && !(r.spare && lacks(action, why)) {
		r.refused(c, fmt.Sprint(action["do"]), why)
	}
	return taken, why
}

// startLeft reports whether a start of this client has made no session, so that
// its form may still hold the message although it is not in front.
func (r *Runner) startLeft(c *Client) bool {
	return slices.ContainsFunc(r.Sent, func(x *Submission) bool {
		chat := r.Chats[x.Chat]
		return x.Client == c.ID && x.Taken && x.Withdrawn == "" && chat != nil && chat.ID == "" && chat.First == x.Marker
	})
}

// submit sends a message for a step.
func (r *Runner) submit(step *due, c *Client, s Step, action map[string]any) {
	x := &Submission{step: step, Marker: markerOf(s.Text), Client: s.On, Chat: s.Chat, Mode: s.Mode, At: r.W.Now().Microseconds(), text: s.Text}
	attach(action, s.Text)
	r.Sent = append(r.Sent, x)
	if c == nil || !c.Running() {
		x.Why = "the client is not running"
		return
	}
	if v := c.Look(); action["do"] == "start" && v != nil && v.Starting == nil && r.startLeft(c) {
		r.act(c, map[string]any{"do": "form"})
	}
	if held := r.pressAgain(c, action["do"] == "start", x.Marker); held != "" {
		x.Why = "the box still holds " + held
		for _, y := range r.Sent {
			if y.Marker == held && action["do"] == "start" {
				r.Chats[s.Chat].instead = y.Chat
				step.did(true) // the person starts that one first, and the plan goes on with it
			}
		}
		return
	}
	x.starting, x.boot = action["do"] == "start", c.Boot
	x.blind = x.starting && slices.Contains(r.versions.hub(), "creation")
	if action["do"] == "send" { // the screen may have changed while the box was cleared
		x.Chat = r.onScreen(c, x.Chat)
	}
	r.press(c, x, action, 3)
}

// press sends what a person wrote. The form for a new conversation may have
// opened before the hub knew the models; the person then tries again soon.
func (r *Runner) press(c *Client, x *Submission, action map[string]any, tries int) {
	chat := r.Chats[x.Chat]
	if !x.starting {
		chat = nil
	}
	down := turndown{client: c, what: cmp.Or(map[bool]string{true: "start"}[x.starting], "take message "+x.Marker), asked: r.W.Now(), joined: c.since, message: !x.starting}
	taken, why, pending := c.Act(action)
	note := func(taken bool, why string) {
		x.Taken, x.Why = taken, why
		x.step.did(taken)
		if chat != nil {
			chat.starting = nil
			// The form was closed before and opened again with what an earlier
			// start had left in it. The person sees that and starts it first.
			if why == "the form holds an earlier message" && tries > 1 && c.Running() && c.Boot == x.boot {
				if held := r.pressAgain(c, true, x.Marker); held != "" {
					x.Why = "the box still holds " + held
					for _, y := range r.Sent {
						if y.Marker == held {
							chat.instead = y.Chat
							x.step.did(true)
						}
					}
				} else {
					r.press(c, x, action, tries-1)
				}
				return
			}
			if taken {
				chat.opening = c
			}
		}
		// The session started before opened in its place. The form keeps what was
		// typed, and the person opens it again.
		away := why == "the new-session form went away"
		if taken {
			r.tookBy[x.Marker] = c
		} else if !away || tries == 1 {
			down.why = why
			r.turnedDown(down)
		}
		r.W.K.Trace.Note(x.Client, "sent", fmt.Sprintf("%s taken=%v %s", x.Marker, taken, why))
		if chat != nil && (away || why == "the model is not offered") && tries > 1 {
			chat.starting = c
			r.W.After(2*time.Second, func() {
				chat.starting = nil
				if c.Running() && c.Boot == x.boot {
					r.press(c, x, action, tries-1)
				}
			})
		}
	}
	if pending != "" {
		x.Why = "the form never became ready"
		r.acting[pending] = func(end ActEnd) {
			if x.starting {
			} else if end.Ref != "" { // the screen may have changed before the press
				x.Chat = r.slotOf(end.Ref, x.Chat)
			} else if end.Reason != "abandoned" { // a phone does not say what it showed, and that changes after an abandoned press
				x.Chat = r.onScreen(c, x.Chat)
			}
			note(end.Taken, end.Reason)
		}
		if chat != nil {
			chat.starting = c
		}
		return
	}
	note(taken, why)
}

// machineOf is what a person chooses in the form of a new session that shall
// run on a machine, when there is more than one.
func (w *World) machineOf(host string) map[string]any {
	if w.Far == nil {
		return nil
	}
	form := map[string]any{"host": cmp.Or(host, "local"), "cwd": filepath.Join(w.Root, host, "home/work")}
	if host != "" { // the form forgets the model with the machine, and asks for one only by refusing to start
		form["model"] = "sim/sim-1"
	}
	return form
}

// pressAgain sends the text that an earlier send left in the box, as the
// person who typed it would before typing anything else. It returns the marker
// of the text that is still there. The text of next is what the person wants to
// send now, such as a waiting message that was opened for editing. Tabs of one
// browser share their unsent text, so a person leaves alone what they already
// sent from another tab.
func (r *Runner) pressAgain(c *Client, starting bool, next string) string {
	box := func() string {
		v := c.Look()
		switch {
		case v == nil:
		case starting && v.Starting != nil:
			return v.Starting.Draft.Text
		case !starting && v.Open != nil:
			return v.Open.Draft.Text
		}
		return ""
	}
	left := func() string {
		m := markersIn(box())
		if len(m) == 0 || m[0] == next || !starting && r.offered(r.chatOf(c.Look().Open.Ref), m[0]) {
			return ""
		}
		if by := r.tookBy[m[0]]; by != nil && by != c && by.Profile != "" && by.Profile == c.Profile {
			return ""
		}
		return m[0]
	}
	held := left()
	if held == "" {
		return ""
	}
	// The client put a text back into the box and said that the message may
	// still be queued. Who then sees it in the conversation takes it out of the
	// box again, and keeps what else is there.
	doubtful := func(m string) bool { return r.unsure[m] }
	if slices.ContainsFunc(markersIn(box()), doubtful) {
		there := func(m string) bool { return r.unsure[m] && c.shows(m) }
		r.W.Run(time.Second, func() bool { return slices.ContainsFunc(markersIn(box()), there) })
		parts := strings.Split(box(), "\n\n")
		kept := slices.DeleteFunc(slices.Clone(parts), func(part string) bool { return slices.ContainsFunc(markersIn(part), there) })
		if len(kept) < len(parts) {
			r.act(c, map[string]any{"do": "draft", "text": strings.Join(kept, "\n\n")})
			if held = left(); held == "" {
				return ""
			}
		}
	}
	press := map[string]any{"do": "send"}
	if starting { // the form may have turned to another machine meanwhile
		press["do"] = "start"
		for _, chat := range r.Chats {
			if chat.First == held {
				maps.Copy(press, r.W.machineOf(chat.Host))
			}
		}
	}
	if starting && next == "" { // the step is this press
		r.perform(c, press)
	} else {
		r.act(c, press)
	}
	r.W.Run(100*time.Millisecond, nil)
	again := left()
	for _, x := range r.Sent {
		if x.Marker == held && (again == "" || starting) { // the form of a new session keeps its text until the hub has answered
			x.again = true
		}
	}
	if again != "" {
		return again
	}
	r.tookBy[held] = c
	return ""
}

// ViewState is the part of a client's view the checks use.
type ViewState struct {
	Connected bool       `json:"connected"`
	Phase     string     `json:"phase"`
	Path      string     `json:"path"`
	Sessions  []Listed   `json:"sessions"`
	Open      *PaneState `json:"open"`
	Starting  *struct {
		Draft Draft  `json:"draft"`
		Error string `json:"error"`
	} `json:"starting"`
	Toasts   []string            `json:"toasts"`
	Pages    []string            `json:"pages"`
	Listed   map[string][]string `json:"listed"`
	Folded   bool                `json:"folded"` // a part of that page stands closed
	Projects []struct {
		Key      string `json:"key"`
		Favorite bool   `json:"favorite"`
		Folded   bool   `json:"folded"`
	} `json:"projects"`
}

// rows are those of the pages that stand open. A page with a part that stands
// closed has none to look at: what ended moves in there.
func (v *ViewState) rows() map[string][]string {
	if v.Folded {
		return nil
	}
	return v.Listed
}

// Listed is a session in the list of a client.
type Listed struct {
	Ref      string `json:"ref"`
	Title    string `json:"title"`
	Status   string `json:"status"`
	NeedsYou bool   `json:"needsYou"`
	Unread   bool   `json:"unread"`
}

// Draft is unsent text.
type Draft struct {
	Text   string   `json:"text"`
	Images []string `json:"images"`
}

// PaneState is one open conversation as shown.
type PaneState struct {
	Ref        string `json:"ref"`
	Title      string `json:"title"`
	Status     string `json:"status"`
	Loading    bool   `json:"loading"`
	Error      string `json:"error"`
	Rows       []Row  `json:"rows"`
	Pending    []Row  `json:"pending"`
	Draft      Draft  `json:"draft"`
	CanSend    bool   `json:"canSend"`
	CanStop    bool   `json:"canStop"`
	HasOlder   bool   `json:"hasOlder"`
	OlderError string `json:"olderError"`
	AskBelow   bool   `json:"askOffScreen"` // a question waits at the end of the conversation, which is not in sight
	Questions  []struct {
		Batch     string `json:"batch"`
		Sending   bool   `json:"sending"`
		Questions []struct {
			Key    string `json:"key"`
			Header string `json:"header"`
		} `json:"questions"`
	} `json:"questions"`
}

// Row is one row of a conversation as shown.
type Row struct {
	Key      string   `json:"key"`
	Kind     string   `json:"kind"`
	Text     string   `json:"text"`
	Status   string   `json:"status"`
	State    string   `json:"state"`
	Error    string   `json:"error"`
	Output   string   `json:"output"`
	Images   []string `json:"images"`
	Controls []string `json:"controls"`
	Caption  string   `json:"caption"`
	Call     string   `json:"call"`
	Tool     string   `json:"tool"`
	Partial  bool     `json:"partial"` // the body loads when a reader opens the row
	Unseen   bool     `json:"offScreen"`
}

// Look reads what a client shows.
func (c *Client) Look() *ViewState { return c.look(c.View) }

// listed is the rows of the pages that stand open, and costs the client less
// than a look at everything.
func (c *Client) listed() map[string][]string {
	if v := c.look(c.ViewListed); v != nil {
		return v.rows()
	}
	return nil
}

func (c *Client) look(view func() json.RawMessage) *ViewState {
	if !c.Running() {
		return nil
	}
	raw := view()
	if raw == nil {
		return nil
	}
	v := &ViewState{}
	if err := json.Unmarshal(raw, v); err != nil {
		c.w.fault("harness", fmt.Sprintf("%s view: %v", c.ID, err))
		return nil
	}
	return v
}

// shows reports whether the open conversation holds a message, waiting or done.
func (c *Client) shows(marker string) bool {
	v := c.Look()
	return v != nil && v.Open != nil && slices.ContainsFunc(slices.Concat(v.Open.Rows, v.Open.Pending), func(x Row) bool {
		return slices.Contains(markersIn(x.Text), marker)
	})
}

// pickedAnswer is an answer that a person gave in a client. The header names its first
// question.
type pickedAnswer struct {
	client, ref, header string
	at                  int64
}

// answer picks an answer to the first question on the screen. It reports
// whether the client sends it.
func (r *Runner) answer(c *Client, pick int) bool {
	if c == nil {
		return false
	}
	v := c.Look()
	if v != nil && v.Open != nil && v.Open.AskBelow {
		r.act(c, map[string]any{"do": "latest"})
		v = c.Look()
	}
	if v == nil || v.Open == nil || len(v.Open.Questions) == 0 {
		return false
	}
	var answers []string
	for range v.Open.Questions[0].Questions {
		answers = append(answers, []string{"left", "right"}[pick%2])
	}
	at := r.W.Now().Microseconds()
	taken, why := r.perform(c, map[string]any{"do": "answer", "answers": answers})
	if taken || why == "pending" {
		r.picked = append(r.picked, pickedAnswer{c.ID, v.Open.Ref, v.Open.Questions[0].Questions[0].Header, at})
	}
	if taken {
		key := c.ID + " " + v.Open.Questions[0].Questions[0].Key
		if at, ok := r.answered[key]; ok && r.calm(at, 10*time.Second, 5*time.Second) {
			r.W.fault("refused", fmt.Sprintf("%s asks again a question that was answered at %v", c.ID, at))
		}
		r.answered[key] = r.W.Now()
	}
	return taken || why == "pending"
}

func (r *Runner) pending(c *Client, s Step) {
	if c == nil {
		return
	}
	// The edited text goes into the box, so what waits there is sent first.
	if s.Do == "edit" && c.Running() && r.pressAgain(c, false, "") != "" {
		return
	}
	v := c.Look()
	if v == nil || v.Open == nil || len(v.Open.Pending) == 0 {
		return
	}
	row := v.Open.Pending[len(v.Open.Pending)-1]
	was := markerOf(row.Text)
	action, how := map[string]any{"do": "remove-pending", "key": row.Key}, "removed"
	if s.Do == "edit" {
		action, how = map[string]any{"do": "edit-pending", "key": row.Key}, "edited"
		attach(action, s.Text)
	}
	step := r.step
	r.wanted = append(r.wanted, wanted{c.ID, was, r.W.Now().Microseconds()})
	done := func(taken bool, _ string) {
		delete(r.editing, c)
		if !taken {
			return
		}
		delete(r.unsure, was)
		r.withdraw(was, how)
		// The text went back to the box of its own conversation, where a
		// person who has opened another one meanwhile finds it later.
		if now := c.Look(); s.Do == "edit" && now != nil && now.Open != nil && now.Open.Ref == v.Open.Ref {
			r.submit(step, c, s, map[string]any{"do": "send", "text": s.Text, "mode": "auto"})
		} else {
			step.did(true)
		}
	}
	if s.Do == "edit" { // the box may hold the text before the hub has said that it left the queue
		r.editing[c], r.unsure[was] = true, true
	}
	switch taken, why := r.actThen(c, action, done); {
	case taken:
		done(true, why)
	case why != "pending":
		delete(r.editing, c)
	}
}

// wanted is a waiting message that somebody wants back.
type wanted struct {
	client, marker string
	at             int64
}

// askedBack finds a request to take this waiting message out of the queue, if
// one went out, and among several one that the hub did not turn down.
func (r *Runner) askedBack(marker string) *back {
	var found *back
	for _, b := range r.W.backs {
		of := ""
		for _, x := range r.wanted {
			if x.client == b.client && x.at <= b.at {
				of = x.marker
			}
		}
		if of == marker && (found == nil || found.stays) {
			found = b
		}
	}
	return found
}

func (r *Runner) withdraw(marker, how string) {
	for _, x := range r.Sent {
		if x.Marker == marker {
			x.Withdrawn = how
		}
	}
}

// asks waits until the client shows a question, but no longer than limit.
func (r *Runner) asks(c *Client, limit time.Duration) bool {
	seen := -1
	return r.W.Run(limit, func() bool {
		if c == nil || c.did == seen {
			return c == nil
		}
		seen = c.did
		v := c.Look()
		return v != nil && v.Open != nil && len(v.Open.Questions) > 0
	})
}

// begun waits until the conversation of a step is there, and returns how long
// that took: nobody can do anything with it before. Whoever is not hasty also
// waits until it stands open, or until it is in the list that they open it from.
func (r *Runner) begun(s Step) time.Duration {
	c, x, start := r.client(s.On), r.Chats[s.Chat], time.Now()
	if x == nil || s.Do == "start" {
		return 0
	}
	if x.starting != nil {
		r.W.Run(15*time.Second, func() bool { return x.starting == nil || !x.starting.Running() })
	}
	if c == nil || s.Hasty || faultSteps[s.Do] {
		return time.Since(start)
	}
	if s.Do == "open" && x.ID == "" {
		r.W.Run(10*time.Second, func() bool { return x.ID != "" })
	}
	if x.opening == c {
		x.opening = nil
		seen := -1
		r.W.Run(15*time.Second, func() bool {
			if !c.Running() || c.did == seen {
				return !c.Running()
			}
			seen = c.did
			v := c.Look()
			return v != nil && v.Open != nil && !v.Open.Loading
		})
	}
	return time.Since(start)
}

// await lets the installation run until the condition of a step holds, and
// returns how long that took. A process that is gone may be on its way back.
func (r *Runner) await(s Step) time.Duration {
	w, start := r.W, time.Now()
	limit, came := ms2(int(s.When.Limit)), r.due(s, "the moment that it waits for never came")
	until := func(limit time.Duration, stop func() bool) {
		if w.Run(limit, stop) && s.When.Op == 0 {
			came()
		}
	}
	if c := r.client(s.When.On); c != nil {
		if s.When.Ask {
			if r.asks(c, limit) {
				came()
			}
			return time.Since(start)
		}
		c.line, c.lines = []byte(s.When.Line), 0
		if w.Run(limit, func() bool { return c.lines >= s.When.Op }) {
			came()
		}
		return time.Since(start)
	}
	if s.When.At != "" {
		if r.turned(s, limit) {
			came()
		}
		return time.Since(start)
	}
	if s.When.From != "" {
		n := r.moments(s.When.From, s.Chat)
		until(limit, func() bool { return r.moments(s.When.From, s.Chat) > n+s.When.Skip })
		if s.When.Op == 0 {
			w.Run(ms2(int(s.When.For)), nil)
			return time.Since(start)
		}
	}
	if s.When.Owed > 0 {
		until(limit, func() bool { return r.owed(s.Chat) >= s.When.Owed })
		if s.When.Op == 0 {
			w.Run(min(ms2(int(s.When.For)), max(limit-time.Since(start), 0)), nil)
			return time.Since(start)
		}
	}
	var p *kernel.Proc
	w.Run(limit-time.Since(start), func() bool {
		switch p = w.Hub; {
		case s.When.On == farHost && w.Far != nil:
			p = w.Far.Hub()
		case s.When.On == "daemon":
			p = nil
			if c := r.Chats[s.Chat]; c != nil {
				p = c.Daemon
			}
		}
		return p == nil && !r.expected(s.Chat) || alive(p)
	})
	if !alive(p) {
		return time.Since(start)
	}
	met := false
	p.HoldAt(&kernel.Hold{
		Op: s.When.Op, File: s.When.File, Line: s.When.Line, Quiet: ms2(int(s.When.Quiet)), After: s.When.After, For: ms2(int(s.When.For)),
		Locks: s.When.Locks, Any: s.When.Any, Begin: func() { met = true; came() },
	})
	w.Run(limit-time.Since(start), func() bool { return (met && s.When.Locks == 0) || simrt.Stalled() != nil })
	p.HoldAt(nil)
	if s.When.Locks > 0 {
		w.K.Trace.Note("plan", "stall", where(simrt.Stalled()))
		if simrt.Stalled() != nil {
			came()
		}
		simrt.Stall(0, 0, 0, 0)
	}
	return time.Since(start)
}

// owed counts the helpers of a conversation that are still to be told something.
func (r *Runner) owed(chat int) int {
	c := r.Chats[chat]
	if c == nil || c.File == "" {
		return 0
	}
	file := filepath.Join(strings.TrimSuffix(c.File, ".transcript.jsonl"), "delegates.jsonl")
	st, err := os.Stat(file)
	if err != nil {
		return 0
	}
	if st.Size() != c.owedAt {
		c.owedAt, c.owed = st.Size(), 0
		for _, h := range readHelpers(file) {
			if len(h.notices) > 0 && !h.stopped {
				c.owed++
			}
		}
	}
	return c.owed
}

// moments counts what has happened so far of a kind that When.From names.
func (r *Runner) moments(kind string, slot int) int {
	n := 0
	if kind == "exit" {
		for _, x := range r.W.Ran {
			n += btoi(x.Ended)
		}
		return n
	}
	root := r.Chats[slot]
	for _, x := range r.W.Provider.Calls {
		if x.Side || !x.failed && (!x.Done || x.last == (kind == "called")) || x.failed && kind == "called" {
			continue
		}
		if kind == "called" {
			n++
		} else if kind == "said" {
			n += btoi(root != nil && x.Session == root.ID)
		} else if !slices.ContainsFunc(r.chats(), func(c *Chat) bool { return c.ID == x.Session }) {
			n++
		}
	}
	return n
}

// expected reports whether a message was just sent to a conversation, so that
// a daemon will be there for it soon.
func (r *Runner) expected(slot int) bool {
	now := r.W.Now().Microseconds()
	return slices.ContainsFunc(r.Sent, func(x *Submission) bool { return x.Chat == slot && now-x.At < 3e6 })
}

// where names the functions of the program that a goroutine was in.
func where(pcs []uintptr) string {
	var out []string
	if len(pcs) > 0 {
		for frames, more := runtime.CallersFrames(pcs), true; more && len(out) < 4; {
			var f runtime.Frame
			if f, more = frames.Next(); strings.Contains(f.Function, "/evener/") {
				out = append(out, path.Base(f.Function)+":"+strconv.Itoa(f.Line))
			}
		}
		out = append(out, "")
	}
	return cmp.Or(strings.Join(out, " "), "not reached")
}

// Play runs the steps of the plan.
func (r *Runner) Play() {
	w := r.W
	if r.Plan.Lag > 0 {
		t := r.disturb("a busy processor")
		t.to = lasting
		simrt.Lag(uint32(min(uint64(r.Plan.Lag)<<32/mostLag, math.MaxUint32)))
		r.restores = append(r.restores, &restore{name: t.what, f: func() {
			t.to = w.Now()
			w.K.Trace.Note("plan", "lag", strconv.FormatUint(simrt.Lag(0), 10)+" times")
		}})
	}
	base := time.Now()
	for _, s := range r.Plan.Steps {
		if wait := time.Until(base.Add(ms2(int(s.At)))); wait > 0 {
			w.Run(wait, nil)
		}
		base = base.Add(r.begun(s))
		if s.When != nil {
			base = base.Add(r.await(s))
		}
		if w.stopped() {
			return
		}
		r.files.look()
		r.turns = nil
		r.Do(s)
	}
	w.Run(time.Second, nil)
}

func (w *World) stopped() bool {
	for _, p := range w.Problems {
		if aborts(p.Kind) {
			return true
		}
	}
	return false
}

// aborts reports whether a run is over at a problem of this kind, before it has
// come to its checks: a hub that never came up, a loop without an end, or
// something that the simulator lacks.
func aborts(kind string) bool { return kind == "start" || kind == "spin" || kind == "harness" }

func (r *Runner) refOf(c *Chat) string { return cmp.Or(c.Ref, cmp.Or(c.Host, "local")+":"+c.ID) }

func base(path string) string { return filepath.Base(path) }
