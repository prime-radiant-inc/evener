//go:build dst

package sim

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"simrt"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"primeradiant.com/evener/dst/kernel"
)

// Host is a client host: a separate real process that runs the product's own
// client code in lockstep with the simulation. See ../clients/PROTOCOL.md.
type Host struct {
	Kind string
	pid  int
	code string // that it runs, by its hash
	in   int
	fd   fdReader
	out  *bufio.Reader
	buf  bytes.Buffer
	Time int64 // real nanoseconds spent waiting for the host
	N    int
	Cost map[string][2]int64 // calls and nanoseconds by request, when wanted
}

type fdReader int

func (f fdReader) Read(b []byte) (int, error) {
	for {
		n, err := syscall.Read(int(f), b)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n == 0 {
			return 0, io.EOF
		}
		return n, nil
	}
}

func newHost(kind string, in, out int) *Host {
	return &Host{Kind: kind, in: in, fd: fdReader(out), out: bufio.NewReaderSize(fdReader(out), 1<<20)}
}

// StartHost starts a client host. It must run before the simulation is on.
func StartHost(kind string, argv []string) (*Host, error) {
	var in, out [2]int
	if err := syscall.Pipe2(in[:], syscall.O_CLOEXEC); err != nil {
		return nil, err
	}
	if err := syscall.Pipe2(out[:], syscall.O_CLOEXEC); err != nil {
		return nil, err
	}
	pid, err := syscall.ForkExec(argv[0], argv, &syscall.ProcAttr{Env: os.Environ(), Files: []uintptr{uintptr(in[0]), uintptr(out[1]), 2}, Sys: &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}})
	if err != nil {
		return nil, fmt.Errorf("start %s client host: %w", kind, err)
	}
	syscall.Close(in[0])
	syscall.Close(out[1])
	h := newHost(kind, in[1], out[0])
	h.pid = pid
	r, err := h.call(map[string]any{"op": "hello"})
	if err != nil {
		return nil, err
	}
	var hello struct{ Code string }
	if err := json.Unmarshal(r.Result, &hello); err != nil || hello.Code == "" {
		return nil, fmt.Errorf("the %s client host does not say which code it runs: build it again", kind)
	}
	h.code = hello.Code
	return h, nil
}

// Effect is something the client did to the outside world.
type Effect struct {
	T         string            `json:"t"`
	Client    string            `json:"client"`
	Conn      string            `json:"conn"`
	URL       string            `json:"url"`
	Protocols []string          `json:"protocols"`
	Token     string            `json:"token"`
	Data      string            `json:"data"`
	Code      int               `json:"code"`
	Reason    string            `json:"reason"`
	Req       string            `json:"req"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers"`
	Body      string            `json:"body"`
}

// Reply is a client host's answer.
type Reply struct {
	OK        bool               `json:"ok"`
	Error     string             `json:"error"`
	Result    json.RawMessage    `json:"result"`
	Effects   []Effect           `json:"effects"`
	NextTimer *float64           `json:"nextTimer"`
	Uncaught  []string           `json:"uncaught"`
	Crashed   bool               `json:"crashed"`
	Wake      map[string]float64 `json:"wake"`
	Acts      []ActEnd           `json:"acts"`
}

// ActEnd is the end of an action that could not finish at once.
type ActEnd struct {
	Act    any    `json:"act"`
	Taken  bool   `json:"taken"`
	Reason string `json:"reason"`
	Ref    string `json:"ref"` // the conversation on screen at the end
}

func (h *Host) call(req map[string]any) (*Reply, error) {
	began := simrt.RealNow()
	h.buf.Reset()
	enc := json.NewEncoder(&h.buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(req); err != nil {
		return nil, err
	}
	for b := h.buf.Bytes(); len(b) > 0; {
		n, err := syscall.Write(h.in, b)
		if err != nil {
			return nil, fmt.Errorf("%s client host: %w", h.Kind, err)
		}
		b = b[n:]
	}
	line, err := h.out.ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("%s client host went away: %w", h.Kind, err)
	}
	var r Reply
	if err := json.Unmarshal(line, &r); err != nil {
		return nil, fmt.Errorf("%s client host: %w: %.200s", h.Kind, err, line)
	}
	d := simrt.RealNow() - began
	h.Time += d
	h.N++
	if h.Cost != nil {
		op := fmt.Sprint(req["op"])
		if a, ok := req["action"].(map[string]any); ok {
			op += " " + fmt.Sprint(a["do"])
		}
		x := h.Cost[op]
		h.Cost[op] = [2]int64{x[0] + 1, x[1] + int64(d)}
	}
	return &r, nil
}

// hostDead ends a run whose client host has died.
type hostDead struct{ error }

