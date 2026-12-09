package acpclient

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/internal/acpprofile"
)

// ProbeConfigOptions starts a harness briefly to read the config options it
// would offer a new session in cwd, then shuts the process down. No session is
// created and no prompt is sent, so the probe also works for a harness that
// requires sign-in. A harness that does not advertise
// sessionCapabilities.options answers nil, nil.
func ProbeConfigOptions(ctx context.Context, cmd *exec.Cmd, cwd string) ([]acp.SessionConfigOption, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cmd == nil || cmd.Process != nil || cmd.Env == nil || !filepath.IsAbs(cmd.Path) || !filepath.IsAbs(cmd.Dir) || !filepath.IsAbs(cwd) || cmd.Stdin != nil || cmd.Stdout != nil {
		return nil, errors.New("ACP requires a configured command with unclaimed stdio")
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	s := &Session{done: make(chan struct{})}
	s.life, s.shutdown = context.WithCancel(context.Background())
	s.input.Writer = input
	var output, childOut *os.File
	s.conn, output, childOut, err = connectHarness(cmd, (*callbacks)(s), &s.input)
	if err != nil {
		_ = input.Close()
		return nil, err
	}
	err = cmd.Start()
	_ = childOut.Close()
	if err != nil {
		_ = input.Close()
		_ = output.Close()
		return nil, fmt.Errorf("%w: %w", ErrStartFailed, err)
	}
	// The probe claims no durable process-group identity: nothing reaps it,
	// and supervise's group kill ends the whole tree on teardown.
	go s.supervise(cmd, output)
	probe := func(ctx context.Context) ([]acp.SessionConfigOption, error) {
		init, err := s.conn.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
		if err != nil {
			return nil, rpcError(err, "ACP initialization failed")
		}
		if init.ProtocolVersion != acp.ProtocolVersionNumber {
			return nil, errors.New("incompatible ACP protocol version")
		}
		if init.AgentCapabilities.SessionCapabilities.Options == nil {
			return nil, nil
		}
		r, err := s.conn.UnstableSessionOptions(ctx, acp.UnstableSessionOptionsRequest{Cwd: cwd})
		if err != nil {
			return nil, rpcError(err, "ACP config option probe failed")
		}
		return r.ConfigOptions, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	options, err := probe(ctx)
	// Teardown always runs: a probe that leaked a harness process tree would
	// outlive the hub operation that started it.
	return options, errors.Join(err, s.Close())
}

// AdvertisedOptions projects a harness's advertised session config options
// onto the persisted profile shape. Only single-value selectors survive;
// nothing else has a New Session surface.
func AdvertisedOptions(options []acp.SessionConfigOption) []acpprofile.AdvertisedOption {
	var out []acpprofile.AdvertisedOption
	for _, o := range options {
		if o.Select == nil {
			continue
		}
		opt := acpprofile.AdvertisedOption{ID: string(o.Select.Id), Name: o.Select.Name, CurrentValue: string(o.Select.CurrentValue)}
		if o.Select.Category != nil {
			opt.Category = string(*o.Select.Category)
		}
		if o.Select.Options.Ungrouped != nil {
			for _, v := range *o.Select.Options.Ungrouped {
				opt.Values = append(opt.Values, acpprofile.AdvertisedValue{Value: string(v.Value), Name: v.Name})
			}
		}
		if o.Select.Options.Grouped != nil {
			for _, g := range *o.Select.Options.Grouped {
				for _, v := range g.Options {
					// A grouped value keeps its header in the label so two
					// same-named values stay distinguishable.
					name := string(g.Group) + " / " + v.Name
					opt.Values = append(opt.Values, acpprofile.AdvertisedValue{Value: string(v.Value), Name: name})
				}
			}
		}
		out = append(out, opt)
	}
	return out
}
