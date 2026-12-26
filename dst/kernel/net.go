//go:build dst

package kernel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"simrt"
	"sort"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Link is the network between two groups of processes.
type Link struct {
	Name     string
	Min, Max time.Duration // one-way delay of a segment
	Down     bool          // nothing arrives, nobody is told
	Refuse   bool          // new connections are refused
	Refused  int           // how often Refuse has stopped somebody
	Held     int           // how often Down has
	Window   int           // bytes in flight before a writer waits
	Forgets  time.Duration // how long an accepting half waits for a peer that vanished
	conns    map[*Conn]bool
	late     []straggler // held arrivals of connections that are closed, see Conn.hold
}

// Network carries TCP between simulated processes.
type Network struct {
	k        *Kernel
	Loopback *Link
	// LinkOf picks the link for a new connection.
	LinkOf func(from *Proc, to *Proc) *Link
	// Pass sees what a process sends to another, and returns what arrives.
	Pass  func(c *Conn, data []byte) []byte
	links []*Link
	nconn int
}

func newNetwork(k *Kernel) *Network {
	n := &Network{k: k}
	n.Loopback = n.NewLink("loopback", 20*time.Microsecond, 200*time.Microsecond)
	return n
}

// NewLink adds a link.
func (n *Network) NewLink(name string, lo, hi time.Duration) *Link {
	l := &Link{Name: name, Min: lo, Max: hi, Window: 1 << 20, Forgets: 150 * time.Second, conns: map[*Conn]bool{}}
	n.links = append(n.links, l)
	return l
}

func (l *Link) delay() time.Duration {
	if l.Max <= l.Min {
		return l.Min
	}
	return l.Min + time.Duration(simrt.Draw()%uint64(l.Max-l.Min))
}

// Listener is a listening socket.
type Listener struct {
	n      *Network
	p      *Proc
	key    string   // its port, or the file of a Unix socket
	addr   net.Addr // a TCPAddr or a UnixAddr
	queue  []*Conn
	wait   chan struct{}
	closed bool
}

// Conn is one end of a connection.
type Conn struct {
	n         *Network
	p         *Proc
	peer      *Conn
	link      *Link
	id        int
	local     net.Addr
	remote    net.Addr
	in        []byte
	inflight  int
	inErr     error // what a reader sees once in is empty
	outErr    error // what a writer sees
	closed    bool
	server    bool      // the accepting half
	gone      bool      // the route is lost, see Link.Vanish
	dead      bool      // broken here, whether or not the other end was told, see Link.Reset
	lastAt    time.Time // when the last segment sent to the peer arrives
	flying    []func()  // sent, not yet arrived
	held      []func()  // arrivals waiting for the link to come back
	rd, wr    deadline
	readWait  chan struct{}
	writeWait chan struct{}
	Tag       any // whatever Pass wants to remember about this direction
}

// Owner is the process at this end, Peer the one at the other.
func (c *Conn) Owner() *Proc { return c.p }
func (c *Conn) Peer() *Proc  { return c.peer.p }

// Answers reports whether this is the end that accepted the connection.
func (c *Conn) Answers() bool { return c.server }

// Back is the other direction of the connection.
func (c *Conn) Back() *Conn { return c.peer }

type deadline struct {
	at    time.Time
	timer *time.Timer
}

func installNet() {
	simrt.Dial = func(ctx any, network, address string) (any, error) {
		dial := current.Net.dial
		if network == "unix" {
			dial = current.Net.dialUnix
		}
		c, err := dial(ctx.(context.Context), address)
		if err != nil {
			return nil, err
		}
		return c, nil
	}
	simrt.Listen = func(_ any, network, address string) (any, error) {
		listen := current.Net.listen
		if network == "unix" {
			listen = current.Net.listenUnix
		}
		l, err := listen(address)
		if err != nil {
			return nil, err
		}
		return l, nil
	}
}

