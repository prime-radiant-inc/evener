//go:build dst

package sim

import (
	"cmp"
	"encoding/json"
	"fmt"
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
	leaving   bool   // it was asked back, whether or not anybody heard how that ended
	starting  bool   // the first message of a new session
	moved     bool   // the client opened another conversation while the person pressed Send
	again     bool   // it came back to the box and was sent anew
	text      string // as planned
	boot      int    // which start of the client took it
}

// Chat is one conversation of the plan.
type Chat struct {
	Slot    int
	First   string // marker of its first message
	ID      string // session id, once the daemon has written it
	File    string
	Daemon  *kernel.Proc
	Host    string        // the machine it runs on; "" is the hub's own
	Cut     bool          // an older version ended while a call of a tool had no result yet
	Ref     string        // its address, if that is not made of the session id
	From    *Chat         // what it is a copy of
	Of      int           // the conversation that this was, before it was cleared
	Gone    string        // cleared or deleted: no client can open it
	Born    time.Duration // when somebody asked for the copy or to clear it, or when it was gone
	undone  bool          // a crash undid a Clear, and what was done to the new conversation is out of reach
	past    bool          // it began under an older version, with the settings of then
	copying *copying      // what it was copied by

	instead  int     // the chat whose unfinished start the person finished in place of this one
	starting *Client // the client whose form for it is not through yet
}

