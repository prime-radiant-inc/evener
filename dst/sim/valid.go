//go:build dst

package sim

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// readPlan reads a plan that somebody wrote or kept. A word in it that nothing
// here knows would make a run that proves less than it seems to.
func readPlan(b []byte) (p Plan, err error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return p, err
	}
	if d.More() {
		return p, errors.New("there is more than one plan in it")
	}
	return p, p.check()
}

// single is a name that can be a part of a file name, and that the runner of
// real processes finds again in what a browser sends.
var single = regexp.MustCompile(`^[\w-]+$`)

// others are what a step can name beside the clients.
var others = []string{"", "hub", "daemon", "daemons", "provider", "model", "ssh", farHost, "app", scripted}

// verbs are the brackets that every plan can have; pad and image add to the
// message itself. Those of a feature are in its Model.
var verbs = []string{"say", "run", "many", "job", "write", "ask", "delegate", "tell", "limit", "broken", "fail", "balk", "wait", "cut", "pad", "image"}

// mostLag has a goroutine wait every time.
const mostLag = 1e6

// steps are those that every plan can have. Those of a feature are in its Do.
var steps = []string{"start", "send", "open", "leave", "stop", "rename", "archive", "answer", "remove", "edit", "kill", "term", "hold", "crash", "fail", "restart",
	"cut", "vanish", "stall", "reload", "hide", "full", "slowdisk"}

// modes are those of a step that has some. Without one it does the usual.
var modes = map[string][]string{
	"send": {"queue", "steer"}, "crash": {"before", "during", "after"}, "fail": {"io", "space"},
	"cut": {"reset", "silent", "deaf"}, "reload": {"close", "crash"}, "hide": {"hidden", "frozen", "offline"},
	"power": {"lazy"}, "reboot": {"lazy"}, "far-hub": {"kill", "term", "before", "during", "after"}, "upgrade": {"kill", "term", "restart"},
	"badfile": {"read", "write", "sync", "replace"}, "slowfile": {"read", "write", "sync", "replace"},
	"spoil": {"read", "empty", "garbage", "gone", "torn"}, "rot": {"read", "empty", "garbage", "gone", "torn"},
	"storage": {"quota", "abort-next-tx", "open", "slow"}, "fork": {"aside", "edit", "defer"},
	"found": {leftFold, leftJobs, leftSteer, leftPin, leftStar, leftShelf},
}

// reads are the fields that each step reads, beside at, do, on, chat, when and
// hasty. In another one it would do less than its plan says.
var reads = map[string]string{
	"start": "text host", "send": "text mode", "open": "", "leave": "", "stop": "", "rename": "text", "archive": "", "answer": "n", "remove": "", "edit": "text",
	"kill": "for", "term": "for", "hold": "", "crash": "text mode n for", "fail": "text mode line n for", "restart": "",
	"cut": "mode for", "vanish": "", "stall": "for", "reload": "mode for", "hide": "mode for", "full": "n for", "slowdisk": "n for",
	"account": "for", "approve": "", "arm": "n for", "badfile": "text mode n for", "clear": "", "compact": "", "delete": "", "deny": "", "dismiss": "for", "draft": "text", "drain": "",
	"effort": "text", "end": "", "far-hub": "mode n for", "favorite": "n", "force": "", "fork": "text mode n for", "found": "text mode n for", "goal": "text", "model": "text", "note": "text",
	"older": "n", "outage": "for", "overlook": "", "pause": "", "pin": "text", "power": "mode for", "press": "", "promote": "n", "reboot": "mode for", "resume": "", "retire": "",
	"retry-pending": "", "retry-turn": "", "rot": "text mode n for", "script": "text", "shutdown": "n for", "slowfile": "text mode n for", "spoil": "text mode n for",
	"steer-pending": "", "stop-helper": "n", "stop-in-list": "", "stop-job": "n", "storage": "mode n for", "upgrade": "text mode for", "version": "text", "visit": "mode n",
}

// aboutChat are the steps that read chat without being on a client or a daemon.
var aboutChat = []string{"badfile", "found", "overlook", "retire", "script", "slowfile"}

