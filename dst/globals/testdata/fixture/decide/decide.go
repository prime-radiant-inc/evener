// Package decide declares variables whose names say what the tool must decide:
// "shared..." or "node...".
package decide

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"fixture.test/decide/lib"
)

type spec struct {
	name    string
	aliases []string
}

type cell struct{ n int }

func (c *cell) read() int { return c.n }
func (c *cell) grow()     { c.n++ }

type table map[string]int

func (t table) put(k string)     { t[k] = 1 }
func (t table) get(k string) int { return t[k] }

type keeper struct{ m map[string]int }

// Only read, however indirectly.
var (
	sharedTable    = map[string]int{"a": 1}
	sharedParam    = map[string]int{"a": 1}
	sharedReturned = map[string]int{"a": 1}
	sharedAlias    = map[string]int{"a": 1}
	sharedSpecs    = []spec{{"a", []string{"x"}}}
	sharedFuncs    = map[string]func(string) string{"up": strings.ToUpper}
	sharedCloned   = []string{"b", "a"}
	sharedAppended = []string{"b", "a"}
	sharedBuilt    = build("a", "b")
	sharedRegexps  = []*regexp.Regexp{regexp.MustCompile("a")}
	sharedPointer  = &cell{n: 1}
	sharedMethod   = table{"a": 1}
	sharedErr      = errors.New("shared")
	sharedWrapped  = fmt.Errorf("wrap: %w", sharedErr)
	sharedZero     int
	sharedSeam     = os.Getenv // a function, evaluated only when called
	sharedIfaces   = []any{1, "two"}
	sharedByInit   map[string]bool
	sharedUsesNode = func() int { return len(nodeAssigned) }
	sharedReplacer = strings.NewReplacer("a", "b")
	sharedWalked   = walked(3)
)

func init() {
	sharedByInit = map[string]bool{}
	for _, s := range sharedSpecs {
		sharedByInit[s.name] = true
	}
}

// Can carry state.
var (
	nodeAssigned   = map[string]int{}
	nodeIndexed    = map[string]int{}
	nodeParam      = map[string]int{}
	nodeDeep       = map[string]int{}
	nodeReturned   = map[string]int{}
	nodeNamed      = map[string]int{}
	nodeSecond     = map[string]int{}
	nodeAlias      = map[string]int{}
	nodeRange      = []spec{{"a", []string{"x"}}}
	nodeClosure    = map[string]int{}
	nodeAny        = map[string]int{}
	nodeTypeSwitch = map[string]int{}
	nodeStored     = map[string]int{}
	nodeVariadic   = []string{"b", "a"}
	nodeMethod     = table{}
	nodeSorted     = []string{"b", "a"}
	nodeSliced     [4]byte
	nodeSubslice   = []byte("abcd")
	nodeCopied     = []byte("abcd")
	nodePointer    = &cell{}
	nodeElement    = map[string]*cell{"a": {}}
	nodeDeferred   = map[string]int{"x": 1}
	nodeConverted  = map[string]int{}
	nodeExternal   = map[string]int{}
	nodeSent       = map[string]int{}
	nodeFuncValue  = map[string]int{}
	nodeEnv        = os.Getenv("HOME")
	nodeTime       = time.Now()
	nodeDerived    = len(nodeAssigned)
	nodeByCall     = readsNode()
	nodeStateful   = counter()
	nodeBound      = nodePointer.read
	nodeSwapped    = swapped()
	nodeOnce       sync.Once
	nodeInitImpure string
	nodeInitFunc   func() int
	nodeAddress    int
	nodeAppended   = make([]string, 1, 8)
	nodeFlag       bool
)

func init() {
	nodeInitImpure = os.Getenv("HOME")
	nodeInitFunc = counter()
}

func build(keys ...string) map[string]int {
	m := map[string]int{}
	for i, k := range keys {
		m[k] = i
	}
	return m
}

func walked(n int) string {
	out := ""
	var walk func(n int)
	walk = func(n int) {
		if n > 0 {
			out += "."
			walk(n - 1)
		}
	}
	walk(n)
	return out
}

func swapped() string {
	f := func() string { return "" }
	if nodeFlag {
		f = os.TempDir
	}
	return f()
}

func counter() func() int { n := 0; return func() int { n++; return n } }

func readsNode() int { return len(nodeIndexed) }

func read(m map[string]int) int     { return m["a"] + len(m) }
func write(m map[string]int)        { m["a"] = 1 }
func through(m map[string]int)      { inner := m; write(inner) }
func shared() map[string]int        { return sharedReturned }
func returned() map[string]int      { return nodeReturned }
func named() (m map[string]int)     { m = nodeNamed; return }
func two() (int, map[string]int)    { return 1, nodeSecond }
func reorder(s ...string)           { s[0], s[1] = s[1], s[0] }
func funcValue() map[string]int     { return nodeFuncValue }
func apply(f func() map[string]int) { f()["a"] = 1 }
func put(v any)                     { v.(map[string]int)["a"] = 1 }

// Touch uses every variable.
func Touch() {
	n := sharedTable["a"] + read(sharedParam) + shared()["a"] + sharedZero
	alias := sharedAlias
	for k, v := range alias {
		n += len(k) + v
	}
	for _, s := range sharedSpecs {
		n += len(s.name) + len(s.aliases[0])
	}
	sorted := slices.Clone(sharedCloned)
	sort.Strings(sorted)
	more := append([]string(nil), sharedAppended...)
	more[0] = sharedFuncs["up"]("a")
	n += sharedBuilt["a"] + len(sharedRegexps[0].String()) + sharedPointer.read() + sharedMethod.get("a")
	fmt.Fprint(discard{}, n, sharedErr, sharedWrapped, sharedSeam("HOME"), sharedIfaces[0], sharedByInit["a"], sharedUsesNode(), sharedReplacer.Replace("a"), sharedWalked)

	nodeAssigned = map[string]int{"a": 1}
	nodeIndexed["a"]++
	write(nodeParam)
	through(nodeDeep)
	returned()["a"] = 1
	named()["a"] = 1
	_, second := two()
	second["a"] = 1
	local := nodeAlias
	local["a"] = 1
	for _, s := range nodeRange {
		s.aliases[0] = "changed"
	}
	captured := nodeClosure
	func() { captured["a"] = 1 }()
	put(nodeAny)
	switch v := any(nodeTypeSwitch).(type) {
	case map[string]int:
		v["a"] = 1
	}
	k := keeper{m: nodeStored}
	k.m["a"] = 1
	reorder(nodeVariadic...)
	nodeMethod.put("a")
	sort.Strings(nodeSorted)
	view := nodeSliced[:]
	view[0] = 1
	sub := nodeSubslice[1:2]
	sub[0] = 'x'
	copy(nodeCopied, "zz")
	nodePointer.grow()
	nodeElement["a"].n++
	defer delete(nodeDeferred, "x")
	table(nodeConverted).put("a")
	lib.Write(nodeExternal)
	ch := make(chan map[string]int, 1)
	ch <- nodeSent
	(<-ch)["a"] = 1
	apply(funcValue)
	nodeOnce.Do(func() {})
	at := &nodeAddress
	*at = 1
	_ = append(nodeAppended, "spare capacity")
	nodeFlag = !nodeFlag
	fmt.Fprint(discard{}, nodeSwapped, nodeEnv, nodeTime, nodeDerived, nodeByCall, nodeStateful(), nodeBound(), nodeInitImpure, nodeInitFunc())
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