// Client is one running client: a browser tab or a phone app.
type Client struct {
	revive   func() // starts it again after an armed crash
	arms     int    // how often a crash was armed or came
	w        *World
	Host     *Host
	ID       string
	Profile  string
	Proc     *kernel.Proc
	Boot     int
	Hidden   string
	conns    map[string]*socket
	inbox    []func()
	failed   map[string]time.Duration // by method: when a request last failed or lost its connection
	at       string                   // the address to open next
	timer    time.Time                // zero when the client waits for nothing
	hc       *http.Client
	Uncaught []string
	joined   bool          // the hub has answered it since it was started
	since    time.Duration // when it last connected
	changed  bool          // something was done to it since it was last filmed
	did      int           // how often something was done to it
	acts     int           // how often its user did something that may change what a list of it shows
	lines    int           // messages that reached it since a step waits for them
	line     []byte        // what stands in those
	wrote    []utterance   // what its user wrote or answered
	spoke    []utterance   // messages of its user, as they first went out to the hub
	missed   *fault        // the last change of its storage while it was closed
	taken    []*taking     // steers that took waiting messages, until the hub names them
}

// utterance is a moment when a person wrote something, and the address of the
// conversation: "new" for one that began with it, "" if nobody knows.
type utterance struct {
	at  time.Duration
	ref string
}

type socket struct {
	id     string
	cancel context.CancelFunc
	asks   map[string]ask // what each unanswered request asked
	out    []outFrame
	wake   chan struct{}
}

type outFrame struct {
	data   string
	close  bool
	code   int
	reason string
}

func (w *World) origin() string { return fmt.Sprintf("http://127.0.0.1:%d", w.HubPort) }

// NewClient declares a client device. Boot starts it.
func (w *World) NewClient(h *Host, id, profile string) *Client {
	c := &Client{w: w, Host: h, ID: id, Profile: profile}
	w.Clients = append(w.Clients, c)
	return c
}

// Start launches the client: a page load or an app launch.
func (c *Client) Start() error {
	p, err := c.w.K.Start(kernel.Spec{Label: c.ID, Exe: "client", Argv: []string{"client", c.Host.Kind}, Env: c.w.env()})
	if err != nil {
		return err
	}
	c.Proc, c.conns, c.inbox = p, map[string]*socket{}, nil
	c.Boot++
	c.failed = map[string]time.Duration{}
	c.joined = false
	c.Hidden = "visible"
	c.hc = nil
	if c.missed != nil { // it names no client, for this one has yet to boot
		r, err := c.Host.call(c.missed.request)
		if err != nil {
			panic(hostDead{err})
		} else if !r.OK {
			c.w.fault("harness", fmt.Sprintf("%s: storage: %s", c.ID, r.Error))
		}
		c.stored(r.Result)
	}
	options := map[string]any{}
	if c.at != "" {
		options["path"] = c.at
	}
	c.do(map[string]any{"op": "boot", "profile": c.Profile, "url": c.w.origin() + "/", "token": token, "options": options})
	return nil
}

// Stop ends the client. A crash runs none of its code.
func (c *Client) Stop(crash bool) {
	if c.Proc == nil {
		return
	}
	c.at = ""
	if v := c.Look(); v != nil && c.Host.Kind == "web" {
		c.at = v.Path // a reloaded or restored page keeps its address
	}
	mode := "close"
	if crash {
		mode = "crash"
	}
	c.do(map[string]any{"op": "kill", "mode": mode})
	if c.Proc == nil { // it was about to crash anyway
		return
	}
	c.w.K.Kill(c.Proc, "client "+mode)
	c.changed = true
	c.Proc, c.timer, c.inbox = nil, time.Time{}, nil
}

// Running reports whether the client is up.
func (c *Client) Running() bool { return c.Proc != nil && !c.Proc.Exited }

func ms(t time.Time) float64 { return float64(t.UnixNano()/1000) / 1000 }

