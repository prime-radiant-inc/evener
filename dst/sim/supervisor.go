//go:build dst

package sim

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"simrt"
	"slices"
	"strings"
	"syscall"
	"unsafe"
)

// supervisor runs plans. Each worker has a nursery: this program again,
// started with fixed arguments and an empty environment, which does nothing but
// fork. So every run starts from the same memory, whatever ran before it, and a
// run that breaks the simulator costs only itself.
type supervisor struct {
	kinds   Kinds
	hostDir string
	limit   int64 // real nanoseconds a run may take
	o       options
	shift   int
	twice   bool // every second run has other memory addresses than the one before
	workers []*worker
	codes   map[string]string // the client code that the hosts of each kind run
}

type worker struct {
	hosts  map[string]*Host
	pid    int      // of the nursery, which leads a process group
	jobs   *os.File // jobs go to the nursery here
	ended  int      // and it says here how they ended
	out    *os.File // the run writes its result here
	busy   bool
	since  int64
	plan   Plan
	number int
}

// job is what a run needs to know.
type job struct {
	Plan  Plan
	Opt   options
	Shift int            // bytes to waste first, so that everything has another address
	Pids  map[string]int // of the client hosts
}

// start starts the client hosts and the nursery of a worker.
func (s *supervisor) start(w *worker) error {
	w.hosts = map[string]*Host{}
	files := []uintptr{0, 1, 2, 0, 0, w.out.Fd()}
	for _, k := range slices.Compact(slices.Sorted(slices.Values(s.kinds))) { // one named twice is drawn more often
		h, err := StartHost(k, hostCommand(s.hostDir, k))
		if err != nil {
			return err
		}
		w.hosts[k] = h
		if s.codes == nil {
			s.codes = map[string]string{}
		}
		if was := s.codes[k]; was != "" && was != h.code { // a host reads the sources as they are when it starts
			return fmt.Errorf("the %s client has changed since these runs began: start again", k)
		}
		s.codes[k] = h.code
		files = append(files, uintptr(h.in), uintptr(h.fd))
	}
	var jobs, ended [2]int
	if err := errors.Join(syscall.Pipe2(jobs[:], syscall.O_CLOEXEC), syscall.Pipe2(ended[:], syscall.O_CLOEXEC)); err != nil {
		return err
	}
	files[3], files[4] = uintptr(jobs[0]), uintptr(ended[1])
	argv := append([]string{"dst"}, slices.Sorted(maps.Keys(w.hosts))...)
	pid, err := syscall.ForkExec("/proc/self/exe", argv, &syscall.ProcAttr{Env: []string{nurseryEnv + "=1"}, Files: files, Sys: &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}})
	if err != nil {
		return fmt.Errorf("start the simulator again: %w", err)
	}
	syscall.Close(jobs[0])
	syscall.Close(ended[1])
	w.pid, w.jobs, w.ended = pid, os.NewFile(uintptr(jobs[1]), "jobs"), ended[0]
	return nil
}

// clientCode says which client code the hosts run, by its hash.
func (s *supervisor) clientCode() (string, error) {
	for _, k := range slices.Compact(slices.Sorted(slices.Values(s.kinds))) {
		if s.codes[k] != "" {
			continue
		}
		h, err := StartHost(k, hostCommand(s.hostDir, k))
		if err != nil {
			return "", err
		}
		h.Close()
		if s.codes == nil {
			s.codes = map[string]string{}
		}
		s.codes[k] = h.code
	}
	var all []string
	for _, k := range slices.Sorted(maps.Keys(s.codes)) {
		all = append(all, k+" "+s.codes[k])
	}
	return strings.Join(all, ", "), nil
}

func (s *supervisor) stop(w *worker) {
	_ = syscall.Kill(-w.pid, syscall.SIGKILL)
	_, _ = syscall.Wait4(w.pid, nil, 0, nil)
	w.jobs.Close()
	syscall.Close(w.ended)
	for _, h := range w.hosts {
		h.Close()
	}
}

const nurseryEnv = "DST_NURSERY"

// The files of a nursery.
const (
	jobFile = 3 + iota
	endedFile
	resultFile
	hostFiles
)

// ending is what the nursery says about a run that has ended.
type ending struct {
	Status uint32
	Micros uint32 // of processor time
}

