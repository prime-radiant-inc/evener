package tally

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Ranges is a set of seeds. As text it is "1-250,300,310-999".
type Ranges struct{ r []span }

type span struct{ from, to uint64 } // both belong to it

// Add puts a seed into the set.
func (s *Ranges) Add(seed uint64) { s.add(span{seed, seed}) }

func (s *Ranges) add(x span) {
	i, _ := slices.BinarySearchFunc(s.r, x.from, func(y span, from uint64) int {
		if y.to < from && y.to+1 != from {
			return -1
		}
		return 1
	})
	j := i
	for ; j < len(s.r) && (s.r[j].from <= x.to || s.r[j].from-1 == x.to); j++ {
		x.from, x.to = min(x.from, s.r[j].from), max(x.to, s.r[j].to)
	}
	s.r = slices.Replace(s.r, i, j, x)
}

// Has reports whether a seed is in the set.
func (s *Ranges) Has(seed uint64) bool { return s.meets(span{seed, seed}) }

func (s *Ranges) meets(x span) bool {
	return slices.ContainsFunc(s.r, func(y span) bool { return x.from <= y.to && y.from <= x.to })
}

// Len is the number of seeds in the set.
func (s *Ranges) Len() (n uint64) {
	for _, x := range s.r {
		n += x.to - x.from + 1
	}
	return n
}

// First returns the lowest seeds of the set, n at most.
func (s *Ranges) First(n int) (seeds []uint64) {
	for _, x := range s.r {
		for seed := x.from; len(seeds) < n; seed++ {
			seeds = append(seeds, seed)
			if seed == x.to {
				break
			}
		}
	}
	return seeds
}

func (s Ranges) String() string {
	var b strings.Builder
	for i, x := range s.r {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(x.from, 10))
		if x.to != x.from {
			b.WriteByte('-')
			b.WriteString(strconv.FormatUint(x.to, 10))
		}
	}
	return b.String()
}

func (s Ranges) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

func (s *Ranges) UnmarshalText(b []byte) error {
	s.r = nil
	if len(b) == 0 {
		return nil
	}
	for part := range strings.SplitSeq(string(b), ",") {
		from, to, two := strings.Cut(part, "-")
		if !two {
			to = from
		}
		x, err := strconv.ParseUint(from, 10, 64)
		if err != nil {
			return err
		}
		y, err := strconv.ParseUint(to, 10, 64)
		if err != nil {
			return err
		}
		if y < x {
			return fmt.Errorf("seeds %q run backwards", part)
		}
		s.add(span{x, y})
	}
	return nil
}
