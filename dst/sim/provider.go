//go:build dst

package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"simrt"
	"slices"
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
	Down   bool              // refuses every request
	Models []string          // what it offers
	Think  int               // the longest time the model takes to begin an answer, in ms
	balked map[string]string // by session, marker and round: the model that could not do it
	rounds map[string]int    // answered so far, by session and marker
	briefs map[string]string // by session of a helper: the marker of its first task
	active int
	away   int // how many of them on the second machine
	named  int
}

// Call is one request the provider served.
type Call struct {
	At      int64         `json:"at"`
	Begun   int64         `json:"begun"` // when the first of it arrived; a slow network brings the rest later
	Session string        `json:"session"`
	Marker  string        `json:"marker"`
	Round   int           `json:"round"`
	Try     int           `json:"try"`
	Users   []string      `json:"users"` // markers of the user messages in the request, in order
	Did     string        `json:"did"`
	Done    bool          `json:"done"` // the whole answer was handed to the network
	Ended   int64         `json:"ended"`
	Model   string        `json:"model"`
	Effort  string        `json:"effort,omitempty"`
	Side    bool          `json:"side"` // not part of a conversation, such as naming
	last    bool          // the turn ends with this answer, or waits for a person
	failed  bool          // the turn ends with this refusal
	notice  bool          // the last word is a report of a job or a helper, not a person's
	bare    bool          // answers with text instead of the communicate tool
	form    bool          // the last answer has to fill in a form
	heard   []chatMessage // the request, until it is answered
	from    *kernel.Proc  // who asked
}

func newProvider(w *World) *Provider {
	return &Provider{w: w, Models: []string{"sim-1"}, asked: map[string]int{}, rounds: map[string]int{}, balked: map[string]string{}, briefs: map[string]string{}}
}

func (p *Provider) run(*kernel.Proc) int {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", providerPort))
	if err != nil {
		return 1
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", p.models)
	mux.HandleFunc("/v1/chat/completions", p.chat)
	s := http.Server{Handler: mux, ConnContext: func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, asker{}, c.(*kernel.Conn).Peer())
	}}
	_ = s.Serve(l)
	return 0
}

// asker names the process at the other end of a request's connection.
type asker struct{}

func (p *Provider) models(rw http.ResponseWriter, _ *http.Request) {
	rw.Header().Set("Content-Type", "application/json")
	var list []string
	for _, m := range p.Models {
		list = append(list, fmt.Sprintf(`{"id":%q,"object":"model","context_length":200000}`, m))
	}
	fmt.Fprintf(rw, `{"object":"list","data":[%s]}`, strings.Join(list, ","))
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
	goal    = regexp.MustCompile(`<objective>(g[0-9]+)((?: ?\[[a-z][^\]]*\])+)</objective>`)
	bracket = regexp.MustCompile(`\[([a-z][^\]]*)\]`)
	report  = regexp.MustCompile(`(?s:<(?:delegate|watch)-notification .*?</(?:delegate|watch)-notification>)` + // these quote what others were told
		`|Watch frame\n(?:(?:[a-z_]+:| ).*(?:\n|\z))*`)
	watchNote = regexp.MustCompile(`V-[md][0-9]+\.[0-9]+\.[0-9]+#[0-9]+`) // is in every message of a watch on work
)

// idle counts the turns at the end of a conversation that ended without a word
// from anybody else after them.
func idle(messages []chatMessage) int {
	n := 0
	for _, m := range slices.Backward(messages) {
		if m.Role == "tool" {
			continue
		}
		if m.Role != "assistant" || slices.ContainsFunc(m.ToolCalls, func(t chatToolCall) bool {
			return t.Function.Name != "communicate" || !strings.Contains(t.Function.Arguments, "end_turn")
		}) {
			break
		}
		n++
	}
	return n
}

type directive struct {
	verb string
	word string // the first argument as written
	n, m int
	more []int // the arguments behind the second
}

// arg returns an argument behind the second, or 0.
func (d directive) arg(i int) int {
	if i < len(d.more) {
		return d.more[i]
	}
	return 0
}

// numberOf is the number in a marker.
func numberOf(marker string) int {
	n, _ := strconv.Atoi(marker[1:])
	return n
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
		for i := 3; i < len(f); i++ {
			n, _ := strconv.Atoi(f[i])
			d.more = append(d.more, n)
		}
		for range times {
			out = append(out, d)
		}
	}
	return out
}