// Runner carries out a plan.
type Runner struct {
	W        *World
	Plan     Plan
	Sent     []*Submission
	Chats    map[int]*Chat
	links    map[string]*kernel.Link
	restores []*restore
	Restarts int
	Film     *Film
	Ends     []End
	acting   map[string]func(taken bool, why string) // actions a client has yet to finish
	editing  map[*Client]bool                        // who has a waiting message on the way back to the box
	unsure   map[string]bool                         // by marker: messages opened for editing that may still wait in the queue, as the client said
	noise    *Noise                                  // counts while the runner listens
	answered map[string]time.Duration                // by client and batch: when a question was answered
	vanished time.Duration                           // when connections last led nowhere
	turned   map[*Client]int64                       // when the person last opened a conversation or left one
	tookBy   map[string]*Client                      // by marker: the client that last took it
	files    ledger
	spoils   []spoiled
	versions *versions             // nil when every program is of one version
	copies   map[string][]*copying // by source: copies that nobody has confirmed
	peer     *Client               // a program that talks to the hub by itself
	calls    int                   // requests of the peer without an answer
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

func (r *Runner) heal() {
	for _, x := range r.restores {
		if !x.done {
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
	r.setupNetwork()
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
	if r.Film != nil {
		r.film(r.Film)
	}
	r.acting, r.editing = map[string]func(bool, string){}, map[*Client]bool{}
	r.tookBy = map[string]*Client{}
	r.turned = map[*Client]int64{}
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
	w.OnAct = func(id string, taken bool, why string) {
		if f := r.acting[id]; f != nil {
			delete(r.acting, id)
			f(taken, why)
		}
	}
	if r.Plan.Settings != "" {
		if err := w.file("home/.config/evener/launch.toml", r.Plan.Settings, 0o600); err != nil {
			return err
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

var transcriptFile = regexp.MustCompile(`/sessions/([0-9A-Za-z]+)\.transcript\.jsonl$`)

// watch learns which session and daemon belong to each conversation.
func (r *Runner) watch() {
	r.files = ledger{w: r.W, books: map[string]*book{}}
	r.W.K.Trace.OnWrite = func(p *kernel.Proc, path string, data []byte) {
		r.files.wrote(path, data)
		if r.noise != nil {
			r.noise.Writes++
			r.noise.Files[r.W.K.Short(path)]++
		}
		m := transcriptFile.FindStringSubmatch(path)
		if m == nil {
			return
		}
		r.W.saved++
		for _, c := range r.Chats {
			if c.ID == m[1] {
				c.Daemon, c.File = p, path
				return
			}
			if c.ID == "" && strings.Contains(string(data), c.First+" [") {
				c.ID, c.File, c.Daemon = m[1], path, p
				if c.Host != "" && !r.W.remote(p) { // the form of the web page falls back to its own machine
					r.W.known("started on another machine", fmt.Sprintf("chat %d was asked for on %s and runs on the machine of the hub", c.Slot, c.Host))
					c.Host = ""
				}
				return
			}
		}
	}
}

func markerOf(text string) string {
	m, _, _ := strings.Cut(text, " ")
	return m
}

// onScreen is the conversation that a client shows, or planned if none.
func (r *Runner) onScreen(c *Client, planned int) int {
	if c != nil {
		if v := c.Look(); v != nil && v.Open != nil {
			for _, x := range r.Chats {
				if x.ID != "" && x.Gone == "" && v.Open.Ref == r.refOf(x) {
					return x.Slot
				}
			}
			for _, x := range r.Chats { // the client has just begun it, and no record names it yet
				if x.ID == "" && x.Gone == "" && x.First != "" && r.tookBy[x.First] == c {
					return x.Slot
				}
			}
		}
	}
	return planned
}

// Do carries out one step.
func (r *Runner) Do(s Step) {
	w := r.W
	w.K.Trace.Note("plan", "step", s.String())
	c := r.client(s.On)
	if c != nil && (s.Do == "send" || s.Do == "edit") { // the box is taken until the edited text is in it and sent again
		w.Run(5*time.Second, func() bool { return !r.editing[c] })
	}
	if x := r.Chats[s.Chat]; c != nil && x != nil && s.Do != "start" { // nobody can do anything with a conversation that is not there yet
		w.Run(10*time.Second, func() bool { return x.starting == nil || !x.starting.Running() })
	}
	if c != nil && (s.Do == "open" || s.Do == "leave") {
		r.turned[c] = w.Now().Microseconds()
	}
	switch s.Do {
	case "send", "stop", "edit", "remove": // these go to whatever is on the screen
		s.Chat = r.onScreen(c, s.Chat)
	}
	chat := r.Chats[s.Chat]
	if faultSteps[s.Do] {
		r.disturb(s.Do)
	}
	switch s.Do {
	case "start":
		r.Chats[s.Chat] = &Chat{Slot: s.Chat, First: markerOf(s.Text), Host: s.Host}
		form := map[string]any{"do": "start", "text": s.Text, "cwd": w.path("home/work")}
		if w.Far != nil {
			form["host"], form["cwd"] = cmp.Or(s.Host, "local"), filepath.Join(w.Root, s.Host, "home/work")
		}
		// These forms ask for a model only by refusing to start.
		if c != nil && (c.Host.Kind == "expo" || c.Host.Kind == "web" && s.Host != "") {
			form["model"] = "sim/sim-1"
		}
		r.submit(c, s, form)
	case "send":
		if chat != nil && chat.instead != 0 {
			s.Chat = chat.instead
		}
		r.submit(c, s, map[string]any{"do": "send", "text": s.Text, "mode": orAuto(s.Mode)})
	case "open":
		if chat != nil && chat.ID != "" {
			r.act(c, map[string]any{"do": "open", "session": r.refOf(chat)})
		}
	case "leave":
		r.act(c, map[string]any{"do": s.Do})
	case "stop":
		stopped := func(taken bool, _ string) {
			if taken && chat != nil {
				r.Ends = append(r.Ends, End{chat.ID, w.Now().Microseconds(), "stopped"})
			}
		}
		for range 30 { // the button may not be there yet, or be asleep because it has just come up
			if ok, why := r.actThen(c, map[string]any{"do": "stop"}, stopped); ok || why == "pending" {
				stopped(ok, why)
				break
			}
			if s.When == nil {
				break
			}
			w.Run(50*time.Millisecond, nil)
		}
	case "rename":
		if chat != nil && chat.ID != "" {
			r.act(c, map[string]any{"do": "rename", "session": r.refOf(chat), "title": s.Text})
		}
	case "archive":
		if chat != nil && chat.ID != "" {
			r.act(c, map[string]any{"do": "archive", "session": r.refOf(chat)})
		}
	case "answer":
		if s.When == nil || s.When.For == 0 {
			r.answer(c, s.N)
			break
		}
		// The question may still be on its way, and be there before the client
		// lets anybody answer it.
		for end := w.Now() + ms2(int(s.When.For)) + time.Second; w.Now() < end; w.Run(50*time.Millisecond, nil) {
			if r.asks(c, end-w.Now()); r.answer(c, s.N) {
				break
			}
		}
	case "remove", "edit":
		r.pending(c, s)
	case "kill":
		if s.On == "hub" {
			r.stopHub(s, func(p *kernel.Proc) { w.K.Kill(p, "killed by the plan") })
		} else if chat != nil && chat.Daemon != nil {
			w.K.Kill(chat.Daemon, "killed by the plan")
		}
	case "term":
		r.stopHub(s, func(p *kernel.Proc) { w.K.Signal(p, syscall.SIGTERM) })
	case "hold": // what goes on meanwhile is the model's
	case "crash":
		at := map[string]kernel.CrashPoint{"during": kernel.During, "after": kernel.After}[s.Mode]
		if s.On == "hub" {
			r.stopHub(s, func(p *kernel.Proc) { arm(p, s, at) })
		} else if chat != nil && chat.Daemon != nil && !chat.Daemon.Exited {
			arm(chat.Daemon, s, at)
		}
	case "restart":
		_, _ = w.K.Start(kernel.Spec{Label: "restarter", Exe: w.path("bin/evener"), Argv: []string{w.path("bin/evener"), "hub", "restart"},
			Env: w.env(), Cwd: w.path("home"), Stdout: w.path("log/restart.log")})
	case "cut":
		l := r.links[s.On]
		l.Refuse = true
		l.Reset(s.Mode == "silent")
		r.later("cut "+s.On, s.For, func() { l.Refuse = false })
	case "vanish":
		r.links[s.On].Vanish()
		r.vanished = w.Now()
	case "stall":
		l := r.links[s.On]
		l.Down = true
		r.later("stall "+s.On, s.For, l.Heal)
	case "reload":
		if c.Running() {
			c.Stop(s.Mode == "crash")
			r.later("reload "+s.On, s.For, func() { _ = c.Start() })
		}
	case "hide":
		if c.Running() {
			c.do(map[string]any{"op": "visibility", "state": s.Mode})
			back := "visible"
			if s.Mode == "offline" {
				back = "online"
				r.links[s.On].Refuse = true
				r.links[s.On].Reset(true)
			}
			r.later("hide "+s.On, s.For, func() {
				r.links[s.On].Refuse = false
				if c.Running() {
					c.do(map[string]any{"op": "visibility", "state": back})
				}
			})
		}
	case "full":
		w.K.Disk.FullAfter = int64(s.N)
		r.later("full disk", s.For, func() { w.K.Disk.Full, w.K.Disk.FullAfter = false, -1 })
	case "slowdisk":
		w.K.Disk.SyncDelay = ms2(s.N)
		r.later("slow disk", s.For, func() { w.K.Disk.SyncDelay = 0 })
	default:
		if do := stepVerb(s.Do); do != nil {
			do(r, c, s)
			return
		}
		w.fault("harness", "unknown step "+s.Do)
	}
}

// faultSteps are the steps that disturb the installation.
var faultSteps = map[string]bool{
	"kill": true, "term": true, "crash": true, "restart": true, "cut": true, "vanish": true, "stall": true, "reload": true, "hide": true,
	"full": true, "slowdisk": true, "power": true,
}

func arm(p *kernel.Proc, s Step, at kernel.CrashPoint) {
	if s.Text != "" {
		p.CrashAtFile(s.Text, s.N, at)
		return
	}
	p.CrashAt(s.N, at)
}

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

// stopHub ends the hub some way and starts it again later, as its service
// manager would.
func (r *Runner) stopHub(s Step, stop func(p *kernel.Proc)) {
	w := r.W
	p := w.Hub
	if p == nil || p.Exited || p.Ending {
		return
	}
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

func (r *Runner) act(c *Client, action map[string]any) (bool, string) {
	return r.actThen(c, action, nil)
}

// actThen performs an action. If the client can only finish it later, done
// hears how it ended; otherwise the result says so at once.
func (r *Runner) actThen(c *Client, action map[string]any, done func(taken bool, why string)) (bool, string) {
	if c == nil || !c.Running() {
		return false, "the client is not running"
	}
	taken, why, pending := c.Act(action)
	if pending != "" {
		why = "pending"
		if done != nil {
			r.acting[pending] = done
		}
	}
	r.W.K.Trace.Note(c.ID, "act", fmt.Sprintf("%v taken=%v %s", action["do"], taken, why))
	if !taken {
		r.refused(c, fmt.Sprint(action["do"]), why)
	}
	return taken, why
}

func (r *Runner) submit(c *Client, s Step, action map[string]any) {
	x := &Submission{Marker: markerOf(s.Text), Client: s.On, Chat: s.Chat, Mode: s.Mode, At: r.W.Now().Microseconds(), text: s.Text}
	attach(action, s.Text)
	r.Sent = append(r.Sent, x)
	if c == nil || !c.Running() {
		x.Why = "the client is not running"
		return
	}
	if held := r.pressAgain(c, action["do"] == "start", x.Marker); held != "" {
		x.Why = "the box still holds " + held
		for _, y := range r.Sent {
			if y.Marker == held && action["do"] == "start" {
				r.Chats[s.Chat].instead = y.Chat
			}
		}
		return
	}
	x.starting, x.boot = action["do"] == "start", c.Boot
	if action["do"] == "send" { // the screen may have changed while the box was cleared
		x.Chat = r.onScreen(c, x.Chat)
	}
	taken, why, pending := c.Act(action)
	note := func(taken bool, why string) {
		x.Taken, x.Why = taken, why
		if taken || why == "abandoned" { // it may be on its way all the same
			x.moved = action["do"] == "send" && x.Chat != r.onScreen(c, x.Chat)
		}
		if chat := r.Chats[s.Chat]; x.starting && chat != nil {
			chat.starting = nil
		}
		if taken {
			r.tookBy[x.Marker] = c
		} else {
			r.refused(c, cmp.Or(map[bool]string{true: "start"}[x.starting], "take message "+x.Marker), why)
		}
		r.W.K.Trace.Note(x.Client, "sent", fmt.Sprintf("%s taken=%v %s", x.Marker, taken, why))
	}
	if pending != "" {
		x.Why = "the form never became ready"
		r.acting[pending] = note
		if chat := r.Chats[s.Chat]; x.starting && chat != nil {
			chat.starting = c
		}
		return
	}
	note(taken, why)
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
	do := "send"
	if starting {
		do = "start"
	}
	r.act(c, map[string]any{"do": do})
	r.W.Run(100*time.Millisecond, nil)
	if again := left(); again != "" {
		return again
	}
	r.tookBy[held] = c
	for _, x := range r.Sent {
		if x.Marker == held {
			x.again = true
		}
	}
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
	Aside  string   `json:"aside"` // what the closed new-session form holds until it is opened again
	Toasts []string `json:"toasts"`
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
	Ref       string `json:"ref"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	Loading   bool   `json:"loading"`
	Error     string `json:"error"`
	Rows      []Row  `json:"rows"`
	Pending   []Row  `json:"pending"`
	Draft     Draft  `json:"draft"`
	CanSend   bool   `json:"canSend"`
	CanStop   bool   `json:"canStop"`
	HasOlder  bool   `json:"hasOlder"`
	Questions []struct {
		Batch     string `json:"batch"`
		Sending   bool   `json:"sending"`
		Questions []struct {
			Key string `json:"key"`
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
}

// Look reads what a client shows.
func (c *Client) Look() *ViewState {
	if !c.Running() {
		return nil
	}
	raw := c.View()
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

// answer picks an answer to the first question on the screen. It reports
// whether the client sends it.
func (r *Runner) answer(c *Client, pick int) bool {
	if c == nil {
		return false
	}
	v := c.Look()
	if v == nil || v.Open == nil || len(v.Open.Questions) == 0 {
		return false
	}
	var answers []string
	for range v.Open.Questions[0].Questions {
		answers = append(answers, []string{"left", "right"}[pick%2])
	}
	taken, why := r.act(c, map[string]any{"do": "answer", "answers": answers})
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
	for _, x := range r.Sent {
		x.leaving = x.leaving || x.Marker == was
	}
	done := func(taken bool, _ string) {
		delete(r.editing, c)
		if !taken {
			// The app says that the message still waits, though its text is
			// in the box already. The person leaves it to the queue.
			if v := c.Look(); s.Do == "edit" && v != nil && v.Open != nil && markerOf(v.Open.Draft.Text) == was && was != "" {
				r.act(c, map[string]any{"do": "draft", "text": ""})
			}
			return
		}
		delete(r.unsure, was)
		r.withdraw(was, how)
		// The text went back to the box of its own conversation, where a
		// person who has opened another one meanwhile finds it later.
		if now := c.Look(); s.Do == "edit" && now != nil && now.Open != nil && now.Open.Ref == v.Open.Ref {
			r.submit(c, s, map[string]any{"do": "send", "text": s.Text, "mode": "auto"})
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

func (r *Runner) withdraw(marker, how string) {
	for _, x := range r.Sent {
		if x.Marker == marker {
			x.Withdrawn = how
		}
	}
}

// asks waits until the client shows a question, but no longer than limit.
func (r *Runner) asks(c *Client, limit time.Duration) {
	seen := -1
	r.W.Run(limit, func() bool {
		if c == nil || c.did == seen {
			return c == nil
		}
		seen = c.did
		v := c.Look()
		return v != nil && v.Open != nil && len(v.Open.Questions) > 0
	})
}

// await lets the installation run until the condition of a step holds, and
// returns how long that took. A process that is gone may be on its way back.
func (r *Runner) await(s Step) time.Duration {
	w, start := r.W, time.Now()
	limit := ms2(int(s.When.Limit))
	if c := r.client(s.When.On); c != nil {
		if s.When.Ask {
			r.asks(c, limit)
			return time.Since(start)
		}
		from := c.frames
		w.Run(limit, func() bool { return c.frames >= from+s.When.Op })
		return time.Since(start)
	}
	if s.When.From != "" {
		n := r.moments(s.When.From, s.Chat)
		w.Run(limit, func() bool { return r.moments(s.When.From, s.Chat) > n })
		if s.When.Op == 0 {
			w.Run(ms2(int(s.When.For)), nil)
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
		return p == nil && !r.expected(s.Chat) || p != nil && !p.Exited && !p.Ending
	})
	if p == nil || p.Exited || p.Ending {
		return time.Since(start)
	}
	met := false
	p.HoldAt(&kernel.Hold{
		Op: s.When.Op, File: s.When.File, Quiet: ms2(int(s.When.Quiet)), After: s.When.After, For: ms2(int(s.When.For)),
		Locks: s.When.Locks, Any: s.When.Any, Begin: func() { met = true },
	})
	w.Run(limit-time.Since(start), func() bool { return (met && s.When.Locks == 0) || simrt.Stalled() != nil })
	p.HoldAt(nil)
	if s.When.Locks > 0 {
		w.K.Trace.Note("plan", "stall", where(simrt.Stalled()))
		simrt.Stall(0, 0, 0, 0)
	}
	return time.Since(start)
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
		simrt.Lag(uint32(uint64(r.Plan.Lag) << 32 / 1e6))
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
		if s.When != nil {
			base = base.Add(r.await(s))
		}
		if w.stopped() {
			return
		}
		r.files.look()
		r.Do(s)
	}
	w.Run(time.Second, nil)
}

func (w *World) stopped() bool {
	for _, p := range w.Problems {
		if p.Kind == "spin" || p.Kind == "harness" {
			return true
		}
	}
	return false
}

func (r *Runner) refOf(c *Chat) string { return cmp.Or(c.Ref, cmp.Or(c.Host, "local")+":"+c.ID) }

func base(path string) string { return filepath.Base(path) }
