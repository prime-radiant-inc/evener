//go:build dst

package sim

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
)

// Feature is one part of Evener that runs exercise: what people, models and
// faults do to it, and what must hold when all is quiet again. Features
// register themselves with Register and know nothing about each other. Every
// seed uses only some of them, so that rare ones get whole runs to themselves.
type Feature struct {
	Name string
	// Asked is a feature that seeds do not draw like the others: a plan names
	// it, a flag does, or Generate has a rule of its own for it.
	Asked bool
	// Share compares how often seeds draw it; 0 counts as 1.
	Share int
	// Setup changes the installation before anything of it runs, Ready waits
	// for it to be complete, and Settle repairs what the feature broke.
	Setup  func(r *Runner) error
	Ready  func(r *Runner)
	Settle func(r *Runner)
	// Begin changes the step that starts a conversation and says how long
	// people wait for it, in ms.
	Begin func(g *generator, s *Step) int64
	// Script writes one bracket of a user message, without the brackets, such
	// as "task 3 10". Its first word is a key of Model. ScriptWeight compares
	// with the built-in brackets, which add up to 100.
	Script       func(g *generator) string
	ScriptWeight int
	// Model answers one round of a turn for a bracket.
	Model map[string]func(t *Round, d directive)
	// Side answers a request outside of any conversation, or reports that the
	// prompt is not for it.
	Side func(p *Provider, prompt string) (string, bool)
	// Settings are lines for the launch.toml of the installation.
	Settings func(g *generator) string
	// User and Fault make a step of client c, or report that there is none to
	// make now. The weights compare with the built-in steps, which add up to
	// 100.
	User  []Move
	Fault []Move
	// Do carries out the steps this feature adds.
	Do map[string]func(r *Runner, c *Client, s Step)
	// Check looks at the end of a settled run, after every client has opened
	// every conversation.
	Check func(r *Runner, e *Evidence)
}

// Move is a kind of step that plans may contain.
type Move struct {
	Weight int
	Make   func(g *generator, c int) (Step, bool)
}

// Evidence is what is left at the end of a run.
type Evidence struct {
	Records map[int]*Record               // by conversation
	Shown   map[int]map[string]*PaneState // by conversation and client; "fresh-<kind>" were never used before
	Views   map[int]map[string]*ViewState // the same, everything the client shows
}

var features []*Feature

// Register adds a feature. It is called while the package is initialised.
func Register(f *Feature) *Feature {
	features = append(features, f)
	slices.SortFunc(features, func(a, b *Feature) int { return cmp.Compare(a.Name, b.Name) })
	return f
}

// knownFeatures says which of the names is not one of a feature: whatever uses
// it would quietly do without.
func knownFeatures(names []string) error {
	for _, name := range names {
		if !slices.ContainsFunc(features, func(f *Feature) bool { return f.Name == name }) {
			return fmt.Errorf("there is no feature %q", name)
		}
	}
	return nil
}

// Round is the model's side of one round of a turn.
type Round struct {
	*Call
	P     *Provider
	Mark  string // identifies this answer; must be part of any text
	s     stream
	why   string
	calls int
}

// Tool calls a tool. Several calls in one round run together.
func (t *Round) Tool(name string, args map[string]any) {
	t.s.tool(t.Call, t.calls, name, args)
	t.calls++
	t.why = "tool_calls"
}

// Text says something in passing, before the tool calls of the round.
func (t *Round) Text(text string) {
	t.s.delta(map[string]any{"role": "assistant", "content": t.Mark + " " + text})
}

// ID names a call of this round uniquely in the run.
func (t *Round) ID(i int) string { return fmt.Sprintf("%s.%d.%d#%d", t.Marker, t.Round, i, t.Try) }

// each calls f for the features of the plan.
func (r *Runner) each(do func(f *Feature)) {
	for _, f := range features {
		if slices.Contains(r.Plan.Uses, f.Name) {
			do(f)
		}
	}
}

func modelVerb(verb string) func(t *Round, d directive) {
	for _, f := range features {
		if fn := f.Model[verb]; fn != nil {
			return fn
		}
	}
	return nil
}

func stepVerb(do string) func(r *Runner, c *Client, s Step) {
	for _, f := range features {
		if fn := f.Do[do]; fn != nil {
			return fn
		}
	}
	return nil
}

// choose returns one move of the active features with a chance that fits their
// weights, given that the built-in moves weigh 100. A feature that was drawn
// but has not come yet weighs more, or half of the plans that a rare one gets
// would do without it.
func (g *generator) choose(moves func(f *Feature) []Move) *Move {
	var all []Move
	var by []string
	weights := []int{100}
	for _, f := range g.features {
		for _, m := range moves(f) {
			all, by = append(all, m), append(by, f.Name)
			if !g.came[f.Name] {
				m.Weight *= 3
			}
			weights = append(weights, m.Weight)
		}
	}
	if len(all) == 0 {
		return nil
	}
	if i := g.r.weighted(weights); i > 0 {
		g.came[by[i-1]] = true
		return &all[i-1]
	}
	return nil
}

// ordered adds up what a pattern finds in the messages so far: a number, or
// several to be multiplied.
func (g *generator) ordered(work *regexp.Regexp) int {
	sum := 0
	for _, s := range g.p.Steps {
		for _, m := range work.FindAllStringSubmatch(s.Text, -1) {
			product := 1
			for _, x := range m[1:] {
				if n, err := strconv.Atoi(x); err == nil {
					product *= n
				}
			}
			sum += product
		}
	}
	return sum
}

// feature adds a step of an active feature. It reports false when the built-in
// steps have their turn.
func (g *generator) feature(c int, moves func(f *Feature) []Move) bool {
	m := g.choose(moves)
	if m == nil {
		return false
	}
	s, ok := m.Make(g, c)
	if ok {
		g.add(s)
	}
	return ok
}
