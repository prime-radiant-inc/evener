package hub

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hostlock"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/internal/hubendpoint"
)

// hubEndpointPollInterval spaces the endpoint reads of a command waiting for a
// hub to come up.
const hubEndpointPollInterval = 250 * time.Millisecond

type endpointOptions struct {
	configPath     string
	configExplicit bool
	addr           string
	addrPresent    bool
}

// runEndpoint inspects one selected hub without acquiring its lock or touching credentials.
func runEndpoint(args []string, stdout, stderr io.Writer, deps mainDeps) error {
	opts := endpointOptions{configPath: DefaultConfigPath()}
	fs := flag.NewFlagSet("evener hub endpoint", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOutput := fs.Bool("json", false, "write a structured endpoint report")
	fs.StringVar(&opts.configPath, "config", opts.configPath, "hub.toml path")
	fs.StringVar(&opts.addr, "addr", "", "override configured listener")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || !*jsonOutput {
		return errors.New("endpoint requires --json and no positional arguments")
	}
	set := setFlagNames(fs)
	opts.configExplicit = set["config"]
	opts.addrPresent = set["addr"]
	report, err := resolveHubEndpoint(context.Background(), opts, deps)
	if err != nil {
		componentlog.NewWriter("hub", stderr).Info(fmt.Sprintf("endpoint: %v", err))
		return err
	}
	return json.NewEncoder(stdout).Encode(report)
}

// resolveHubEndpoint selects the state-root owner, then checks lock, record
// and serving process identity without reading credentials.
func resolveHubEndpoint(ctx context.Context, opts endpointOptions, deps mainDeps) (hubendpoint.Report, error) {
	if ctx.Err() != nil {
		return hubendpoint.Report{}, ctx.Err()
	}
	var cfg Config
	var endpoint EndpointConfig
	var err error
	if deps.loadConfig == nil {
		cfg, endpoint, err = loadResolvedConfig(opts.configPath, opts.configExplicit, EndpointInput{opts.addr, opts.addrPresent})
	} else {
		cfg, err = deps.loadConfig(opts.configPath, opts.configExplicit)
		if err == nil {
			cfg, endpoint, err = resolveLoadedEndpointConfig(cfg, opts.configPath, EndpointInput{opts.addr, opts.addrPresent})
		}
	}
	if err != nil {
		return hubendpoint.Report{}, err
	}
	configPath, err := endpointConfigPath(opts.configPath, endpoint.ConfigExists)
	if err != nil {
		return hubendpoint.Report{}, err
	}
	if err := hostlock.CheckStorage(cfg.HubStateRoot, deps.inspectFilesystem); err != nil {
		return hubendpoint.Report{}, err
	}
	report := hubendpoint.Report{SchemaVersion: hubendpoint.SchemaVersion, ConfigPath: configPath, ConfigExists: endpoint.ConfigExists, HubStateRoot: cfg.HubStateRoot, ConfiguredListenAddr: endpoint.ListenAddr.String(), ListenSource: endpoint.ListenSource, State: "stopped"}
	if endpoint.PublicURL != nil {
		report.PublicURL = endpoint.PublicURL.String()
	}
	lockPath := filepath.Join(cfg.HubStateRoot, "hub.lock")
	held, err := hostlock.IsHeld(lockPath)
	if errors.Is(err, hostlock.ErrNonlocalStorage) {
		return hubendpoint.Report{}, err
	}
	if err != nil {
		return unavailableEndpoint(report, "lock_unavailable")
	}
	if !held {
		return report, nil
	}
	record, err := hubendpoint.Read(cfg.HubStateRoot)
	if errors.Is(err, os.ErrNotExist) {
		report.State = "starting"
		report.Reason = "lock_held_without_record"
		return report, nil
	}
	if err != nil {
		return unavailableEndpoint(report, "invalid_record")
	}
	if record.LocalURL == "" {
		return unavailableEndpoint(report, "no_portable_local_origin")
	}
	origin, err := hubendpoint.ParseOrigin(record.LocalURL)
	if err != nil || origin.Scheme() != "http" || !hubendpoint.LocalTarget(origin) {
		return unavailableEndpoint(report, "nonlocal_target")
	}
	conn, health, err := hubendpoint.DialLocal(ctx, origin, record)
	if err != nil {
		if ctx.Err() != nil {
			return hubendpoint.Report{}, ctx.Err()
		}
		if errors.Is(err, hubendpoint.ErrIdentityMismatch) {
			return unavailableEndpoint(report, "identity_mismatch")
		}
		return unavailableEndpoint(report, "unreachable")
	}
	record.OverSocket = conn.RemoteAddr().Network() == "unix"
	_ = conn.Close()
	held, err = hostlock.IsHeld(lockPath)
	if errors.Is(err, hostlock.ErrNonlocalStorage) {
		return hubendpoint.Report{}, err
	}
	if err != nil || !held {
		return unavailableEndpoint(report, "lock_changed")
	}
	record.Version = health.Version
	record.BackendGitSHA = health.BackendGitSha
	report.State = "running"
	report.Running = &record
	return report, nil
}

// waitHubEndpoint is resolveHubEndpoint for a command that needs a running hub:
// while the selected hub is starting, it waits until ctx ends, then reports the
// hub as still starting.
func waitHubEndpoint(ctx context.Context, opts endpointOptions, deps mainDeps) (hubendpoint.Report, error) {
	ticker := time.NewTicker(hubEndpointPollInterval)
	defer ticker.Stop()
	report, err := resolveHubEndpoint(ctx, opts, deps)
	for err == nil && report.State == "starting" {
		select {
		case <-ctx.Done():
			return report, nil
		case <-ticker.C:
		}
		next, nextErr := resolveHubEndpoint(ctx, opts, deps)
		if nextErr != nil && ctx.Err() != nil {
			// The wait ended during this read, which says nothing about the hub.
			return report, nil
		}
		report, err = next, nextErr
	}
	return report, err
}

// endpointConfigPath is shared by publication and inspection. An existing file
// is named by its canonical path, resolved as the kernel opens it: a relative
// path's .. follows the physical parent of the owning process's cwd, while Abs
// would clean symlink/.. lexically, or against a symlinked $PWD, into a
// different file. Joining without cleaning lets EvalSymlinks resolve each
// component, the cwd's symlinks included, before any .. after it.
func endpointConfigPath(path string, exists bool) (string, error) {
	if !exists {
		return filepath.Abs(path)
	}
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = cwd + string(os.PathSeparator) + path
	}
	return filepath.EvalSymlinks(path)
}

func unavailableEndpoint(report hubendpoint.Report, reason string) (hubendpoint.Report, error) {
	report.State = "unavailable"
	report.Reason = reason
	return report, nil
}
