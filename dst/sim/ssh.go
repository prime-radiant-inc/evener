//go:build dst

package sim

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"simrt"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// The simulated ssh and sshd. They speak a protocol of their own over one
// connection between two machines: frames of a kind, a length and a body.
const (
	frameHello   = 'h' // both ways, a round trip of the handshake
	frameCommand = 'c' // what to run
	frameInput   = 'i' // for the command's standard input
	frameEnd     = 'E' // the input is over
	frameOut     = 'o'
	frameErr     = 'e'
	frameOver    = 'O' // the command says no more, though it may still listen
	frameExit    = 'x' // how the command ended
	frameAlive   = 'k' // asks for an answer
	frameHere    = 'K' // the answer
)

const (
	sshPort       = 22
	sshHandshakes = 4   // round trips before a command can be sent
	sshLost       = 255 // the exit code that says ssh itself failed
)

// framed is a connection that carries frames.
type framed struct {
	c  net.Conn
	r  *bufio.Reader
	mu sync.Mutex
}

func frames(c net.Conn) *framed { return &framed{c: c, r: bufio.NewReader(c)} }

func (f *framed) send(kind byte, body []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := append([]byte{kind, 0, 0, 0, 0}, body...)
	binary.BigEndian.PutUint32(b[1:], uint32(len(body)))
	_, err := f.c.Write(b)
	return err
}

func (f *framed) next() (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(f.r, head[:]); err != nil {
		return 0, nil, err
	}
	body := make([]byte, binary.BigEndian.Uint32(head[1:]))
	_, err := io.ReadFull(f.r, body)
	return head[0], body, err
}

// copy sends what r says in frames of one kind until it ends.
func (f *framed) copy(kind byte, r io.Reader) {
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 && f.send(kind, buf[:n]) != nil || err != nil {
			return
		}
	}
}

type sshOptions struct {
	connect  time.Duration // ConnectTimeout
	interval time.Duration // ServerAliveInterval
	count    int           // ServerAliveCountMax
	dump     bool          // -G
	log      string        // -E
	host     string
	command  string
}

// sshArgs reads a command line. Options that change nothing here are known by
// name; any other is an error, as it is to the real program.
func sshArgs(args []string) (o sshOptions, err error) {
	o.count = 3
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		flag := args[0]
		args = args[1:]
		switch flag {
		case "--":
		case "-T", "-v":
			continue
		case "-G":
			o.dump = true
			continue
		case "-o", "-i", "-E":
			if len(args) == 0 {
				return o, fmt.Errorf("option requires an argument -- %s", flag[1:])
			}
			value := args[0]
			args = args[1:]
			if flag == "-E" {
				o.log = value
			}
			if flag == "-o" {
				err = o.set(value)
			}
			if err != nil {
				return o, err
			}
			continue
		default:
			return o, fmt.Errorf("unknown option -- %s", flag[1:])
		}
		break
	}
	if len(args) == 0 {
		return o, errors.New("usage: ssh destination [command]")
	}
	o.host, o.command = args[0], strings.Join(args[1:], " ")
	if _, host, ok := strings.Cut(o.host, "@"); ok {
		o.host = host
	}
	return o, nil
}

func (o *sshOptions) set(option string) error {
	name, value, _ := strings.Cut(option, "=")
	n, err := strconv.Atoi(value)
	switch strings.ToLower(name) {
	case "connecttimeout":
		o.connect = time.Duration(n) * time.Second
	case "serveraliveinterval":
		o.interval = time.Duration(n) * time.Second
	case "serveralivecountmax":
		o.count = n
	case "batchmode", "compression", "stricthostkeychecking":
		return nil
	default:
		return fmt.Errorf("command-line: line 0: Bad configuration option: %s", name)
	}
	return err
}

