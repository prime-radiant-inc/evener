// Package forms holds package-level variables in every syntactic position.
package forms

import (
	"embed"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"fixture.test/other"
	"fixture.test/reg"
)

var counter = 40 + 2 // a trailing comment

var a, b = pair("a")
var c, d = 3, "d"
var _, onlySecond = pair("second")
var found, ok = lookup["k"]
var typedA, typedB int64 = 7, 8

// Declared before what it is computed from.
var total = sum(parts)
var parts = []int{1, 2, 3}

var (
	// Shared between the per-node declarations around it.
	digits = regexp.MustCompile(`\d+`)

	grouped = map[string][]int{
		"one": {1},
		"two": {1, 2},
	} // after a multi-line value

	inline, second = "i", 2
	fallback       fmt.Stringer // the only use of a type's package
	lookup         = map[string]string{"k": "v"}

	multiLineType struct {
		mu   sync.Mutex
		n    int
		tags []string
	}
	callSite = where()
)

//go:embed data/hello.txt
var hello string

//go:embed data/hello.txt
var helloBytes []byte

//go:embed data
var files embed.FS

var (
	arr    [4]int
	pool   = sync.Pool{New: func() any { return new(int) }}
	once   sync.Once
	onced  int
	hits   atomic.Int64
	seen   sync.Map
	lazy   = sync.OnceValue(func() int { counter++; return counter })
	events = make(chan int, 4)
	clock  = func() string { return "real" }
	boxed  Box[int]
	iface  any = &boxed
	errOne     = errors.New("one")
	args       = strings.Join(os.Args[1:], ",")
	argc       = func() int { return len(os.Args) }
)

const arrLen = len(arr)

var sized [len(other.Sizes) + arrLen]byte

var _ = reg.Add("forms")
var _ fmt.Stringer = (*Box[int])(nil)

// Box is a generic type.
type Box[T any] struct{ V T }

func (b *Box[T]) Set(v T)        { b.V = v }
func (b *Box[T]) String() string { return fmt.Sprint(b.V) }

type holder struct{ counter int }

func pair(s string) (string, int) { return s + "!", len(s) }

func sum(xs []int) (n int) {
	for _, x := range xs {
		n += x
	}
	return n
}

func where() string {
	_, file, line, _ := runtime.Caller(1)
	return fmt.Sprintf("%s:%d", file[strings.LastIndex(file, "/")+1:], line)
}

func bump[T any](v T) T {
	counter++
	return v
}

func init() {
	reverse = map[string]string{}
	for k, v := range lookup {
		reverse[v] = k
	}
}

var reverse map[string]string

var vowels map[rune]bool // filled by init and then only read

func init() {
	vowels = map[rune]bool{}
	for _, r := range "aeiou" {
		vowels[r] = true
	}
}

// Mutate changes every variable in every way the language offers.
func Mutate() {
	counter++
	counter += 2
	p := &counter
	*p *= 2
	a, b = "A", b+1
	c, d = 30, d+d
	onlySecond--
	found, ok = "", false
	typedA, typedB = typedB, typedA
	total = -total
	parts[0] = 100
	parts = append(parts, 4)
	grouped["one"][0] = 11
	delete(grouped, "two")
	inline += "!"
	second <<= 3
	fallback = &boxed
	lookup["new"] = "value"
	multiLineType.mu.Lock()
	multiLineType.n++
	multiLineType.tags = append(multiLineType.tags, "t")
	multiLineType.mu.Unlock()
	copy(helloBytes, "J")
	for arr[0] = range 3 {
	}
	for arr[1], arr[2] = range []int{5, 6} {
	}
	*pool.Get().(*int) = 5
	once.Do(func() { onced = counter })
	defer hits.Add(1)
	seen.Store("k", counter)
	_ = lazy()
	select {
	case events <- 1:
	default:
	}
	clock = func() string { return "fake" }
	boxed.Set(5)
	bump("generic")
	iface.(*Box[int]).V++
	if counter := 1; counter > 0 { // shadows the package variable
		counter++
		h := holder{counter: counter}
		h.counter++
	}
	func(counter int) { counter++ }(0)
	sized[0] = 1
	reverse["r"] = "R"

	other.Count += 5
	other.Hidden.Bump()
	other.Hidden.N *= 10
	other.Sizes[0], other.Sizes[1] = 1, 2
	other.Table["b"] = 2
	other.Handler = func(s string) string { return s }
	other.Leak()[0] = 77
	reg.Add("late")

	os.Args = append(os.Args, "extra")
	log.SetPrefix("changed ")
	slog.SetDefault(slog.New(slog.DiscardHandler))
	mutateTagged()
}

// Snapshot renders every variable.
func Snapshot() map[string]string {
	s := map[string]string{}
	put := func(name string, v any) { s[name] = fmt.Sprintf("%v", v) }
	put("counter", counter)
	put("a", a)
	put("b", b)
	put("c", c)
	put("d", d)
	put("onlySecond", onlySecond)
	put("found", found)
	put("ok", ok)
	put("typed", [...]int64{typedA, typedB})
	put("total", total)
	put("parts", parts)
	put("digits", digits.FindString("ab12"))
	put("grouped", grouped)
	put("inline", inline)
	put("second", second)
	put("fallback", fallback)
	put("lookup", lookup)
	put("multiLineType", multiLineType.n+len(multiLineType.tags))
	put("callSite", callSite)
	put("hello", hello)
	put("helloBytes", string(helloBytes))
	b, err := files.ReadFile("data/hello.txt")
	put("files", string(b)+fmt.Sprint(err))
	put("arr", arr)
	put("onced", onced)
	put("hits", hits.Load())
	v, loaded := seen.Load("k")
	put("seen", fmt.Sprint(v, loaded))
	put("events", len(events))
	put("clock", clock())
	put("boxed", boxed.V)
	put("iface", iface.(*Box[int]).V)
	put("aliased", iface.(*Box[int]) == &boxed)
	put("errOne", errors.Is(errOne, errOne))
	put("args", args)
	put("argc", argc())
	put("sized", sized)
	put("reverse", reverse)
	keys := make([]string, 0, len(vowels))
	for r := range vowels {
		keys = append(keys, string(r))
	}
	sort.Strings(keys)
	put("vowels", keys)
	put("other.Count", other.Count)
	put("other.Hidden", other.Hidden)
	put("other.Sizes", other.Sizes)
	put("other.Table", other.Table)
	put("other.Names", other.Names)
	put("other.Handler", other.Handler("h"))
	put("other.Leak", other.Leak())
	put("reg.Names", reg.Names())
	put("log.Prefix", log.Prefix())
	put("slog", slog.Default().Enabled(nil, slog.LevelError))
	put("panicLine", panicLine())
	snapshotTagged(put)
	return s
}

func panicLine() (at string) {
	defer func() {
		if recover() == nil {
			at = "no panic"
			return
		}
		pc := make([]uintptr, 20)
		frames := runtime.CallersFrames(pc[:runtime.Callers(1, pc)])
		for {
			f, more := frames.Next()
			if strings.HasSuffix(f.Function, "forms.panicLine") {
				at = fmt.Sprint(f.Line)
			}
			if !more {
				return
			}
		}
	}()
	return fmt.Sprint(grouped["one"][len(grouped)+100])
}
