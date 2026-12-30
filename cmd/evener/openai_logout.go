package main

import (
	"flag"
	"fmt"
	"io"
	"strings"

	authopenai "primeradiant.com/evener/auth/openai"
)

var openAILogoutAction = func(stateDir, instanceName string) (bool, error) {
	return authopenai.NewService(authopenai.DefaultConfig(), nil).Logout(stateDir, instanceName)
}

func runOpenAILogout(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("openai logout", flag.ContinueOnError)
	fs.SetOutput(stderr)

	workDir := fs.String("dir", "", "working directory hint")
	stateDir := fs.String("state-dir", "", "override OpenAI auth state directory")
	instance := fs.String("instance", codexInstance, "instance name (default: "+codexInstance+")")
	fs.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "Usage: evener openai logout [flags]\n\n")
		_, _ = fmt.Fprintf(stderr, "Delete Evener's locally stored OpenAI OAuth state.\n\n")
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

	deleted, err := openAILogoutAction(resolvedStateDir, instanceName)
	if err != nil {
		return err
	}

	status, err := openAIStatusAction(resolvedStateDir, instanceName)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(stdout, "%s deleted=%t\n", formatOpenAIStatus(status), deleted)
	return nil
}
