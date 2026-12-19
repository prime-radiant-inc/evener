package hub

import (
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpprofile"
)

// harnessCandidatesWire converts the copies of a program that are not the one
// launched. An empty input yields nil so the field stays off the wire.
func harnessCandidatesWire(cs []acpprofile.Candidate) []appwire.HarnessCandidate {
	if len(cs) == 0 {
		return nil
	}
	out := make([]appwire.HarnessCandidate, len(cs))
	for i, c := range cs {
		out[i] = appwire.HarnessCandidate{Program: c.Program, Path: c.Path, State: string(c.State)}
	}
	return out
}
