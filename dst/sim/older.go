//go:build dst

package sim

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/dst/kernel"
)

// novelty is something that programs know since some version. The code of older
// versions is not at hand, but this is all that the program at the other end
// sees of it: what an older one does not offer, refuses, and leaves out.
type novelty struct {
	needs    string   // the novelty that is older than this one
	hub      bool     // only hubs have it
	features []string // what a server names when a connection opens
	caps     []string // what a conversation says it can do
	methods  []string // unknown to an older server
	strict   []string // "method field": parameters that an older server refuses
	facts    []string // what a conversation says about itself
	status   []string // what a change of its status brings along
	rows     []string // what the lists of a hub say about a session
	anywhere []string // left out of everything
}

// protocol is the one novelty that changes the number of the protocol: both
// ends must have it, or neither.
const protocol = "protocol"

var novelties = map[string]novelty{
	"history": {methods: []string{"evener/thread/history/read", "evener/thread/history/turns/list"}},
	"outline": {needs: "history", features: []string{"historyOutlineV1"}, methods: []string{"evener/thread/history/items/fetch"}},
	"status":  {features: []string{"mutationStatusV1"}, methods: []string{"evener/mutation/status"}},
	"files":   {features: []string{"fileInput"}, caps: []string{"fileInput"}},
	"window": {caps: []string{"windowRead"}, strict: params("turnWindow itemTypes previewBytes messageBytes windowBudgetBytes windowTransfer",
		"thread/read", "thread/turns/list")},
	"transfer": {needs: "window", strict: params("windowTransfer", "thread/read")},
	"before":   {caps: []string{"pageBefore"}, strict: params("before", "thread/turns/list")},
	"skills":   {caps: []string{"skillInput", "commandInput"}},
	"stopping": {caps: []string{"stopSubagent"}, methods: []string{"evener/delegate/stop"}},
	"boot":     {anywhere: []string{"bootGeneration"}},
	"fence": {needs: "boot", caps: []string{"askFence"}, facts: []string{"pendingAsk"},
		strict: params("expectedAskRevision expectedAskBootGeneration", "thread/read", "turn/start", "turn/queue", "turn/steer")},
	"waiting": {facts: []string{"awaitingAnswer", "awaitingAnswerTurnId"}, status: []string{"awaitingAnswer"}, rows: []string{"awaiting_answer"}},
	"facts": {facts: []string{"pendingQuestion", "failure", "activity", "lastTurnEndedAt", "lastMessage", "subagents", "access", "defaultReasoningEffort"},
		rows: []string{"wake_pending", "approval_pending", "question", "failure", "last_message", "turn_ended_at"}},
	"forks":     {hub: true, features: []string{"threadForkIdempotency"}, strict: params("clientMutationId", "thread/fork")},
	"meters":    {status: []string{"meters", "endedTurnId", "failedToolCalls", "askPending"}},
	"consumed":  {anywhere: []string{"consumedClientMutationIds"}},
	"retiring":  {methods: []string{"evener/daemon/status", "evener/daemon/retire", "evener/daemon/idle-timeout/set"}},
	"tools":     {features: []string{"sessionTools"}, methods: []string{"evener/runtime/session/bind", "evener/hub/session-tools/identify"}},
	"metadata":  {methods: []string{"evener/thread/metadata/read"}},
	"seen":      {hub: true, methods: []string{"evener/session/seen/set"}, rows: []string{"turn_ended_at", "unseen", "seen_through"}},
	"sort":      {hub: true, features: []string{"navigationProjectSort"}, strict: params("sortKey", "evener/navigation/read")},
	"creation":  {hub: true, features: []string{"threadStartIdempotency"}},
	"recent":    {hub: true, methods: []string{"evener/activity/read", "evener/notices/list"}},
	"locations": {hub: true, strict: params("catalog", "evener/navigation/read"), rows: []string{"catalog"}},
	"settings":  {hub: true, features: []string{"transcriptDisplaySettings", "keybindingsSettings"}},
	inOrder:     {},
	protocol:    {},
}

// inOrder is the one novelty that no name on the wire shows: a daemon that has
// it takes a message during a turn and lets it wait, and steers what waits when
// it is asked. An older one refuses a message that meets a turn, and a request
// about a queue that has changed since.
const inOrder = "queueing"

