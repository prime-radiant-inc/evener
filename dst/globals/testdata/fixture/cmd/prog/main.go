// Command prog prints snapshots of its package-level variables as they pass
// through the lives of several nodes.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"fixture.test/decide"
	"fixture.test/forms"
)

// inNode runs f in a node; fresh starts the node's program image first. The
// test's driver replaces it, because an ordinary build has no nodes.
var inNode = func(node int, fresh bool, f func()) { f() }

func main() {
	decide.Touch()
	out := map[string]map[string]string{}
	take := func(name string) { out[name] = forms.Snapshot() }
	take("start")
	if os.Getenv("FIXTURE_MODE") == "plain" {
		forms.Mutate()
		take("mutated")
	} else {
		done := make(chan struct{})
		inNode(1, true, func() {
			take("node 1 start")
			go func() { // goroutines belong to the node that starts them
				forms.Mutate()
				take("node 1 mutated")
				close(done)
			}()
			<-done
		})
		inNode(2, true, func() { take("node 2 start") })
		inNode(1, false, func() { take("node 1 later") })
		inNode(1, true, func() { take("node 1 restarted") })
		take("node 0 later")
	}
	data, err := json.Marshal(out)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(string(data))
}
