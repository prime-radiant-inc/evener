package doctor

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpprofile"
)

// HarnessProfileReport is one ACP profile's launch readiness beside its latest
// recorded failure. Launchable is Installed and not LaunchBlocked, the same
// admission facts a launch checks. RecordError holds the read error when the
// record exists but cannot be loaded, so one damaged record never hides the
// other profiles. ShellDiffers is true when this process resolves the
// connector, the agent, or PATH differently than the recorded failure did.
type HarnessProfileReport struct {
	ID           string
	Registered   bool
	Launchable   bool
	Resolution   acpdiag.Resolution
	LastFailure  *acpdiag.Diagnostic
	RecordError  string
	ShellDiffers bool
}

// HarnessReport is every ACP profile the registry knows under Root.
type HarnessReport struct {
	Root     string
	Profiles []HarnessProfileReport
}

// Harnesses reports each profile under the host state root, or only the
// profile named by filter when it is non-empty. It reads the registry and the
// failure records and changes nothing.
func Harnesses(root, filter string) (HarnessReport, error) {
	entries, err := acpprofile.Inventory(root)
	if err != nil {
		return HarnessReport{}, err
	}
	report := HarnessReport{Root: root}
	for _, entry := range entries {
		if filter != "" && entry.ID != filter {
			continue
		}
		report.Profiles = append(report.Profiles, harnessProfile(root, entry))
	}
	if filter != "" && len(report.Profiles) == 0 {
		return HarnessReport{}, fmt.Errorf("no ACP profile %q", filter)
	}
	return report, nil
}

func harnessProfile(root string, entry acpprofile.InventoryEntry) HarnessProfileReport {
	p := HarnessProfileReport{
		ID:         entry.ID,
		Registered: entry.Registered,
		Launchable: entry.Installed && !entry.LaunchBlocked,
		Resolution: acpdiag.ResolutionFrom(root, entry),
	}
	failure, found, err := acpdiag.Load(root, entry.ID)
	switch {
	case err != nil:
		p.RecordError = err.Error()
	case found:
		p.LastFailure = &failure
		p.ShellDiffers = p.Resolution.Connector != failure.Resolution.Connector ||
			p.Resolution.AgentPath != failure.Resolution.AgentPath ||
			os.Getenv("PATH") != failure.PATH
	}
	return p
}

// Summary returns the report without any profile's Detail tier, for surfaces
// that must not carry harness output, PATH, account or env names.
func (r HarnessReport) Summary() HarnessReport {
	r.Profiles = slices.Clone(r.Profiles)
	for i, p := range r.Profiles {
		if p.LastFailure != nil {
			summary := p.LastFailure.Summary()
			r.Profiles[i].LastFailure = &summary
		}
	}
	return r
}

// AllLaunchable reports whether every registered profile can launch.
func (r HarnessReport) AllLaunchable() bool {
	return !slices.ContainsFunc(r.Profiles, func(p HarnessProfileReport) bool {
		return p.Registered && !p.Launchable
	})
}

// RenderHarnesses writes the report for a person reading the CLI. An agent
// should use --json and read the structs.
func RenderHarnesses(r HarnessReport, tier acpdiag.Tier) string {
	var b strings.Builder
	fmt.Fprintf(&b, "state root: %s\n", r.Root)
	for _, p := range r.Profiles {
		b.WriteString("\n")
		status := "not registered"
		switch {
		case p.Registered && p.Launchable:
			status = "registered, launchable"
		case p.Registered:
			status = "registered, not launchable"
		}
		fmt.Fprintf(&b, "%s: %s\n", p.ID, status)
		if p.RecordError != "" {
			fmt.Fprintf(&b, "  failure record unreadable: %s\n", p.RecordError)
		}
		if p.LastFailure == nil {
			continue
		}
		if p.ShellDiffers {
			b.WriteString("  this shell resolves the harness differently than the recorded failure did\n")
		}
		b.WriteString("  latest failure: ")
		b.WriteString(strings.ReplaceAll(strings.TrimSuffix(acpdiag.Render(*p.LastFailure, tier), "\n"), "\n", "\n  "))
		b.WriteString("\n")
	}
	return b.String()
}
