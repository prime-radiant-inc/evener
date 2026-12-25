//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// perChat are the parts of a client that depend on the open conversation; the
// other parts say the same whichever is open.
var perChat = []string{"session", "transcript", "overview"}

// survey opens everything there is to open in every web and Expo client that
// shows the conversation, and compares what a person would read there with an
// unused client. The iPhone host has no pages to open.
//
// A daemon that ends meanwhile, as one without work does after a while, shows
// its end only to the clients that look later, so all of them look again.
func (r *Runner) survey(chat *Chat, whole bool) {
	alive := r.alive()
	screens := r.surveyOnce(chat, whole)
	if r.alive() != alive && !r.W.stopped() {
		r.W.Run(5*time.Second, nil)
		screens = r.surveyOnce(chat, whole)
	}
	r.compareSurveys(chat, screens)
}

// alive counts the sessions with a running daemon.
func (r *Runner) alive() int {
	n := 0
	for _, c := range r.chats() {
		if c.Daemon != nil && !c.Daemon.Exited {
			n++
		}
	}
	return n
}

func (r *Runner) surveyOnce(chat *Chat, whole bool) map[string]map[string][]string {
	w := r.W
	ended := map[*Client]bool{}
	var asked []*Client
	action := map[string]any{"do": "survey"}
	if !whole {
		action["of"] = perChat
	}
	for _, c := range w.Clients {
		if c.Host.Kind == "ios" {
			continue
		}
		taken, why := r.actThen(c, action, func(taken bool, why string) {
			ended[c] = true
			if !taken {
				w.fault("harness", fmt.Sprintf("%s could not be surveyed: %s", c.ID, why))
			}
		})
		if taken || why == "pending" {
			asked = append(asked, c)
			ended[c] = taken
		}
	}
	for range 120 {
		if !slices.ContainsFunc(asked, func(c *Client) bool { return !ended[c] }) || w.stopped() {
			break
		}
		w.Run(time.Second, nil)
	}
	if w.stopped() {
		return nil
	}
	screens := map[string]map[string][]string{}
	for _, c := range asked {
		if !ended[c] {
			w.fault("stuck", fmt.Sprintf("%s: not everything of chat %d opens", c.ID, chat.Slot))
			continue
		}
		var s map[string][]string
		_ = json.Unmarshal(c.do(map[string]any{"op": "screen"}), &s)
		screens[c.ID] = s
		if b, err := json.MarshalIndent(s, "", " "); err == nil && w.Keep {
			_ = os.WriteFile(w.path(fmt.Sprintf("log/%s.screen%d.json", c.ID, chat.Slot)), b, 0o600)
		}
	}
	return screens
}

func (r *Runner) compareSurveys(chat *Chat, screens map[string]map[string][]string) {
	w := r.W
	for _, c := range w.Clients {
		fresh, own := screens[freshOf(c)], screens[c.ID]
		if c.ID == freshOf(c) || fresh == nil || own == nil || !r.versions.alike(w.Clients, c.ID, freshOf(c)) {
			continue
		}
		v := c.Look()
		held := v != nil && v.Open != nil && slices.ContainsFunc(v.Open.Pending, func(x Row) bool { return x.State == "waiting" || x.State == "uncertain" })
		for _, region := range regionsOf(fresh, own) {
			if standsOpen(region) || private(fresh, region) || private(own, region) || r.showsWaiting(c, chat.Slot, region, own[region]) {
				continue
			}
			old := r.versions.lacked("meters")
			if old && slices.Contains(meters, region) {
				continue
			}
			theirs, mine := shared(fresh[region], old), shared(own[region], old)
			if v := c.Look(); v != nil && !r.keepsSeen(v.Sessions) {
				theirs, mine = seen(theirs), seen(mine)
			}
			if held { // nothing before its own message is tried again
				theirs, mine = without("[disabled]", theirs), without("[disabled]", mine)
			}
			mine = r.jobsSeen(c, chat, region, theirs, r.impersonal(c, chat, mine))
			if d := diff(theirs, mine); d != "" {
				for _, x := range []*Client{r.client(freshOf(c)), c} {
					w.K.Trace.Note(x.ID, "screen", fmt.Sprintf("%s: %.4000s", region, strings.Join(screens[x.ID][region], " / ")))
				}
				if region == "corrected" {
					d = fmt.Sprintf("%.500s", strings.Join(own[region], "; "))
				}
				w.fault("disagree", fmt.Sprintf("%s, chat %d open: %q of a fresh client and of this one: %s", c.ID, chat.Slot, region, d))
			}
		}
	}
}

// The words of a browser about jobs whose journal the disk no longer holds, and
// what an open one keeps of those that it saw end.
const jobsGone = "p Jobs unavailable for this session."

var jobEnded = regexp.MustCompile(`^tool-call-body completed in \S+$`)

// jobsSeen takes out of a region what only a browser can show that was open
// before the job journal of its conversation was damaged.
func (r *Runner) jobsSeen(c *Client, chat *Chat, region string, theirs, mine []string) []string {
	if c.Host.Kind != "web" || !slices.ContainsFunc(r.spoils, func(s spoiled) bool { return s.chat == chat && s.kind == "jobs" }) {
		return mine
	}
	switch {
	case region == "overview jobs" && slices.Equal(theirs, []string{jobsGone}):
		return theirs
	case region == "transcript" && !slices.ContainsFunc(theirs, jobEnded.MatchString):
		return slices.DeleteFunc(slices.Clone(mine), jobEnded.MatchString)
	}
	return mine
}