// only returns the step without the fields that it does not read.
func (s Step) only() Step {
	may := strings.Fields(reads[s.Do])
	switch {
	case s.On == scripted: // the program sends a request once more
		may = append(may, "n", "for")
	case s.On == "daemon" && (s.Do == "kill" || s.Do == "crash"): // only the hub is started again
		may = slices.DeleteFunc(may, func(f string) bool { return f == "for" })
	}
	out := Step{At: s.At, Do: s.Do, On: s.On, When: s.When, Hasty: s.Hasty}
	for _, f := range may {
		switch f {
		case "text":
			out.Text = s.Text
		case "mode":
			out.Mode = s.Mode
		case "line":
			out.Line = s.Line
		case "host":
			out.Host = s.Host
		case "n":
			out.N = s.N
		case "for":
			out.For = s.For
		}
	}
	if s.When != nil || !slices.Contains(others, s.On) || s.On == "daemon" || s.On == scripted || slices.Contains(aboutChat, s.Do) {
		out.Chat = s.Chat
	}
	return out
}

// whom says what a step can be on, if that is not just a client. An empty name
// stands for no name.
var whom = map[string][]string{
	"send": {client, scripted}, "stop": {client, scripted}, "answer": {client, scripted},
	"kill": {"hub", "daemon"}, "crash": {"hub", "daemon"}, "fail": {"hub", "daemon"},
	"term": {"hub"}, "restart": {"hub"}, "account": {"hub"}, "outage": {"provider"},
	"dismiss": {"daemon"}, "spoil": {"daemon"}, "rot": {"daemon"},
	"cut": {client, "ssh"}, "vanish": {client, "ssh"}, "stall": {client, "ssh", "daemons"},
	"version": {client, "hub", farHost, "app"}, "upgrade": {client, "hub", farHost},
	"hold": {client, ""}, "power": {"", "hub", "daemon"}, // the power is that of the whole machine
	"badfile": {""}, "slowfile": {""}, "far-hub": {""}, "found": {""}, "full": {""}, "overlook": {""}, "pause": {""},
	"reboot": {""}, "retire": {""}, "script": {""}, "shutdown": {""}, "slowdisk": {""},
}

const client = "a client"

// plainSettings are the lines that the settings of a plan may have, as regular
// expressions; ../real/run.mjs reads them too. The launch.toml that they become
// can name commands and files, and the simulated programs open real files, so
// anything else is refused. With the last one no session can start.
//
//go:embed settings.json
var plainSettings []byte

// fallbacks name other models, all of them scripted.
const fallbacks = `model_fallbacks = \["(sim|` + spareAccount + `)/sim-2", "(sim|` + spareAccount + `)/sim-3"\]`

func checkSettings(text string) error {
	may := []string{}
	if err := json.Unmarshal(plainSettings, &may); err != nil {
		return err
	}
	plain := regexp.MustCompile("^(?:" + strings.Join(append(may, fallbacks), "|") + ")?$")
	for _, line := range strings.Split(text, "\n") {
		if !plain.MatchString(line) {
			return fmt.Errorf("a plan cannot set %q; what it may is in dst/sim/settings.json", line)
		}
	}
	return nil
}

