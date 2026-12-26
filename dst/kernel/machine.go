//go:build dst

package kernel

import (
	"context"
	"fmt"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Machine is one of the computers of a run. A process belongs to the machine
// of its parent and sees that machine's processes, process ids, ports,
// temporary files, host name and boot, and no file of another machine.
type Machine struct {
	k        *Kernel
	Name     string // begins the labels of its processes; the first machine has none
	Host     string // its host name; "" is the name of the computer the simulator runs on
	Root     string // the directory its files live under
	IP       net.IP // where other machines reach it
	Build    string // the commit its programs say they were built from; "" is a build that does not say
	Disk     *Disk
	Off      bool // it has no power
	boots    int
	bootAt   int64
	Pids     int // how many process ids it has; 0: so many that none comes back
	procs    map[int]*Proc
	nextPid  int
	ports    map[string]*Listener // by port, and by path for Unix sockets
	nextPort int
	unsynced *volatile // nil: the disk loses nothing
}

const firstPid, firstPort = 1000, 40000

func (k *Kernel) newMachine(root string, disk *Disk) *Machine {
	m := &Machine{k: k, Root: root, IP: net.IPv4(10, 0, 0, byte(len(k.machines)+1)), Disk: disk, procs: map[int]*Proc{}, nextPid: firstPid,
		ports: map[string]*Listener{}, nextPort: firstPort, bootAt: time.Now().Add(-1000 * time.Second).UnixNano()}
	m.Disk.FullAfter = -1
	k.machines = append(k.machines, m)
	return m
}

// countOn goes to the next free process id. Ids of processes that somebody has
// waited for come back, unless a group or a session is still called so. It
// reports whether there is one.
func (m *Machine) countOn() bool {
	for tries := 0; m.Pids == 0 || tries < m.Pids; tries++ {
		if m.nextPid++; m.Pids > 0 && m.nextPid > firstPid+m.Pids {
			m.nextPid = firstPid + 1
		}
		if !m.taken(m.nextPid) {
			return true
		}
	}
	return false
}

func (m *Machine) taken(id int) bool {
	for _, p := range m.procs {
		if !p.reaped && (p.Pid == id || p.Pgid == id || p.Sid == id) {
			return true
		}
	}
	return false
}

// Machines returns the computers of the run.
func (k *Kernel) Machines() []*Machine { return slices.Clone(k.machines) }

// First is the machine that every run has.
func (k *Kernel) First() *Machine { return k.machines[0] }

// AddMachine adds a computer whose files live under root, a directory below
// the kernel's own. From then on every path a process names is looked at.
func (k *Kernel) AddMachine(name, root string) *Machine {
	m := k.newMachine(root, &Disk{})
	m.Name, m.Host = name, name
	t := classes()
	t[unix.SYS_UNAME] = always
	for i, c := range t {
		if c == pathAt || c == pathOnly {
			t[i] = always
		}
	}
	k.classes = t
	k.watchReads()
	return m
}

// Proc finds a live process.
func (m *Machine) Proc(pid int) *Proc {
	if p := m.procs[pid]; p != nil && !p.Exited {
		return p
	}
	return nil
}

// Procs lists the live processes by pid.
func (m *Machine) Procs() []*Proc {
	var out []*Proc
	for _, p := range m.procs {
		if !p.Exited {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b *Proc) int { return a.Pid - b.Pid })
	return out
}

// Listening reports whether something accepts connections on port.
func (m *Machine) Listening(port int) bool { return m.ports[fmt.Sprint(port)] != nil }

// label is what a process is called until somebody names it.
func (p *Proc) label() string {
	name := fmt.Sprintf("%s[%d]", filepath.Base(p.Exe), p.Pid)
	if p.On.Name != "" {
		name = p.On.Name + ":" + name
	}
	return name
}

// PowerOff stops the machine without warning: every process is gone at once,
// nobody at the other end of a connection is told, and the disk loses what it
// need not hold, see Volatile. lazy is a disk that loses more. Processes that
// spare picks run on; then the machine counts as on, and starting nothing there
// is up to the caller.
func (m *Machine) PowerOff(lazy bool, spare func(p *Proc) bool) {
	m.Off = spare == nil
	for _, p := range m.procs {
		p.dark = spare == nil || !spare(p)
	}
	for _, l := range m.k.Net.links { // nobody sends again what a process had sent last
		l.late = slices.DeleteFunc(l.late, func(s straggler) bool { return s.of.p.dark })
	}
	for _, p := range m.Procs() {
		if !p.dark {
			continue
		}
		if !p.Ending {
			p.Why, p.WaitStatus, p.Fell = "power off", uint32(syscall.SIGKILL), time.Now()
			m.k.stopImage(p)
		}
		m.k.gone(p)
	}
	if m.unsynced != nil {
		names, writes := m.unsynced.lose(lazy)
		m.k.Trace.Note("disk", "lost", fmt.Sprintf("%d writes, %d changes of names", writes, names))
	}
}

// Sync brings everything that programs wrote to the disk, as a machine does
// that is switched off in order.
func (m *Machine) Sync() {
	if v := m.unsynced; v != nil {
		for id, u := range v.data {
			_ = unix.Close(u.fd)
			delete(v.data, id)
		}
		v.order = nil
		v.all()
	}
}

// PowerOn boots the machine: process ids start over, and it has a new boot id.
// What was sent to it meanwhile arrives and finds nobody.
func (m *Machine) PowerOn() {
	m.Off = false
	m.boots++
	m.bootAt = time.Now().UnixNano()
	for _, p := range m.procs {
		p.dark = false
	}
	maps.DeleteFunc(m.procs, func(_ int, p *Proc) bool { return p.Exited })
	m.nextPid, m.nextPort = firstPid, firstPort
	for _, l := range m.k.Net.links {
		if !l.Down {
			l.arrive()
		}
	}
}

// proc answers the files of /proc that differ between machines.
func (m *Machine) proc(rest string) (string, bool) {
	switch {
	case rest == "sys/kernel/random/boot_id" && len(m.k.machines)+m.boots > 1:
		return fmt.Sprintf("5eed0000-0000-4000-8000-%06d%06d\n", slices.Index(m.k.machines, m), m.boots+1), true
	case rest == "sys/kernel/hostname" && m.Host != "":
		return m.Host + "\n", true
	}
	return "", false
}

// absent is where a path of another machine leads: nowhere.
func (m *Machine) absent(path string) (string, bool) {
	if len(m.k.machines) < 2 || !under(path, m.k.Root) {
		return "", false
	}
	path = strings.TrimRight(path, "/")
	owner := m.k.machines[0]
	for _, o := range m.k.machines[1:] {
		if under(path, o.Root) {
			owner = o
		}
	}
	if owner == m || filepath.Clean(path) == m.k.Root {
		return "", false
	}
	return filepath.Join(m.Root, ".proc", "absent", filepath.Base(path)), true
}

func under(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir) && path[len(dir)] == '/'
}

// uname puts the machine's own name into the answer.
func (m *Machine) uname(a [6]uintptr) (uintptr, uintptr) {
	r, e := raw(unix.SYS_UNAME, a)
	if e == 0 && m.Host != "" {
		node := mem(a[0]+65, 65)
		clear(node)
		copy(node, m.Host)
	}
	return r, e
}

// Reach opens a connection from the calling process to a port of a machine,
// over the network between machines.
func (m *Machine) Reach(ctx context.Context, port int) (*Conn, error) {
	return m.k.Net.connect(ctx, m, fmt.Sprint(port))
}
