//go:build dst

package sim

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"simrt"
	"syscall"
	"unsafe"
)

// supervisor runs plans, each in a fork of this process. The parent never
// starts the simulation, so what one run did cannot reach the next, and a run
// that breaks the simulator costs only itself.
type supervisor struct {
	kinds   Kinds
	hostDir string
	limit   int64 // real nanoseconds a run may take
	o       options
	workers []*worker
}

type worker struct {
	hosts  map[string]*Host
	pid    int
	pidfd  int
	out    *os.File // the child writes its result here
	since  int64
	plan   Plan
	number int
}

func (s *supervisor) startHosts(w *worker) error {
	w.hosts = map[string]*Host{}
	for _, k := range s.kinds {
		if w.hosts[k] != nil {
			continue // named twice to be drawn more often
		}
		h, err := StartHost(k, hostCommand(s.hostDir, k))
		if err != nil {
			return err
		}
		w.hosts[k] = h
	}
	return nil
}

func (s *supervisor) stopHosts(w *worker) {
	for _, h := range w.hosts {
		h.Close()
	}
}

// open starts n workers with their client hosts.
func (s *supervisor) open(n int, o options) error {
	s.o = o
	if s.limit == 0 {
		s.limit = 120e9
	}
	if err := os.MkdirAll(o.root, 0o755); err != nil {
		return err
	}
	for i := range n {
		w := &worker{}
		s.workers = append(s.workers, w)
		var err error
		if w.out, err = os.Create(filepath.Join(o.root, fmt.Sprintf("w%d.%d.result", os.Getpid(), i))); err != nil {
			return err
		}
		if err := s.startHosts(w); err != nil {
			return err
		}
	}
	return nil
}

func (s *supervisor) close() {
	for _, w := range s.workers {
		s.stopHosts(w)
		w.out.Close()
		_ = os.Remove(w.out.Name())
	}
}

// run keeps every worker busy until next has no more plans, and hands over
// each result with the number of its plan.
func (s *supervisor) run(next func() (Plan, bool), done func(int, *Result)) error {
	busy, count := 0, 0
	for {
		for _, w := range s.workers {
			if w.pid != 0 {
				continue
			}
			p, ok := next()
			if !ok {
				break
			}
			if err := s.start(w, p); err != nil {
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
			s.stopHosts(w)
			if err := s.startHosts(w); err != nil {
				return err
			}
		}
		done(w.number, r)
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
	}, func(n int, r *Result) { out[n] = r })
	return out, err
}

func (s *supervisor) start(w *worker, p Plan) error {
	o := s.o
	if err := w.out.Truncate(0); err != nil {
		return err
	}
	pid, errno := simrt.Fork()
	if errno != 0 {
		return syscall.Errno(errno)
	}
	if pid == 0 {
		root, err := ownDisk(o.root)
		if err != nil {
			fatal(err)
		}
		r := child(p, root, o, w.hosts)
		if o.keep {
			if err := keep(o.root+"/kept", os.DirFS(root)); err != nil {
				fmt.Fprintln(os.Stderr, "dst: keep the disk:", err)
			}
		}
		b, _ := json.Marshal(r)
		if _, err := w.out.WriteAt(b, 0); err != nil {
			fatal(err)
		}
		os.Exit(0)
	}
	fd, _, e := syscall.Syscall(434 /* pidfd_open */, uintptr(pid), 0, 0)
	if e != 0 {
		return e
	}
	w.pid, w.pidfd, w.since, w.plan = pid, int(fd), simrt.RealNow(), p
	return nil
}

// keep replaces the disk kept from an earlier run.
func keep(dir string, disk fs.FS) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.CopyFS(dir, disk)
}

// ownDisk gives this run a RAM disk of its own. Every run sees it at the same
// path, because paths end up in prompts, records and hashes.
func ownDisk(dir string) (string, error) {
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
		if w.pid != 0 {
			fds = append(fds, pollFd{fd: int32(w.pidfd), events: 1})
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
		if now-w.since > s.limit {
			_ = syscall.Kill(w.pid, syscall.SIGKILL)
		}
	}
	return nil, nil
}

func (s *supervisor) finish(w *worker) *Result {
	var status syscall.WaitStatus
	_, err := syscall.Wait4(w.pid, &status, 0, nil)
	syscall.Close(w.pidfd)
	w.pid = 0
	r := &Result{Plan: w.plan}
	switch {
	case err != nil:
		r.Died = err.Error()
	case status.Signaled() && simrt.RealNow()-w.since > s.limit:
		r.Died = "took too long"
	case status.Signaled() || status.ExitStatus() != 0:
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