// ssh runs a command on another machine and becomes its standard streams and
// exit code. It is OpenSSH's client as far as a caller without a terminal can
// tell: what it says when it fails, when it gives up, and code 255 for its own
// failures.
func (w *World) ssh(p *kernel.Proc) int {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE) // a write to a caller that has gone only fails
	complain := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, format+"\r\n", a...)
		return sshLost
	}
	o, err := sshArgs(p.Argv[1:])
	if err != nil {
		w.fault("harness", fmt.Sprintf("ssh: %v in %q", err, p.Argv))
		return complain("%v", err)
	}
	if o.dump {
		if o.log != "" {
			_ = os.WriteFile(o.log, nil, 0o600)
		}
		fmt.Printf("host %s\nhostname %s\nport %d\nstricthostkeychecking ask\n", o.host, o.host, sshPort)
		return 0
	}
	if w.Far == nil || o.host != w.Far.Host {
		return complain("ssh: Could not resolve hostname %s: Name or service not known", o.host)
	}
	if o.connect == 0 {
		o.connect = 127 * time.Second // when TCP itself gives up
	}
	deadline := time.Now().Add(o.connect)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	c, err := w.Far.Reach(ctx, sshPort)
	if err != nil {
		why := "Connection timed out"
		if errors.Is(err, syscall.ECONNREFUSED) {
			why = "Connection refused"
		}
		return complain("ssh: connect to host %s port %d: %s", o.host, sshPort, why)
	}
	_ = c.SetReadDeadline(deadline)
	f := frames(c)
	for range sshHandshakes {
		if err = f.send(frameHello, nil); err == nil {
			_, _, err = f.next()
		}
		switch {
		case errors.Is(err, os.ErrDeadlineExceeded):
			return complain("Connection timed out during banner exchange\r\nConnection to %s port %d timed out", o.host, sshPort)
		case errors.Is(err, io.EOF):
			return complain("Connection closed by %s port %d", o.host, sshPort)
		case err != nil:
			return complain("kex_exchange_identification: read: Connection reset by peer\r\nConnection reset by %s port %d", o.host, sshPort)
		}
	}
	_ = c.SetReadDeadline(time.Time{})
	if f.send(frameCommand, []byte(o.command)) != nil {
		return complain("client_loop: send disconnect: Broken pipe")
	}
	go func() {
		f.copy(frameInput, os.Stdin)
		_ = f.send(frameEnd, nil)
	}()
	ended := make(chan int, 1)
	heard, asked, writing := time.Now(), 0, false
	go func() {
		for {
			kind, body, err := f.next()
			heard, asked = time.Now(), 0
			writing = true
			switch {
			case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
				ended <- complain("Connection to %s closed by remote host.", o.host)
				return
			case err != nil:
				ended <- complain("client_loop: send disconnect: Connection reset by peer")
				return
			case kind == frameOut:
				_, _ = os.Stdout.Write(w.arrives(o.command, body))
			case kind == frameErr:
				_, _ = os.Stderr.Write(w.arrives(o.command, body))
			case kind == frameOver:
				_ = os.Stdout.Close()
			case kind == frameExit:
				ended <- int(body[0])
				return
			}
			writing = false
		}
	}()
	if o.interval == 0 {
		return <-ended
	}
	for {
		select {
		case code := <-ended:
			return code
		case <-time.After(time.Until(heard.Add(o.interval))):
		}
		if time.Since(heard) < o.interval {
			continue
		}
		heard = time.Now() // of the last thing to wait for
		if writing {
			continue
		}
		if asked++; asked > o.count {
			return complain("Timeout, server %s not responding.", o.host)
		}
		go func() { _ = f.send(frameAlive, nil) }()
	}
}

// sshd serves every connection with a login shell for one command. A
// connection that breaks closes the command's streams and leaves it running.
func (w *World) sshd(*kernel.Proc) int {
	l, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", sshPort))
	if err != nil {
		w.fault("harness", "sshd: "+err.Error())
		return 1
	}
	for {
		c, err := l.Accept()
		if err != nil {
			return 1
		}
		go serveSSH(c)
	}
}

func serveSSH(c net.Conn) {
	defer func() { _ = c.Close() }()
	f := frames(c)
	for {
		kind, body, err := f.next()
		if err != nil {
			return
		}
		switch kind {
		case frameHello:
			time.Sleep(time.Duration(5+simrt.Draw()%30) * time.Millisecond) // keys and accounts
			if f.send(frameHello, nil) != nil {
				return
			}
		case frameCommand:
			f.command(string(body))
			return
		}
	}
}

// command runs one command for the client and returns when both are done with
// each other.
func (f *framed) command(text string) {
	shell, err := exec.LookPath("login")
	if err != nil {
		return
	}
	cmd := exec.Command(shell, "-c", text) //nolint:noctx // it outlives the connection
	cmd.Dir = os.Getenv("HOME")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	bad, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		_ = f.send(frameErr, []byte(err.Error()+"\n"))
		_ = f.send(frameExit, []byte{126})
		return
	}
	lost := make(chan struct{})
	go func() {
		defer close(lost)
		for {
			kind, body, err := f.next()
			switch {
			case err != nil:
				_, _, _ = in.Close(), out.Close(), bad.Close()
				return
			case kind == frameInput:
				_, _ = in.Write(body)
			case kind == frameEnd:
				_ = in.Close()
			case kind == frameAlive:
				if f.send(frameHere, nil) != nil {
					return
				}
			}
		}
	}()
	var streams sync.WaitGroup
	streams.Go(func() {
		f.copy(frameOut, out)
		_ = f.send(frameOver, nil)
	})
	streams.Go(func() { f.copy(frameErr, bad) })
	streams.Wait()
	code := 0
	if err := cmd.Wait(); err != nil {
		code = sshLost // a command that a signal ended has no exit code
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.Exited() {
			code = exit.ExitCode()
		}
	}
	if f.send(frameExit, []byte{byte(code)}) == nil {
		<-lost // the client hangs up
	}
}

// arrives is what arrives of the output of a command.
func (w *World) arrives(command string, data []byte) []byte {
	if w.Says != nil {
		return w.Says(command, data)
	}
	return data
}
