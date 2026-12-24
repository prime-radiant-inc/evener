// Package globals gives every simulated process ("node") its own copy of the
// package-level variables of the programs it runs.
//
// The simulator runs many real Evener processes inside one operating system
// process. Go gives them one shared copy of every package-level variable, so a
// restarted node would still see the memory of its previous life, and two nodes
// would see each other's. [Rewrite] produces a `go build -overlay` map in which
// every variable that can carry state lives in a struct that belongs to the
// current node, and in which a node start runs the package initialisers again,
// exactly as a fresh process would.
//
// # The rewritten form
//
// In a package with per-node variables,
//
//	var cache = map[string]int{}
//	func get(k string) int { return cache[k] }
//
// becomes, on the same source lines,
//
//	func simInit_cache() { SimG().cache = map[string]int{} }
//	func get(k string) int { return SimG().cache[k] }
//
// and one generated file declares the struct, the accessor SimG, the package's
// simInitGlobals and a real init that initialises node 0 and registers the
// package with simglobals, a generated standard-library package. Other packages
// reach an exported variable as pkg.SimG().Name. The edits never add or remove
// a line, so stack traces keep naming the original file and line.
//
// The kernel calls simglobals.InitAll on the first goroutine of a new process,
// before anything else runs there, and simglobals.Drop once none of its
// goroutines can run again. The current node comes from simrt.Node.
//
// # The decision
//
// A variable stays shared only when the analysis proves that it cannot carry
// state from one process to another; see classify.go. Everything else is
// per-node. Every decision is in the [Report], with its reason.
//
// The standard library and the dependencies are too large, and too dynamic, for
// that rule: it would copy big tables at every process start. There, only the
// variables that [LibraryVars] names, and those initialised from them, are
// per-node. The go command accepts no overlay for the module cache, so a
// changed dependency is built from a directory of its own: the overlay holds
// its files, and a go.work with a replace directive for it.
package globals
