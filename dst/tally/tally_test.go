package tally

import (
	"encoding/json"
	"math/rand/v2"
	"path/filepath"
	"reflect"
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
		for seed := range uint64(100) {
			if back.Has(seed) != in[seed] {
				t.Fatalf("%s: Has(%d) = %v", b, seed, !in[seed])
			}
		}
		for i := 1; i < len(back.r); i++ {
			if back.r[i].from <= back.r[i-1].to+1 {
				t.Fatalf("%s is not as short as it can be", b)
			}
		}
	}
}

func TestRangesRefuseNonsense(t *testing.T) {
	for _, text := range []string{"x", "5-", "9-3", "1,,2"} {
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
		r.Problems = []Problem{{"stuck", "message m3 waits"}, {"stuck", "message m4 waits"}, {"lost", "message m9 is nowhere"}}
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
	if p.Runs != 100 || p.Failed != 20 || p.Full != 10 || p.Steps["kill hub"] != 200 || p.Known["C01"] != 100 || p.Devices["web"] != 200 || len(p.Failures) != 2 {
		t.Errorf("wrong counts: %+v", p)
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
}

// The same seed is another run with another program or other clients.
func TestDifferentKindsStayApart(t *testing.T) {
	sum := &Tally{}
	for _, kind := range []Kind{{Commit: "c", Clients: "web"}, {Commit: "d", Clients: "web"}, {Commit: "c", Clients: "ios"}} {
		x := &Tally{}
		x.Part(kind).Add(run(1))
		if err := sum.Merge(x); err != nil {
			t.Fatal(err)
		}
	}
	if len(sum.Parts) != 3 {
		t.Errorf("%d parts", len(sum.Parts))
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
