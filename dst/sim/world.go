//go:build dst

// Package sim runs a whole Evener installation - hub, session daemons, model
// provider and clients - inside one process under a seed, breaks it, and
// checks that nothing was lost, repeated or put out of order.
package sim

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime/pprof"
	"simrt"
	"syscall"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// Epoch is when every run begins.
var Epoch = time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)

// Config selects one run.
type Config struct {
	Seed  uint64
	Root  string
	Keep  bool // keep the disk afterwards
	Trace bool
	Film  bool
	Echo  bool
	Limit time.Duration // simulated time

	Memory int // MB that it may take
}

// World is one simulated installation.
type World struct {
	Config
	K        *kernel.Kernel
	Hub      *kernel.Proc
	Off      bool // the machine has no power
	HubPort  int
	Provider *Provider
	Far      *Far                                     // the second machine, in runs that have one
	Asks     func(args []string) []string             // may change what a command that came through ssh is told
	Says     func(command string, data []byte) []byte // and what it answers
	Start    time.Time

	Clients []*Client
	faults  map[string]func() // by storage: what hears that its fault has struck
	Ran     []*Execution
	OnAct   func(id string, end ActEnd) // an action finished late
	// OnAsk hears the requests of clients by method, OnTell the notifications they get.
	OnAsk, OnTell map[string]func(c *Client, message []byte)
	waits         map[string]string // the marker of a queued message by its conversation and entry
	OnStill       func()            // called when nothing is left to do at an instant
	saved         int               // writes to session records
	frames        int               // messages clients sent
	repeats       map[string]int    // notices by client and method, while the runner listens

	troubles []*trouble
	Asked    map[string]int // what clients asked the hub for, and how often
	Refusals []Refusal
	// asleep reports whether a conversation has had no program since some moment
	// and nobody has tried to start one.
	asleep   func(thread string, since int64) bool
	late     []late                   // requests that people waited for
	agreed   map[string]int64         // by marker: when the hub first said that it has the message
	backs    []*back                  // requests to take a waiting message back
	first    map[string]int64         // when a mutation was asked for the first time
	said     map[string]telling       // by recording, entry and version
	unnamed  map[string]bool          // notices that do not say what they are
	Recorded map[string]Shown         // the model's words and calls that clients were told are recorded
	Warned   map[string]time.Duration // what sessions warned people of, as templates, and when first
	Decided  []*Decision
	posed    map[string]*question                   // the questions that clients were told of, by call
	put      map[string]*question                   // those that wait for an answer, by conversation
	ended    map[string]bool                        // goals that no longer stand, as a client was told
	unsure   []ask                                  // reshaping requests of which nobody has heard the end
	Requests map[string]request                     // what sessions asked permission for, by request
	OnReply  func(from ask, result json.RawMessage) // hears of new, cleared and deleted conversations
	Serves   func(ref string) string                // the session that now stands behind an address
	OnTold   func(from ask, result json.RawMessage) // hears what an answer says about a Clear whose own answer is missing
	busy     map[string]bool                        // conversations that run a turn, as last told to any client
	heeded   []heeded
	errands  []*errand // what clients wanted of conversations, whatever became of it
	replies  []ask     // replies to questions that the hub took
	wakes    []ask     // requests that have a conversation go on
	at       []alarm
	going    int // how deep the programs or a client are being let go on
	burst    struct {
		until time.Duration
		from  int
	}
	turns    int  // of Run's loop
	full     bool // it was ended because it took too much memory
	large    bool // it has waited until it is the only large run
	Problems []Problem
	Asides   []Problem // steps of a drawn plan that came to nothing
	Known    []Problem // happened as an open case of docs/product/friction.md says
}

// Problem is something that must never happen.
type Problem struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	At     int64  `json:"at"`              // simulated microseconds
	Moved  bool   `json:"moved,omitempty"` // the step that -sweep moves never came to its write
	heard  bool   // it was noticed as it happened, not found by looking
}

func (w *World) fault(kind, detail string) { w.faultAt(w.Now(), kind, detail) }

// faultAt reports what turned out only later to have been wrong at a time.
func (w *World) faultAt(at time.Duration, kind, detail string) {
	if len(detail) > 3000 {
		detail = detail[:2000] + " ... " + detail[len(detail)-500:]
	}
	w.Problems = append(w.Problems, Problem{Kind: kind, Detail: detail, At: at.Microseconds(), heard: w.going > 0})
	w.K.Trace.Note("checker", "PROBLEM", kind+": "+detail)
}

func (w *World) known(id, detail string) {
	w.Known = append(w.Known, Problem{Kind: id, Detail: detail, At: w.Now().Microseconds()})
	w.K.Trace.Note("checker", "known", id+": "+detail)
}

type alarm struct {
	when time.Time
	f    func()
}

const (
	hubPort      = 9180
	providerPort = 9100
	token        = "simulated-hub-token-simulated-hub-token-0001"
)

