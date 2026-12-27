package doctor

import (
	"context"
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
// connector, the command, the agent, or PATH differently than the recorded
// failure did.
type HarnessProfileReport struct {
	ID            string              `json:"id"`
	Registered    bool                `json:"registered"`
	Launchable    bool                `json:"launchable"`
	MCPMode       string              `json:"mcp_mode,omitempty"`
	FullModeError string              `json:"full_mode_error,omitempty"`
	Resolution    acpdiag.Resolution  `json:"resolution"`
	LastFailure   *acpdiag.Diagnostic `json:"last_failure,omitempty"`
	RecordError   string              `json:"record_error,omitempty"`
	ShellDiffers  bool                `json:"shell_differs"`
}

// HarnessReport is every ACP profile the registry knows under Root.
type HarnessReport struct {
	Root     string                 `json:"root"`
	Profiles []HarnessProfileReport `json:"profiles"`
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
		MCPMode:    entry.MCPMode,
		Resolution: acpdiag.ResolutionFrom(entry),
	}
	if p.Launchable && entry.MCPMode == acpprofile.MCPModeFull && (entry.ID == "pi" || entry.Agent == "pi") {
		if profile, lookupErr := acpprofile.Lookup(root, entry.ID); lookupErr == nil {
			env := profile.Environment(os.Environ())
			piBin, binErr := acpprofile.ResolvePiExecutable(env, profile, "")
			if binErr != nil {
				p.FullModeError = binErr.Error()
				p.Launchable = false
			} else if err := acpprofile.CheckPiFullModeVersion(context.Background(), piBin, env); err != nil {
				p.FullModeError = err.Error()
				p.Launchable = false
			}
		}
	}
	failure, found, err := acpdiag.Load(root, entry.ID)
	switch {
	case err != nil:
		p.RecordError = err.Error()
	case found:
		p.LastFailure = &failure
		historicalCommand := failure.Resolution.Command
		agentPathUnknown := false
		if failure.Resolution.Source == "manual" && historicalCommand == "" {
			// Saved manual failures before ConfiguredCommand stored the command
			// in AgentPath with no Command; treat that as the historical command
			// and leave the historical agent path unknown.
			historicalCommand = failure.Resolution.AgentPath
			agentPathUnknown = true
		}
		p.ShellDiffers = p.Resolution.Connector != failure.Resolution.Connector ||
			(!agentPathUnknown && p.Resolution.AgentPath != failure.Resolution.AgentPath) ||
			p.Resolution.Command != historicalCommand ||
			launchPath() != failure.PATH
	}
	return p
}

// launchPath is the PATH this process's environment gives a harness: the
// recorded PATH went through the same normalization.
func launchPath() string {
	path, _ := acpdiag.LookupEnv((acpprofile.Profile{}).Environment(os.Environ()), "PATH")
	return path
}

// Summary limits each saved failure to its Summary fields. It retains the
// current inventory and Full mode checks, including version probe errors.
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

// RenderHarnesses writes the report for a person reading the CLI, showing
// what r holds. An agent should use --json and read the structs.
func RenderHarnesses(r HarnessReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "state root: %s\n", r.Root)
	recorded := false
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
		if p.MCPMode == acpprofile.MCPModeFull {
			fmt.Fprintf(&b, "  %-10s %s\n", "MCP mode", p.MCPMode)
		}
		if p.FullModeError != "" {
			fmt.Fprintf(&b, "  %-10s %s\n", "Full mode", p.FullModeError)
		}
		writeResolution(&b, p.Resolution)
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
		b.WriteString(strings.ReplaceAll(strings.TrimSuffix(acpdiag.Render(*p.LastFailure), "\n"), "\n", "\n  "))
		b.WriteString("\n")
		recorded = true
	}
	if !recorded {
		fmt.Fprintf(&b, "\nno records at %s\n", r.Root)
	}
	return b.String()
}

// writeResolution lists what Evener resolves for the profile now, so a
// profile that cannot launch says which program is missing and where else a
// copy sits.
func writeResolution(b *strings.Builder, r acpdiag.Resolution) {
	line := func(label, value string) {
		if value != "" {
			fmt.Fprintf(b, "  %-10s %s\n", label, value)
		}
	}
	line("Reg. error", r.RegistryError)
	line("Registry", r.RegistryPath)
	line("Connector", r.Connector)
	line("Agent", r.AgentPath)
	line("Command", r.Command)
	if r.Missing != nil {
		line("Missing", r.Missing.Program)
		line("Install", r.Missing.Install)
	}
	for _, c := range r.Shadowed {
		line("Shadowed", fmt.Sprintf("%s (%s)", c.Path, c.State))
	}
	line("Node", r.Node)
}