// params lists every one of the named parameters for every method.
func params(names string, methods ...string) (out []string) {
	for _, m := range methods {
		for n := range strings.FieldsSeq(names) {
			out = append(out, m+" "+n)
		}
	}
	return out
}

// versions says how old the programs of a run are, by what they lack.
type versions struct {
	r         *Runner
	installed map[string][]string       // by machine, "hub" or "far", and by client; "app" for the others
	running   map[*kernel.Proc][]string // what the program of a process lacks
	busy      map[*kernel.Proc]map[string]*standing
	declined  map[string]bool // messages that an older daemon refused because a turn ran or the queue had moved
}

// standing is what a daemon has told about one of its conversations.
type standing struct {
	turn, asks bool
	revision   string // of the queue
}

// started notes the version of a program as it begins. A daemon is as old as
// the hub of its machine at that moment: hubs start daemons of their own
// version, and daemons may count on a hub that is not older.
func (v *versions) started(p *kernel.Proc) {
	w := v.r.W
	where := "hub"
	if w.remote(p) {
		where = farHost
	}
	var lacks []string
	switch {
	case len(p.Argv) > 1 && base(p.Exe) == "evener":
		lacks = v.installed[where]
		if where == farHost { // nobody updates the second machine alone
			lacks = union(lacks, v.hub())
		}
		if v.isHub(p) {
			v.meet(p, where, lacks)
		} else if h := v.hubAt(where); h != nil {
			lacks = v.running[h]
		}
	case p.Label == "peer": // whoever writes a program writes it for the hub that there is
		lacks = slices.DeleteFunc(slices.Clone(v.hub()), func(n string) bool { return n != protocol })
	case slices.ContainsFunc(w.Clients, func(c *Client) bool { return c.ID == p.Label }):
		own, updated := v.installed[p.Label]
		if lacks = own; !updated {
			lacks = v.installed["app"]
		}
		if len(p.Argv) > 1 && p.Argv[1] == "web" { // it comes from the hub
			lacks = v.hub()
		}
	}
	v.running[p] = lacks
}

// alike reports whether two clients are of the same version. Others may word
// and offer things differently.
func (v *versions) alike(clients []*Client, a, b string) bool {
	if v == nil {
		return true
	}
	lacks := map[string][]string{}
	for _, c := range clients {
		lacks[c.ID] = slices.Sorted(slices.Values(v.running[c.Proc]))
	}
	return slices.Equal(lacks[a], lacks[b])
}

// lacked reports whether any program of the run has been without a novelty.
func (v *versions) lacked(name string) bool {
	if v != nil {
		for _, lacks := range v.running {
			if slices.Contains(lacks, name) {
				return true
			}
		}
	}
	return false
}

// tellsServed reports whether the hubs between a client and a conversation say
// what they read it from. Without that, a client that got no answer cannot
// know that no daemon runs the conversation, and waits for the person.
func (v *versions) tellsServed(c *Chat) bool { return !slices.Contains(v.between(c), "history") }

// between is what the hubs between a client and a conversation lack.
func (v *versions) between(c *Chat) []string {
	hubs := v.hub()
	if v != nil && c != nil && c.Host != "" {
		if far := v.hubAt(farHost); far != nil {
			hubs = union(hubs, v.running[far])
		}
	}
	return hubs
}

func (v *versions) isHub(p *kernel.Proc) bool {
	return len(p.Argv) > 1 && base(p.Exe) == "evener" && p.Argv[1] == "hub" && (len(p.Argv) == 2 || strings.HasPrefix(p.Argv[2], "-"))
}

func (v *versions) hubAt(where string) *kernel.Proc {
	p := v.r.W.Hub
	if where == farHost {
		p = v.r.W.Far.Hub()
	}
	if p == nil || p.Exited {
		return nil
	}
	return p
}

// hub is what the first machine's hub lacks, or will lack once it runs.
func (v *versions) hub() []string {
	if v == nil {
		return nil
	}
	if p := v.hubAt("hub"); p != nil {
		return v.running[p]
	}
	return v.installed["hub"]
}