// nursery forks one run for each job until its input ends. It must not allocate
// in between: the next run would see it. A run reads its job itself.
func nursery(kinds []string) {
	hosts := map[string]*Host{}
	for i, k := range kinds {
		hosts[k] = newHost(k, hostFiles+2*i, hostFiles+2*i+1)
	}
	var one [1]byte
	var end ending
	var used syscall.Rusage
	for {
		n, _, e := syscall.RawSyscall(syscall.SYS_READ, jobFile, uintptr(unsafe.Pointer(&one)), 1)
		if e == syscall.EINTR {
			continue
		}
		if e != 0 || n != 1 {
			os.Exit(0)
		}
		pid, errno := simrt.Fork()
		if pid == 0 && errno == 0 {
			born(hosts)
		}
		end = ending{Status: 1 << 8}
		for errno == 0 {
			_, _, e := syscall.RawSyscall6(syscall.SYS_WAIT4, uintptr(pid), uintptr(unsafe.Pointer(&end.Status)), 0, uintptr(unsafe.Pointer(&used)), 0, 0)
			if e != syscall.EINTR {
				end.Micros = uint32(used.Utime.Sec+used.Stime.Sec)*1e6 + uint32(used.Utime.Usec+used.Stime.Usec)
				break
			}
		}
		_, _, _ = syscall.RawSyscall(syscall.SYS_WRITE, endedFile, uintptr(unsafe.Pointer(&end)), unsafe.Sizeof(end))
	}
}

// born is the life of a forked run.
func born(hosts map[string]*Host) {
	// A large run holds a lock that the runs of every other simulator wait for,
	// so it must not outlive the one that started it.
	_, _, _ = syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_SET_PDEATHSIG, uintptr(syscall.SIGKILL), 0)
	var j job
	b := make([]byte, jobSize)
	if _, err := io.ReadFull(os.NewFile(jobFile, "jobs"), b); err != nil {
		fatal(err)
	}
	if err := json.Unmarshal(b, &j); err != nil {
		fatal(err)
	}
	for n := j.Shift; n > 0; n -= 1000 {
		wasted = append(wasted, make([]byte, min(n, 1000)))
	}
	root, err := ownDisk()
	if err != nil {
		fatal(err)
	}
	for kind, h := range hosts {
		h.pid = j.Pids[kind]
	}
	if j.Opt.Cost {
		for _, h := range hosts {
			h.Cost = map[string][2]int64{}
		}
	}
	r := child(j.Plan, root, j.Opt, hosts)
	if j.Opt.Keep {
		if err := keep(j.Opt.Root+"/kept", os.DirFS(root)); err != nil {
			fatal(fmt.Errorf("keep the disk: %w", err))
		}
	}
	if b, err = json.Marshal(r); err == nil {
		_, err = os.NewFile(resultFile, "result").WriteAt(b, 0)
	}
	if err != nil {
		fatal(err)
	}
	os.Exit(0)
}

var wasted [][]byte

// jobSize is the length of a job on its way to the nursery, filled up with
// spaces: a run must not read a part of the next one.
const jobSize = 1 << 18

// open starts n workers with their client hosts.
func (s *supervisor) open(n int, o options) error {
	s.o = o
	if s.limit == 0 {
		s.limit = 600e9 // a busy computer gives a run very little processor time
	}
	if err := os.MkdirAll(o.Root, 0o755); err != nil {
		return err
	}
	for i := range n {
		w := &worker{}
		s.workers = append(s.workers, w)
		var err error
		if w.out, err = os.Create(filepath.Join(o.Root, fmt.Sprintf("w%d.%d.result", os.Getpid(), i))); err != nil {
			return err
		}
		if err := s.start(w); err != nil {
			return err
		}
	}
	return nil
}

func (s *supervisor) close() {
	for _, w := range s.workers {
		s.stop(w)
		w.out.Close()
		_ = os.Remove(w.out.Name())
	}
}

// run keeps every worker busy until next has no more plans, and hands over
// each result with the number of its plan.
func (s *supervisor) run(next func() (Plan, bool), done func(int, *Result) error) error {
	busy, count := 0, 0
	for {
		for _, w := range s.workers {
			if w.busy {
				continue
			}
			p, ok := next()
			if !ok {
				break
			}
			shift := s.shift
			if s.twice && count%2 == 1 {
				shift += 5e6
			}
			if err := s.give(w, p, shift); err != nil {
				return err
			}
			w.number = count
			count++
			busy++
		}
		if busy == 0 {
			return nil
		}
		w, err := s.wait()
		if err != nil {
			return err
		}
		if w == nil {
			continue
		}
		busy--
		r := s.finish(w)
		if r.Died != "" { // its client hosts may be out of step
			s.stop(w)
			if err := s.start(w); err != nil {
				return err
			}
		}
		if err := done(w.number, r); err != nil {
			return err
		}
	}
}

