//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"regexp"
	"simrt"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// Provider is the scripted model provider. A user message says what the model
// does with it, one bracket per model round:
//
//	m7 [run 300][ask][say 3 200]
//
// Every message starts with a marker (m7) that occurs nowhere else, and every
// answer carries the marker, the round and how often the provider has been
// asked for that round, so each piece of text in a transcript can be traced.
type Provider struct {
	w      *World
	Calls  []*Call
	asked  map[string]int
	Down   bool // refuses every request
	Think  int  // the longest time the model takes to begin an answer, in ms
	active int
	named  int
}

// Call is one request the provider served.
type Call struct {
	At      int64    `json:"at"`
	Session string   `json:"session"`
	Marker  string   `json:"marker"`
	Round   int      `json:"round"`
	Try     int      `json:"try"`
	Users   []string `json:"users"` // markers of the user messages in the request, in order
	Did     string   `json:"did"`
	Done    bool     `json:"done"` // the whole answer was handed to the network
	Ended   int64    `json:"ended"`
	Side    bool     `json:"side"` // not part of a conversation, such as naming
	bare    bool     // answers with text instead of the communicate tool
}

func newProvider(w *World) *Provider { return &Provider{w: w, asked: map[string]int{}} }

func (p *Provider) run(*kernel.Proc) int {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", providerPort))
	if err != nil {
		return 1
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", p.models)
	mux.HandleFunc("/v1/chat/completions", p.chat)
	_ = http.Serve(l, mux)
	return 0
}

func (p *Provider) models(rw http.ResponseWriter, _ *http.Request) {
	rw.Header().Set("Content-Type", "application/json")
	fmt.Fprint(rw, `{"object":"list","data":[{"id":"sim-1","object":"model","context_length":200000}]}`)
}

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []chatToolCall  `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
}

type chatToolCall struct {
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func (m chatMessage) text() string {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(m.Content, &parts)
	for _, x := range parts {
		s += x.Text + "\n"
	}
	return s
}

// Marker finds message markers: m7, or d7 for a delegate's brief.
var Marker = regexp.MustCompile(`\b[md][0-9]+(?: \[|\b)`)

var (
	message = regexp.MustCompile(`\b([md][0-9]+)((?: ?\[[a-z][^\]]*\])+)`)
	bracket = regexp.MustCompile(`\[([a-z][^\]]*)\]`)
)

type directive struct {
	verb string
	word string // the first argument as written
	n, m int
}

func parseScript(s string) []directive {
	var out []directive
	for _, b := range bracket.FindAllStringSubmatch(s, -1) {
		f := strings.Fields(b[1])
		times := 1
		if n, err := strconv.Atoi(strings.TrimPrefix(f[0], "x")); err == nil && len(f) > 1 { // x40 run 0 is forty rounds
			times, f = n, f[1:]
		}
		d := directive{verb: f[0]}
		if len(f) > 1 {
			d.word = f[1]
			d.n, _ = strconv.Atoi(f[1])
		}
		if len(f) > 2 {
			d.m, _ = strconv.Atoi(f[2])
		}
		for range times {
			out = append(out, d)
		}
	}
	return out
}

func (p *Provider) chat(rw http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	var body struct {
		Stream   bool              `json:"stream"`
		Tools    []json.RawMessage `json:"tools"`
		Messages []chatMessage     `json:"messages"`
	}
	if p.w.Keep {
		image := simrt.Node() // looking on must not change the run
		simrt.SetNode(0)
		if f, err := os.OpenFile(p.w.path("log/provider.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			f.Write(append(raw, '\n'))
			f.Close()
		}
		simrt.SetNode(image)
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		http.Error(rw, "bad request", 400)
		return
	}
	p.active++
	defer func() { p.active-- }()
	c := &Call{At: p.w.Now().Microseconds(), Session: r.Header.Get("session_id")}
	p.Calls = append(p.Calls, c)
	defer func() { c.Ended = p.w.Now().Microseconds() }()
	if len(body.Tools) == 0 {
		c.Side = true
		p.side(rw, body.Stream, c)
		return
	}
	var script []directive
	asker := true // the last word is a user's message, not a notice
	for _, m := range body.Messages {
		switch m.Role {
		case "user":
			for _, found := range message.FindAllStringSubmatch(m.text(), -1) {
				if found[1][0] == 'd' && c.Marker != "" && c.Marker[0] == 'm' {
					continue // a notice about a delegate quotes its brief
				}
				c.Users = append(c.Users, found[1])
				c.Marker, c.Round, script = found[1], 0, parseScript(found[2])
				asker = true
			}
			if c.Round > 0 {
				asker = false
			}
		case "assistant":
			c.Round++
		}
	}
	key := fmt.Sprintf("%s/%s.%d", c.Session, c.Marker, c.Round)
	p.asked[key]++
	c.Try = p.asked[key]
	d := directive{verb: "say"}
	if c.Round < len(script) {
		d = script[c.Round]
	}
	c.bare = asker && mix(p.w.Seed^uint64(len(p.Calls)))%4 == 0
	c.Did = d.verb
	p.w.K.Trace.Note("provider", "asked", fmt.Sprintf("%s round %d try %d: %s", c.Marker, c.Round, c.Try, d.verb))
	if !pause(r, p.thinks()) {
		return
	}
	p.answer(rw, r, body.Stream, c, d)
}

// thinks draws how long the model takes to begin its answer: as often a few
// milliseconds as a few seconds.
func (p *Provider) thinks() time.Duration {
	if p.Think == 0 {
		return 0
	}
	x := float64(mix(p.w.Seed^uint64(len(p.Calls))<<20)%1000) / 1000
	return time.Duration(math.Pow(float64(p.Think), x) * float64(time.Millisecond))
}

// side answers a request that belongs to no conversation, such as naming a
// session.
func (p *Provider) side(rw http.ResponseWriter, stream bool, c *Call) {
	c.Did = "side"
	p.named++
	time.Sleep(time.Duration(mix(p.w.Seed+uint64(p.named))%1500) * time.Millisecond)
	text := fmt.Sprintf(`{"name":"Title %d"}`, p.named)
	if stream {
		s := sse(rw)
		s.delta(map[string]any{"role": "assistant", "content": text})
		s.finish("stop")
	} else {
		rw.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(rw, `{"id":"c","model":"sim-1","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, text)
	}
	c.Done = true
}

