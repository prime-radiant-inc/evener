//go:build dst

package sim

import (
	"fmt"
	"hash/fnv"
	"hash/maphash"
	"sync"
)

// noteWalk writes down in which order maps are walked whose keys are addresses.
// Programs walk such maps all the time, but the order rarely shows in what they
// do. Here it is part of the trace of every run, so two runs at different
// memory addresses differ as soon as an address has a say in it. A map must
// also find what was put into it, however the runtime gets at the hash.
func (w *World) noteWalk() {
	type pair struct {
		p *int
		n int
	}
	type odd struct { // of a size that is no multiple of an address
		p *int
		n int32
	}
	type named struct {
		s string
		p *int
	}
	const n = 200 // enough to grow a map several times
	one, face, two, short, long := map[*int]int{}, map[any]int{}, map[pair]int{}, map[odd]int{}, map[[9]*int]int{}
	names, shared := map[named]int{}, sync.Map{}
	h := fnv.New64a()
	note := func(x uint64) { _, _ = fmt.Fprintln(h, x) }
	seed := maphash.MakeSeed()
	keys := make([]*int, n)
	for i := range keys {
		p := new(int)
		keys[i] = p
		one[p], face[p], two[pair{p, i}], short[odd{p, 1}], long[[9]*int{8: p}], names[named{"x", p}] = i, i, i, i, i, i
		shared.Store(p, i)
		note(maphash.Comparable(seed, p))
	}
	for _, m := range []func(func(int)){walk(one), walk(face), walk(two), walk(short), walk(long), walk(names)} {
		m(func(i int) { note(uint64(i)) })
	}
	shared.Range(func(_, i any) bool { note(uint64(i.(int))); return true })
	w.K.Trace.Note("simulator", "walk", fmt.Sprintf("%016x", h.Sum64()))
	for i, p := range keys {
		x, _ := shared.Load(p)
		if one[p] != i || face[p] != i || two[pair{p, i}] != i || short[odd{p, 1}] != i || long[[9]*int{8: p}] != i || names[named{"x", p}] != i || x != i {
			w.fault("harness", "a map does not find what was put into it")
			return
		}
	}
}

func walk[K comparable](m map[K]int) func(func(int)) {
	return func(f func(int)) {
		for _, i := range m {
			f(i)
		}
	}
}