// do sends one request to the client and carries out what it did.
func (c *Client) do(req map[string]any) json.RawMessage {
	if c.Proc == nil { // it crashed while somebody was about to do this
		return nil
	}
	c.changed = true
	if req["op"] != "view" {
		c.did++
	}
	req["client"] = c.ID
	req["now"] = ms(time.Now())
	c.w.going++
	defer func() { c.w.going-- }()
	r, err := c.Host.call(req)
	if c.w.Keep && r != nil && req["op"] != "view" {
		if f, err := os.OpenFile(c.w.path("log/"+c.ID+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintf(f, "%s", c.Host.buf.Bytes())
			for _, e := range r.Effects {
				b, _ := json.Marshal(e)
				fmt.Fprintf(f, "  %s\n", b)
			}
			f.Close()
		}
	}
	if err != nil {
		panic(hostDead{err}) // nothing about this run can be trusted any more
	}
	if !r.OK {
		c.w.fault("harness", fmt.Sprintf("%s: %v: %s", c.ID, req["op"], r.Error))
		return nil
	}
	for _, u := range r.Uncaught {
		c.w.K.Trace.Note(c.ID, "uncaught", u)
		if !slices.Contains(c.Uncaught, u) {
			c.Uncaught = append(c.Uncaught, u)
			c.w.fault("broken", fmt.Sprintf("%s threw %s", c.ID, u))
		}
	}
	c.timer = time.Time{}
	if r.NextTimer != nil {
		c.timer = time.UnixMicro(int64(math.Round(*r.NextTimer*1000)) + 1)
	}
	for id := range r.Wake { // they have work now, whatever timer they wait for
		for _, o := range c.w.Clients {
			if now := time.Now(); o.ID == id && o.Host == c.Host && (o.timer.IsZero() || o.timer.After(now)) {
				o.timer = now
			}
		}
	}
	for _, a := range r.Acts {
		if c.w.OnAct != nil {
			c.w.OnAct(c.actKey(a.Act), a)
		}
	}
	for _, e := range r.Effects {
		to := c
		if e.Client != "" {
			for _, o := range c.w.Clients {
				if o.ID == e.Client && o.Host == c.Host {
					to = o
				}
			}
		}
		to.effect(e)
	}
	if r.Crashed && c.Proc != nil { // the armed crash happened
		c.w.K.Kill(c.Proc, "client crash between its writes")
		c.Proc, c.timer, c.inbox = nil, time.Time{}, nil
		if c.revive != nil {
			c.revive()
		}
	}
	return r.Result
}

// step runs whatever the client has due. It reports whether it did anything.
func (c *Client) step(now time.Time) bool {
	if !c.Running() {
		return false
	}
	if len(c.inbox) > 0 {
		f := c.inbox[0]
		c.inbox = c.inbox[1:]
		f()
		return true
	}
	if !c.timer.IsZero() && !c.timer.After(now) {
		c.do(map[string]any{"op": "advance"})
		return true
	}
	return false
}

// storage makes the client's durable storage fail after so many writes, or
// work again. A closed client finds it so when it starts.
func (c *Client) storage(kind string, ms, after int, struck func()) {
	c.missed = &fault{map[string]any{"op": "storage", "profile": c.Profile, "fault": kind, "ms": ms, "after": after}, struck}
	if c.Running() {
		c.stored(c.do(c.missed.request))
	}
}

// fault is a change of what a client's storage does.
type fault struct {
	request map[string]any
	struck  func() // called if it turns out to have refused or delayed something
}

// stored notes that the host knows of the last change. Its answer says whether
// the one before it has struck.
func (c *Client) stored(answer json.RawMessage) {
	var last struct{ Struck bool }
	_ = json.Unmarshal(answer, &last)
	key := c.Host.Kind + " " + c.Profile
	if before := c.w.faults[key]; before != nil && last.Struck {
		before()
	}
	c.w.faults[key], c.missed = c.missed.struck, nil
}

func (c *Client) post(f func()) { c.inbox = append(c.inbox, f) }

func (c *Client) effect(e Effect) {
	if !c.Running() {
		return
	}
	switch e.T {
	case "ws.connect":
		c.connect(e)
	case "ws.send":
		c.w.frames++
		if s := c.conns[e.Conn]; s != nil {
			s.out = append(s.out, outFrame{data: e.Data})
			s.ring()
		}
	case "ws.close":
		if s := c.conns[e.Conn]; s != nil {
			s.out = append(s.out, outFrame{close: true, code: e.Code, reason: e.Reason})
			s.ring()
		}
	case "http":
		c.fetch(e)
	case "http.abort":
	case "reload":
		c.w.K.Trace.Note(c.ID, "reload", "")
		c.post(func() {
			c.Stop(false)
			_ = c.Start()
		})
	default:
		c.w.K.Trace.Note(c.ID, "effect", e.T)
	}
}

func (s *socket) ring() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (c *Client) client() *http.Client {
	if c.hc == nil {
		c.hc = &http.Client{Transport: &http.Transport{IdleConnTimeout: time.Minute}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return c.hc
}

// connect opens a WebSocket from the client's own machine.
func (c *Client) connect(e Effect) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &socket{id: e.Conn, cancel: cancel, asks: map[string]ask{}, wake: make(chan struct{}, 1)}
	c.conns[e.Conn] = s
	event := func(m map[string]any) {
		m["op"], m["conn"] = "ws", e.Conn
		c.post(func() { c.do(m) })
	}
	target := strings.Replace(e.URL, "http://", "ws://", 1)
	header := http.Header{"User-Agent": {"evener-dst/" + c.Host.Kind}}
	if c.Host.Kind != "ios" {
		header.Set("Origin", c.w.origin())
	}
	if e.Token != "" {
		header.Set("Authorization", "Bearer "+e.Token)
	}
	hc := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	simrt.GoOn(c.Proc.Image, func() {
		done := func(code int, reason string) {
			delete(c.conns, e.Conn)
			for _, a := range s.asks {
				c.failed[a.method] = c.w.Now()
			}
			event(map[string]any{"event": "close", "code": code, "reason": reason})
		}
		ws, resp, err := websocket.Dial(ctx, target, &websocket.DialOptions{HTTPClient: hc, HTTPHeader: header, Subprotocols: e.Protocols})
		if err != nil {
			failed := map[string]any{"event": "error"}
			if resp != nil {
				failed["status"] = resp.StatusCode
			}
			event(failed)
			done(1006, "")
			return
		}
		ws.SetReadLimit(-1)
		c.since = c.w.Now()
		event(map[string]any{"event": "open", "protocol": ws.Subprotocol()})
		go func() {
			for range s.wake {
				for len(s.out) > 0 {
					f := s.out[0]
					s.out = s.out[1:]
					if f.close {
						code := f.code
						if code == 0 {
							code = 1000
						}
						_ = ws.Close(websocket.StatusCode(code), f.reason)
						return
					}
					c.asked(s, f.data)
					if err := ws.Write(ctx, websocket.MessageText, []byte(f.data)); err != nil {
						return
					}
				}
			}
		}()
		s.ring()
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				code := int(websocket.CloseStatus(err))
				if code < 0 {
					code = 1006
				}
				done(code, "")
				return
			}
			if bytes.Contains(data, c.line) {
				c.lines++
			}
			c.answered(s, data)
			event(map[string]any{"event": "message", "data": string(data)})
		}
	})
}

