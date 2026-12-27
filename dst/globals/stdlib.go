package globals

import (
	"go/types"
)

// purePackages are standard packages whose functions depend only on their
// arguments, except for the names listed.
var purePackages = map[string]map[string]bool{
	"bytes":           nil,
	"cmp":             nil,
	"crypto/md5":      nil,
	"crypto/sha1":     nil,
	"crypto/sha256":   nil,
	"crypto/sha512":   nil,
	"embed":           nil,
	"encoding/base32": nil,
	"encoding/base64": nil,
	"encoding/binary": nil,
	"encoding/hex":    nil,
	"encoding/json":   nil,
	"errors":          nil,
	"fmt":             {"Print": true, "Printf": true, "Println": true, "Scan": true, "Scanf": true, "Scanln": true, "Fprint": true, "Fprintf": true, "Fprintln": true, "Fscan": true, "Fscanf": true, "Fscanln": true},
	"hash/crc32":      nil,
	"hash/fnv":        nil,
	"html":            nil,
	"html/template":   {"ParseFiles": true, "ParseGlob": true},
	"io/fs":           nil,
	"iter":            nil,
	"maps":            nil,
	"math":            nil,
	"math/bits":       nil,
	"net/netip":       nil,
	"net/url":         nil,
	"path":            nil,
	"path/filepath":   {"Abs": true, "EvalSymlinks": true, "Glob": true, "Walk": true, "WalkDir": true},
	"reflect":         nil,
	"regexp":          nil,
	"regexp/syntax":   nil,
	"slices":          nil,
	"sort":            nil,
	"strconv":         nil,
	"strings":         nil,
	"text/template":   {"ParseFiles": true, "ParseGlob": true},
	"time":            {"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true, "NewTimer": true, "NewTicker": true, "Tick": true, "LoadLocation": true, "Local": true},
	"unicode":         nil,
	"unicode/utf16":   nil,
	"unicode/utf8":    nil,
	"compress/gzip":   nil,
	"bufio":           nil,
	"net/textproto":   nil,
	"mime":            {"AddExtensionType": true, "ExtensionsByType": true, "TypeByExtension": true},
}

// pureFuncs are further functions with that property, outside pure packages.
var pureFuncs = map[string]bool{
	"io.ReadAll":                                 true,
	"io.ReadFull":                                true,
	"io.Copy":                                    true,
	"io.EOF":                                     true,
	"net/http.CanonicalHeaderKey":                true,
	"net/http.StatusText":                        true,
	"golang.org/x/mod/semver.Compare":            true,
	"golang.org/x/mod/semver.IsValid":            true,
	"go/token.IsIdentifier":                      true,
	"github.com/bmatcuk/doublestar/v4.Match":     true,
	"context.Background":                         true,
	"context.TODO":                               true,
	"github.com/BurntSushi/toml.Decode":          true,
	"github.com/BurntSushi/toml.Unmarshal":       true,
	"(github.com/BurntSushi/toml.MetaData).Keys": true,
}

func pureFunc(f *types.Func) bool {
	except, ok := purePackages[f.Pkg().Path()]
	if ok {
		// Methods share the exception list: (time.Time).Local reads the zone.
		return !except[f.Name()]
	}
	return pureFuncs[f.FullName()]
}

// pureVar reports whether reading a variable of an unscanned package gives the
// same constant in every process.
func pureVar(v *types.Var) bool {
	if types.Identical(v.Type(), types.Universe.Lookup("error").Type()) {
		return true
	}
	switch v.Pkg().Path() {
	case "encoding/base64", "encoding/base32", "encoding/binary", "unicode", "internal/poll":
		return true
	}
	return varID(v) == "time.UTC"
}

type argEffect uint8

const (
	argUnknown argEffect = iota
	argFresh             // the arguments are only read and the result does not refer to them
	argShallow           // the result is a new container with the same elements
	argAlias             // the arguments are only read but the result may refer to them
)

var readOnlyPackages = map[string]bool{
	"strings": true, "strconv": true, "unicode": true, "unicode/utf8": true, "path": true, "path/filepath": true,
	"math": true, "cmp": true, "html": true, "crypto/sha256": true, "crypto/sha1": true, "crypto/md5": true,
}

var readOnlyFuncs = map[string]argEffect{
	"errors.Is": argFresh, "errors.Join": argAlias, "errors.Unwrap": argAlias,
	"fmt.Sprint": argFresh, "fmt.Sprintf": argFresh, "fmt.Sprintln": argFresh, "fmt.Errorf": argAlias,
	"encoding/json.Marshal": argFresh, "encoding/json.MarshalIndent": argFresh, "encoding/json.Valid": argFresh,
	"encoding/hex.EncodeToString":                argFresh,
	"(*encoding/base64.Encoding).EncodeToString": argFresh,
	"reflect.DeepEqual":                          argFresh, "reflect.TypeOf": argFresh,
	"bytes.Equal": argFresh, "bytes.Contains": argFresh, "bytes.HasPrefix": argFresh, "bytes.HasSuffix": argFresh,
	"bytes.Index": argFresh, "bytes.IndexByte": argFresh, "bytes.Compare": argFresh, "bytes.Count": argFresh,
	"bytes.Clone": argFresh, "bytes.NewReader": argAlias, "bytes.TrimSpace": argAlias,
	"slices.Contains": argFresh, "slices.ContainsFunc": argShallow, "slices.Index": argFresh, "slices.IndexFunc": argShallow,
	"slices.Equal": argFresh, "slices.BinarySearch": argFresh, "slices.BinarySearchFunc": argShallow,
	"slices.Clone": argShallow, "slices.Sorted": argShallow, "slices.Concat": argShallow, "slices.Max": argShallow, "slices.Min": argShallow,
	"slices.Values": argShallow, "slices.All": argShallow, "slices.Backward": argShallow, "slices.IsSorted": argFresh,
	"slices.Compare": argFresh, "slices.Repeat": argShallow, "slices.SortedFunc": argShallow,
	"maps.Clone": argShallow, "maps.Keys": argFresh, "maps.Values": argShallow, "maps.All": argShallow, "maps.Equal": argFresh,
	"sort.SearchStrings": argFresh, "sort.SearchInts": argFresh, "sort.StringsAreSorted": argFresh,
	"sort.SliceIsSorted": argFresh,
}

func readOnlyFunc(f *types.Func) argEffect {
	if e, ok := readOnlyFuncs[f.FullName()]; ok {
		return e
	}
	if readOnlyPackages[f.Pkg().Path()] && f.Signature().Recv() == nil {
		return argFresh
	}
	return argUnknown
}

// watchedStd names standard-library state and services that belong to the
// operating system process. The tool reports every use outside the standard
// library; the simulator's kernel has to give each node its own.
var watchedStd = map[string]string{
	"os.Args":                       "argv",
	"os.Stdin":                      "standard files",
	"os.Stdout":                     "standard files",
	"os.Stderr":                     "standard files",
	"os.Setenv":                     "environment",
	"os.Unsetenv":                   "environment",
	"os.Clearenv":                   "environment",
	"os.Getenv":                     "environment",
	"os.LookupEnv":                  "environment",
	"os.Environ":                    "environment",
	"os.ExpandEnv":                  "environment",
	"os.Chdir":                      "working directory",
	"os.Getwd":                      "working directory",
	"path/filepath.Abs":             "working directory",
	"syscall.Umask":                 "umask",
	"golang.org/x/sys/unix.Umask":   "umask",
	"os.Getpid":                     "process identity",
	"os.Getppid":                    "process identity",
	"syscall.Getpid":                "process identity",
	"os.Exit":                       "process exit",
	"log.Fatal":                     "process exit",
	"log.Fatalf":                    "process exit",
	"syscall.Exec":                  "process replacement",
	"golang.org/x/sys/unix.Exec":    "process replacement",
	"syscall.Kill":                  "signals to real processes",
	"golang.org/x/sys/unix.Kill":    "signals to real processes",
	"os.StartProcess":               "child processes",
	"os.FindProcess":                "child processes",
	"os/exec.Command":               "child processes",
	"os/exec.CommandContext":        "child processes",
	"os/exec.LookPath":              "environment",
	"os/signal.Notify":              "signals",
	"os/signal.NotifyContext":       "signals",
	"os/signal.Stop":                "signals",
	"os/signal.Ignore":              "signals",
	"os/signal.Reset":               "signals",
	"runtime/debug.SetGCPercent":    "runtime settings",
	"runtime/debug.SetMemoryLimit":  "runtime settings",
	"runtime/debug.SetMaxThreads":   "runtime settings",
	"runtime/debug.SetPanicOnFault": "runtime settings",
	"runtime/debug.SetTraceback":    "runtime settings",
	"runtime/debug.SetCrashOutput":  "runtime settings",
	"runtime/debug.FreeOSMemory":    "runtime settings",
	"runtime/debug.ReadBuildInfo":   "build information",
	"runtime.GOMAXPROCS":            "runtime settings",
	"runtime.NumGoroutine":          "whole-process statistics",
	"runtime.ReadMemStats":          "whole-process statistics",
	"runtime.Stack":                 "whole-process statistics",
	"runtime.LockOSThread":          "threads",
	"runtime.SetFinalizer":          "finalizers",
	"runtime.AddCleanup":            "finalizers",
	"runtime/pprof.StartCPUProfile": "profiling",
	"math/rand.Seed":                "global random source",
	"math/rand.Int":                 "global random source",
	"math/rand.Intn":                "global random source",
	"math/rand.Int63n":              "global random source",
	"math/rand.Float64":             "global random source",
	"math/rand/v2.Int64N":           "global random source",
	"math/rand/v2.IntN":             "global random source",
	"math/rand/v2.N":                "global random source",
	"math/rand/v2.Float64":          "global random source",
	"crypto/rand.Reader":            "random source",
	"crypto/rand.Read":              "random source",
	"crypto/rand.Text":              "random source",
	"time.Local":                    "time zone",
	"flag.CommandLine":              "command-line flags",
	"flag.Parse":                    "command-line flags",
	"flag.String":                   "command-line flags",
	"flag.Bool":                     "command-line flags",
	"flag.Int":                      "command-line flags",
	"flag.Args":                     "command-line flags",
	"flag.Usage":                    "command-line flags",
	"net/http.DefaultClient":        "shared HTTP client",
	"net/http.DefaultTransport":     "shared HTTP connections",
	"net/http.DefaultServeMux":      "shared HTTP routes",
	"net/http.Get":                  "shared HTTP client",
	"net/http.Post":                 "shared HTTP client",
	"net/http.PostForm":             "shared HTTP client",
	"net/http.Head":                 "shared HTTP client",
	"net/http.Handle":               "shared HTTP routes",
	"net/http.HandleFunc":           "shared HTTP routes",
	"net/http.ProxyFromEnvironment": "environment, cached on first use",
	"net.DefaultResolver":           "resolver",
	"log/slog.Default":              "default logger",
	"log/slog.SetDefault":           "default logger",
	"log/slog.SetLogLoggerLevel":    "default logger",
	"log/slog.Debug":                "default logger",
	"log/slog.Info":                 "default logger",
	"log/slog.Warn":                 "default logger",
	"log/slog.Error":                "default logger",
	"log/slog.Log":                  "default logger",
	"log/slog.LogAttrs":             "default logger",
	"log/slog.With":                 "default logger",
	"log/slog.DebugContext":         "default logger",
	"log/slog.InfoContext":          "default logger",
	"log/slog.WarnContext":          "default logger",
	"log/slog.ErrorContext":         "default logger",
	"log.Print":                     "default logger",
	"log.Printf":                    "default logger",
	"log.Println":                   "default logger",
	"log.SetOutput":                 "default logger",
	"log.SetFlags":                  "default logger",
	"log.SetPrefix":                 "default logger",
	"log.Default":                   "default logger",
	"log.Writer":                    "default logger",
	"expvar.Publish":                "process-wide registry",
	"expvar.NewInt":                 "process-wide registry",
	"expvar.NewMap":                 "process-wide registry",
	"expvar.NewString":              "process-wide registry",
	"encoding/gob.Register":         "process-wide registry",
	"encoding/gob.RegisterName":     "process-wide registry",
	"database/sql.Register":         "process-wide registry",
	"mime.AddExtensionType":         "process-wide registry",
	"mime.TypeByExtension":          "registry read from system files on first use",
	"image.RegisterFormat":          "process-wide registry",
	"os/user.Current":               "cached on first use",
	"os.UserHomeDir":                "environment",
	"os.TempDir":                    "environment",
	"crypto/x509.SystemCertPool":    "cached on first use",
}
