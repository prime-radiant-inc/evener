package hub

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/term"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/internal/hubendpoint"
)

// loginURLTimeout bounds the whole command: discovery and one request to a hub
// on this machine.
const loginURLTimeout = 30 * time.Second

var (
	ErrLoginURLUnavailable = errors.New("hub login URL unavailable")
	ErrLoginURLToken       = errors.New("hub login token unavailable")
)

// runLoginURL prints a new single-use login link for a verified running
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
	ctx, cancel := context.WithTimeout(context.Background(), loginURLTimeout)
	defer cancel()
	report, err := resolveHubEndpoint(ctx, opts, deps)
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
	origin, err := browserLoginOrigin(*report.Running, hubHostname)
	if err != nil {
		log.Info("running hub has no valid advertised origin")
		return fmt.Errorf("%w: invalid running origin", ErrLoginURLUnavailable)
	}
	path, err := createSignInLink(ctx, *report.Running, token)
	if err != nil {
		if wire, ok := errors.AsType[appwire.WireError](err); ok && wire.Code == appwire.CodeMethodNotFound {
			log.Info("the running hub is older than this command; run evener hub restart, then try again")
		} else {
			log.Info(fmt.Sprintf("login-url: %v", err))
		}
		return fmt.Errorf("%w: %w", ErrLoginURLUnavailable, err)
	}
	log.Info("this link signs in one browser and works for ten minutes")
	_, err = fmt.Fprintln(stdout, origin+path)
	return err
}

// createSignInLink asks the running hub for a sign-in link, relative to its
// origin. Only that process can honor the link.
func createSignInLink(ctx context.Context, record hubendpoint.Record, token string) (string, error) {
	local, err := hubendpoint.ParseOrigin(record.LocalURL)
	if err != nil {
		return "", err
	}
	client, err := dialHubControl(ctx, local, token, record)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()
	var resp appwire.SignInCreateLinkResponse
	if err := client.Request(ctx, appwire.MethodEvenerSignInCreateLink, appwire.EmptyParams{}, &resp); err != nil {
		return "", err
	}
	return resp.Path, nil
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

func isTerminalWriter(w io.Writer) bool {
	// The hub serializes its diagnostics destination, so look through that
	// wrapper to the descriptor the terminal check needs.
	if wrapped, ok := w.(interface{ Unwrap() io.Writer }); ok {
		w = wrapped.Unwrap()
	}
	file, ok := w.(*os.File)
	return ok && file != nil && term.IsTerminal(int(file.Fd()))
}
