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
	if s.Host != "" && s.Do != "start" {
		return errors.New("only a start says on which machine")
	}
	if s.At < 0 || s.For < 0 || s.N < 0 || s.Chat < 0 {
		return errors.New("a number is below 0")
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
	case s.Line != "" && s.Do != "fail":
		return errors.New("only a write that fails is found by its line")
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
	case w.Op < 0 || w.Quiet < 0 || w.Owed < 0 || w.Skip < 0 || w.For < 0 || w.Locks < 0 || w.Limit < 0:
		return errors.New("when: a number is below 0")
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