// all runs every plan and returns the results in the same order.
func (s *supervisor) all(plans []Plan) ([]*Result, error) {
	out := make([]*Result, len(plans))
	i := 0
	err := s.run(func() (Plan, bool) {
		if i == len(plans) {
			return Plan{}, false
		}
		i++
		return plans[i-1], true
	}, func(n int, r *Result) error { out[n] = r; return nil })
	return out, err
}

func (s *supervisor) give(w *worker, p Plan, shift int) error {
	if err := w.out.Truncate(0); err != nil {
		return err
	}
	pids := map[string]int{}
	for kind, h := range w.hosts {
		pids[kind] = h.pid
	}
	b, err := json.Marshal(job{Plan: p, Opt: s.o, Shift: shift, Pids: pids})
	if err != nil {
		return err
	}
	if len(b) > jobSize {
		return fmt.Errorf("the plan of seed %d is too long", p.Seed)
	}
	w.busy, w.since, w.plan = true, simrt.RealNow(), p
	b = append(append(make([]byte, 0, 1+jobSize), '\n'), b...)
	_, err = w.jobs.Write(append(b, bytes.Repeat([]byte{' '}, jobSize+1-len(b))...))
	return err
}

// keep replaces the disk kept from an earlier run.
func keep(dir string, disk fs.FS) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.CopyFS(dir, filesOnly{disk.(fs.ReadLinkFS)})
}

// filesOnly leaves out sockets and what stands for /proc: there is nothing in
// them to copy.
type filesOnly struct{ fs.ReadLinkFS }

func (d filesOnly) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(d.ReadLinkFS, name)
	return slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return e.Type()&fs.ModeSocket != 0 || e.Name() == ".proc" }), err
}

// ownDisk gives this run a RAM disk of its own. Every run sees it at the same
// path, because paths end up in prompts, records and hashes.
func ownDisk() (string, error) {
	root := "/dev/shm/evener-dst/disk"
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	if err := syscall.Unshare(syscall.CLONE_NEWNS); err != nil {
		return "", fmt.Errorf("a private mount namespace: %w", err)
	}
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return "", fmt.Errorf("a private mount namespace: %w", err)
	}
	if err := syscall.Mount("tmpfs", root, "tmpfs", 0, "mode=0755"); err != nil {
		return "", fmt.Errorf("a RAM disk: %w", err)
	}
	return root, nil
}

type pollFd struct {
	fd      int32
	events  int16
	revents int16
}

// wait returns a worker whose run has ended, or nil after a while.
func (s *supervisor) wait() (*worker, error) {
	var fds []pollFd
	var who []*worker
	for _, w := range s.workers {
		if w.busy {
			fds = append(fds, pollFd{fd: int32(w.ended), events: 1})
			who = append(who, w)
		}
	}
	_, _, e := syscall.Syscall(syscall.SYS_POLL, uintptr(unsafe.Pointer(&fds[0])), uintptr(len(fds)), 1000)
	if e != 0 && e != syscall.EINTR {
		return nil, e
	}
	now := simrt.RealNow()
	for i, w := range who {
		if fds[i].revents != 0 {
			return w, nil
		}
		if st, err := w.out.Stat(); err == nil && st.Size() == 1 { // it waits for memory
			w.since = now
		}
		if now-w.since > s.limit {
			_ = syscall.Kill(-w.pid, syscall.SIGKILL) // the nursery too
		}
	}
	return nil, nil
}

func (s *supervisor) finish(w *worker) *Result {
	var b [unsafe.Sizeof(ending{})]byte
	n, err := syscall.Read(w.ended, b[:])
	status := syscall.WaitStatus(binary.NativeEndian.Uint32(b[:]))
	w.busy = false
	r := &Result{Plan: w.plan}
	switch {
	case err != nil:
		r.Died = err.Error()
	case n == 0 && simrt.RealNow()-w.since > s.limit:
		r.Died = "took too long"
	case n == 0:
		r.Died = "the nursery ended"
	case status != 0:
		r.Died = fmt.Sprintf("ended with status %#x", uint32(status))
	default:
		b, err := os.ReadFile(w.out.Name())
		if err == nil {
			err = json.Unmarshal(b, r)
		}
		if err != nil {
			r.Died = errors.Join(errors.New("no result"), err).Error()
		}
	}
	r.CPUMS = float64(binary.NativeEndian.Uint32(b[4:])) / 1e3
	return r
}

// Close ends the client host.
func (h *Host) Close() {
	syscall.Close(h.in)
	syscall.Close(int(h.fd))
	_ = syscall.Kill(h.pid, syscall.SIGKILL)
	var status syscall.WaitStatus
	_, _ = syscall.Wait4(h.pid, &status, 0, nil)
}
