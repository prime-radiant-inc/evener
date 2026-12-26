//go:build dst

// Package kernel is a small simulated operating system. Real hub and daemon
// programs run on it as processes inside one real process: they get their own
// pids, environments, descriptors, signals, sockets and clock, and can be
// killed at any system call. Files are real files on a RAM disk, reached
// through real system calls that pass through here first.
//
// Everything here runs without locks. The runtime runs one goroutine at a
// time, and kernel code never blocks or yields while it changes shared state.
package kernel

import (
	"bytes"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"simrt"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Program is a simulated executable. It returns its exit code.
type Program func(p *Proc) int

// Proc is a simulated process.
type Proc struct {
	k          *Kernel
	On         *Machine
	Pid        int
	Ppid       int
	Pgid       int
	Sid        int
	Label      string
	Argv       []string
	Exe        string
	Cwd        string
	Start      int64
	Image      int32  // the current program image; exec replaces it
	Why        string // how it ended
	Ending     bool   // it runs no more, but the kernel is still taking it down
	Exited     bool
	dark       bool      // its machine lost power and is not back yet
	Crashed    bool      // by CrashAt
	LastWord   string    // the last line that it wrote to standard error, if it gave up by itself
	Told       bool      // it was sent a signal that ends a program
	Fell       time.Time // when it ran for the last time, once it has ended
	WaitStatus uint32
	reaped     bool

	fds     map[int]*file
	stdio   [3]int
	passed  []int // what the parent passed on beyond stdio, as numbers from 3
	conns   map[*Conn]bool
	lists   map[*Listener]bool
	umask   int
	Ops     int // state-changing system calls made so far
	crashAt int // crash when Ops reaches this; 0 is never
	crashTo CrashPoint
	crashIn string // count only calls on files whose path contains this
	hold    *Hold
	failure *Failure
	lastOp  time.Time
	onExit  []func()
}

// CrashPoint says where in the chosen system call a crash lands.
type CrashPoint int

const (
	Before CrashPoint = iota // the call has no effect
	During                   // a write lands in part
	After                    // the call takes effect but the process never learns
)

type file struct {
	fd      int
	path    string
	flags   int
	cloexec bool
	locked  int // LOCK_SH, LOCK_EX or 0
	dev     uint64
	ino     uint64
	pidfd   *Proc
	pidW    int // write end that hangs up at exit
}

// Kernel runs the simulated machines. Most runs have one.
type Kernel struct {
	Root     string // directory every simulated path lives under
	Programs map[string]Program
	// Unknown handles an executable no program is registered for.
	Unknown func(argv0 string, argv []string) Program
	Net     *Network
	Trace   *Trace
	Disk    Disk // of the first machine

	machines []*Machine
	images   map[int32]*Proc
	owner    map[int]*Proc
	waits    []*pending
	scratch  []byte
	// Outside counts absolute paths used outside Root, when not nil.
	Outside map[string]int
	gaps    map[string]int
	locks   map[inode][]recordLock
	OnExit  func(p *Proc)
	// OnImage is told of every program that begins, in a new process or in
	// place of the program a process ran before.
	OnImage func(p *Proc)
	// Edit may change in place what a process is about to write to a file.
	Edit func(p *Proc, path string, data []byte)
	// Startup says how long a program takes to load before it does anything.
	// Programs rely on it: a process that records its own start in the clock
	// tick it was created in looks like one that reused a process id.
	Startup func(p *Proc) time.Duration
	// Teardown says how long the kernel needs to take a stopped program down.
	Teardown func(p *Proc) time.Duration
	OnSpawn  func(p *Proc)
	OnLife   func(p *Proc, what Life) // hears of the turning points of processes
	// SharedLocks counts locks in shared memory that dead processes held.
	SharedLocks int
	classes     *[1024]uint8 // which system calls are looked at
	OnPanic     func(p *Proc, text string)
	OnGap       func(p *Proc, what string) // see gap
	stopping    bool
}

// Disk holds the file system faults in force.
type Disk struct {
	Full      bool
	Short     func()        // called when there is no room for a write, or not for all of it
	FullAfter int64         // bytes left before Full; ignored when negative
	SyncDelay time.Duration // how long fsync takes
	Slowed    func()        // called when somebody waits for that
	Bad       []*BadFiles
	Written   int64
}

// within reports whether a path contains part. A part that ends in $ is the end
// of the path, which tells a record from the index beside it.
func within(path, part string) bool { return strings.Contains(path+"$", part) }

// BadFiles makes some files fail, as a bad sector, a lost network disk or a
// denied permission does.
type BadFiles struct {
	Match string        // part of the path below the root
	Op    string        // read, write, sync or replace (rename and unlink)
	Errno syscall.Errno // 0 for files that are only slow
	After time.Duration // how long the disk takes, or tries before it gives up
	Begin func()        // called whenever it strikes, but not when only a temporary file cannot be removed
}

// AddBad makes files of a machine fail until gone is called. Programs read so
// often that this is only looked at while some reads are to fail or to be slow.
func (m *Machine) AddBad(b *BadFiles) (gone func()) {
	d := m.Disk
	d.Bad = append(d.Bad, b)
	m.k.watchReads()
	return func() {
		d.Bad = slices.DeleteFunc(d.Bad, func(x *BadFiles) bool { return x == b })
		m.k.watchReads()
	}
}

// reads are the calls that read a file which is open.
var reads = []int{unix.SYS_READ, unix.SYS_READV, unix.SYS_PREAD64}

func (k *Kernel) watchReads() {
	t := *k.classes
	if slices.ContainsFunc(k.machines, func(m *Machine) bool {
		return slices.ContainsFunc(m.Disk.Bad, func(b *BadFiles) bool { return b.Op == "read" })
	}) {
		for _, nr := range reads {
			t[nr] = always
		}
	}
	simrt.SetClass(&t)
}

func (d *Disk) bad(op, path string) *BadFiles {
	for _, b := range d.Bad {
		if b.Op == op && within(path, b.Match) {
			return b
		}
	}
	return nil
}

type pending struct {
	gp    uintptr
	image int32
	try   func() (r1, errno uintptr, done bool)
	reads bool // it waits for a pipe to have something to read
}

var (
	current   *Kernel
	nextImage int32
)

// New makes a kernel with one machine, whose files live under root, and makes
// it current.
func New(root string) *Kernel {
	k := &Kernel{
		Root:     root,
		Programs: map[string]Program{},
		images:   map[int32]*Proc{},
		owner:    map[int]*Proc{},
		gaps:     map[string]int{},
		locks:    map[inode][]recordLock{},
		scratch:  make([]byte, 0, 4096),
	}
	k.newMachine(root, &k.Disk)
	k.Net = newNetwork(k)
	k.Trace = &Trace{k: k}
	k.classes = classes()
	k.watchReads()
	current = k
	return k
}

var installed bool

// Install connects the patched runtime to whichever machine is current. It
// is called once per real process, from the simulator's own goroutine.
func Install() {
	if installed {
		return
	}
	installed = true
	simrt.ForkExec = func(argv0 string, argv []string, attr any) (int, error) {
		return current.forkExec(argv0, argv, attr.(*syscall.ProcAttr))
	}
	simrt.Exec = func(argv0 string, argv []string, envv []string) error { return current.exec(argv0, argv, envv) }
	simrt.Exit = func(code int) { current.exitCurrent(uint32(code&0xff) << 8) }
	simrt.Raise = func(sig int) { current.raise(syscall.Signal(sig)) }
	simrt.Executable = func() (string, error) {
		if p := current.self(); p != nil {
			return p.Exe, nil
		}
		return "", syscall.ENOENT
	}
	simrt.OnPanic(func(v any) { current.panicked(v) })
	installNet()
	simrt.SetClass(classes())
	go trapLoop()
}

func trapLoop() {
	var a [6]uintptr
	for {
		gp, trap, image := simrt.NextTrap(&a)
		k := current
		p := k.images[image]
		if p == nil {
			simrt.Finish(gp, ^uintptr(0), 0, uintptr(syscall.ESRCH), true)
			continue
		}
		k.trap(p, gp, trap, a)
	}
}

func (k *Kernel) self() *Proc { return k.images[simrt.Node()] }

// Self is the process of the calling goroutine.
func Self() *Proc {
	if current == nil {
		return nil
	}
	return current.self()
}

// Procs lists the live processes by machine and pid.
func (k *Kernel) Procs() []*Proc {
	var out []*Proc
	for _, m := range k.machines {
		out = append(out, m.Procs()...)
	}
	return out
}

// Life is a turning point of a process.
type Life int

const (
	Spawned Life = iota // it was created and begins to load
	Listens             // it accepts connections from now on
	Called              // somebody has connected to it
	Dying               // it runs no more, but others still find it
	Dead                // it is gone, and its connections are closed
)

func (k *Kernel) lives(p *Proc, what Life) {
	if k.OnLife != nil {
		k.OnLife(p, what)
	}
}

// Spec describes a process to start.
type Spec struct {
	Label  string
	Exe    string
	Argv   []string
	Env    []string
	Cwd    string
	Stdout string // file to append standard output and error to; "" discards
	Parent *Proc
	On     *Machine // where it runs without a parent; nil is the first machine
}

// Start runs a process from outside the simulation, as init would.
func (k *Kernel) Start(s Spec) (*Proc, error) {
	stdin, err := unix.Open("/dev/null", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	name := s.Stdout
	if name == "" {
		name = "/dev/null"
	}
	out, err := unix.Open(name, unix.O_WRONLY|unix.O_CREAT|unix.O_APPEND|unix.O_CLOEXEC, 0o644)
	if err != nil {
		unix.Close(stdin)
		return nil, err
	}
	errfd, _ := unix.FcntlInt(uintptr(out), unix.F_DUPFD_CLOEXEC, 3)
	return k.spawn(s, [3]int{stdin, out, errfd})
}

func (k *Kernel) program(exe string, argv []string) Program {
	base := filepath.Base(exe)
	if pr := k.Programs[base]; pr != nil {
		return pr
	}
	if k.Unknown != nil {
		return k.Unknown(exe, argv)
	}
	return nil
}

func (k *Kernel) spawn(s Spec, stdio [3]int) (*Proc, error) {
	pr := k.program(s.Exe, s.Argv)
	if pr == nil {
		return nil, syscall.ENOENT
	}
	on := s.On
	if s.Parent != nil {
		on = s.Parent.On
	} else if on == nil {
		on = k.machines[0]
	}
	if on.Off {
		return nil, syscall.EHOSTDOWN
	}
	if !on.countOn() {
		return nil, syscall.EAGAIN
	}
	p := &Proc{k: k, On: on, Pid: on.nextPid, Ppid: 1, Label: s.Label, Argv: append([]string(nil), s.Argv...), Exe: s.Exe,
		Cwd: s.Cwd, Start: time.Now().UnixNano(), fds: map[int]*file{}, stdio: stdio, conns: map[*Conn]bool{}, lists: map[*Listener]bool{}, umask: 0o22}
	if p.Cwd == "" {
		p.Cwd = on.Root
	}
	p.Pgid, p.Sid = p.Pid, p.Pid
	if s.Parent != nil {
		p.Ppid, p.Pgid, p.Sid = s.Parent.Pid, s.Parent.Pgid, s.Parent.Sid
	}
	if p.Label == "" {
		p.Label = p.label()
	}
	for _, fd := range stdio {
		if fd >= 0 {
			k.track(p, fd, "", 0, false)
		}
	}
	on.procs[p.Pid] = p
	k.Trace.add(p, "spawn", strings.Join(p.Argv, " "))
	if k.OnSpawn != nil {
		k.OnSpawn(p)
	}
	k.lives(p, Spawned)
	k.run(p, pr, s.Env)
	return p, nil
}

func (k *Kernel) run(p *Proc, pr Program, env []string) {
	nextImage++
	image := nextImage
	p.Image = image
	k.images[image] = p
	simrt.GoOn(image, func() {
		syscall.SimSetEnviron(env)
		if InitImage != nil {
			InitImage(p)
		}
		if k.OnImage != nil {
			watch(func() { k.OnImage(p) })
		}
		if k.Startup != nil {
			time.Sleep(k.Startup(p))
		}
		code := pr(p)
		k.exitCurrent(uint32(code&0xff) << 8)
	})
}

// InitImage prepares a fresh program image: it gives the image its own copy
// of every package-level variable.
var InitImage func(p *Proc)

// exitCurrent ends the calling process. It never returns.
func (k *Kernel) exitCurrent(status uint32) {
	if p := k.self(); p != nil {
		image := simrt.Node()
		simrt.SetNode(0)
		k.end(p, status, "exit")
		simrt.SetNode(image)
	}
	select {} // this image is dead: the goroutine never runs again
}

// raise sends a signal to the calling process. It returns if the process
// handles or ignores it.
func (k *Kernel) raise(sig syscall.Signal) {
	if signal.SimDeliver(sig) {
		return
	}
	if p := k.self(); p != nil {
		image := simrt.Node()
		simrt.SetNode(0)
		k.end(p, uint32(sig), "unhandled signal")
		simrt.SetNode(image)
	}
	select {} // this image is dead: the goroutine never runs again
}

// panicked ends the calling process the way an uncaught Go panic does.
func (k *Kernel) panicked(v any) {
	p := k.self()
	text := fmt.Sprintf("panic: %v\n\n%s", v, debug.Stack())
	fmt.Fprint(os.Stderr, text)
	if k.OnPanic != nil {
		k.OnPanic(p, text)
	}
	k.exitCurrent(2 << 8)
}

// ImageBase is the number of program images started so far.
func ImageBase() int32 { return nextImage }

// Kill ends a process at once, as SIGKILL does.
func (k *Kernel) Kill(p *Proc, why string) {
	if !p.Exited && !p.Ending {
		k.end(p, uint32(syscall.SIGKILL), why)
	}
}

// Then runs f once the process is gone.
func (p *Proc) Then(f func()) { p.onExit = append(p.onExit, f) }

// CrashAt arms a crash at the n-th state-changing system call from now.
func (p *Proc) CrashAt(n int, at CrashPoint) {
	p.crashAt, p.crashTo, p.crashIn = p.Ops+max(n, 1), at, ""
}

// CrashAtFile arms a crash at the n-th state-changing system call from now on a
// file whose path contains match.
func (p *Proc) CrashAtFile(match string, n int, at CrashPoint) {
	p.crashAt, p.crashTo, p.crashIn = max(n, 1), at, match
}

// Hold makes one state-changing system call of a process slow, as a busy disk
// or processor does, and tells the simulator when that begins. What happens
// meanwhile finds the process half way through its work.
type Hold struct {
	Op    int           // which call, from 1
	File  string        // count only calls on files whose path contains this
	Line  string        // and only writes that contain this
	Quiet time.Duration // begin to count after the process has made no call for this long
	After bool          // the call takes effect at once, but returns late
	For   time.Duration
	Locks int  // hold the goroutine not here but when it has come to so many more yield points
	Any   bool // and count those of all goroutines of the process, and hold the last
	Begin func()
}

// HoldAt arms h, or disarms the last one if h is nil.
func (p *Proc) HoldAt(h *Hold) { p.hold = h }

// holdDue returns the armed hold when it applies to this call.
func (k *Kernel) holdDue(p *Proc, nr uintptr, a [6]uintptr) *Hold {
	h, last := p.hold, p.lastOp
	p.lastOp = time.Now()
	if h == nil || h.File != "" && !within(k.short(k.target(p, nr, a)), h.File) || !writes(nr, a, h.Line) {
		return nil
	}
	if h.Quiet > 0 {
		if p.lastOp.Sub(last) < h.Quiet {
			return nil
		}
		h.Quiet = 0
	}
	if h.Op--; h.Op > 0 {
		return nil
	}
	p.hold = nil
	return h
}

// CrashNever disarms CrashAt.
func (p *Proc) CrashNever() { p.crashAt = 0 }

// crashDue reports whether the armed crash happens in this call.
func (k *Kernel) crashDue(p *Proc, nr uintptr, a [6]uintptr) bool {
	if p.crashAt == 0 {
		return false
	}
	if p.crashIn == "" {
		return p.Ops >= p.crashAt
	}
	if !within(k.short(k.target(p, nr, a)), p.crashIn) {
		return false
	}
	p.crashAt--
	return p.crashAt == 0
}

// end stops a process. Like a real kernel it frees the memory first, which
// takes a while, and closes files and connections after that; until then others
// still find the process, but no command line and nobody who answers.
func (k *Kernel) end(p *Proc, status uint32, why string) {
	if p.Exited || p.Ending {
		return
	}
	p.Why = fmt.Sprintf("%s (%s)", why, statusText(status))
	p.WaitStatus = status
	p.Fell = time.Now()
	if status>>8 != 0 {
		p.LastWord = lastLine(p.stdio[2])
	}
	k.stopImage(p)
	var takes time.Duration
	if k.Teardown != nil {
		takes = k.Teardown(p)
	}
	if takes == 0 {
		k.gone(p)
		return
	}
	p.Ending = true
	k.Trace.add(p, "ending", p.Why)
	k.lives(p, Dying)
	image := simrt.Node()
	simrt.SetNode(0)
	time.AfterFunc(takes, func() { k.gone(p) })
	simrt.SetNode(image)
}

// lastLine is the last line of the file behind a descriptor, which may have
// another name by now, or none.
func lastLine(fd int) string {
	name := fmt.Sprintf("/proc/self/fd/%d", fd)
	if is, err := os.Stat(name); err != nil || !is.Mode().IsRegular() {
		return "" // a pipe would have us wait
	}
	b, _ := os.ReadFile(name)
	b = bytes.TrimSpace(b)
	return string(b[bytes.LastIndexByte(b, '\n')+1:])
}

func (k *Kernel) gone(p *Proc) {
	if p.Exited {
		return // its machine lost power while it was being taken down
	}
	p.Ending, p.Exited = false, true
	for _, f := range sortedFiles(p.fds) {
		k.closeFD(p, f.fd)
	}
	for _, c := range sortedConns(p.conns) {
		if p.dark {
			c.lose()
		} else {
			c.vanish()
		}
	}
	for _, l := range sortedListeners(p.lists) {
		l.drop()
	}
	k.Trace.add(p, "end", p.Why)
	k.lives(p, Dead)
	for _, f := range p.onExit {
		f()
	}
	if k.OnExit != nil {
		k.OnExit(p)
	}
	// Orphans are inherited by init, and init reaps.
	for _, c := range p.On.procs {
		if c.Ppid == p.Pid {
			c.Ppid = 1
			if c.Exited {
				c.reaped = true
			}
		}
	}
	if p.Ppid == 1 {
		p.reaped = true
	}
	k.wake()
}

func (k *Kernel) stopImage(p *Proc) {
	simrt.Kill(p.Image)
	for {
		addr, kind := simrt.HeldBy(p.Image)
		if addr == nil {
			break
		}
		switch kind {
		case 1:
			(*sync.Mutex)(addr).Unlock()
		case 2:
			(*sync.RWMutex)(addr).Unlock()
		case 3:
			(*sync.RWMutex)(addr).RUnlock()
		}
		k.SharedLocks++
	}
	delete(k.images, p.Image)
	simrt.Drop(p.Image)
	if DropImage != nil {
		DropImage(p.Image)
	}
	kept := k.waits[:0]
	for _, w := range k.waits {
		if w.image != p.Image {
			kept = append(kept, w)
		}
	}
	k.waits = kept
}

// DropImage frees a dead image's package-level variables.
var DropImage func(image int32)

func statusText(s uint32) string {
	if s&0x7f != 0 {
		return "signal " + syscall.Signal(s&0x7f).String()
	}
	return fmt.Sprintf("status %d", s>>8)
}

// Signal delivers sig to p.
func (k *Kernel) Signal(p *Proc, sig syscall.Signal) {
	if p.Exited || p.Ending || sig == 0 {
		return
	}
	k.Trace.add(p, "signal", sig.String())
	p.Told = p.Told || slices.Contains([]syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT}, sig)
	if sig == syscall.SIGKILL {
		k.end(p, uint32(sig), "killed")
		return
	}
	simrt.GoOn(p.Image, func() {
		if signal.SimDeliver(sig) {
			return
		}
		switch sig {
		case syscall.SIGCHLD, syscall.SIGURG, syscall.SIGWINCH, syscall.SIGCONT, syscall.SIGPIPE:
			return
		}
		simrt.SetNode(0) // the end of p stops every goroutine of p, and this one brings it about
		k.end(p, uint32(sig), "unhandled signal")
	})
}

func (k *Kernel) forkExec(argv0 string, argv []string, attr *syscall.ProcAttr) (int, error) {
	parent := k.self()
	env := attr.Env
	if env == nil {
		env = syscall.Environ()
	}
	image := simrt.Node()
	simrt.SetNode(0)
	defer simrt.SetNode(image)
	exe := argv0
	if !filepath.IsAbs(exe) {
		exe = filepath.Join(parent.Cwd, exe)
	}
	if st, err := os.Stat(k.host(exe)); err != nil {
		return 0, syscall.ENOENT
	} else if st.IsDir() || st.Mode()&0o111 == 0 {
		return 0, syscall.EACCES
	}
	cwd := attr.Dir
	if cwd == "" {
		cwd = parent.Cwd
	}
	if st, err := os.Stat(k.host(cwd)); err != nil || !st.IsDir() {
		return 0, syscall.ENOENT
	}
	stdio := [3]int{-1, -1, -1}
	passed := make([]int, max(len(attr.Files)-3, 0))
	for i, fd := range attr.Files {
		real := parent.realFD(int(fd))
		n, err := unix.FcntlInt(uintptr(real), unix.F_DUPFD_CLOEXEC, 3)
		if err != nil {
			n = -1
		}
		if i < 3 {
			stdio[i] = n
		} else {
			passed[i-3] = n
		}
	}
	p, err := k.spawn(Spec{Exe: exe, Argv: argv, Env: env, Cwd: cwd, Parent: parent}, stdio)
	if err != nil {
		for _, fd := range append(stdio[:], passed...) {
			if fd >= 0 {
				unix.Close(fd)
			}
		}
		return 0, err
	}
	p.passed = passed
	for _, fd := range passed {
		if fd >= 0 {
			k.track(p, fd, "", 0, false)
		}
	}
	if attr.Sys != nil {
		if attr.Sys.Setsid {
			p.Sid, p.Pgid = p.Pid, p.Pid
		}
		if attr.Sys.Setpgid {
			p.Pgid = attr.Sys.Pgid
			if p.Pgid == 0 {
				p.Pgid = p.Pid
			}
		}
		if attr.Sys.PidFD != nil {
			*attr.Sys.PidFD = -1
		}
	}
	return p.Pid, nil
}

func (k *Kernel) exec(argv0 string, argv []string, envv []string) error {
	p := k.self()
	pr := k.program(argv0, argv)
	if pr == nil {
		return syscall.ENOENT
	}
	old := p.Image
	simrt.SetNode(0)
	k.Trace.add(p, "exec", strings.Join(argv, " "))
	for _, f := range sortedFiles(p.fds) {
		if f.cloexec && f.fd != p.stdio[0] && f.fd != p.stdio[1] && f.fd != p.stdio[2] {
			k.closeFD(p, f.fd)
		}
	}
	for _, c := range sortedConns(p.conns) {
		c.vanish()
	}
	for _, l := range sortedListeners(p.lists) {
		l.drop()
	}
	k.stopImage(p)
	unnamed := p.Label == p.label()
	p.Argv = append([]string(nil), argv...)
	p.Exe = argv0
	if unnamed {
		p.Label = p.label()
	}
	k.run(p, pr, envv)
	simrt.SetNode(old)
	select {} // this image is dead: the goroutine never runs again
}

// Stop kills everything and closes every descriptor, ending the run.
func (k *Kernel) Stop() {
	k.stopping = true
	k.OnExit, k.OnSpawn, k.OnLife = nil, nil, nil
	k.Teardown = nil
	for _, p := range k.Procs() {
		k.end(p, uint32(syscall.SIGKILL), "run over")
	}
}

func (k *Kernel) host(path string) string { return path }

// Passed opens a descriptor beyond stdio that the parent passed on.
func (p *Proc) Passed(fd int) *os.File {
	if fd < 3 || fd-3 >= len(p.passed) || p.passed[fd-3] < 0 {
		return nil
	}
	return os.NewFile(uintptr(p.passed[fd-3]), "passed")
}

func (p *Proc) realFD(fd int) int {
	if fd >= 0 && fd < 3 {
		return p.stdio[fd]
	}
	return fd
}

func (k *Kernel) track(p *Proc, fd int, path string, flags int, cloexec bool) *file {
	f := &file{fd: fd, path: path, flags: flags, cloexec: cloexec, pidW: -1}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) == nil {
		f.dev, f.ino = st.Dev, st.Ino
	}
	p.fds[fd] = f
	k.owner[fd] = p
	return f
}

