package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/launchconfig"
)

// projectMCPApproval is the approval check for a session this process starts.
// trustAll is --trust-project-mcp: it accepts the file without recording
// anything.
func projectMCPApproval(trustAll bool) mcpconfig.ProjectApproval {
	if trustAll {
		return func(string, []byte) bool { return true }
	}
	return launchconfig.ApprovedProjectMCP(delegateLaunchConfigRoot())
}

// skippedLaunchConfigWarnings says when a hub-started session is running without
// the project's launch settings because nobody approved them. A session started
// by hand never uses those files, so it has nothing to report.
func skippedLaunchConfigWarnings(workingDir string) []events.WarningData {
	root, hubStarted := envvars.EVENERLaunchConfigRoot.LookupEnv()
	if !hubStarted || root == "" {
		return nil
	}
	var warnings []events.WarningData
	for _, path := range launchconfig.UnapprovedLaunchFiles(root, workingDir) {
		warnings = append(warnings, events.WarningData{
			Source:  string(diagnostic.SourceEvener),
			Title:   "Project settings not applied",
			Message: "This session started without the settings in " + path + " because that version isn't approved. Review it in the project's settings.",
		})
	}
	return warnings
}

// runMCPTrust shows the project's MCP config file that awaits approval, with its
// hash. Given that hash it approves the file, so what is approved is what was shown.
func runMCPTrust(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp trust", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "", "project directory (default: the current directory)")
	approve := fs.String("approve", "", "approve the file if its content still has this `hash`")
	fs.Usage = func() {
		printMCPFlagUsage(stderr, fs,
			"evener mcp trust [--dir directory] [--approve hash]",
			"Show this project's .evener/mcp.json, or a file in the project that its launch\n"+
				"settings name, whichever needs approval. With --approve, let sessions start its\n"+
				"servers. Each server is a command that runs with your access. If the file changes,\n"+
				"it needs approving again.")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return unexpectedArguments(fs)
	}
	if err := validateLaunchConfigRoot(); err != nil {
		return err
	}
	target, err := (&mcpCommonOptions{dir: *dir}).workingDir()
	if err != nil {
		return err
	}
	root := delegateLaunchConfigRoot()
	status, err := launchconfig.MCPStatus(root, target)
	if err != nil {
		return err
	}
	switch status.Trust {
	case launchconfig.TrustAbsent:
		return errors.New("no MCP config file in this project")
	case launchconfig.TrustTrusted:
		_, _ = fmt.Fprintf(stdout, "%s is already approved.\n", status.Path)
		return nil
	}
	if *approve == "" {
		dirFlag := ""
		if *dir != "" {
			dirFlag = " --dir " + shellquote.Literal(target)
		}
		_, _ = fmt.Fprintf(stdout, "%s:\n\n%s\n\nNot approved. If you trust these servers, run:\n\n  evener mcp trust%s --approve %s\n", status.Path, status.Preview, dirFlag, status.Hash)
		return nil
	}
	if err := launchconfig.ApproveMCP(root, target, *approve, time.Now()); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Approved %s.\n", status.Path)
	if launchconfig.MCPAwaitsApproval(root, target) {
		_, _ = fmt.Fprintln(stdout, "Another file needs approval. Run `evener mcp trust` again to review it.")
	}
	return nil
}