func mix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// NewWorld lays out a fresh disk and starts the machine.
func NewWorld(c Config, programs map[string]kernel.Program, yield int) (*World, error) {
	if c.Limit == 0 {
		c.Limit = 5 * time.Minute
	}
	simrt.Reseed(mix(c.Seed), mix(c.Seed^0x5eed), uint32(yield)*4294967, Epoch.UnixNano(), kernel.ImageBase())
	w := &World{Config: c, HubPort: hubPort, Start: Epoch, busy: map[string]bool{}, faults: map[string]func(){}, unnamed: map[string]bool{}, said: map[string]telling{}, first: map[string]int64{}, agreed: map[string]int64{},
		Asked: map[string]int{}, Requests: map[string]request{}, Recorded: map[string]Shown{}, ended: map[string]bool{}, Warned: map[string]time.Duration{}, posed: map[string]*question{}, put: map[string]*question{},
		waits: map[string]string{}, OnAsk: map[string]func(*Client, []byte){}, OnTell: map[string]func(*Client, []byte){}}
	for _, d := range []string{".proc", "bin", "home/.config/evener", "home/.local/state/evener", "tmp", "home/work", "log"} {
		if err := os.MkdirAll(filepath.Join(c.Root, d), 0o700); err != nil {
			return nil, err
		}
	}
	k := kernel.New(c.Root)
	k.Trace.Start = Epoch
	k.Trace.On, k.Trace.Echo = c.Trace, c.Echo
	w.K = k
	w.noteWalk()
	if c.Echo {
		k.Outside = map[string]int{}
	}
	starts := rand.New(rand.NewPCG(c.Seed, 0x57a27))
	k.Startup = func(p *kernel.Proc) time.Duration {
		switch filepath.Base(p.Exe) {
		case "evener":
			return 60*time.Millisecond + time.Duration(starts.Int64N(int64(200*time.Millisecond)))
		case "sh", "bash":
			return time.Millisecond + time.Duration(starts.Int64N(int64(4*time.Millisecond)))
		}
		return 0
	}
	k.Teardown = func(p *kernel.Proc) time.Duration {
		if filepath.Base(p.Exe) != "evener" {
			return 0
		}
		longest := []time.Duration{3 * time.Millisecond, 40 * time.Millisecond, 400 * time.Millisecond}[starts.IntN(3)]
		return 1 + time.Duration(starts.Int64N(int64(longest)))
	}
	k.OnGap = func(p *kernel.Proc, what string) {
		w.fault("harness", p.Label+" needs "+what+", which this machine lacks")
	}
	k.OnPanic = func(p *kernel.Proc, text string) { w.fault("panic", p.Label+": "+text) }
	for name, p := range programs {
		k.Programs[name] = p
		if err := w.file("bin/"+name, "#!simulated\n", 0o755); err != nil {
			return nil, err
		}
	}
	w.Provider = newProvider(w)
	k.Programs["provider"] = w.Provider.run
	for _, name := range []string{"sh", "bash"} {
		k.Programs[name] = w.shell
		if err := w.file("bin/"+name, "#!simulated\n", 0o755); err != nil {
			return nil, err
		}
	}
	k.Programs["client"] = func(*kernel.Proc) int { select {} }
	files := map[string]string{
		"home/.config/evener/hub.toml":        hubTOML,
		"home/.local/state/evener/auth-token": token + "\n",
		"home/.config/evener/providers.toml":  fmt.Sprintf(providersTOML, providerPort),
	}
	for name, text := range files {
		if err := w.file(name, text, 0o600); err != nil {
			return nil, err
		}
	}
	return w, nil
}

const hubTOML = `addr = "127.0.0.1:9180"
plugin_auto_upgrade = false
`

const providersTOML = `default = "sim"

[providers.sim]
base = "openai-compatible"
base_url = "http://127.0.0.1:%d/v1"
api_key = "sim-key"
session_affinity_headers = true
`

func (w *World) path(name string) string { return filepath.Join(w.Root, name) }

func (w *World) file(name, text string, mode os.FileMode) error {
	return os.WriteFile(w.path(name), []byte(text), mode)
}

func (w *World) env() []string { return envAt(w.Root) }

// envAt is the environment of programs on the machine whose files are in root.
func envAt(root string) []string {
	return []string{
		"HOME=" + filepath.Join(root, "home"),
		"PATH=" + filepath.Join(root, "bin"),
		"SHELL=" + filepath.Join(root, "bin/sh"),
		"TMPDIR=" + filepath.Join(root, "tmp"),
		"USER=sim", "LOGNAME=sim", "LANG=C.UTF-8", "TERM=dumb", "TZ=UTC",
		"EVENER_OFFLINE=1",
	}
}

// StartProvider starts the model provider.
func (w *World) StartProvider() error {
	_, err := w.K.Start(kernel.Spec{Label: "provider", Exe: w.path("bin/provider"), Argv: []string{"provider"}, Env: w.env()})
	return err
}

// StartHub starts the hub.
func (w *World) StartHub() error {
	if w.Far != nil {
		w.Far.startOver()
	}
	p, err := w.K.Start(kernel.Spec{Label: "hub", Exe: w.path("bin/evener"), Argv: []string{w.path("bin/evener"), "hub"},
		Env: w.env(), Cwd: w.path("home"), Stdout: w.path("log/hub.log")})
	w.Hub = p
	return err
}

