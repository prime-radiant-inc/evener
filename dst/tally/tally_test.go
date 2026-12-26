package tally

import (
	"encoding/json"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func TestRangesHoldWhatWasAdded(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		var s Ranges
		in := map[uint64]bool{}
		for range 60 {
			seed := rnd.Uint64N(100)
			s.Add(seed)
			in[seed] = true
		}
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var back Ranges
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if back.Len() != uint64(len(in)) || len(back.First(1000)) != len(in) {
			t.Fatalf("%s: %d seeds, want %d", b, back.Len(), len(in))
		}
		for i, seed := range back.First(1000) {
			if !in[seed] || back.At(uint64(i)) != seed {
				t.Fatalf("%s: seed %d is number %d", b, seed, i)
			}
		}
		for i := 1; i < len(back.r); i++ {
			if back.r[i].from <= back.r[i-1].to+1 {
				t.Fatalf("%s is not as short as it can be", b)
			}
		}
	}
}

func TestShardsHoldEverySeedOnce(t *testing.T) {
	rnd := rand.New(rand.NewPCG(3, 4))
	for range 100 {
		var s Ranges
		for range 40 {
			s.Add(rnd.Uint64N(100))
		}
		var got []uint64
		n := 1 + rnd.Uint64N(60) // also more parts than seeds
		for i := range n {
			part := s.Shard(i+1, n)
			if size := part.Len(); size < s.Len()/n || size > s.Len()/n+1 {
				t.Fatalf("part %d of %d of %s has %d seeds", i+1, n, s, size)
			}
			got = append(got, part.First(1000)...)
		}
		if want := s.First(1000); !slices.Equal(got, want) {
			t.Fatalf("%d parts of %s hold %d", n, s, got)
		}
	}
}

// More seeds than 2^64 divided by the number of parts.
func TestShardsOfVeryManySeedsMeet(t *testing.T) {
	const n = 30
	all := Span(1, 1<<62+7)
	next := uint64(1)
	for i := uint64(1); i <= n; i++ {
		part := all.Shard(i, n)
		if size := part.Len(); part.At(0) != next || size < all.Len()/n || size > all.Len()/n+1 {
			t.Fatalf("part %d is %s, want it to begin at %d", i, part, next)
		}
		next += part.Len()
	}
	if next != all.Len()+1 {
		t.Errorf("the parts end before %d, want %d", next, all.Len()+1)
	}
}

func TestWithoutLeavesTheOthers(t *testing.T) {
	rnd := rand.New(rand.NewPCG(5, 6))
	for range 500 {
		var a, b Ranges
		in := map[uint64]bool{}
		for range rnd.Uint64N(60) {
			a.Add(rnd.Uint64N(60))
		}
		for range rnd.Uint64N(60) {
			seed := rnd.Uint64N(60)
			b.Add(seed)
			in[seed] = true
		}
		want := slices.DeleteFunc(a.First(1000), func(seed uint64) bool { return in[seed] })
		if got := a.Without(b); !slices.Equal(got.First(1000), want) {
			t.Fatalf("%s without %s is %s", a, b, got)
		}
	}
}

func TestRangesRefuseNonsense(t *testing.T) {
	for _, text := range []string{"x", "5-", "9-3", "1,,2", "0-18446744073709551615"} {
		if err := new(Ranges).UnmarshalText([]byte(text)); err == nil {
			t.Errorf("%q was read", text)
		}
	}
}

func run(seed uint64) Run {
	r := Run{Seed: seed, CPU: 1, ClientCPU: 2, Simulated: 3, Events: 4, Switches: 5, Devices: []string{"web", "web"}, Uses: []string{"files"},
		Steps: map[string]int{"kill hub": 2}, Known: []string{"C01", "C01"}}
	switch seed % 10 {
	case 3:
		r.Problems = []Problem{{"stuck", "message m3 waits"}, {"stuck", "message m4 waits"}, {"stuck", "web-1 is not connected"}, {"lost", "message m9 is nowhere"}}
	case 4:
		r.Problems = []Problem{{"stuck", "message m17 waits"}}
		r.Full = true
	}
	return r
}