func (n *Network) listen(address string) (*Listener, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	p := n.k.self()
	m := p.On
	if port == "0" || port == "" {
		for {
			m.nextPort++
			port = strconv.Itoa(m.nextPort)
			if m.ports[port] == nil {
				break
			}
		}
	}
	if m.ports[port] != nil {
		return nil, os.NewSyscallError("bind", syscall.EADDRINUSE)
	}
	num, err := strconv.Atoi(port)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(host)
	if host == "localhost" || ip == nil {
		ip = net.IPv4(127, 0, 0, 1)
	}
	l := &Listener{n: n, p: p, key: port, addr: &net.TCPAddr{IP: ip, Port: num}}
	m.ports[port] = l
	p.lists[l] = true
	n.k.lives(p, Listens)
	return l, nil
}

// listenUnix binds a Unix socket: a file that outlives its process unless the
// listener is closed.
func (n *Network) listenUnix(path string) (*Listener, error) {
	if err := syscall.Mknod(path, syscall.S_IFSOCK|0o755, 0); err != nil {
		if errors.Is(err, syscall.EEXIST) {
			err = syscall.EADDRINUSE
		}
		return nil, os.NewSyscallError("bind", err)
	}
	p := n.k.self()
	l := &Listener{n: n, p: p, key: p.file(path), addr: &net.UnixAddr{Name: path, Net: "unix"}}
	p.On.ports[l.key] = l
	p.lists[l] = true
	n.k.lives(p, Listens)
	return l, nil
}

// dialUnix connects to a Unix socket of the caller's own machine.
func (n *Network) dialUnix(ctx context.Context, path string) (*Conn, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return nil, os.NewSyscallError("connect", err)
	}
	p := n.k.self()
	return n.connect(ctx, p.On, p.file(path))
}

func (n *Network) linkOf(from, to *Proc) *Link {
	if n.LinkOf != nil {
		if l := n.LinkOf(from, to); l != nil {
			return l
		}
	}
	return n.Loopback
}

func (n *Network) dial(ctx context.Context, address string) (*Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return n.connect(ctx, n.k.self().On, port)
}

