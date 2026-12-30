package main

import (
	"os/exec"
	"strings"
	"testing"
)

// Every Go lane builds this binary first, and the lane planner runs web-unit
// for every package it links. An agent package among them would rebuild it in
// each lane, and run the web unit gate, on every agent change.
func TestGateBinaryLinksNoAgentPackage(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	const agentModule = "primeradiant.com/evener/agent"
	linked := false
	for pkg := range strings.FieldsSeq(string(out)) {
		linked = linked || pkg == "primeradiant.com/evener/cmd/evener-dev"
		if pkg == agentModule || strings.HasPrefix(pkg, agentModule+"/") {
			t.Errorf("the gate binary links %s", pkg)
		}
	}
	if !linked {
		t.Fatalf("go list -deps did not name the package this binary dispatches to:\n%s", out)
	}
}