// Whatever way the seeds are split and in whatever order they come, the merged
// tally is that of one machine that ran them all.
func TestShardsMergeIntoTheWhole(t *testing.T) {
	kind := Kind{Commit: "c", Clients: "web", Lag: -1}
	whole, merged := &Tally{}, &Tally{}
	for seed := range uint64(100) {
		whole.Part(kind).Add(run(seed))
	}
	dir := t.TempDir()
	for _, shard := range []uint64{2, 0, 3, 1} {
		part := &Tally{}
		for seed := (shard+1)*25 - 1; seed+1 > shard*25; seed-- {
			part.Part(kind).Add(run(seed))
		}
		file := filepath.Join(dir, "shard")
		if err := part.Write(file); err != nil {
			t.Fatal(err)
		}
		back, err := Read(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := merged.Merge(back); err != nil {
			t.Fatal(err)
		}
	}
	for _, x := range []*Tally{whole, merged} {
		if err := x.Write(filepath.Join(dir, "all")); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(whole, merged) {
		a, _ := json.Marshal(whole)
		b, _ := json.Marshal(merged)
		t.Fatalf("one machine: %s\nfour: %s", a, b)
	}
	p := whole.Part(kind)
	if p.Runs != 100 || p.Failed != 20 || p.Full != 10 || p.Steps["kill hub"] != 200 || p.Known["C01"] != 100 || p.Devices["web"] != 200 || len(p.Failures) != 3 {
		t.Errorf("wrong counts: %+v", p)
	}
	if n := p.kinds(); n["stuck"] != 20 || n["lost"] != 10 {
		t.Errorf("a run counts once for each kind of problem: %v", n)
	}
	if n := p.Failures[0].Seeds.Len(); p.Failures[0].Kind != "stuck" || n != 20 {
		t.Errorf("%d seeds fail with %s", n, p.Failures[0].Kind)
	}
}

func TestSeedsAreNotCountedTwice(t *testing.T) {
	kind := Kind{Commit: "c", Clients: "web"}
	a, b := &Tally{}, &Tally{}
	a.Part(kind).Add(run(1))
	a.Part(kind).Add(run(9))
	b.Part(kind).Add(run(9))
	if a.Merge(b) == nil {
		t.Error("two tallies of seed 9 were added up")
	}
	b.Part(Kind{Commit: "d", Clients: "web"}).Add(run(1))
	if a.Merge(b) == nil || len(a.Parts) != 1 || a.Parts[0].Runs != 2 {
		t.Errorf("a tally that was refused left %d kinds of runs", len(a.Parts))
	}
}

// The same seed is another run with another program or other clients.
func TestDifferentKindsStayApart(t *testing.T) {
	sum := &Tally{}
	for _, kind := range []Kind{{Commit: "c", Clients: "web"}, {Commit: "d", Clients: "web"}, {Commit: "c", Clients: "ios"}, {Commit: "c", Variant: "p", Clients: "web"}, {Commit: "c", Code: "x", Clients: "web"}} {
		x := &Tally{}
		x.Part(kind).Add(run(1))
		if err := sum.Merge(x); err != nil {
			t.Fatal(err)
		}
	}
	if len(sum.Parts) != 5 {
		t.Errorf("%d parts", len(sum.Parts))
	}
}

func TestMixesTellWhichClientsFail(t *testing.T) {
	p := (&Tally{}).Part(Kind{Commit: "c"})
	for i, devices := range [][]string{{"web", "ios"}, {"ios", "web", "ios"}, {"ios"}} {
		p.Add(Run{Seed: uint64(i), CPU: 1, ClientCPU: 2, Devices: devices, Problems: make([]Problem, i%2)})
	}
	if m := p.Mixes["ios+web"]; len(p.Mixes) != 2 || m == nil || *m != (Mix{Runs: 2, Failed: 1, CPU: 6}) {
		t.Errorf("%+v", p.Mixes)
	}
}

// A file that was cut or changed by hand must not enter a total.
func TestCountsMustMatchTheSeeds(t *testing.T) {
	x := &Tally{}
	x.Part(Kind{Commit: "c"}).Add(run(1))
	x.Parts[0].Runs++
	file := filepath.Join(t.TempDir(), "sum")
	if err := x.Write(file); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(file); err == nil {
		t.Error("two runs of one seed were read")
	}
}

func TestMissingFileIsAnEmptyTally(t *testing.T) {
	x, err := Read(filepath.Join(t.TempDir(), "none"))
	if err != nil || len(x.Parts) != 0 {
		t.Errorf("%v %v", x, err)
	}
}

func TestGistKeepsWhatTellsProblemsApart(t *testing.T) {
	first := Gist(`web-3, chat 1 open: "sessions" of this one: row 18 is "Idle m4"`)
	if other := Gist(`web-1, chat 2 open: "sessions" of this one: row 7 is "Busy m9"`); other != first {
		t.Errorf("%q and %q are one problem", first, other)
	}
	if other := Gist(`web-3, chat 1 open: "transcript" of this one: row 18 is "Idle m4"`); other == first {
		t.Errorf("%q hides which part of the screen is wrong", first)
	}
}