func (k *Kernel) closeFD(p *Proc, fd int) error {
	f := p.fds[fd]
	delete(p.fds, fd)
	delete(k.owner, fd)
	err := unix.Close(fd)
	k.wakeReaders()
	if f != nil && f.locked != 0 {
		k.wake()
	}
	if f != nil && f.ino != 0 {
		k.dropLocks(p, inode{f.dev, f.ino})
	}
	return err
}

func sortedFiles(m map[int]*file) []*file {
	out := make([]*file, 0, len(m))
	for _, f := range m {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].fd < out[j].fd })
	return out
}

// wait holds a system call until try succeeds. It is tried again whenever the
// machine's state changes, and at the deadline.
func (k *Kernel) wait(gp uintptr, image int32, timeout time.Duration, try func() (uintptr, uintptr, bool), expired func() (uintptr, uintptr)) {
	if r, e, done := try(); done {
		simrt.Finish(gp, r, 0, e, true)
		return
	}
	w := &pending{gp: gp, image: image, try: try}
	k.waits = append(k.waits, w)
	if timeout >= 0 {
		time.AfterFunc(timeout, func() {
			for i, x := range k.waits {
				if x == w {
					k.waits = append(k.waits[:i:i], k.waits[i+1:]...)
					r, e := expired()
					simrt.Finish(gp, r, 0, e, false)
					return
				}
			}
		})
	}
}

// wake retries every held call.
func (k *Kernel) wake() {
	if len(k.waits) == 0 {
		return
	}
	waits := k.waits
	k.waits = nil
	for _, w := range waits {
		if r, e, done := w.try(); done {
			simrt.Finish(w.gp, r, 0, e, false)
		} else {
			k.waits = append(k.waits, w)
		}
	}
}

// Stacks describes every goroutine of a process.
func (p *Proc) Stacks() string {
	buf := make([]byte, 8<<20)
	buf = buf[:runtime.Stack(buf, true)]
	tag := fmt.Sprintf(" node=%d ", p.Image)
	var out []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if head, _, _ := strings.Cut(g, "\n"); strings.Contains(head, tag) {
			out = append(out, g)
		}
	}
	return strings.Join(out, "\n\n")
}
