package acpdiag

import (
	"fmt"
	"strings"
	"time"

	"primeradiant.com/evener/internal/acpprofile"
)

// Render writes a readable block for whatever d holds. A summary surface
// renders d.Summary(), which holds no harness output (peer error, stderr),
// Evener error text (the registry error included), PATH, account or env names.
func Render(d Diagnostic) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s\n", Headline(d), d.NextStep)
	r := d.Resolution
	line := func(label, value string) {
		if value != "" {
			fmt.Fprintf(&b, "  %-10s %s\n", label, value)
		}
	}
	line("Reg. error", r.RegistryError)
	line("Source", r.Source)
	line("Registry", r.RegistryPath)
	connector := r.Connector
	if connector != "" && r.ConnectorVersion != "" {
		connector += " (pinned " + r.ConnectorVersion + ")"
	} else if connector == "" && r.ConnectorVersion != "" {
		connector = "none (pinned " + r.ConnectorVersion + ")"
	}
	line("Connector", connector)
	if r.LaunchBlocked {
		line("Blocked", "connector publication blocks launch")
	}
	agent := r.AgentPath
	if agent != "" && r.AgentRealPath != "" && r.AgentRealPath != agent {
		agent += " -> " + r.AgentRealPath
	}
	if agent != "" && d.AgentVersion != "" {
		agent += " " + d.AgentVersion
	}
	line("Agent", agent)
	line("Command", r.Command)
	for _, c := range r.Shadowed {
		line("Shadowed", fmt.Sprintf("%s (%s)", c.Path, c.State))
	}
	line("Node", r.Node)
	if d.InitializeName != "" {
		line("Speaks ACP", strings.TrimSpace(d.InitializeName+" "+d.InitializeVersion))
	}
	line("Launcher", string(d.Launcher))
	line("Directory", d.WorkingDir)
	if !d.Time.IsZero() {
		line("Time", d.Time.Format(time.RFC3339))
	}
	line("Error", d.Error)
	line("PATH", d.PATH)
	line("Account", d.Account)
	for _, e := range d.DeclaredEnv {
		state := "unset"
		if e.Set {
			state = "set"
		}
		line("Env", e.Name+" "+state)
	}
	if d.Peer != nil {
		line("Peer error", fmt.Sprintf("code %d: %s", d.Peer.Code, d.Peer.Message))
		if len(d.Peer.Data) > 0 {
			line("Peer data", string(d.Peer.Data))
		}
	}
	if d.Stderr != "" {
		fmt.Fprintf(&b, "  Harness output:\n%s\n", indent(d.Stderr, "    "))
	}
	return b.String()
}

// Headline is the line Render leads with: the failure class with its step,
// elapsed time and exit.
func Headline(d Diagnostic) string {
	text := strings.ReplaceAll(string(d.Class), "_", " ")
	if text == "" {
		text = "launch failed"
	}
	text = strings.ToUpper(text[:1]) + text[1:]
	if d.Step != "" {
		text += " at " + d.Step
	}
	// Elapsed time under the 10 ms rounding resolution is left out rather than shown as "0s".
	if elapsed := (time.Duration(d.ElapsedMS) * time.Millisecond).Round(10 * time.Millisecond); elapsed > 0 {
		text += " after " + elapsed.String()
	}
	// A spawn failure has no process, so its confirmed teardown holds no exit.
	switch {
	case d.Step == stepSpawn:
	case d.Exit.ByEvener:
		text += "; Evener stopped the harness"
	case d.Exit.Confirmed && d.Exit.Signal != "":
		text += "; harness killed by " + d.Exit.Signal
	case d.Exit.Confirmed:
		text += fmt.Sprintf("; harness exited with code %d", d.Exit.Code)
	}
	return text
}

// NextStep tells the operator what to do about d's class.
func NextStep(d Diagnostic) string {
	r := d.Resolution
	id := "<id>"
	if acpprofile.ValidID(d.ID) {
		id = d.ID
	}
	doctor := "evener doctor harnesses --harness " + id
	check := "evener harness check " + id + " or " + doctor
	switch d.Class {
	case ClassSandboxRefused:
		return "this host or project requires Evener's sandbox for launches, and an ACP harness cannot run under it; change the host's or project's launch configuration to allow external harnesses, or use a native session"
	case ClassRegistryUnreadable:
		return "fix the harness registry file on the host (" + doctor + " shows the registry error), then check the harness again"
	case ClassNotEnabled:
		return "enable the harness in Settings, External harnesses"
	case ClassProgramMissing:
		if r.Missing == nil {
			return "install the missing program on the host"
		}
		step := "install " + r.Missing.Program
		if r.Missing.Install != "" {
			step += " (" + r.Missing.Install + ")"
		}
		return step + "; the hub resolves programs on its service's PATH, which can differ from your shell's"
	case ClassConnectorUnavailable:
		return "use the connector action in Settings, External harnesses (Install connector, Repair, or Remove)"
	case ClassSpawnFailed:
		return "check that the harness command exists and is executable on the host"
	case ClassLoginRequired:
		return "sign in to the harness on the host that runs it"
	case ClassProtocolMismatch:
		return "update the harness or its connector to a version that speaks a supported ACP protocol"
	case ClassHarnessError:
		return "run " + check + " on the host for the harness's own error"
	case ClassTimedOut:
		return "the harness did not answer in time; check its output and the host's load, then retry"
	case ClassExited:
		return "the harness exited on its own; run " + check + " on the host for its output"
	}
	return "run " + check + " on the host for the full error, then retry"
}

func indent(text, prefix string) string {
	return prefix + strings.ReplaceAll(strings.TrimRight(text, "\n"), "\n", "\n"+prefix)
}

// stepSpawn is the launch step recorded when the harness process could not be
// started. It matches acpclient.StepSpawn, which acplaunch's tests pin.
const stepSpawn = "spawn"
