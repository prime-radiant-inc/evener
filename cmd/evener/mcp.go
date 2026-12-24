package main

import (
	"fmt"
	"io"
)

// runMCP dispatches the evener mcp command group.
func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printMCPUsage(stderr)
		return nil
	}
	switch args[0] {
	case "status":
		return runMCPStatus(args[1:], stdout, stderr)
	case "login":
		return runMCPLogin(args[1:], stdin, stdout, stderr)
	case "logout":
		return runMCPLogout(args[1:], stdout, stderr)
	case "trust":
		return runMCPTrust(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printMCPUsage(stderr)
		return nil
	default:
		printMCPUsage(stderr)
		return &unknownSubcommandError{group: "mcp", name: args[0]}
	}
}

func printMCPUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "Usage: evener mcp <command> [flags]\n\nManage MCP servers: approve a project's servers, sign in and remove credentials.\n\n")
	_, _ = fmt.Fprintf(w, "Commands:\n")
	_, _ = fmt.Fprintf(w, "  status   Show configured MCP servers and their auth state\n")
	_, _ = fmt.Fprintf(w, "  login    Sign in to an OAuth-eligible MCP server\n")
	_, _ = fmt.Fprintf(w, "  logout   Remove stored MCP OAuth credentials\n")
	_, _ = fmt.Fprintf(w, "  trust    Approve the MCP servers in this project's .evener/mcp.json\n")
}
