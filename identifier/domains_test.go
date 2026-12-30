package identifier

import (
	"strings"
	"testing"
)

func TestGeneratedIDDomains(t *testing.T) {
	for _, dc := range domainCases() {
		t.Run(dc.name, func(t *testing.T) {
			got := dc.mint()
			if len(got) != len(dc.prefix)+22 || !strings.HasPrefix(got, dc.prefix) {
				t.Errorf("%q: %q", dc.name, got)
			}
			if err := dc.validate(got); err != nil {
				t.Errorf("%s: %v", dc.name, err)
			}
		})
	}
}

func TestGeneratedIDValidatorsRejectWrongDomain(t *testing.T) {
	for _, dc := range domainCases() {
		t.Run(dc.name, func(t *testing.T) {
			valid := dc.mint()
			for name, input := range map[string]string{
				"wrong prefix": "wrong_" + valid[len(dc.prefix):],
				"ULID":         dc.prefix + strings.Repeat("0", 26),
				"truncated":    valid[:len(valid)-1],
			} {
				t.Run(name, func(t *testing.T) {
					if err := dc.validate(input); err == nil {
						t.Fatalf("accepted %q", input)
					}
				})
			}
		})
	}
}

func TestGeneratedIDValidatorsRejectCrossDomain(t *testing.T) {
	job, err := NewJobID("02wMz5TxvEMoJEDTDGOTil")
	if err != nil {
		t.Fatal(err)
	}
	for name, validate := range map[string]func(string) error{
		"session": ValidateSessionID, "delegate": ValidateDelegateID, "watch": ValidateWatchID,
		"agent call": ValidateAgentCallID, "API attempt": ValidateAPIAttemptID,
		"synthetic call": ValidateSyntheticCallID,
	} {
		t.Run(name, func(t *testing.T) {
			if err := validate(job); err == nil {
				t.Fatalf("accepted cross-domain ID %q", job)
			}
		})
	}
}

func TestMustGeneratedIDDomains(t *testing.T) {
	for name, newID := range map[string]func() string{
		"session": MustNewSessionID, "installation": MustNewInstallationID,
		"delegate": MustNewDelegateID,
		"watch":    MustNewWatchID, "watch generation": MustNewWatchGeneration,
		"watch delivery": MustNewWatchDeliveryID, "agent call": MustNewAgentCallID,
		"API attempt": MustNewAPIAttemptID, "synthetic call": MustNewSyntheticCallID,
		"client mutation": MustNewClientMutationID, "terminal generation": MustNewTerminalGeneration,
		"turn": MustNewTurnID, "round": MustNewRoundID,
	} {
		t.Run(name, func(t *testing.T) {
			if got := newID(); got == "" {
				t.Fatal("returned empty ID")
			}
		})
	}
}

func TestAPIAttemptGeneratedIDsAreValidAndUnique(t *testing.T) {
	seen := make(map[string]struct{}, 1000)
	for range 1000 {
		id, err := NewAPIAttemptID()
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidateAPIAttemptID(id); err != nil {
			t.Fatalf("ValidateAPIAttemptID(%q): %v", id, err)
		}
		if _, exists := seen[id]; exists {
			t.Fatalf("duplicate API attempt ID %q", id)
		}
		seen[id] = struct{}{}
	}
}