func (p *Provider) chat(rw http.ResponseWriter, r *http.Request) {
	begun := p.w.Now().Microseconds()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	var body struct {
		Stream   bool              `json:"stream"`
		Tools    []json.RawMessage `json:"tools"`
		Messages []chatMessage     `json:"messages"`
		Model    string            `json:"model"`
		Effort   string            `json:"reasoning_effort"`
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
	if p.w.remote(kernel.Self()) {
		p.away++
		defer func() { p.away-- }()
	}
	c := &Call{At: p.w.Now().Microseconds(), Begun: begun, Session: r.Header.Get("session_id"), Model: body.Model, Effort: body.Effort}
	c.from, _ = r.Context().Value(asker{}).(*kernel.Proc)
	p.Calls = append(p.Calls, c)
	defer func() { c.Ended = p.w.Now().Microseconds() }()
	if len(body.Tools) == 0 {
		c.Side = true
		prompt := ""
		for _, m := range body.Messages {
			prompt += m.text()
		}
		p.side(rw, body.Stream, c, prompt)
		return
	}
	var script []directive
	asker := true // the last word is a user's message, not a notice
	folded := false
	seen := false // the last word is the message of a watch
	brief, known := p.briefs[c.Session]
	if !known {
		for _, m := range body.Messages {
			if m.Role == "user" {
				for _, found := range markersIn(m.text()) {
					brief = found
				}
			}
		}
		p.briefs[c.Session] = brief
	}
	for _, m := range body.Messages {
		switch m.Role {
		case "user":
			c.notice = strings.Contains(m.text(), "-notification ")
			folded = folded || strings.Contains(m.text(), "[CONTEXT ")
			seen = watchNote.MatchString(m.text())
			above := len(c.Users)
			for _, found := range message.FindAllStringSubmatch(report.ReplaceAllString(m.text(), ""), -1) {
				if found[1] == brief && brief[0] == 'd' {
					c.Users, c.Marker = nil, "" // what stands above was said to the one that called the helper
				}
				if found[1][0] == 'd' && c.Marker != "" && c.Marker[0] == 'm' {
					continue // a notice about a delegate quotes its brief
				}
				if strings.HasPrefix(m.text(), "[CONTEXT ") && slices.Contains(c.Users[min(above, len(c.Users)):], found[1]) {
					continue // a checkpoint names the first message and then keeps them all
				}
				c.Users = append(c.Users, found[1])
				c.Marker, c.Round, script = found[1], 0, parseScript(found[2])
				asker, seen, c.notice = true, false, false
			}
			if found := goal.FindStringSubmatch(m.text()); found != nil { // it goes on by itself, turn after turn
				c.Marker, c.Round, script = found[1], 0, parseScript(found[2])
			}
			if c.Round > 0 {
				asker = false
			}
		case "assistant":
			c.Round++
			seen = false
		}
	}
	turn := c.Session + "/" + c.Marker
	if n := len(body.Messages); n > 0 && goal.MatchString(body.Messages[n-1].text()) {
		delete(p.rounds, turn) // every turn of a goal begins with the first round
	}
	if folded { // the rounds before the summary are not in the request any more
		c.Round = max(c.Round, p.rounds[turn])
	}
	defer func() {
		if c.Done {
			p.rounds[turn] = c.Round + 1
		}
	}()
	key := fmt.Sprintf("%s.%d", turn, c.Round)
	p.asked[key]++
	c.Try = p.asked[key]
	d := directive{verb: "say"}
	if c.Round < len(script) {
		d = script[c.Round]
	} else if seen { // that is no news for the caller, who may be the one that is watched
		d.verb = "hush"
	}
	c.bare = asker && mix(p.w.Seed^uint64(len(p.Calls)))%4 == 0
	c.Did, c.last = d.verb, c.Round+1 >= len(script) || d.verb == "ask" || d.verb == "hush"
	c.form = slices.ContainsFunc(body.Tools, func(tool json.RawMessage) bool { return bytes.Contains(tool, []byte(reportForm)) })
	p.w.K.Trace.Note("provider", "asked", fmt.Sprintf("%s round %d try %d: %s", c.Marker, c.Round, c.Try, d.verb))
	if idle(body.Messages) == 3 { // news that came while the model thought is new to it in the next turn
		p.w.fault("loop", c.Marker+" begins one turn after the other, though nobody tells it anything")
	}
	c.heard = body.Messages
	defer func() { c.heard = nil }()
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
func (p *Provider) side(rw http.ResponseWriter, stream bool, c *Call, prompt string) {
	c.Did = "side"
	p.named++
	time.Sleep(time.Duration(mix(p.w.Seed+uint64(p.named))%1500) * time.Millisecond)
	text := fmt.Sprintf(`{"name":"Title %d"}`, p.named)
	if strings.Contains(prompt, `"changed"`) {
		text = fmt.Sprintf(`{"changed":%v,"name":"Title %d"}`, p.named%2 == 0, p.named)
	}
	for _, f := range features {
		if f.Side != nil {
			if t, ok := f.Side(p, prompt); ok {
				text = t
			}
		}
	}
	if stream {
		s := sse(rw, c.Model)
		s.delta(map[string]any{"role": "assistant", "content": text})
		s.finish("stop")
	} else {
		rw.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(rw, `{"id":"c","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, c.Model, text)
	}
	c.Done = true
}

type stream struct {
	rw    http.ResponseWriter
	model string // the one that was asked for
}

func sse(rw http.ResponseWriter, model string) stream {
	rw.Header().Set("Content-Type", "text/event-stream")
	return stream{rw, model}
}

func (s stream) send(v any) {
	b, _ := json.Marshal(v)
	fmt.Fprintf(s.rw, "data: %s\n\n", b)
	s.rw.(http.Flusher).Flush()
}

func (s stream) delta(d map[string]any) {
	s.send(map[string]any{"id": "c", "model": s.model, "choices": []any{map[string]any{"index": 0, "delta": d, "finish_reason": nil}}})
}

func (s stream) finish(why string) {
	s.send(map[string]any{"id": "c", "model": s.model, "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": why}},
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
	case "balk": // the model that is asked first cannot do it, and says so after n ms
		key := fmt.Sprintf("%s/%s.%d", c.Session, c.Marker, c.Round)
		if p.balked[key] == "" {
			p.balked[key] = c.Model
		}
		if p.balked[key] == c.Model {
			if pause(r, ms2(d.n)) {
				refuse(404, "model_not_found")
			}
			return
		}
		d = directive{verb: "say"}
	case "fail": // refused for good after n ms, unless it is asked again
		if c.Try <= 1 {
			if c.failed = pause(r, ms2(d.n)); c.failed {
				refuse(400, "invalid_request_error")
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
	s := sse(rw, c.Model)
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
		tool(0, "write_file", map[string]any{"file_path": filepath.Join(kernel.Self().On.Root, "home/work", c.Marker+".txt"), "content": mark + "\n"})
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
			end := `","next":"send_and_end_turn"`
			if c.form {
				end += `,"output":{"result":"` + mark + `"}`
			}
			call(map[string]any{"arguments": end + "}"})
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