// check says what is wrong with a plan before anything of it runs.
func (p Plan) check() error {
	if len(p.Clients) == 0 || len(p.Steps) == 0 {
		return errors.New("a plan needs clients and steps")
	}
	if p.Yield < 0 || p.Yield > 1000 || p.Lag < 0 || p.Lag > mostLag || p.Slow < 0 || p.Think < 0 {
		return errors.New("yield, lag, slow or think is out of range")
	}
	if _, err := regexp.Compile(p.Guards); err != nil {
		return fmt.Errorf("guards: %w", err)
	}
	if err := knownFeatures(p.Uses); err != nil {
		return err
	}
	if err := checkSettings(p.Settings); err != nil {
		return err
	}
	there := slices.Clone(others)
	var ids []string
	var chats []int
	said := map[string]bool{}
	lacks := map[string][]string{} // by machine or client: what its version does not know
	for _, c := range p.Clients {
		if !single.MatchString(c.ID) || strings.HasPrefix(c.ID, "fresh") || c.Profile != "" && !single.MatchString(c.Profile) {
			return fmt.Errorf("a client cannot be named %q, with the profile %q", c.ID, c.Profile)
		}
		if slices.Contains(there, c.ID) {
			return fmt.Errorf("%q names two things", c.ID)
		}
		if err := (Kinds{c.Kind}).known(); err != nil {
			return fmt.Errorf("%s: %w", c.ID, err)
		}
		there, ids = append(there, c.ID), append(ids, c.ID)
	}
	kind := func(id string) string {
		i := slices.IndexFunc(p.Clients, func(c ClientPlan) bool { return c.ID == id })
		if i < 0 {
			return ""
		}
		return p.Clients[i].Kind
	}
	for i, s := range p.Steps {
		if err := s.check(there, ids); err != nil {
			return fmt.Errorf("step %d, %s: %w", i+1, s.Do, err)
		}
		on := s.On
		if slices.Contains(ids, on) {
			on = client
		}
		if can := whom[s.Do]; !slices.Contains(can, on) && (can != nil || on != client) {
			return fmt.Errorf("step %d, %s: it cannot be on %q", i+1, s.Do, s.On)
		}
		begins := 0
		switch s.Do {
		case "start", "found":
			begins = s.Chat
		case "fork":
			begins = s.N
		case "open", "rename", "archive": // others go to what is on the screen
			if !slices.Contains(chats, s.Chat) {
				return fmt.Errorf("step %d, %s: no step before it begins chat %d", i+1, s.Do, s.Chat)
			}
		}
		if begins > 0 {
			if slices.Contains(chats, begins) {
				return fmt.Errorf("step %d, %s: there is a chat %d already", i+1, s.Do, begins)
			}
			chats = append(chats, begins)
		}
		for _, m := range s.markers() {
			if said[m] {
				return fmt.Errorf("step %d, %s: there is a message %s already", i+1, s.Do, m)
			}
			said[m] = true
		}
		if (s.Do == "spoil" || s.Do == "rot") && !p.Drawn {
			if err := s.checkDamage(); err != nil {
				return fmt.Errorf("step %d, %s: %w", i+1, s.Do, err)
			}
		}
		if s.Do == "arm" && kind(s.On) != "ios" {
			return fmt.Errorf("step %d, %s: only a phone counts what it writes", i+1, s.Do)
		}
		if (s.Do == "draft" || s.Do == "fork") && !p.Drawn && strings.Contains(s.Text, "[image ") { // drawn ones go without it
			return fmt.Errorf("step %d, %s: it takes no picture along", i+1, s.Do)
		}
		if s.Do == "version" || s.Do == "upgrade" {
			if kind(s.On) == "web" {
				return fmt.Errorf("step %d, %s: a web client is as old as the hub that it comes from", i+1, s.Do)
			}
			had, own := lacks[s.On]
			if s.Do == "version" && (own || s.At != 0) {
				return fmt.Errorf("step %d, %s: each has one, from the start; an upgrade comes later", i+1, s.Do)
			}
			if !own && on == client {
				had = lacks["app"]
			}
			for _, name := range strings.Fields(s.Text) {
				if _, ok := novelties[name]; !ok {
					return fmt.Errorf("step %d, %s: no version is known by %q", i+1, s.Do, name)
				}
				if s.Do == "upgrade" && !p.Drawn && !slices.Contains(had, name) {
					return fmt.Errorf("step %d, %s: the version before it knew %q", i+1, s.Do, name)
				}
			}
			lacks[s.On] = strings.Fields(s.Text)
		}
		if (s.On == "daemon" && s.Do != "power" || s.Do == "start" || s.Do == "found") && s.Chat == 0 {
			return fmt.Errorf("step %d, %s: it names no chat", i+1, s.Do)
		}
	}
	return nil
}