func union(a, b []string) []string {
	out := slices.Clone(a)
	for _, x := range b {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

// meet lets a hub find the daemons that an earlier one left with the number of
// the protocol that they have in its eyes.
func (v *versions) meet(hub *kernel.Proc, where string, lacks []string) {
	w := v.r.W
	root := w.K.First().Root
	if where == farHost {
		root = w.Far.Root
	}
	for _, p := range w.K.Procs() {
		file := filepath.Join(root, "home/.local/state/evener/run", strconv.Itoa(p.Pid)+".json")
		if data, err := os.ReadFile(file); err == nil && p.On.Root == root {
			if renumber(data, slices.Contains(v.running[p], protocol) && !slices.Contains(lacks, protocol)) {
				_ = os.WriteFile(file, data, 0o600)
			}
		}
	}
}

var numbers = [2][]byte{[]byte(appwire.ProtocolVersion), []byte(olderProtocol)}

// olderProtocol is as long as the present one: it is put in its place.
var olderProtocol = strings.TrimSuffix(appwire.ProtocolVersion, "7") + "6"

// newerProtocol is what the present one is to a program that has the older.
var newerProtocol = strings.TrimSuffix(appwire.ProtocolVersion, "7") + "8"

// renumber writes the older or the present number into data, in place.
func renumber(data []byte, older bool) bool {
	from, to := numbers[1], numbers[0]
	if older {
		from, to = to, from
	}
	i := bytes.Index(data, from)
	if i >= 0 {
		copy(data[i:], to)
	}
	return i >= 0
}

// edit gives the entry that a daemon writes about itself the number that the
// hub of its machine reads there.
func (v *versions) edit(p *kernel.Proc, path string, data []byte) {
	if !slices.Contains(v.running[p], protocol) || !strings.Contains(path, "/evener/run/") || !bytes.Contains(data, []byte(`"protocol"`)) {
		return
	}
	where := "hub"
	if v.r.W.remote(p) {
		where = farHost
	}
	if h := v.hubAt(where); h != nil && !slices.Contains(v.running[h], protocol) {
		renumber(data, true)
	}
}

// farOlder reports whether the second machine has an older protocol than the
// first machine's hub: the program installed there, or the hub that runs, which
// was started while the first machine was older still.
func (v *versions) farOlder() bool {
	if v == nil || v.r.W.Far == nil || slices.Contains(v.hub(), protocol) {
		return false
	}
	h := v.hubAt(farHost)
	return slices.Contains(v.installed[farHost], protocol) || h != nil && slices.Contains(v.running[h], protocol)
}

// ask gives the second machine's program a protocol that it does not have, if
// it is older than the first machine's hub, which asks for its own.
func (v *versions) ask(args []string) []string {
	if len(args) < 2 || args[1] != "launch-check" || !v.farOlder() {
		return args
	}
	out := slices.Clone(args)
	for i, x := range out {
		if x == appwire.ProtocolVersion {
			out[i] = newerProtocol
		}
	}
	return out
}

// say puts the numbers of the older program into what it answers to ask.
func (v *versions) say(command string, data []byte) []byte {
	if !strings.Contains(command, "launch-check") || !v.farOlder() {
		return data
	}
	return []byte(strings.NewReplacer(newerProtocol, appwire.ProtocolVersion, appwire.ProtocolVersion, olderProtocol).Replace(string(data)))
}

// speaker is the program at the end of a connection: a process that only
// passes on what the first machine's hub says is that hub.
func (v *versions) speaker(p *kernel.Proc) []string {
	if len(p.Argv) > 2 && p.Argv[1] == "hub" && p.Argv[2] == "attach" {
		return v.hub()
	}
	return v.running[p]
}

// parted reports whether a client and the hub have different protocols.
func (v *versions) parted(c *Client) bool {
	return slices.Contains(v.running[c.Proc], protocol) != slices.Contains(v.hub(), protocol)
}

// talk is a connection on which one end is older than the other.
type talk struct {
	server, both []string // what the server lacks, and what one of them lacks
	number       int      // -1: only the client has the older protocol, 1: only the server
	asked        map[string]asked
	note         func(name, what string) // is told what made a difference
	stands       map[string]*standing    // by conversation, when the server is a daemon without inOrder
	declined     map[string]bool         // that of the versions
}

// asked is a request that waits for its answer.
type asked struct {
	method  string
	changed bool
	refusal string // what an older server says instead
	message string // the message it refuses
}

// half is one direction of a talk.
type half struct {
	*talk
	raw     []byte // the beginning of a frame
	message []byte // the frames of a message so far
	packed  bool
	frames  bool // the head of the request or the answer is through
}

// pass makes older programs of new ones: it changes what they send and get.
func (v *versions) pass(c *kernel.Conn, data []byte) []byte {
	h, known := c.Tag.(*half)
	if !known {
		client, server := v.speaker(c.Owner()), v.speaker(c.Peer())
		if c.Answers() {
			client, server = server, client
		}
		if len(client)+len(server) > 0 {
			t := &talk{server: server, both: union(server, client), asked: map[string]asked{}}
			said := map[string]bool{}
			t.note = func(name, what string) {
				if x := name + ": " + what; !said[x] {
					said[x] = true
					v.r.W.K.Trace.Note(c.Owner().Label+" "+c.Peer().Label, "older", x)
				}
			}
			if old := slices.Contains(server, protocol); old != slices.Contains(client, protocol) {
				t.number = map[bool]int{false: -1, true: 1}[old]
			}
			daemon := c.Peer()
			if c.Answers() {
				daemon = c.Owner()
			}
			if slices.Contains(server, inOrder) && len(daemon.Argv) > 1 && daemon.Argv[1] == "serve" {
				if v.busy[daemon] == nil {
					v.busy[daemon] = map[string]*standing{}
				}
				t.stands, t.declined = v.busy[daemon], v.declined
			}
			c.Back().Tag = &half{talk: t}
			h = &half{talk: t}
		}
		c.Tag = h
	}
	if h == nil {
		return data
	}
	if !h.frames {
		if !h.opens(c.Answers(), data) {
			return data
		}
		h.frames = true
		end := bytes.Index(data, []byte("\r\n\r\n")) + 4
		return append(data[:end:end], h.read(c.Answers(), data[end:])...)
	}
	return h.read(c.Answers(), data)
}

// opens reports whether data is the head after which a connection carries
// frames.
func (h *half) opens(answer bool, data []byte) bool {
	if !bytes.Contains(data, []byte("\r\n\r\n")) {
		return false
	}
	if answer {
		return bytes.HasPrefix(data, []byte("HTTP/1.1 101 "))
	}
	return bytes.HasPrefix(data, []byte("GET ")) && bytes.Contains(bytes.ToLower(data), []byte("\r\nupgrade: websocket\r\n"))
}

const (
	finalFrame  = 0x80
	packedFrame = 0x40
	maskedFrame = 0x80
	textFrame   = 1
)

// read takes the frames out of a stream and returns what is to arrive now.
func (h *half) read(answer bool, data []byte) (out []byte) {
	h.raw = append(h.raw, data...)
	for len(h.raw) >= 2 {
		b, at, n := h.raw, 2, int(h.raw[1]&0x7f)
		switch {
		case n == 126 && len(b) >= 4:
			at, n = 4, int(binary.BigEndian.Uint16(b[2:]))
		case n == 127 && len(b) >= 10:
			at, n = 10, int(binary.BigEndian.Uint64(b[2:]))
		case n >= 126:
			return out
		}
		var mask []byte
		if b[1]&maskedFrame != 0 {
			if len(b) < at+4 {
				return out
			}
			mask = b[at : at+4]
			at += 4
		}
		if len(b) < at+n {
			return out
		}
		frame, body := b[:at+n], slices.Clone(b[at:at+n])
		h.raw = b[at+n:]
		if frame[0]&0x0f > 2 { // a control frame
			out = append(out, frame...)
			continue
		}
		for i := range body {
			if mask != nil {
				body[i] ^= mask[i%4]
			}
		}
		if frame[0]&0x0f != 0 {
			h.message, h.packed = nil, frame[0]&packedFrame != 0
		}
		h.message = append(h.message, body...)
		if frame[0]&finalFrame == 0 {
			continue
		}
		text := h.message
		if h.packed {
			text, _ = io.ReadAll(flate.NewReader(io.MultiReader(bytes.NewReader(text), strings.NewReader("\x00\x00\xff\xff\x01\x00\x00\xff\xff"))))
		}
		h.message = nil
		out = append(out, wrap(h.change(answer, text), mask)...)
	}
	return out
}

// wrap makes one frame of a message.
func wrap(text, mask []byte) []byte {
	out := []byte{finalFrame | textFrame}
	bit := byte(0)
	if mask != nil {
		bit = maskedFrame
	}
	switch n := len(text); {
	case n < 126:
		out = append(out, bit|byte(n))
	case n < 1<<16:
		out = binary.BigEndian.AppendUint16(append(out, bit|126), uint16(n))
	default:
		out = binary.BigEndian.AppendUint64(append(out, bit|127), uint64(n))
	}
	out = append(out, mask...)
	at := len(out)
	out = append(out, text...)
	for i := range text {
		if mask != nil {
			out[at+i] ^= mask[i%4]
		}
	}
	return out
}

// foreign marks the names that an older program does not know, so that the
// new one that plays it does not know them either.
const foreign = "~"

// change makes of a message what an older sender would have sent, or what an
// older server would have made of it.
func (h *half) change(answer bool, text []byte) []byte {
	d := json.NewDecoder(bytes.NewReader(text))
	d.UseNumber()
	var m map[string]any
	if d.Decode(&m) != nil {
		return text
	}
	method, _ := m["method"].(string)
	id, _ := json.Marshal(m["id"])
	changed := false
	if !answer {
		to := asked{method: method}
		to.refusal, to.message = h.refuses(m, method)
		changed = h.request(m, method)
		if to.changed = changed; to.refusal != "" {
			m["method"], changed = method+foreign, true // so that the daemon does nothing
			h.note(inOrder, method)
			h.declined[to.message] = true
		}
		if m["id"] != nil && method != "" {
			h.asked[string(id)] = to
		}
	} else {
		to := asked{method: method}
		if method == "" {
			to = h.asked[string(id)]
			delete(h.asked, string(id))
		}
		if to.refusal != "" {
			e := appwire.Conflict(to.refusal).NotAccepted(to.message)
			m["error"], changed = map[string]any{"code": e.Code, "message": e.Message, "data": e.Data}, true
		} else {
			h.stand(m, method)
			changed = h.answer(m, to)
		}
	}
	if !changed {
		return text
	}
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	if e.Encode(m) != nil {
		return text
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

// refuses says with which words a daemon without inOrder refuses a request, if
// it does, going by what it has told about the conversation, and which message
// it refuses. An answer to an open question is what the turn waits for.
func (h *half) refuses(m map[string]any, method string) (words, message string) {
	p, _ := m["params"].(map[string]any)
	id, _ := p["threadId"].(string)
	if id == "" {
		ref, _ := p["ref"].(string)
		id = ref[strings.LastIndex(ref, ":")+1:]
	}
	is := h.stands[id]
	if is == nil {
		return "", ""
	}
	message, _ = p["clientMutationId"].(string)
	revision, _ := p["expectedQueueRevision"].(json.Number)
	switch {
	case method == appwire.MethodTurnStart && is.turn && !is.asks:
		return "turn is already active", message
	case revision != "" && is.revision != "" && string(revision) != is.revision:
		return "queue revision changed", message
	}
	return "", ""
}

// stand remembers what a daemon tells about a conversation.
func (h *half) stand(m map[string]any, method string) {
	if h.stands == nil {
		return
	}
	about, _ := m["params"].(map[string]any)
	id, _ := about["threadId"].(string)
	if method != appwire.NotifyThreadStatusChanged {
		result, _ := m["result"].(map[string]any)
		thread, _ := result["thread"].(map[string]any)
		about, _ = thread["evener"].(map[string]any)
		id, _ = thread["id"].(string)
	}
	if about == nil || id == "" {
		return
	}
	is := &standing{}
	turn, _ := about["activeTurnId"].(string)
	asks, _ := about["askPending"].(bool)
	waits, _ := about["awaitingAnswer"].(bool)
	is.turn, is.asks = turn != "", asks || waits
	if queue, _ := about["queue"].(map[string]any); queue != nil {
		revision, _ := queue["revision"].(json.Number)
		is.revision = string(revision)
	}
	h.stands[id] = is
}

// request changes what a client asks for.
func (h *half) request(m map[string]any, method string) (changed bool) {
	p, _ := m["params"].(map[string]any)
	if method == "initialize" && h.number != 0 && p["protocolVersion"] == appwire.ProtocolVersion {
		// A server refuses a client that is newer than itself, and one that
		// is older, each in its own way.
		p["protocolVersion"] = map[int]string{-1: olderProtocol, 1: newerProtocol}[h.number]
		h.note(protocol, method)
		return true
	}
	for _, name := range h.server {
		n := novelties[name]
		if slices.Contains(n.methods, method) {
			m["method"], changed = method+foreign, true
			h.note(name, method)
		}
		for _, s := range n.strict {
			if of, field, _ := strings.Cut(s, " "); of == method && p[field] != nil && (field != "catalog" || placed(p)) {
				p[field+foreign], changed = p[field], true
				delete(p, field)
				h.note(name, s)
			}
		}
	}
	return changed
}

// placed reports whether these are the parameters or the answer of the kind
// that "locations" is about: a read of one project, or where a session is. The
// name of a catalog is older everywhere else.
func placed(x map[string]any) bool {
	of, _ := x["resource"].(string)
	return strings.HasPrefix(of, "project") || x["top_level_ref"] != nil
}

// answer changes what a server answers or tells.
func (h *half) answer(m map[string]any, to asked) (changed bool) {
	method := to.method
	if e, _ := m["error"].(map[string]any); e != nil {
		if !to.changed {
			return false
		}
		text, _ := e["message"].(string)
		plain := strings.ReplaceAll(text, foreign, "")
		if h.number > 0 {
			plain = strings.NewReplacer(newerProtocol, appwire.ProtocolVersion, appwire.ProtocolVersion, olderProtocol).Replace(plain)
		}
		e["message"] = plain
		return plain != text
	}
	drop := func(in map[string]any, name string, names []string) {
		for _, n := range names {
			if _, has := in[n]; has {
				delete(in, n)
				changed = true
				h.note(name, n)
			}
		}
	}
	rows := strings.HasPrefix(method, "evener/navigation/") || method == "evener/archived/list"
	var walk func(x any)
	walk = func(x any) {
		switch x := x.(type) {
		case []any:
			for _, y := range x {
				walk(y)
			}
		case map[string]any:
			about, _ := x["evener"].(map[string]any)
			can, _ := x["capabilities"].(map[string]any)
			for _, name := range h.both {
				n := novelties[name]
				drop(about, name, n.facts)
				drop(can, name, n.caps)
				drop(x, name, n.anywhere)
				if rows && (name != "locations" || placed(x)) {
					drop(x, name, n.rows)
				}
			}
			for _, y := range x { // in any order: every value is changed by itself
				walk(y)
			}
		}
	}
	walk(m["result"])
	walk(m["params"])
	result, _ := m["result"].(map[string]any)
	told, _ := m["params"].(map[string]any)
	for _, name := range h.both {
		if method == "initialize" {
			features, _ := result["features"].(map[string]any)
			drop(features, name, novelties[name].features)
		}
		if method == appwire.NotifyThreadStatusChanged {
			drop(told, name, novelties[name].status)
		}
	}
	return changed
}

// tooOld reports whether the daemon of a conversation had an older protocol
// than its hub at a moment. The hub then refuses the conversation's messages
// and names the way out: that daemon has to be stopped.
func (v *versions) tooOld(session string, at time.Duration) bool {
	if v == nil {
		return false
	}
	w := v.r.W
	return slices.ContainsFunc(v.r.chats(), func(c *Chat) bool {
		return c.ID == session && slices.ContainsFunc(c.daemons, func(p *kernel.Proc) bool {
			h := v.hubAt("hub")
			if w.remote(p) {
				h = v.hubAt(farHost)
			}
			// The hub looks again some seconds after a daemon is gone.
			gone := p.Exited && p.Fell.Sub(w.Start) < at-10*time.Second
			return !gone && slices.Contains(v.running[p], protocol) && h != nil && !slices.Contains(v.running[h], protocol)
		})
	})
}