func (c *Client) fetch(e Effect) {
	target := e.URL
	if strings.HasPrefix(target, "/") {
		target = c.w.origin() + target
	}
	event := func(m map[string]any) {
		m["op"], m["req"] = "http", e.Req
		c.post(func() { c.do(m) })
	}
	hc := c.client()
	simrt.GoOn(c.Proc.Image, func() {
		body, _ := base64.StdEncoding.DecodeString(e.Body)
		req, err := http.NewRequest(e.Method, target, bytes.NewReader(body))
		if err != nil {
			event(map[string]any{"error": err.Error()})
			return
		}
		for k, v := range e.Headers {
			req.Header.Set(k, v)
		}
		if e.Token != "" && req.Header.Get("Authorization") == "" { // what a browser adds by itself
			req.Header.Set("Authorization", "Bearer "+e.Token)
		}
		res, err := hc.Do(req)
		if err != nil {
			event(map[string]any{"error": "network"})
			return
		}
		data, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			event(map[string]any{"error": "network"})
			return
		}
		h := map[string]string{}
		for k := range res.Header {
			h[strings.ToLower(k)] = res.Header.Get(k)
		}
		event(map[string]any{"status": res.StatusCode, "headers": h, "body": base64.StdEncoding.EncodeToString(data)})
	})
}

// actKey names an unfinished action among those of every client. Each app
// numbers its own actions, from one at each start.
func (c *Client) actKey(act any) string { return fmt.Sprintf("%s/%d/%v", c.ID, c.Boot, act) }

// unsaid are the actions that ask nothing of the model: a person looks at a
// conversation, or keeps it in order.
var unsaid = []any{"open", "leave", "load-older", "latest", "visit", "survey", "draft", "notes", "rename", "archive", "pin", "unpin", "favorite", "stop", "end", "force"}

// Act performs one user action and says whether the client took it.
// An action that has to wait for the hub first returns its id in pending and
// ends in a later OnAct.
func (c *Client) Act(action map[string]any) (taken bool, reason, pending string) {
	if !slices.Contains(unsaid, action["do"]) {
		ref := "new"
		if action["do"] != "start" {
			if ref = ""; c.Running() {
				if v := c.Look(); v != nil && v.Open != nil {
					ref = v.Open.Ref
				}
			}
		}
		c.wrote = append(c.wrote, utterance{c.w.Now(), ref})
	}
	if !slices.Contains([]any{"send", "draft", "rename", "stop", "answer"}, action["do"]) {
		c.acts++
	}
	raw := c.do(map[string]any{"op": "act", "action": action})
	var out struct {
		Taken   bool   `json:"taken"`
		Reason  string `json:"reason"`
		Pending bool   `json:"pending"`
		Act     any    `json:"act"`
	}
	_ = json.Unmarshal(raw, &out)
	if out.Pending {
		pending = c.actKey(out.Act)
	}
	return out.Taken, out.Reason, pending
}

// View is what the user of the client can see.
func (c *Client) View() json.RawMessage { return c.do(map[string]any{"op": "view"}) }

// ViewListed is the part of a view that says which rows the open pages have.
func (c *Client) ViewListed() json.RawMessage {
	return c.do(map[string]any{"op": "view", "only": "listed"})
}