func (s Step) check(there, ids []string) error {
	if !slices.Contains(steps, s.Do) && stepVerb(s.Do) == nil {
		return errors.New("there is no such step")
	}
	if !slices.Contains(there, s.On) {
		return fmt.Errorf("there is no %q", s.On)
	}
	if s.Host != "" && s.Host != farHost {
		return fmt.Errorf("there is no machine %q", s.Host)
	}
	if _, ok := reads[s.Do]; !ok {
		return errors.New("dst/sim/valid.go does not say what it reads")
	}
	if own := s.only(); own != s {
		return fmt.Errorf("it reads no more than %s", own)
	}
	if s.At < 0 || s.For < 0 || s.N < 0 || s.Chat < 0 {
		return errors.New("a number is below 0")
	}
	if s.At > most || s.For > most || s.N > most {
		return fmt.Errorf("a number is over %d, the milliseconds of a day", most)
	}
	if err := s.checkText(); err != nil {
		return err
	}
	if s.Mode != "" && s.Do != "visit" {
		for _, mode := range strings.Fields(s.Mode) {
			if !slices.Contains(modes[s.Do], mode) && (s.Do != "fork" || !digits.MatchString(mode)) {
				return fmt.Errorf("it has no mode %q", mode)
			}
		}
		if s.Do != "fork" && s.Do != "found" && len(strings.Fields(s.Mode)) > 1 {
			return errors.New("it has one mode")
		}
	}
	switch {
	case s.N == 0 && (s.Do == "slowfile" || s.Do == "storage" && s.Mode == "slow"):
		return errors.New("it says in n how many ms it takes")
	case s.Do == "upgrade" && s.On == farHost && s.Mode != "kill" && s.Mode != "term":
		return errors.New("the hub of the other machine ends with the mode kill or term")
	case s.Do == "spoil" || s.Do == "rot":
		if kind, name, named := strings.Cut(s.Text, "/"); s.Text != "" && (!slices.Contains(kinds, strings.TrimPrefix(plainKind(kind), "helper ")) || named && name == "") {
			return fmt.Errorf("there is no kind of file %q", s.Text)
		}
	}
	if (s.Do == "hide" || s.Do == "storage") && s.Mode == "" {
		return errors.New("it says in mode what happens to the client")
	}
	if s.Do == "found" {
		if err := s.checkFound(); err != nil {
			return err
		}
	}
	said := s.script()
	if s.Do == "goal" || s.Do == "draft" {
		said = parseScript(s.Text)
	}
	for _, d := range said {
		if !slices.Contains(verbs, d.verb) && modelVerb(d.verb) == nil {
			return fmt.Errorf("the model does not know [%s]", d.verb)
		}
		if d.big {
			return fmt.Errorf("[%s] takes numbers up to %d", d.verb, most)
		}
		if d.odd != "" && d.verb != "load" { // that one takes a name
			return fmt.Errorf("[%s] takes numbers, not %q", d.verb, d.odd)
		}
	}
	w := s.When
	switch {
	case w == nil:
	case !slices.Contains(there, w.On):
		return fmt.Errorf("when: there is no %q", w.On)
	case w.At != "" && !slices.Contains(points(), w.At):
		return fmt.Errorf("when: there is no point %q in the life of a process", w.At)
	case !slices.Contains([]string{"", "said", "helper", "called", "exit"}, w.From):
		return fmt.Errorf("when: there is no moment %q", w.From)
	case w.Ask && (w.Op > 0 || !slices.Contains(ids, w.On)):
		return errors.New("when: ask waits for the question of a client, without op")
	case slices.Contains(ids, w.On) && (When{On: w.On, Op: w.Op, Line: w.Line, Ask: w.Ask, Limit: w.Limit}) != *w:
		return errors.New("when: of a client there are only op, line, ask and limit")
	case slices.Contains(ids, w.On) && !w.Ask && w.Op == 0:
		return errors.New("when: of a client it waits for messages, whose number is op, or with ask for a question")
	case w.Ask && w.Line != "":
		return errors.New("when: line is not a part of ask")
	case w.At != "" && !slices.Contains([]string{"hub", farHost, "daemon", "ssh", "provider"}, w.On):
		return fmt.Errorf("when: %q is no process", w.On)
	case w.At == "" && !slices.Contains(ids, w.On) && !slices.Contains([]string{"hub", farHost, "daemon"}, w.On):
		return fmt.Errorf("when: nothing can wait for a write of %q", w.On)
	case w.At != "" && (When{On: w.On, Op: w.Op, At: w.At, Skip: w.Skip, For: w.For, Limit: w.Limit}) != *w:
		return errors.New("when: with at there are only on, op, skip, for and limit")
	case w.Op == 0 && (w.From != "" || w.Owed > 0) && (When{On: w.On, From: w.From, Owed: w.Owed, Skip: w.Skip, For: w.For, Limit: w.Limit}) != *w:
		return errors.New("when: without op nothing waits for a write, so there is no file, line, quiet, after, locks or any")
	case w.Op == 0 && w.From != "" && w.Owed > 0:
		return errors.New("when: without op it waits for from or for owed")
	case w.Op > most || w.Quiet > most || w.For > most || w.Locks > most || w.Limit > most:
		return fmt.Errorf("when: a number is over %d, the milliseconds of a day", most)
	case w.Skip > 0 && w.From == "" && w.At == "":
		return errors.New("when: skip lets moments of from or at pass")
	case w.Any && w.Locks == 0:
		return errors.New("when: any is a part of locks")
	case w.Op < 0 || w.Quiet < 0 || w.Owed < 0 || w.Skip < 0 || w.For < 0 || w.Locks < 0 || w.Limit < 0:
		return errors.New("when: a number is below 0")
	}
	return nil
}

// most is the largest number that a step can have.
const most = 24 * 60 * 60 * 1000

// spoken is a message with its name and what the model does about it, and set
// a goal. Anything else in it would be read as something else, or by nobody.
var (
	spoken = regexp.MustCompile(`^[md][0-9]+` + orders)
	aim    = regexp.MustCompile(`^g[0-9]+` + orders)
)

const orders = `(?: ?\[(?:x[1-9][0-9]{0,2} )?[a-wyz][a-z0-9-]*(?: [^\[\] ]+)*\])+$`

