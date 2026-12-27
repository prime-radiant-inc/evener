// Package other declares variables that package forms uses from outside.
package other

import "fixture.test/reg"

type hidden struct{ N int }

func (h *hidden) Bump() int { h.N++; return h.N }

var (
	Count   int
	Hidden  = hidden{N: 1}
	Sizes   [3]int
	Table   = map[string]int{"a": 1}
	Names   = []string{"x", "y"} // only read
	Handler = func(s string) string { return "<" + s + ">" }

	_ = reg.Add("other")
)

func init() { Sizes[2] = 9 }

// Leak hands out memory that a caller changes.
func Leak() []int { return leaked }

var leaked = []int{1, 2, 3}
