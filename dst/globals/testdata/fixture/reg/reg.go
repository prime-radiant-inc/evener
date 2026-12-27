// Package reg is a registry that other packages fill from their initialisers.
package reg

import "sync"

var (
	mu    sync.Mutex
	names []string
)

// Add registers a name and fails on duplicates, as many registries do.
func Add(name string) int {
	mu.Lock()
	defer mu.Unlock()
	for _, n := range names {
		if n == name {
			panic("duplicate " + name)
		}
	}
	names = append(names, name)
	return len(names)
}

// Names returns the registered names in order.
func Names() []string { return append([]string(nil), names...) }
