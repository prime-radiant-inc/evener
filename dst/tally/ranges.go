package tally

import (
	"errors"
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

// Len is the number of seeds in the set.
func (s *Ranges) Len() (n uint64) {
	for _, x := range s.r {
		n += x.to - x.from + 1
	}
	return n
}

// Span returns n seeds from the first on.
func Span(first, n uint64) (s Ranges) {
	if n > 0 {
		s.add(span{first, first + n - 1})
	}
	return s
}

// At returns the seed that i others of the set are lower than.
func (s *Ranges) At(i uint64) uint64 {
	for _, x := range s.r {
		if n := x.to - x.from + 1; i >= n {
			i -= n
			continue
		}
		return x.from + i
	}
	panic("the set has not that many seeds")
}

// Shard returns the i-th of n parts of the set. Their sizes differ by one at most.
func (s *Ranges) Shard(i, n uint64) (part Ranges) {
	all := s.Len()
	first := func(i uint64) uint64 { return all/n*i + min(i, all%n) } // all*i does not fit for very many
	from, to := first(i-1), first(i)                                  // the seeds from .. to-1 of the set
	at := uint64(0)
	for _, x := range s.r {
		size := x.to - x.from + 1
		if a, b := max(from, at), min(to, at+size); a < b {
			part.add(span{x.from + a - at, x.from + b - at - 1})
		}
		at += size
	}
	return part
}

// Without returns the seeds that are not in o.
func (s *Ranges) Without(o Ranges) (rest Ranges) {
	for _, x := range s.r {
		left := true
		for _, y := range o.r {
			if y.to < x.from || y.from > x.to {
				continue
			}
			if y.from > x.from {
				rest.add(span{x.from, y.from - 1})
			}
			if left = y.to < x.to; !left {
				break
			}
			x.from = y.to + 1
		}
		if left {
			rest.add(x)
		}
	}
	return rest
}

// Has reports whether a seed is in the set.
func (s *Ranges) Has(seed uint64) bool {
	return slices.ContainsFunc(s.r, func(x span) bool { return x.from <= seed && seed <= x.to })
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
	if s.Len() == 0 {
		return errors.New("there is one seed too many to count them")
	}
	return nil
}