// checkText says what is wrong with the messages of a step.
func (s Step) checkText() error {
	var said []string
	form := spoken
	switch s.Do {
	case "start", "edit", "send", "draft":
		said = []string{s.Text}
	case "fork":
		if mode, _, _ := strings.Cut(s.Mode, " "); s.Text != "" || mode == "edit" {
			said = []string{s.Text}
		}
	case "goal":
		if form = aim; s.Text != "" { // without one it takes the goal away
			said = []string{s.Text}
		}
	case "found":
		for _, text := range strings.Split(s.Text, " | ") {
			said = append(said, strings.TrimPrefix(strings.TrimPrefix(text, claimed), waits))
		}
	case "script":
		for _, text := range strings.Split(s.Text, "\n") {
			verb, rest, _ := strings.Cut(text, " ")
			switch {
			case lineMethods[verb] == "":
				return fmt.Errorf("a script cannot %q", verb)
			case verb == "stop" && rest != "":
				return errors.New("stop takes nothing")
			case verb != "stop" && verb != "title":
				said = append(said, rest)
			}
		}
	}
	for _, text := range said {
		if !form.MatchString(text) {
			return fmt.Errorf("%q is no message such as \"m1 [run 300] [say]\"", text)
		}
	}
	return nil
}

// checkFound says why no older version can have left such a conversation.
func (s Step) checkFound() error {
	ran := 0
	for i, text := range strings.Split(s.Text, " | ") {
		if strings.HasPrefix(text, waits) || strings.HasPrefix(text, claimed) {
			continue
		}
		if ran < i {
			return errors.New("messages that had not run come after those that had")
		}
		ran++
	}
	switch {
	case ran == 0:
		return errors.New("its first message has run")
	case s.N >= shapes:
		return fmt.Errorf("n is the shape of its record, below %d", shapes)
	case s.For >= ends:
		return fmt.Errorf("for is how the old program ended, below %d", ends)
	case ran == 1 && slices.Contains(strings.Fields(s.Mode), leftFold):
		return errors.New("a fold takes two messages that have run")
	}
	return nil
}

// checkDamage says why a step cannot damage its file in this way. In a plan that
// a seed has drawn it damages another one, or tears it.
func (s Step) checkDamage() error {
	kind, _, named := strings.Cut(s.Text, "/")
	may := map[string]map[string]bool{"spoil": losable, "rot": reopened}[s.Do]
	if _, ok := may[plainKind(kind)]; !ok && !named && s.Mode != "read" && s.Text != "" {
		return fmt.Errorf("the product need not do without %q; it can only be unreadable for a while", s.Text)
	}
	if plainKind(kind) == "helper record" && s.Mode != "read" && s.Mode != "torn" {
		return errors.New("the record of a helper can only be torn or unreadable")
	}
	return nil
}

// markers are the names of the messages that a step brings into the plan.
func (s Step) markers() (all []string) {
	switch s.Do {
	case "start", "send", "edit", "fork", "found", "script", "draft":
		for _, m := range message.FindAllStringSubmatch(s.Text, -1) {
			all = append(all, m[1])
		}
	}
	return all
}

var digits = regexp.MustCompile(`^\d+$`)

func points() (names []string) {
	for name := range lives {
		names = append(names, name)
	}
	return names
}

// script is what the message of a step has the model do.
func (s Step) script() (all []directive) {
	switch s.Do {
	case "start", "send", "edit", "fork", "found", "script":
		for _, m := range message.FindAllStringSubmatch(s.Text, -1) {
			all = append(all, parseScript(m[2])...)
		}
	}
	return all
}

// needs lists the features that a plan names and those that its steps belong
// to. Without its feature a step would do less, such as a power cut on a disk
// that keeps everything, or nobody would check what became of it.
func (p Plan) needs() []string {
	names := slices.Clone(p.Uses)
	add := func(name string) {
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	for _, s := range p.Steps {
		add(owner(func(f *Feature) bool { return f.Do[s.Do] != nil }))
		for _, d := range s.script() {
			name := owner(func(f *Feature) bool { return f.Model[d.verb] != nil })
			if name != tree || d.arg(2) == onSpare { // all that it sets up is the account that such helpers work on
				add(name)
			}
		}
		if s.Host == farHost || s.On == farHost || s.On == "ssh" || s.When != nil && s.When.On == farHost {
			add("machine")
		}
	}
	return names
}

func owner(of func(f *Feature) bool) string {
	if i := slices.IndexFunc(features, of); i >= 0 {
		return features[i].Name
	}
	return ""
}
