package delegatestore

import (
	"errors"
	"fmt"
	"strings"
)

// RestoreFrozenSkillBodies validates the descriptor's frozen skill names and
// bodies and returns the saved bodies in their own slice, leaving saved bytes
// unchanged.
func (d Descriptor) RestoreFrozenSkillBodies() ([]string, error) {
	if len(d.FrozenSkillNames) == 0 {
		if len(d.FrozenSkillBodies) != 0 {
			return nil, errors.New("restore frozen skills: descriptor has skill bodies without skill names")
		}
		return nil, nil
	}
	if len(d.FrozenSkillBodies) == 0 {
		return nil, errors.New("restore frozen skills: descriptor missing frozen skill bodies")
	}
	if len(d.FrozenSkillBodies) != len(d.FrozenSkillNames) {
		return nil, fmt.Errorf("restore frozen skills: descriptor has %d skill bodies for %d skill names", len(d.FrozenSkillBodies), len(d.FrozenSkillNames))
	}
	bodies := make([]string, 0, len(d.FrozenSkillBodies))
	for i, body := range d.FrozenSkillBodies {
		if strings.TrimSpace(body) == "" {
			return nil, fmt.Errorf("restore frozen skill %q: skill body unavailable", d.FrozenSkillNames[i])
		}
		bodies = append(bodies, body)
	}
	return bodies, nil
}
