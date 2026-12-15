package hub

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"golang.org/x/term"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/internal/hubendpoint"
)

var (
	ErrLoginURLUnavailable = errors.New("hub login URL unavailable")
	ErrLoginURLToken       = errors.New("hub login token unavailable")
)

// runLoginURL deliberately discloses one login link for a verified running
// instance. Unlike server startup, stdout redirection is an explicit choice.
func runLoginURL(args []string, stdout, stderr io.Writer, deps mainDeps) error {
	log := componentlog.NewWriter("hub", stderr)
	opts := endpointOptions{configPath: DefaultConfigPath()}
	fs := flag.NewFlagSet("evener hub login-url", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.configPath, "config", opts.configPath, "hub.toml path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("login-url accepts only --config PATH")
	}
	opts.configExplicit = setFlagNames(fs)["config"]
	report, err := resolveHubEndpoint(context.Background(), opts, deps)
	if err != nil {
		log.Info(fmt.Sprintf("login-url: %v", err))
		return err
	}
	if report.State != "running" || report.Running == nil {
		log.Info("no verified running instance for login-url")
		return ErrLoginURLUnavailable
	}
	token, err := readAuthToken(report.Running.HubStateRoot)
	if err != nil {
		log.Info("cannot read running hub token")
		return ErrLoginURLToken
	}
	origin, err := hubendpoint.ParseOrigin(report.Running.LocalURL)
	if err != nil {
		log.Info("running hub has no valid local origin")
		return ErrLoginURLUnavailable
	}
	if _, err := verifiedLocalHealth(context.Background(), origin, *report.Running, token); err != nil {
		log.Info("running hub did not prove endpoint identity")
		return ErrLoginURLUnavailable
	}
	link, err := browserLoginURL(*report.Running, hubHostname, token)
	if err != nil {
		log.Info("running hub has no valid advertised origin")
		return fmt.Errorf("%w: invalid running origin", ErrLoginURLUnavailable)
	}
	_, err = fmt.Fprintln(stdout, link)
	return err
}

func browserLoginOrigin(record hubendpoint.Record, hostname func() (string, error)) (string, error) {
	raw := record.PublicURL
	if raw == "" {
		raw = "http://" + advertisedHubHost(record.BoundAddr, hostname)
	}
	origin, err := hubendpoint.ParseOrigin(raw)
	if err != nil {
		return "", fmt.Errorf("invalid running hub origin: %w", err)
	}
	return origin.String(), nil
}

func browserLoginURL(record hubendpoint.Record, hostname func() (string, error), token string) (string, error) {
	origin, err := browserLoginOrigin(record, hostname)
	if err != nil {
		return "", err
	}
	return hubedge.AuthURLFor(origin, token), nil
}

func isTerminalWriter(w io.Writer) bool {
	file, ok := w.(*os.File)
	return ok && file != nil && term.IsTerminal(int(file.Fd()))
}