// Now is the simulated time since the run began.
func (w *World) Now() time.Duration { return time.Since(w.Start) }

// After runs f from the driver once d has passed.
func (w *World) After(d time.Duration, f func()) {
	a := alarm{time.Now().Add(d), f}
	i := len(w.at)
	for i > 0 && w.at[i-1].when.After(a.when) {
		i--
	}
	w.at = append(w.at[:i], append([]alarm{a}, w.at[i:]...)...)
}

// stepBudget bounds the goroutine switches without a moment of rest; past it,
// some loop is spinning. After every stepSlice of them the world goes on around
// the programs, because time does.
const (
	stepBudget = 5_000_000
	stepSlice  = 2000
)

// Run lets the installation live until stop returns true or the time limit
// passes. It reports whether stop was satisfied.
func (w *World) Run(limit time.Duration, stop func() bool) bool {
	w.going++
	defer func() { w.going-- }()
	end, spent := time.Now().Add(limit), 0
	for {
		if w.stopped() || w.runaway(spent > 0) {
			return false
		}
		next, busy := simrt.WaitIdle(stepSlice)
		if busy {
			if spent += stepSlice; spent >= stepBudget {
				w.fault("spin", "a loop is spinning: no goroutine waits")
				return false
			}
		} else if spent = 0; stop != nil && stop() {
			return true
		}
		now := time.Now()
		if w.stepClients(now) && !busy { // a busy program may keep them busy too
			continue
		}
		if len(w.at) > 0 && !w.at[0].when.After(now) {
			a := w.at[0]
			w.at = w.at[1:]
			a.f()
			continue
		}
		if busy {
			continue
		}
		if w.OnStill != nil {
			w.OnStill()
		}
		if !now.Before(end) {
			return false
		}
		t := end.UnixNano()
		if next != 0 && next < t {
			t = next
		}
		if len(w.at) > 0 && w.at[0].when.UnixNano() < t {
			t = w.at[0].when.UnixNano()
		}
		for _, c := range w.Clients {
			if c.Running() && !c.timer.IsZero() && c.timer.UnixNano() < t {
				t = c.timer.UnixNano()
			}
		}
		simrt.Advance(t)
	}
}

const (
	burstLimit = 100_000 // events in one simulated second; a busy one has a few thousand
	largeRun   = 1500    // MB; most runs need a few hundred
)

// runaway ends a run that would not end by itself: a loop in which some time
// passes, or one that holds on to more and more memory.
func (w *World) runaway(busy bool) bool {
	if now := w.Now(); now >= w.burst.until {
		w.burst.until, w.burst.from = now+time.Second, w.K.Trace.Count
	} else if n := w.K.Trace.Count - w.burst.from; n > burstLimit {
		w.fault("spin", fmt.Sprintf("a loop never rests: more than %d events in a second", burstLimit))
		return true
	}
	if w.turns++; !busy && w.turns%1024 != 0 {
		return false
	}
	mb := memoryMB()
	if mb > w.Memory {
		w.full = true
		w.fault("harness", fmt.Sprintf("this run used more than %d MB", w.Memory))
		if w.Keep { // log/heap tells what holds it
			if f, err := os.Create(w.path("log/heap")); err == nil {
				_ = pprof.Lookup("heap").WriteTo(f, 0)
				f.Close()
			}
		}
		return true
	}
	if mb > largeRun && !w.large {
		w.large = true
		waitForMemory()
	}
	return false
}

// waitForMemory waits until no other large run is under way on this machine, in
// this simulator or another one. The run does not notice, because only real
// time passes. The lock lasts until this process ends. A result of one byte
// tells the supervisor that the run waits.
func waitForMemory() {
	fd, err := syscall.Open("/dev/shm/evener-dst/large", syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o644)
	if err != nil || syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		return
	}
	_, _ = syscall.Pwrite(resultFile, statm[:1], 0)
	for syscall.Flock(fd, syscall.LOCK_EX) == syscall.EINTR {
	}
	_ = syscall.Ftruncate(resultFile, 0)
}

// memoryMB is what this process holds, simulated programs included. It does
// not allocate: a run must not depend on when it is asked.
func memoryMB() int {
	fd, err := syscall.Open("/proc/self/statm", syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return 0
	}
	defer syscall.Close(fd)
	n, _ := syscall.Read(fd, statm[:])
	pages, field := 0, 0
	for _, c := range statm[:max(n, 0)] {
		if c == ' ' {
			field++
		} else if field == 1 {
			pages = pages*10 + int(c-'0')
		}
	}
	return pages * os.Getpagesize() >> 20
}

var statm [128]byte

// stepClients runs one client that has something due, chosen by the seed.
func (w *World) stepClients(now time.Time) bool {
	n := len(w.Clients)
	if n == 0 {
		return false
	}
	at := int(simrt.Draw() % uint64(n))
	for i := range n {
		if w.Clients[(at+i)%n].step(now) {
			return true
		}
	}
	return false
}

// Close ends the run and frees its disk.
func (w *World) Close() {
	w.K.Stop()
	simrt.WaitIdle(stepBudget)
}

var _ = syscall.SIGKILL