type stream struct {
	rw http.ResponseWriter
}

func sse(rw http.ResponseWriter) stream {
	rw.Header().Set("Content-Type", "text/event-stream")
	return stream{rw}
}

func (s stream) send(v any) {
	b, _ := json.Marshal(v)
	fmt.Fprintf(s.rw, "data: %s\n\n", b)
	s.rw.(http.Flusher).Flush()
}

func (s stream) delta(d map[string]any) {
	s.send(map[string]any{"id": "c", "model": "sim-1", "choices": []any{map[string]any{"index": 0, "delta": d, "finish_reason": nil}}})
}

func (s stream) finish(why string) {
	s.send(map[string]any{"id": "c", "model": "sim-1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": why}},
		"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 10, "total_tokens": 110}})
	fmt.Fprint(s.rw, "data: [DONE]\n\n")
	s.rw.(http.Flusher).Flush()
}

func (s stream) tool(c *Call, i int, name string, args map[string]any) {
	b, _ := json.Marshal(args)
	s.delta(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": fmt.Sprintf("call_%s_%d_%d_%d", c.Marker, c.Round, c.Try, i), "type": "function",
		"function": map[string]any{"name": name, "arguments": string(b)}}}})
}

func ms2(n int) time.Duration { return time.Duration(n) * time.Millisecond }

// AnswerMark is the text that identifies one answer.
func AnswerMark(c *Call) string { return fmt.Sprintf("<%s.%d#%d>", c.Marker, c.Round, c.Try) }

