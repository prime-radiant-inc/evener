// Package rtpatch turns the installed Go standard library into the
// simulator's: one processor, a seeded scheduler, simulated time, and system
// calls that a simulated kernel can answer. Nothing in GOROOT is changed; the
// patched files are handed to the go command as an overlay.
//
// Each edit names the text it replaces. A Go release that moved that text
// fails the build here, by name, instead of producing a half-patched runtime.
package rtpatch

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

//go:embed files
var files embed.FS

type edit struct {
	file     string
	old, new string
	count    int // expected occurrences; 0 means 1, anyCount means one or more
}

const anyCount = -1

var edits = []edit{
	// One thread of execution: no monitor thread, no wake-up batching.
	{"runtime/proc.go", `const haveSysmon = GOARCH != "wasm"`, `const haveSysmon = false`, 0},
	{"runtime/proc.go", "\t\tprocs = defaultGOMAXPROCS(numCPUStartup)\n", "\t\tprocs = 1\n", 0},
	{"runtime/runtime1.go", "\tdebug.invalidptr = 1\n", "\tdebug.invalidptr = 0\n\tdebug.asyncpreemptoff = 1\n", 0},

	// The collector is off from the first instruction: when it ran would show
	// in heap addresses.
	{"runtime/mgcpacer.go", "func readGOGC() int32 {\n", "func readGOGC() int32 {\n\tif true {\n\t\treturn -1\n\t}\n", 0},
	{"runtime/alg.go", "\treturn maps.MemHash(p, h, s)\n", "\tif s == 8 {\n\t\treturn maps.MemHash64(simHashKey(readUnaligned64(p)), h)\n\t}\n\tif s%8 == 0 && s <= 64 {\n\t\tvar b [8]uint64\n\t\tfor i := uintptr(0); i < s/8; i++ {\n\t\t\tb[i] = simHashKey(readUnaligned64(add(p, i*8)))\n\t\t}\n\t\treturn maps.MemHash(noescape(unsafe.Pointer(&b)), h, s)\n\t}\n\treturn maps.MemHash(p, h, s)\n", 0},
	{"runtime/alg.go", "\treturn maps.MemHash64(readUnaligned64(p), seed)\n", "\treturn maps.MemHash64(simHashKey(readUnaligned64(p)), seed)\n", 0},
	// Maps with 8-byte keys hash in place; that has to agree with memhash64.
	{"internal/runtime/maps/runtime_fast64.go", "hash = memHash64AES(key, m.seed)", "hash = memHash64AES(simHashKey(key), m.seed)", 2},
	{"internal/runtime/maps/runtime_fast64.go", "hash = memHash64AES(uint64((uintptr)(key)), m.seed)", "hash = memHash64AES(simHashKey(uint64((uintptr)(key))), m.seed)", 0},
	{"internal/runtime/maps/runtime_fast64.go", "hash = memHash64Fallback(key, m.seed)", "hash = memHash64Fallback(simHashKey(key), m.seed)", 2},
	{"internal/runtime/maps/runtime_fast64.go", "hash = memHash64Fallback(uint64((uintptr)(key)), m.seed)", "hash = memHash64Fallback(simHashKey(uint64((uintptr)(key))), m.seed)", 0},
	{"internal/runtime/maps/runtime_fast64.go", "//go:linkname runtime_mapaccess1_fast64 ", "func simHashKey(x uint64) uint64\n\n//go:linkname runtime_mapaccess1_fast64 ", 0},
	{"runtime/proc.go", "\n\tmallocinit()\n", "\n\tmallocinit()\n\tsimInit()\n", 0},

	// simHashKey knows a heap address by the range that the heap starts in.
	{"runtime/malloc.go", "\trandomizeHeapBase = goexperiment.RandomizedHeapBase64 && ", "\trandomizeHeapBase = false && goexperiment.RandomizedHeapBase64 && ", 0},

	// Memory remembers whether a run or the simulator allocated it.
	{"runtime/mheap.go", "\tstartAddr uintptr // address of first byte of span aka s.base()\n", "\tstartAddr uintptr // address of first byte of span aka s.base()\n\tsimnew bool\n", 0},
	{"runtime/mheap.go", "func (span *mspan) init(base uintptr, npages uintptr) {\n", "func (span *mspan) init(base uintptr, npages uintptr) {\n\tspan.simnew = sim.on\n", 0},

	// The seeded choice of the next goroutine.
	{"runtime/proc.go", "func runqget(pp *p) (gp *g, inheritTime bool) {\n", "func runqget(pp *p) (gp *g, inheritTime bool) {\n\tif sim.on {\n\t\treturn simPick(pp), false\n\t}\n", 0},
	{"runtime/proc.go", "\t\tlock(&sched.lock)\n\t\tglobrunqput(gp)\n\t\tunlock(&sched.lock)\n\t}\n\n\tif mainStarted {", "\t\tif sim.on {\n\t\t\trunqput(pp, gp, false)\n\t\t} else {\n\t\t\tlock(&sched.lock)\n\t\t\tglobrunqput(gp)\n\t\t\tunlock(&sched.lock)\n\t\t}\n\t}\n\n\tif mainStarted {", 0},
	{"runtime/proc.go", "\t// Poll network.\n\t// This netpoll is only an optimization before we resort to stealing.\n", "\tif sim.on && gcBlackenEnabled == 0 {\n\t\tif netpollinited() && netpollAnyWaiters() {\n\t\t\tif list, delta := netpoll(0); !list.empty() {\n\t\t\t\tinjectglist(&list)\n\t\t\t\tnetpollAdjustWaiters(delta)\n\t\t\t\tgoto top\n\t\t\t}\n\t\t}\n\t\tif gp, again := simIdle(pp); gp != nil {\n\t\t\treturn gp, false, false\n\t\t} else if again {\n\t\t\tgoto top\n\t\t}\n\t}\n\n\t// Poll network.\n\t// This netpoll is only an optimization before we resort to stealing.\n", 0},
	{"runtime/proc.go", "\tnewg.startpc = fn.fn\n", "\tnewg.startpc = fn.fn\n\tnewg.simnode = callergp.simnode\n\tnewg.simcall.trap = 0\n\tnewg.simlocks = 0\n\tnewg.simmeter = nil\n\tif isSystemGoroutine(newg, false) {\n\t\tnewg.simnode = 0\n\t}\n", 0},
	{"runtime/runtime2.go", "\tcoroarg *coro // argument during coroutine transfers\n", "\tcoroarg *coro // argument during coroutine transfers\n\tsimnode int32\n\tsimlocks int32\n\tsimmeter *simMeter\n\tsimcall simcall\n", 0},
	{"runtime/select.go", "j := cheaprandn(uint32(norder + 1))", "j := simSelectRand(uint32(norder + 1))", 0},
	{"runtime/stack.go", "\tif gp.syscallsp != 0 {\n\t\treturn false\n\t}\n\t// We also can't copy the stack if we're at an asynchronous", "\tif gp.syscallsp != 0 || gp.simcall.trap != 0 {\n\t\treturn false\n\t}\n\t// We also can't copy the stack if we're at an asynchronous", 0},

	// Randomness that programs can see.
	{"runtime/rand.go", "\tseed := &globalRand.seed\n", "\tstartupRand = nil\n\tseed := &globalRand.seed\n", 0},
	{"runtime/rand.go", "readRandom(seed[:]) != len(seed) || allZero(seed[:])", "simFixedSeed(seed) != len(seed)", 0},
	{"runtime/rand.go", "\tmp := getg().m\n\tc := &mp.chacha8\n", "\tif sim.on {\n\t\treturn simRand()\n\t}\n\tmp := getg().m\n\tc := &mp.chacha8\n", 0},
	{"crypto/internal/sysrand/rand.go", "func Read(b []byte) {\n", "func Read(b []byte) {\n\tif simrt.On() {\n\t\tsimrt.Fill(b)\n\t\treturn\n\t}\n", 0},
	{"crypto/internal/sysrand/rand.go", "import (\n", "import (\n\t\"simrt\"\n", 0},

	// Timers belong to the node that set them and stop with it.
	{"runtime/time.go", "type timer struct {\n", "type timer struct {\n\tsimnode int32\n", 0},
	{"runtime/time.go", "\toldPeriod := t.period\n\tt.period = period\n", "\tif curg := getg().m.curg; curg != nil {\n\t\tt.simnode = curg.simnode\n\t}\n\toldPeriod := t.period\n\tt.period = period\n", 0},
	{"runtime/time.go", "\tf := t.f\n\targ := t.arg\n\tseq := t.seq\n\tvar next int64\n\tdelay := now - t.when\n", "\tif simDead(t.simnode) {\n\t\tt.period = 0\n\t}\n\tsimnode := t.simnode\n\tf := t.f\n\targ := t.arg\n\tseq := t.seq\n\tvar next int64\n\tdelay := now - t.when\n", 0},
	{"runtime/time.go", "\tif t.isChan {\n\t\t// For a timer channel, we want to make sure that no stale sends\n", "\tif simDead(simnode) && !t.isChan {\n\t\tif ts != nil {\n\t\t\tts.lock()\n\t\t}\n\t\treturn\n\t}\n\tgetg().simnode = simnode\n\n\tif t.isChan {\n\t\t// For a timer channel, we want to make sure that no stale sends\n", 0},

	// Preemption points.
	{"runtime/chan.go", "func chansend1(c *hchan, elem unsafe.Pointer) {\n", "func chansend1(c *hchan, elem unsafe.Pointer) {\n\tsimYield()\n", 0},
	{"sync/mutex.go", "func (m *Mutex) Lock() {\n\tm.mu.Lock()\n", "func runtime_simYield()\nfunc runtime_simLocked(p unsafe.Pointer, kind uint8)\nfunc runtime_simUnlocked(p unsafe.Pointer, kind uint8)\n\nfunc (m *Mutex) Lock() {\n\truntime_simYield()\n\tm.mu.Lock()\n\truntime_simLocked(unsafe.Pointer(m), 1)\n", 0},
	{"sync/mutex.go", "\treturn m.mu.TryLock()\n", "\tif !m.mu.TryLock() {\n\t\treturn false\n\t}\n\truntime_simLocked(unsafe.Pointer(m), 1)\n\treturn true\n", 0},
	{"sync/mutex.go", "func (m *Mutex) Unlock() {\n", "func (m *Mutex) Unlock() {\n\truntime_simUnlocked(unsafe.Pointer(m), 1)\n", 0},
	{"sync/mutex.go", "import (\n", "import (\n\t\"unsafe\"\n", 0},
	{"sync/rwmutex.go", "func (rw *RWMutex) RLock() {\n", "func (rw *RWMutex) RLock() {\n\truntime_simYield()\n\tdefer runtime_simLocked(unsafe.Pointer(rw), 3)\n", 0},
	{"sync/rwmutex.go", "func (rw *RWMutex) RUnlock() {\n", "func (rw *RWMutex) RUnlock() {\n\truntime_simUnlocked(unsafe.Pointer(rw), 3)\n", 0},
	{"sync/rwmutex.go", "func (rw *RWMutex) Lock() {\n", "func (rw *RWMutex) Lock() {\n\truntime_simYield()\n\tdefer runtime_simLocked(unsafe.Pointer(rw), 2)\n", 0},
	{"sync/rwmutex.go", "func (rw *RWMutex) Unlock() {\n", "func (rw *RWMutex) Unlock() {\n\truntime_simUnlocked(unsafe.Pointer(rw), 2)\n", 0},

	// System calls.
	{"syscall/syscall_linux.go", "func Syscall(trap, a1, a2, a3 uintptr) (r1, r2 uintptr, err Errno) {\n", "func Syscall(trap, a1, a2, a3 uintptr) (r1, r2 uintptr, err Errno) {\n\tif s1, s2, e, done := runtime_simTrap(trap, a1, a2, a3, 0, 0, 0); done {\n\t\treturn s1, s2, Errno(e)\n\t}\n", 0},
	{"syscall/syscall_linux.go", "func Syscall6(trap, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err Errno) {\n", "func Syscall6(trap, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err Errno) {\n\tif s1, s2, e, done := runtime_simTrap(trap, a1, a2, a3, a4, a5, a6); done {\n\t\treturn s1, s2, Errno(e)\n\t}\n", 0},
	{"syscall/syscall_linux.go", "func RawSyscall6(trap, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err Errno) {\n", "func RawSyscall6(trap, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err Errno) {\n\tif s1, s2, e, done := runtime_simTrap(trap, a1, a2, a3, a4, a5, a6); done {\n\t\treturn s1, s2, Errno(e)\n\t}\n", 0},
	{"syscall/syscall_linux.go", "func rawSyscallNoError(", "func runtime_simTrap(trap, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2, errno uintptr, done bool)\n\nfunc rawSyscallNoError(", 0},
	{"syscall/zsyscall_linux_amd64.go", "r0, _ := rawSyscallNoError(SYS_GETPID, 0, 0, 0)", "r0, _, _ := RawSyscall(SYS_GETPID, 0, 0, 0)", 0},
	{"syscall/zsyscall_linux_amd64.go", "r0, _ := rawSyscallNoError(SYS_GETPPID, 0, 0, 0)", "r0, _, _ := RawSyscall(SYS_GETPPID, 0, 0, 0)", 0},
	{"syscall/exec_unix.go", "func forkExec(argv0 string, argv []string, attr *ProcAttr) (pid int, err error) {\n", "func forkExec(argv0 string, argv []string, attr *ProcAttr) (pid int, err error) {\n\tif simrt.Node() != 0 {\n\t\tif attr == nil {\n\t\t\tattr = &zeroProcAttr\n\t\t}\n\t\treturn simrt.ForkExec(argv0, argv, attr)\n\t}\n", 0},
	{"syscall/exec_unix.go", "func Exec(argv0 string, argv []string, envv []string) (err error) {\n", "func Exec(argv0 string, argv []string, envv []string) (err error) {\n\tif simrt.Node() != 0 {\n\t\treturn simrt.Exec(argv0, argv, envv)\n\t}\n", 0},
	{"syscall/exec_unix.go", "import (\n", "import (\n\t\"simrt\"\n", 0},

	// Process-wide state that each simulated process owns.
	{"os/proc.go", "func Exit(code int) {\n", "func Exit(code int) {\n\tif simrt.Node() != 0 {\n\t\tsimrt.Exit(code)\n\t}\n", 0},
	{"os/proc.go", "import (\n", "import (\n\t\"simrt\"\n", 0},
	{"os/file_unix.go", "file.stdoutOrErr {\n", "file.stdoutOrErr {\n\t\tif simrt.Node() != 0 {\n\t\t\tsimrt.Raise(int(syscall.SIGPIPE))\n\t\t\treturn\n\t\t}\n", 0},
	{"os/file_unix.go", "import (\n", "import (\n\t\"simrt\"\n", 0},
	{"os/executable.go", "func Executable() (string, error) {\n", "func Executable() (string, error) {\n\tif simrt.Node() != 0 {\n\t\treturn simrt.Executable()\n\t}\n", 0},
	{"os/executable.go", "package os\n", "package os\n\nimport \"simrt\"\n", 0},
	{"runtime/mfinal.go", "func SetFinalizer(obj any, finalizer any) {\n", "func SetFinalizer(obj any, finalizer any) {\n\tif getg().simnode != 0 {\n\t\treturn\n\t}\n", 0},
	{"runtime/mcleanup.go", "func AddCleanup[T, S any](ptr *T, cleanup func(S), arg S) Cleanup {\n", "func AddCleanup[T, S any](ptr *T, cleanup func(S), arg S) Cleanup {\n\tif simNode() != 0 {\n\t\treturn Cleanup{}\n\t}\n", 0},
	{"os/pidfd_linux.go", "func checkPidfd() error {\n", "func checkPidfd() error {\n\tif simrt.On() {\n\t\treturn syscall.ENOSYS\n\t}\n", 0},
	{"os/pidfd_linux.go", "import (\n", "import (\n\t\"simrt\"\n", 0},
	{"runtime/debug/garbage.go", "func SetGCPercent(percent int) int {\n", "func SetGCPercent(percent int) int {\n\tif simrt.Node() != 0 {\n\t\treturn 100\n\t}\n", 0},
	{"runtime/debug/garbage.go", "func FreeOSMemory() {\n", "func FreeOSMemory() {\n\tif simrt.Node() != 0 {\n\t\treturn\n\t}\n", 0},
	{"runtime/debug/garbage.go", "func SetMemoryLimit(limit int64) int64 {\n", "func SetMemoryLimit(limit int64) int64 {\n\tif simrt.Node() != 0 {\n\t\treturn 1<<63 - 1\n\t}\n", 0},
	{"runtime/debug/garbage.go", "import (\n", "import (\n\t\"simrt\"\n", 0},
	{"runtime/mgc.go", "func GC() {\n", "func GC() {\n\tif getg().simnode != 0 {\n\t\treturn\n\t}\n", 0},

	{"runtime/traceback.go", "\tprint(\"goroutine \", gp.goid)\n", "\tprint(\"goroutine \", gp.goid)\n\tif gp.simnode != 0 {\n\t\tprint(\" node=\", gp.simnode)\n\t}\n", 0},

	// Every machine looks alike.
	{"runtime/debug.go", "func NumCPU() int {\n", "func NumCPU() int {\n\tif sim.on {\n\t\treturn 4\n\t}\n", 0},
	{"runtime/debug.go", "func GOMAXPROCS(n int) int {\n", "func GOMAXPROCS(n int) int {\n\tif sim.on {\n\t\treturn 4\n\t}\n", 0},

	// A panic nobody recovers ends one simulated process, not the simulator.
	{"runtime/panic.go", "\tpreprintpanics(&p)\n\n\tfatalpanic(&p)", "\tif simPanic != nil && getg().simnode != 0 {\n\t\tsimPanic(e)\n\t}\n\tpreprintpanics(&p)\n\n\tfatalpanic(&p)", 0},

	// Signal handlers.
	{"os/signal/signal.go", "var handlers struct {\n", "type handlerTable struct {\n", 0},
	{"os/signal/signal.go", "\taction(n)\n", "\tif simrt.Node() == 0 {\n\t\t\taction(n)\n\t\t}\n", 0},
	{"os/signal/signal.go", "return sn >= 0 && signalIgnored(sn)", "return simrt.Node() == 0 && sn >= 0 && signalIgnored(sn)", 0},
	{"os/signal/signal.go", "if handlers.ref[n] == 0 {\n\t\t\t\tenableSignal(n)", "if handlers.ref[n] == 0 && simrt.Node() == 0 {\n\t\t\t\tenableSignal(n)", 0},
	{"os/signal/signal.go", "if handlers.ref[n] == 0 {\n\t\t\t\tdisableSignal(n)", "if handlers.ref[n] == 0 && simrt.Node() == 0 {\n\t\t\t\tdisableSignal(n)", 0},
	{"os/signal/signal.go", "\tsignalWaitUntilIdle()\n\n\thandlers.Lock()", "\tif simrt.Node() == 0 {\n\t\tsignalWaitUntilIdle()\n\t}\n\n\thandlers.Lock()", 0},
	{"os/signal/signal.go", "handlers.", "simHandlers().", anyCount},
	{"os/signal/signal.go", "import (\n", "import (\n\t\"simrt\"\n", 0},

	// The network.
	{"net/dial.go", "func (d *Dialer) DialContext(ctx context.Context, network, address string) (Conn, error) {\n", "func (d *Dialer) DialContext(ctx context.Context, network, address string) (Conn, error) {\n\tif simrt.Node() != 0 {\n\t\treturn simDial(ctx, d, network, address)\n\t}\n", 0},
	{"net/dial.go", "func (lc *ListenConfig) Listen(ctx context.Context, network, address string) (Listener, error) {\n", "func (lc *ListenConfig) Listen(ctx context.Context, network, address string) (Listener, error) {\n\tif simrt.Node() != 0 {\n\t\treturn simListen(ctx, network, address)\n\t}\n", 0},
	{"net/dial.go", "import (\n", "import (\n\t\"simrt\"\n", 0},
	{"net/fd_posix.go", "type netFD struct {\n", "type netFD struct {\n\tsim Conn\n", 0},
	{"net/net.go", "func (c *conn) Read(b []byte) (int, error) {\n", "func (c *conn) Read(b []byte) (int, error) {\n\tif c.ok() && c.fd.sim != nil {\n\t\treturn c.fd.sim.Read(b)\n\t}\n", 0},
	{"net/net.go", "func (c *conn) Write(b []byte) (int, error) {\n", "func (c *conn) Write(b []byte) (int, error) {\n\tif c.ok() && c.fd.sim != nil {\n\t\treturn c.fd.sim.Write(b)\n\t}\n", 0},
	{"net/net.go", "func (c *conn) Close() error {\n", "func (c *conn) Close() error {\n\tif c.ok() && c.fd.sim != nil {\n\t\treturn c.fd.sim.Close()\n\t}\n", 0},
	{"net/net.go", "func (c *conn) LocalAddr() Addr {\n", "func (c *conn) LocalAddr() Addr {\n\tif c.ok() && c.fd.sim != nil {\n\t\treturn c.fd.sim.LocalAddr()\n\t}\n", 0},
	{"net/net.go", "func (c *conn) RemoteAddr() Addr {\n", "func (c *conn) RemoteAddr() Addr {\n\tif c.ok() && c.fd.sim != nil {\n\t\treturn c.fd.sim.RemoteAddr()\n\t}\n", 0},
	{"net/net.go", "func (c *conn) SetDeadline(t time.Time) error {\n", "func (c *conn) SetDeadline(t time.Time) error {\n\tif c.ok() && c.fd.sim != nil {\n\t\treturn c.fd.sim.SetDeadline(t)\n\t}\n", 0},
	{"net/net.go", "func (c *conn) SetReadDeadline(t time.Time) error {\n", "func (c *conn) SetReadDeadline(t time.Time) error {\n\tif c.ok() && c.fd.sim != nil {\n\t\treturn c.fd.sim.SetReadDeadline(t)\n\t}\n", 0},
	{"net/net.go", "func (c *conn) SetWriteDeadline(t time.Time) error {\n", "func (c *conn) SetWriteDeadline(t time.Time) error {\n\tif c.ok() && c.fd.sim != nil {\n\t\treturn c.fd.sim.SetWriteDeadline(t)\n\t}\n", 0},
	{"net/unixsock.go", "func (c *UnixConn) SyscallConn() (syscall.RawConn, error) {\n", "func (c *UnixConn) SyscallConn() (syscall.RawConn, error) {\n\tif c.ok() && c.fd.sim != nil {\n\t\treturn simRaw(c.fd.sim)\n\t}\n", 0},
}

