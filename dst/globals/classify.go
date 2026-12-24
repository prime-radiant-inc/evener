package globals

import (
	"fmt"
	"slices"
	"strings"
)

// classification is the whole-program decision.
type classification struct {
	perNode map[string]string // variable -> reason it is per-node
	shared  map[string]string // variable -> reason it may be shared
	inits   map[string]string // init function or initialiser -> reason it runs for every node
	blank   map[*initFact]string
	impure  map[string]string // function -> why its result may differ between processes
	pinned  map[string]string // variable that must stay shared -> why it should not
}

// classify decides, for every variable of the rewritten packages, whether two
// processes could observe each other through it. A variable is shared only if
// all of these hold:
//
//   - Its initialiser gives the same value in every process: it calls only
//     functions known to depend on their arguments alone, directly and through
//     every function it reaches.
//   - That value holds no hidden state: it is constant, or it is memory that
//     the initialiser made and whose changes all go through the variable.
//   - No code assigns the variable, takes its address, or changes that memory,
//     following references through local variables, parameters and results.
//     The package's own init functions may do so when they are pure
//     themselves, because they then finish the same value once.
//   - Neither its initialiser nor such an init function touches a per-node
//     variable.
//
// Everything else is per-node.
func classify(units []*unit, overrides map[string]Override) (*classification, error) {
	c := &classification{
		perNode: map[string]string{},
		shared:  map[string]string{},
		inits:   map[string]string{},
		blank:   map[*initFact]string{},
		impure:  map[string]string{},
		pinned:  map[string]string{},
	}
	bodies := map[string]bool{}
	callers := map[string][]string{} // function -> functions and init functions that reference it
	var impureQueue []string
	markImpure := func(f, why string) {
		if _, ok := c.impure[f]; !ok {
			c.impure[f] = why
			impureQueue = append(impureQueue, f)
		}
	}
	for _, u := range units {
		if u.facts == nil {
			continue
		}
		for i := range u.facts.Funcs {
			f := &u.facts.Funcs[i]
			if f.Body {
				bodies[f.ID] = true
			}
			for _, g := range f.Refs.Funcs {
				callers[g] = append(callers[g], f.ID)
			}
		}
	}
	for _, u := range units {
		if u.facts == nil {
			continue
		}
		for i := range u.facts.Funcs {
			f := &u.facts.Funcs[i]
			if !f.Body {
				markImpure(f.ID, "has no Go body")
			}
			if len(f.Refs.Impure) > 0 {
				markImpure(f.ID, f.Refs.Impure[0])
			}
			for _, g := range f.Refs.Funcs {
				if !bodies[g] {
					markImpure(f.ID, "calls "+g)
				}
			}
		}
	}
	for len(impureQueue) > 0 {
		f := impureQueue[0]
		impureQueue = impureQueue[1:]
		for _, g := range callers[f] {
			markImpure(g, chain(shortName(f), c.impure[f]))
		}
	}

	// Resolve parameter and result flows: a node is bad if any use of it is.
	badFlow := map[string]string{}
	flowUsers := map[string][]string{}
	var flowQueue []string
	markFlow := func(n, why string) {
		if _, ok := badFlow[n]; !ok {
			badFlow[n] = why
			flowQueue = append(flowQueue, n)
		}
	}
	for _, u := range units {
		if u.facts == nil {
			continue
		}
		for i := range u.facts.Flows {
			f := &u.facts.Flows[i]
			if f.Bad != "" {
				markFlow(f.Node, f.Bad)
				continue
			}
			for _, d := range f.Deps {
				flowUsers[d] = append(flowUsers[d], f.Node)
				if fn, _, ok := strings.Cut(d, "#"); ok && !bodies[fn] && !strings.HasSuffix(d, "#ret") {
					markFlow(d, "unknown function")
				}
			}
		}
	}
	for len(flowQueue) > 0 {
		n := flowQueue[0]
		flowQueue = flowQueue[1:]
		for _, m := range flowUsers[n] {
			markFlow(m, chain(shortName(n), badFlow[n]))
		}
	}
	useProblem := func(use *useFact) string {
		if use.Kind != useCond {
			return fmt.Sprintf("%s: %s", use.Kind, use.Why)
		}
		for _, d := range use.Deps {
			if fn, _, ok := strings.Cut(d, "#"); ok && !bodies[fn] {
				return "passed to unknown function " + fn
			}
			if why, ok := badFlow[d]; ok {
				return chain("passed to "+shortName(d), why)
			}
		}
		return ""
	}

	// Seed the per-node set from each variable's own properties.
	type evaluation struct { // an initialiser or init function
		id   string
		vars []string // variables that share its fate
		init *initFact
	}
	varUsers := map[string][]string{} // variable -> functions that touch it
	evalsOf := map[string][]*evaluation{}
	peers := map[string][]string{} // variables of one specification, which is rewritten as a whole
	evalsByFunc := map[string][]*evaluation{}
	facts := map[string]*varFact{}
	forced := map[string]Override{}
	var queue []string
	touched := map[string]string{} // function -> reason it touches per-node state
	untouched := map[string]bool{} // not selected: per-node only by propagation
	mark := func(v, why string) {
		if o, ok := forced[v]; ok && o.Shared {
			if _, ok := c.pinned[v]; ok && c.pinned[v] == "" {
				c.pinned[v] = why
			}
			return
		}
		if _, ok := c.perNode[v]; !ok {
			c.perNode[v] = why
			queue = append(queue, "v"+v)
		}
	}
	touch := func(f, why string) {
		if _, ok := touched[f]; !ok {
			touched[f] = why
			queue = append(queue, "f"+f)
		}
	}
	type pendingMark struct{ v, why string }
	var seeds []pendingMark
	for _, u := range units {
		if u.facts == nil || !u.rewrite {
			continue
		}
		pf := u.facts
		if pf.HasSimG != "" {
			return nil, fmt.Errorf("%s already declares %s", u.path, pf.HasSimG)
		}
		for i := range pf.Vars {
			v := &pf.Vars[i]
			id := u.path + "." + v.Name
			facts[id] = v
			if u.only != nil {
				if why := u.only[v.Name]; why != "" {
					seeds = append(seeds, pendingMark{id, why})
				} else {
					untouched[id] = true
				}
			}
			if o, ok := overrides[id]; ok {
				forced[id] = o
				if !o.Shared {
					seeds = append(seeds, pendingMark{id, "override: " + o.Reason})
				}
			}
			if v.Value == absUnknown {
				seeds = append(seeds, pendingMark{id, "holds hidden state: " + v.ValueWhy})
			}
		}
		for _, d := range pf.Decls {
			for _, s := range d.Specs {
				if len(s.Names) < 2 {
					continue
				}
				var ids []string
				for _, n := range s.Names {
					if n != "_" {
						ids = append(ids, u.path+"."+n)
					}
				}
				for _, id := range ids {
					peers[id] = ids
				}
			}
		}
		for i := range pf.Inits {
			in := &pf.Inits[i]
			ev := &evaluation{id: fmt.Sprintf("%s.initialiser@%d:%d", u.path, in.File, in.RhsOff), init: in}
			for _, name := range in.Vars {
				if name != "_" {
					ev.vars = append(ev.vars, u.path+"."+name)
				}
			}
			for _, v := range ev.vars {
				evalsOf[v] = append(evalsOf[v], ev)
			}
			for _, v := range in.Refs.Vars {
				varUsers[v] = append(varUsers[v], ev.id)
			}
			for _, f := range in.Refs.Funcs {
				callers[f] = append(callers[f], ev.id)
			}
			evalsByFunc[ev.id] = append(evalsByFunc[ev.id], ev)
			why := ""
			if len(in.Refs.Impure) > 0 {
				why = in.Refs.Impure[0]
			}
			for _, f := range in.Refs.Funcs {
				if w, ok := c.impure[f]; ok && why == "" {
					why = chain(shortName(f), w)
				}
				if !bodies[f] && why == "" {
					why = "calls " + f
				}
			}
			if why != "" {
				c.impure[ev.id] = why
				for _, v := range ev.vars {
					seeds = append(seeds, pendingMark{v, "initialiser may differ between processes: " + why})
				}
			}
		}
		for _, f := range pf.InitFuncs {
			evalsByFunc[f.ID] = append(evalsByFunc[f.ID], &evaluation{id: f.ID})
		}
	}
	// A variable that init assigns holds what init put there.
	value := map[string]absValue{}
	for id, v := range facts {
		value[id] = v.Value
	}
	for _, u := range units {
		if u.facts == nil {
			continue
		}
		for i := range u.facts.Uses {
			use := &u.facts.Uses[i]
			if vf := facts[use.Var]; vf != nil && use.InInit != "" && use.Kind == useAssign {
				value[use.Var] = absFresh
				if !vf.Followable {
					seeds = append(seeds, pendingMark{use.Var, "init assigns a value that may hold hidden state: " + use.Why})
				}
			}
		}
	}
	for _, u := range units {
		if u.facts == nil {
			continue
		}
		for i := range u.facts.Funcs {
			f := &u.facts.Funcs[i]
			for _, v := range f.Refs.Vars {
				varUsers[v] = append(varUsers[v], f.ID)
			}
		}
		for i := range u.facts.Uses {
			use := &u.facts.Uses[i]
			vf := facts[use.Var]
			if vf == nil {
				continue
			}
			if use.Kind <= useEscape && value[use.Var] == absConst {
				continue // references into a constant value lead nowhere
			}
			why := useProblem(use)
			if why == "" {
				continue
			}
			if use.In != "" {
				why += " (in " + use.In + ")"
			}
			if use.InInit != "" && (untouched[use.Var] || use.Kind != useEscape && use.Kind != useAddr) {
				w, impure := c.impure[use.InInit]
				if !impure || untouched[use.Var] {
					// The init function finishes the value; tie their fates.
					for _, ev := range evalsByFunc[use.InInit] {
						ev.vars = append(ev.vars, use.Var)
					}
					continue
				}
				why += "; init is not pure: " + w
			}
			seeds = append(seeds, pendingMark{use.Var, why})
		}
	}
	pin := func(id, why string) {
		if _, ok := forced[id]; !ok && facts[id] != nil {
			forced[id] = Override{Shared: true, Reason: why}
			c.pinned[id] = ""
		}
	}
	for _, u := range units {
		if u.facts == nil {
			continue
		}
		for i := range u.facts.Vars {
			if v := &u.facts.Vars[i]; v.Opaque != "" {
				pin(u.path+"."+v.Name, "of a type the package cannot name ("+v.Opaque+")")
			}
		}
		for _, n := range u.facts.AsmRefs {
			pin(u.path+"."+n, "referenced from assembly")
		}
		for _, id := range u.facts.Linknames {
			pin(id, "named in a go:linkname directive")
		}
	}
	for _, s := range seeds {
		if !untouched[s.v] {
			mark(s.v, s.why)
		}
	}
	for _, u := range units {
		for name := range u.only {
			if facts[u.path+"."+name] == nil {
				return nil, fmt.Errorf("%s has no variable %s", u.path, name)
			}
		}
	}

	// Propagate: code that touches a per-node variable must run for each node,
	// and what it computes is per-node too.
	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		name := item[1:]
		if item[0] == 'v' {
			for _, f := range varUsers[name] {
				touch(f, "uses "+shortName(name))
			}
			for _, v := range peers[name] {
				mark(v, "declared together with "+shortName(name))
			}
			for _, ev := range evalsOf[name] {
				for _, v := range ev.vars {
					mark(v, "initialised together with "+shortName(name))
				}
			}
			continue
		}
		why := touched[name]
		for _, ev := range evalsByFunc[name] {
			c.inits[ev.id] = why
			if ev.init != nil {
				c.blank[ev.init] = why
			}
			for _, v := range ev.vars {
				mark(v, "initialiser "+why)
			}
		}
		for _, g := range callers[name] {
			touch(g, chain("calls "+shortName(name), why))
		}
	}
	for id, v := range facts {
		if _, ok := c.perNode[id]; ok {
			continue
		}
		if o, ok := forced[id]; ok && o.Shared {
			c.shared[id] = o.Reason
			continue
		}
		if untouched[id] {
			c.shared[id] = "not selected"
			continue
		}
		c.shared[id] = v.Value.String() + ": " + v.ValueWhy + "; only read"
	}
	return c, nil
}

func chain(head, tail string) string {
	const limit = 240
	s := head + ": " + tail
	if len(s) > limit {
		s = s[:limit-3] + "..."
	}
	return s
}

// shortName drops the directory part of the import path in a qualified name.
func shortName(id string) string {
	id = strings.TrimPrefix(id, "(*")
	id = strings.Replace(id, ").", ".", 1)
	id = strings.TrimPrefix(id, "(")
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[i+1:]
	}
	return id
}

// externalEffects lists what a per-node initialiser or init function reaches
// outside the analysed code. Running it again for each node repeats those
// effects, which is wrong when they change state that the nodes share.
func externalEffects(refs refSet, funcs map[string]*funcFact) []string {
	seen := map[string]bool{}
	out := map[string]bool{}
	var walk func(r refSet)
	walk = func(r refSet) {
		for _, s := range r.Impure {
			if name, ok := strings.CutPrefix(s, "calls "); ok {
				out[name] = true
			}
		}
		for _, f := range r.Funcs {
			if !seen[f] {
				seen[f] = true
				if ff := funcs[f]; ff != nil {
					walk(ff.Refs)
				}
			}
		}
	}
	walk(refs)
	keys := sortedKeys(out)
	return slices.Clip(keys)
}