// private reports whether a client says itself that a region depends on what
// only this device has.
func private(screen map[string][]string, region string) bool {
	lines, named := screen[region]
	return named && lines == nil
}

// contextUse is how much of the model's window was used last. An open client
// learns it with the status of the session (docs/product/session-activity.md),
// but a status without meters, from an older version, leaves it as it was.
var contextUse = regexp.MustCompile(`(Context: )[\d.]+K?( of [\d.]+K? tokens used, )\d+( percent)|\d+%( [\d.]+K?)( / [\d.]+K)`)

// meters are the pages that show those figures together with tokens and times.
var meters = []string{"overview about", "overview session info"}

// without takes a mark out of lines.
func without(mark string, lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.Replace(l, mark, "", 1)
	}
	return out
}

// An Android phone says on the row of a helper that it stopped at the request
// of the phone's own person, in a line of its own below the row or in the row's
// label. The number is the same in the helper's name and in its task.
var (
	helperEntry = regexp.MustCompile(`^button \((?:helper-|d)(\d+)\b`)
	atRequest   = regexp.MustCompile(`(, Stopped) at your request(,|\))`)
)

// impersonal takes these words out of what a client shows of the helpers that
// were stopped from it. Nobody else knows whose request it was, and a client
// that says so of another helper is wrong.
func (r *Runner) impersonal(c *Client, chat *Chat, lines []string) []string {
	if chat == nil || chat.File == "" || !slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, " at your request") }) {
		return lines
	}
	stopped := map[string]bool{}
	for id, h := range readHelpers(chat.file("delegates.jsonl")) {
		stopped[strings.TrimPrefix(h.name, "helper-")] = slices.ContainsFunc(r.W.Decided, func(d *Decision) bool {
			return d.What == "halted" && d.Of == id && d.Client == c.ID && !d.No
		})
	}
	var out []string
	helper := ""
	for _, l := range lines {
		if m := helperEntry.FindStringSubmatch(l); m != nil {
			helper = m[1]
		}
		switch {
		case !stopped[helper]:
		case strings.HasPrefix(l, "subagent-why:stop-settled "):
			continue
		default:
			l = atRequest.ReplaceAllString(l, "$1$2")
		}
		out = append(out, l)
	}
	return out
}

// unreadLine is what only an unread session has.
var unreadLine = regexp.MustCompile(`^(was |now )?rail-row-unread-label`)

// seen takes the marks of unread sessions out of a list, and out of one of
// changes the lines that lost or got nothing but such a mark.
func seen(lines []string) []string {
	var out []string
	for _, l := range lines {
		if !unreadLine.MatchString(l) {
			out = append(out, strings.ReplaceAll(l, "[unread]", ""))
		}
	}
	for _, l := range slices.Clone(out) {
		if was, ok := strings.CutPrefix(l, "was "); ok {
			if i, j := slices.Index(out, l), slices.Index(out, "now "+was); i >= 0 && j >= 0 {
				out = slices.Delete(slices.Delete(out, max(i, j), max(i, j)+1), min(i, j), min(i, j)+1)
			}
		}
	}
	return out
}

// ownNotice is what a phone says of the last thing that its person tried in
// vain. That the outcome is not known is no such notice: it has to end.
var ownNotice = regexp.MustCompile(`^action-error:(not-sent|refused) `)

// counted are the rows of the Overview that come with the meters alone.
var counted = regexp.MustCompile(`^session-details-(context|tokens|cost|work-time)\b`)

// quietYields is a group of turns in which the agent had nothing to say. The
// line up to which this device has seen the conversation divides it.
var quietYields = regexp.MustCompile(`^summary (\d+) quiet yields$`)

// ungrouped counts the quiet turns of a transcript in one line at its end.
func ungrouped(lines []string) []string {
	total := 0
	out := slices.DeleteFunc(slices.Clone(lines), func(l string) bool {
		m := quietYields.FindStringSubmatch(l)
		if m != nil {
			n, _ := strconv.Atoi(m[1])
			total += n
		}
		return m != nil
	})
	if total > 0 {
		out = append(out, fmt.Sprintf("%d quiet yields", total))
	}
	return out
}

// shared is what a client's screen shows that others can know of. The old ones
// among them do not say how much of the model's window is used.
func shared(lines []string, old bool) []string {
	lines = slices.DeleteFunc(ungrouped(lines), func(l string) bool { return ownNotice.MatchString(l) || old && counted.MatchString(l) })
	for i, l := range lines {
		if old {
			lines[i] = contextUse.ReplaceAllString(l, "${1}#${2}#${3}${5}")
		}
	}
	return lines
}

func regionsOf(screens ...map[string][]string) []string {
	var out []string
	for _, s := range screens {
		for region := range s {
			if !slices.Contains(out, region) {
				out = append(out, region)
			}
		}
	}
	slices.SortFunc(out, strings.Compare)
	return out
}
