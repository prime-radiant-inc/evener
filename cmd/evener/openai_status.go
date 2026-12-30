package main

import (
	"flag"
	"fmt"
	"io"
	"strings"

	authopenai "primeradiant.com/evener/auth/openai"
)

var openAIStatusAction = func(stateDir, instanceName string) (authopenai.AuthStatus, error) {
	return authopenai.NewService(authopenai.DefaultConfig(), nil).Status(stateDir, instanceName)
}

func runOpenAIStatus(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("openai status", flag.ContinueOnError)
	fs.SetOutput(stderr)

	workDir := fs.String("dir", "", "working directory hint")
	stateDir := fs.String("state-dir", "", "override OpenAI auth state directory")
	instance := fs.String("instance", codexInstance, "instance name (default: "+codexInstance+")")
	fs.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "Usage: evener openai status [flags]\n\n")
		_, _ = fmt.Fprintf(stderr, "Show the current OpenAI auth status.\n\n")
		_, _ = fmt.Fprintf(stderr, "Flags:\n")
		_, _ = fmt.Fprintf(stderr, "  --dir <path>         Working directory hint\n")
		_, _ = fmt.Fprintf(stderr, "  --state-dir <path>   Override OpenAI auth state directory\n")
		_, _ = fmt.Fprintf(stderr, "  --instance <name>    Instance name (default: %s)\n", codexInstance)
	}

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return unexpectedArguments(fs)
	}

	resolvedStateDir, err := resolveOpenAIStateDir(*workDir, *stateDir)
	if err != nil {
		return err
	}
	instanceName := strings.TrimSpace(*instance)
	if instanceName == "" {
		instanceName = codexInstance
	}

	status, err := openAIStatusAction(resolvedStateDir, instanceName)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintln(stdout, formatOpenAIStatus(status))
	return nil
}

func formatOpenAIStatus(status authopenai.AuthStatus) string {
	source := strings.TrimSpace(status.Source)
	if source == "" {
		source = authopenai.AuthSourceSignedOut
	}
	return formatAuthStatusLine(authStatusFields{
		SignedIn:     status.SignedIn,
		Source:       source,
		Email:        status.Email,
		AccountID:    status.AccountID,
		WorkspaceID:  status.WorkspaceID,
		Expiry:       status.Expiry,
		OAuthRecord:  status.Source == authopenai.AuthSourceOAuth,
		NeedsRefresh: status.NeedsRefresh,
		NeedsLogin:   status.NeedsLogin,
	})
}