// connect opens a connection from the calling process to a port or a socket
// file of m.
func (n *Network) connect(ctx context.Context, m *Machine, port string) (*Conn, error) {
	p := n.k.self()
	from, to := net.IPv4(127, 0, 0, 1), net.IPv4(127, 0, 0, 1)
	if p.On != m {
		from, to = p.On.IP, m.IP
	}
	l := m.ports[port]
	other := &Proc{On: m} // if nobody listens, the way there is the same
	if l != nil {
		other = l.p
	}
	link := n.linkOf(p, other)
	// On a socket file the operating system connects at once, even to a program
	// that answers nothing. Elsewhere the handshake is sent again, as TCP does.
	file := filepath.IsAbs(port)
	for again := time.Second; link.Down && !file || m.Off; again *= 2 {
		if link.Down && !file {
			link.Held++
		}
		select {
		case <-time.After(again):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	select {
	case <-time.After(2 * link.delay()):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if l = m.ports[port]; l == nil || l.closed || link.Refuse {
		if link.Refuse {
			link.Refused++
		}
		return nil, os.NewSyscallError("connect", syscall.ECONNREFUSED)
	}
	n.nconn++
	local, remote := net.Addr(&net.UnixAddr{Name: "@", Net: "unix"}), l.addr
	if at, ok := l.addr.(*net.TCPAddr); ok {
		p.On.nextPort++
		local = &net.TCPAddr{IP: from, Port: p.On.nextPort}
		if p.On != m {
			remote = &net.TCPAddr{IP: to, Port: at.Port}
		}
	}
	a := &Conn{n: n, p: p, link: link, id: n.nconn, local: local, remote: remote}
	b := &Conn{n: n, p: l.p, link: link, id: n.nconn, local: remote, remote: local}
	a.peer, b.peer, b.server = b, a, true
	link.conns[a], link.conns[b] = true, true
	p.conns[a], l.p.conns[b] = true, true
	l.queue = append(l.queue, b)
	ring(&l.wait)
	n.k.Trace.net(p, l.p, "connect", n.nconn, nil)
	n.k.lives(l.p, Called)
	return a, nil
}

func ring(c *chan struct{}) {
	if *c != nil {
		close(*c)
		*c = nil
	}
}

func waitOn(c *chan struct{}) <-chan struct{} {
	if *c == nil {
		*c = make(chan struct{})
	}
	return *c
}

func (l *Listener) Accept() (net.Conn, error) {
	for {
		if l.closed {
			return nil, &net.OpError{Op: "accept", Net: l.addr.Network(), Addr: l.addr, Err: net.ErrClosed}
		}
		if len(l.queue) > 0 {
			c := l.queue[0]
			l.queue = l.queue[1:]
			return c, nil
		}
		<-waitOn(&l.wait)
	}
}

func (l *Listener) Close() error {
	if l.closed {
		return net.ErrClosed
	}
	if at, ok := l.addr.(*net.UnixAddr); ok {
		_ = syscall.Unlink(at.Name)
	}
	l.drop()
	return nil
}

// drop is what the operating system does with a dead process's listener.
func (l *Listener) drop() {
	if l.closed {
		return
	}
	l.closed = true
	if l.p.On.ports[l.key] == l {
		delete(l.p.On.ports, l.key)
	}
	delete(l.p.lists, l)
	for _, c := range l.queue {
		if l.p.dark {
			c.lose()
		} else {
			c.vanish()
		}
	}
	l.queue = nil
	ring(&l.wait)
}

func (l *Listener) Addr() net.Addr { return l.addr }

func (c *Conn) Read(b []byte) (int, error) {
	for {
		if c.closed {
			return 0, c.opErr("read", net.ErrClosed)
		}
		if c.rd.passed() {
			return 0, c.opErr("read", os.ErrDeadlineExceeded)
		}
		if len(b) == 0 {
			return 0, nil
		}
		if len(c.in) > 0 {
			n := copy(b, c.in)
			c.in = c.in[n:]
			if len(c.in) == 0 {
				c.in = nil
			}
			ring(&c.peer.writeWait)
			return n, nil
		}
		if c.inErr != nil {
			if errors.Is(c.inErr, io.EOF) {
				return 0, io.EOF
			}
			return 0, c.opErr("read", c.inErr)
		}
		<-waitOn(&c.readWait)
	}
}

func (c *Conn) Write(b []byte) (int, error) {
	done := 0
	for done < len(b) {
		if c.closed {
			return done, c.opErr("write", net.ErrClosed)
		}
		if c.wr.passed() {
			return done, c.opErr("write", os.ErrDeadlineExceeded)
		}
		if c.outErr != nil {
			return done, c.opErr("write", c.outErr)
		}
		room := c.link.Window - c.inflight - len(c.peer.in)
		if room <= 0 {
			<-waitOn(&c.writeWait)
			continue
		}
		n := min(room, len(b)-done)
		data := append([]byte(nil), b[done:done+n]...)
		if c.n.Pass != nil {
			watch(func() { data = c.n.Pass(c, data) })
		}
		done += n
		c.inflight += n
		c.send(func() {
			c.inflight -= n
			q := c.peer
			if len(data) < n { // Pass keeps the rest, and no reader makes room
				ring(&c.writeWait)
			}
			if q.closed || q.dead {
				// Data for a closed socket is answered with a reset. Until that
				// arrives, the writer is told that all is well.
				q.send(func() { c.fail(syscall.EPIPE, syscall.ECONNRESET) })
				return
			}
			if q.inErr != nil {
				return
			}
			q.in = append(q.in, data...)
			c.n.k.Trace.net(c.p, q.p, "deliver", c.id, data)
			ring(&q.readWait)
		})
	}
	return done, nil
}

// send runs arrive when a segment sent now reaches the peer. Segments of a
// connection arrive in the order they were sent.
func (c *Conn) send(arrive func()) {
	at := time.Now().Add(c.link.delay())
	if at.Before(c.lastAt) {
		at = c.lastAt
	}
	c.lastAt = at.Add(1)
	if c.gone {
		return // bytes in flight stay unacknowledged
	}
	c.flying = append(c.flying, arrive)
	image := simrt.Node()
	simrt.SetNode(0)
	time.AfterFunc(time.Until(at), func() {
		// Two timers that expire together may run in either order.
		next := c.flying[0]
		c.flying = c.flying[1:]
		if c.gone {
			return
		}
		if c.link.Down || c.peer.p.off() || len(c.held) > 0 {
			if c.link.Down {
				c.link.Held++
			}
			c.hold(next)
			return
		}
		next()
	})
	simrt.SetNode(image)
}

// Heal brings a link back; what was sent while it was down arrives now, as
// retransmission would deliver it.
func (l *Link) Heal() {
	l.Down = false
	l.arrive()
}

// straggler is a segment that a connection sent before it was closed.
type straggler struct {
	of     *Conn
	arrive func()
}

// off reports whether nothing that is sent to p arrives, for want of power.
func (p *Proc) off() bool { return p.On.Off || p.dark }

// arrive lets the held segments reach the other end. A machine without power
// takes none: they are sent again until it is back.
func (l *Link) arrive() {
	for _, c := range sortedConns(l.conns) {
		if c.peer.p.off() {
			continue
		}
		held := c.held
		c.held = nil
		for _, f := range held {
			f()
		}
	}
	late := l.late
	l.late = nil
	for _, s := range late {
		if s.of.peer.p.off() {
			l.late = append(l.late, s)
		} else {
			s.arrive()
		}
	}
}

// hold keeps a segment until the link is back. That includes what a process
// sent last, and the end of its connection, if it is gone by then.
func (c *Conn) hold(arrive func()) {
	if c.p.dark { // nobody sends it again
		return
	}
	if c.closed || c.dead {
		c.link.late = append(c.link.late, straggler{c, arrive})
		return
	}
	c.held = append(c.held, arrive)
}

// Told says which end of a connection hears that it is broken.
type Told int

const (
	Both     Told = iota
	Dialler       // the other end waits on, and finds out when it next writes
	Accepter      // the same the other way round
)

// Reset breaks every connection on the link.
func (l *Link) Reset(told Told) int {
	n := 0
	for _, c := range sortedConns(l.conns) {
		if c.server || c.closed || c.inErr != nil || c.dead || c.peer.dead {
			continue
		}
		n++
		c.held, c.peer.held = nil, nil
		if told != Accepter {
			c.dead = true
			c.fail(syscall.ECONNRESET, syscall.ECONNRESET)
		}
		if told != Dialler {
			c.peer.dead = true
			c.peer.fail(syscall.ECONNRESET, syscall.ECONNRESET)
		}
	}
	return n
}

// Vanish makes every connection on the link lead nowhere, as a router that
// forgot them does. Nobody is told; the side with keepalive notices in minutes.
func (l *Link) Vanish() int {
	n := 0
	for _, c := range sortedConns(l.conns) {
		if c.closed || c.inErr != nil || c.gone {
			continue
		}
		n++
		c.gone, c.held = true, nil
		if c.server {
			time.AfterFunc(l.Forgets, func() { c.fail(syscall.ETIMEDOUT, syscall.ETIMEDOUT) })
		}
	}
	return n
}

// Connected reports whether the process has a connection whose other end is
// there and would answer.
func (p *Proc) Connected() bool {
	for c := range p.conns {
		if !c.closed && !c.gone && c.inErr == nil && !c.link.Down && !c.peer.closed && c.peer.inErr == nil {
			return true
		}
	}
	return false
}

// Conns counts the open connections on the link.
func (l *Link) Conns() int { return len(l.conns) / 2 }

func (c *Conn) fail(write, read error) {
	if c.outErr == nil {
		c.outErr = write
	}
	if c.inErr == nil {
		c.inErr = read
	}
	ring(&c.readWait)
	ring(&c.writeWait)
	delete(c.link.conns, c)
}

// vanish is what the operating system does with a dead process's socket.
func (c *Conn) vanish() {
	if c.closed {
		return
	}
	if c.dead { // after a reset nothing more is sent
		c.lose()
		return
	}
	reset := len(c.in) > 0
	for _, f := range c.held { // from here on only the link knows of it
		c.link.late = append(c.link.late, straggler{c, f})
	}
	c.held = nil
	c.closed = true
	c.release()
	q := c.peer
	c.send(func() {
		if q.closed || q.inErr != nil {
			return
		}
		if reset {
			q.fail(syscall.ECONNRESET, syscall.ECONNRESET)
			return
		}
		// The end of a TCP stream does not say whether anybody still listens:
		// the answer to the next thing written does.
		q.inErr = io.EOF
		if q.local.Network() == "unix" {
			q.outErr = syscall.EPIPE
		}
		ring(&q.readWait)
		ring(&q.writeWait)
	})
}

// lose ends a connection whose machine lost power, or that is broken at this
// end. The other end hears of it when it next sends something.
func (c *Conn) lose() {
	if !c.closed {
		c.closed = true
		c.release()
	}
}

func (c *Conn) release() {
	delete(c.link.conns, c)
	delete(c.p.conns, c)
	c.rd.stop()
	c.wr.stop()
	ring(&c.readWait)
	ring(&c.writeWait)
}

func (c *Conn) Close() error {
	if c.closed {
		return net.ErrClosed
	}
	c.vanish()
	return nil
}

// CloseWrite ends the outgoing stream only.
func (c *Conn) CloseWrite() error {
	q := c.peer
	c.outErr = syscall.EPIPE
	c.send(func() {
		if q.inErr == nil {
			q.inErr = io.EOF
		}
		ring(&q.readWait)
	})
	return nil
}

func (c *Conn) opErr(op string, err error) error {
	if e, ok := err.(syscall.Errno); ok {
		err = os.NewSyscallError(op, e)
	}
	return &net.OpError{Op: op, Net: c.local.Network(), Source: c.local, Addr: c.remote, Err: err}
}

// firstSocket is the first descriptor of a connection. Only the socket options
// know such a number.
const firstSocket = 1 << 20

// Descriptor is what the owner of the connection asks its socket options with.
func (c *Conn) Descriptor() uintptr { return uintptr(firstSocket + c.id) }

// sockopt answers getsockopt for a connection of p.
func (k *Kernel) sockopt(p *Proc, a [6]uintptr) (uintptr, uintptr) {
	for c := range p.conns {
		if c.Descriptor() != a[0] || c.local.Network() != "unix" || a[1] != unix.SOL_SOCKET || a[2] != unix.SO_PEERCRED {
			continue
		}
		cred := (*unix.Ucred)(unsafe.Pointer(unsafe.SliceData(mem(a[3], unix.SizeofUcred))))
		*cred = unix.Ucred{Pid: int32(c.peer.p.Pid), Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}
		return 0, 0
	}
	k.gap(p, fmt.Sprintf("socket option %d of level %d", a[2], a[1]))
	return fail(syscall.ENOPROTOOPT)
}

func (c *Conn) LocalAddr() net.Addr  { return c.local }
func (c *Conn) RemoteAddr() net.Addr { return c.remote }

func (c *Conn) SetDeadline(t time.Time) error {
	c.rd.set(t, &c.readWait)
	c.wr.set(t, &c.writeWait)
	return nil
}
func (c *Conn) SetReadDeadline(t time.Time) error  { c.rd.set(t, &c.readWait); return nil }
func (c *Conn) SetWriteDeadline(t time.Time) error { c.wr.set(t, &c.writeWait); return nil }

func (d *deadline) passed() bool { return !d.at.IsZero() && !time.Now().Before(d.at) }
func (d *deadline) stop() {
	if d.timer != nil {
		d.timer.Stop()
	}
}
func (d *deadline) set(t time.Time, w *chan struct{}) {
	d.stop()
	d.at = t
	if t.IsZero() {
		return
	}
	if wait := time.Until(t); wait > 0 {
		d.timer = time.AfterFunc(wait, func() { ring(w) })
	} else {
		ring(w)
	}
}

func sortedConns(m map[*Conn]bool) []*Conn {
	out := make([]*Conn, 0, len(m))
	for c := range m {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].id != out[j].id {
			return out[i].id < out[j].id
		}
		return out[i].local.String() < out[j].local.String()
	})
	return out
}

func sortedListeners(m map[*Listener]bool) []*Listener {
	out := make([]*Listener, 0, len(m))
	for l := range m {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

func (c *Conn) String() string { return fmt.Sprintf("conn %d on %s", c.id, c.link.Name) }

// Listening reports whether something on the first machine accepts connections
// on port.
func (n *Network) Listening(port int) bool { return n.k.machines[0].Listening(port) }
