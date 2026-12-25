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

// runMCPTrust shows the project's MCP config files that await approval, each with
// its hash. Given a hash it approves that file, so what is approved is what was shown.
func runMCPTrust(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp trust", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "", "project directory (default: the current directory)")
	approve := fs.String("approve", "", "approve the file if its content still has this `hash`")
	fs.Usage = func() {
		printMCPFlagUsage(stderr, fs,
			"evener mcp trust [--dir directory] [--approve hash]",
			"Show this project's MCP config files that need approval: .evener/mcp.json, and any\n"+
				"file in the project that its launch settings name. With --approve, let sessions\n"+
				"start that file's servers. Each server is a command that runs with your access. If\n"+
				"the file changes, it needs approving again.")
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
	statuses, readErr := launchconfig.MCPStatuses(root, target)
	if *approve != "" {
		if err := launchconfig.ApproveMCP(root, target, *approve, time.Now()); err != nil {
			return err
		}
		for _, status := range statuses {
			if status.Hash == *approve {
				_, _ = fmt.Fprintf(stdout, "Approved %s.\n", status.Path)
			}
		}
		return nil
	}
	if len(statuses) == 0 && readErr == nil {
		return errors.New("no MCP config file in this project")
	}
	dirFlag := ""
	if *dir != "" {
		dirFlag = " --dir " + shellquote.Literal(target)
	}
	for _, status := range statuses {
		if status.Trust == launchconfig.TrustTrusted {
			_, _ = fmt.Fprintf(stdout, "%s is already approved.\n", status.Path)
			continue
		}
		_, _ = fmt.Fprintf(stdout, "%s:\n\n%s\n\nNot approved. If you trust these servers, run:\n\n  evener mcp trust%s --approve %s\n", status.Path, status.Preview, dirFlag, status.Hash)
	}
	return readErr
}