// extra files, by destination under GOROOT/src.
var added = map[string]string{
	"runtime/sim.go":       "files/runtime/sim.go.txt",
	"runtime/time_fake.go": "files/runtime/time_fake.go.txt",
	"syscall/time_fake.go": "files/syscall/time_fake.go.txt",
	"syscall/env_unix.go":  "files/syscall/env_unix.go.txt",
	"os/signal/sim.go":     "files/signal/sim.go.txt",
	"net/sim.go":           "files/net/sim.go.txt",
	"simrt/simrt.go":       "files/simrt/simrt.go.txt",
}

// Generate writes the patched files under out and returns the overlay entries.
func Generate(goroot, out string) (map[string]string, error) {
	src := filepath.Join(goroot, "src")
	texts := map[string]string{}
	for _, e := range edits {
		text, ok := texts[e.file]
		if !ok {
			b, err := os.ReadFile(filepath.Join(src, e.file))
			if err != nil {
				return nil, err
			}
			text = string(b)
		}
		want := max(e.count, 1)
		if e.count == anyCount {
			want = max(strings.Count(text, e.old), 1)
		}
		if got := strings.Count(text, e.old); got != want {
			return nil, fmt.Errorf("rtpatch: %s: %d matches, want %d, for:\n%s", e.file, got, want, e.old)
		}
		texts[e.file] = strings.ReplaceAll(text, e.old, e.new)
	}
	for dst, name := range added {
		b, err := files.ReadFile(name)
		if err != nil {
			return nil, err
		}
		texts[dst] = string(b)
	}
	overlay := map[string]string{}
	for file, text := range texts {
		path := filepath.Join(out, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
		if old, err := os.ReadFile(path); err != nil || string(old) != text {
			if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
				return nil, err
			}
		}
		overlay[filepath.Join(src, file)] = path
	}
	return overlay, nil
}