func (p *Provider) answer(rw http.ResponseWriter, r *http.Request, streaming bool, c *Call, d directive) {
	refuse := func(status int, kind string) {
		rw.Header().Set("Content-Type", "application/json")
		if status == 429 {
			rw.Header().Set("Retry-After", "1")
		}
		rw.WriteHeader(status)
		fmt.Fprintf(rw, `{"error":{"message":%q,"type":%q,"code":%q}}`, kind, kind, kind)
	}
	if p.Down {
		c.Did = "down"
		refuse(503, "overloaded")
		return
	}
	switch d.verb {
	case "limit", "broken": // refused n times, then an ordinary answer
		if c.Try <= max(d.n, 1) {
			if d.verb == "limit" {
				refuse(429, "rate_limit_exceeded")
			} else {
				refuse(500, "server_error")
			}
			return
		}
		d = directive{verb: "say"}
	case "wait": // thinks for n ms before the first word
		if !pause(r, ms2(d.n)) {
			return
		}
		d = directive{verb: "say"}
	}
	s := sse(rw)
	mark := AnswerMark(c)
	if model := modelVerb(d.verb); model != nil {
		t := &Round{Call: c, P: p, Mark: mark, s: s, why: "stop"}
		model(t, d)
		s.finish(t.why)
		c.Done = r.Context().Err() == nil
		return
	}
	tool := func(i int, name string, args map[string]any) { s.tool(c, i, name, args) }
	id := func(i int) string { return fmt.Sprintf("%s.%d.%d#%d", c.Marker, c.Round, i, c.Try) }
	why := "tool_calls"
	switch d.verb {
	case "run": // one command that takes n ms
		s.delta(map[string]any{"role": "assistant", "content": mark + " running. "})
		tool(0, "shell", map[string]any{"command": fmt.Sprintf("mark %s; sleep %.3f; echo done-%s", id(0), float64(d.n)/1000, id(0))})
	case "many": // n commands at once
		for i := range max(d.n, 2) {
			tool(i, "shell", map[string]any{"command": fmt.Sprintf("mark %s; sleep %.3f; echo done-%s", id(i), float64((i+1)*max(d.m, 10))/1000, id(i))})
		}
	case "job": // a background command that takes n ms
		tool(0, "shell", map[string]any{"mode": "background", "command": fmt.Sprintf("mark %s; sleep %.3f; echo done-%s", id(0), float64(d.n)/1000, id(0))})
	case "write":
		tool(0, "write_file", map[string]any{"file_path": p.w.path("work/" + c.Marker + ".txt"), "content": mark + "\n"})
	case "ask":
		tool(0, "ask_user", map[string]any{"questions": []any{map[string]any{"header": "Q " + c.Marker, "question": "which way for " + mark + "?",
			"options": []any{map[string]any{"label": "left", "description": "go left"}, map[string]any{"label": "right", "description": "go right"}}}}})
	case "delegate":
		tool(0, "delegate", map[string]any{"prompt": fmt.Sprintf("d%d [run %d][say]", 1000+d.n, max(d.m, 20)), "name": fmt.Sprintf("helper-%d", d.n)})
	case "tell": // a progress report in the middle of the work
		tool(0, "communicate", map[string]any{"content": mark + " so far", "next": "send_and_continue"})
	default: // say: n pieces, m ms apart; cut breaks off part way
		pieces := max(d.n, 1)
		if !c.bare && d.verb != "cut" {
			call := func(fn map[string]any) {
				s.delta(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call_%s_%d_%d_0", c.Marker, c.Round, c.Try), "type": "function", "function": fn}}})
			}
			call(map[string]any{"name": "communicate", "arguments": `{"content":"` + mark})
			for i := 1; i < pieces; i++ {
				if !pause(r, ms2(max(d.m, 1))) {
					return
				}
				call(map[string]any{"arguments": fmt.Sprintf(" part%d", i)})
			}
			call(map[string]any{"arguments": `","next":"send_and_end_turn"}`})
			break
		}
		why = "stop"
		for i := range pieces {
			text := mark
			if i > 0 {
				text = fmt.Sprintf(" part%d", i)
			}
			s.delta(map[string]any{"role": "assistant", "content": text})
			if d.verb == "cut" && c.Try <= 1 && i == pieces/2 {
				if hj, ok := rw.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						conn.Close()
					}
				}
				return
			}
			if i+1 < pieces && !pause(r, ms2(max(d.m, 1))) {
				return
			}
		}
	}
	s.finish(why)
	c.Done = r.Context().Err() == nil
}

// pause waits unless the caller goes away.
func pause(r *http.Request, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-r.Context().Done():
		return false
	}
}
