package main

import (
	"fmt"
	"io"

	"primeradiant.com/evener/auth/githubcopilot"
)

func runGitHubCopilotStatus(args []string, stdout, stderr io.Writer) error {
	stateDir, instance, err := parseGitHubCopilotFlags("status", "Show the current GitHub Copilot auth status.", args, stderr)
	if err != nil {
		return err
	}
	status, err := gitHubCopilotServiceFactory().Status(stateDir, instance)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, formatGitHubCopilotStatus(status))
	return nil
}

// formatGitHubCopilotStatus renders the compact key=value status line.
func formatGitHubCopilotStatus(status githubcopilot.AuthStatus) string {
	return formatAuthStatusLine(authStatusFields{
		SignedIn:     status.SignedIn,
		Source:       status.Source,
		Email:        status.Email,
		AccountID:    status.AccountID,
		Expiry:       status.Expiry,
		OAuthRecord:  status.Source == githubcopilot.AuthSourceOAuth,
		NeedsRefresh: status.NeedsRefresh,
		NeedsLogin:   status.NeedsLogin,
	})
}
