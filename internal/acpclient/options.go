package acpclient

import (
	"context"
	"errors"
	"os/exec"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// ProbeConfigOptions starts a harness briefly to read the config options it
// would offer a new session in cwd, then shuts the process down. No session is
// created and no prompt is sent, so the probe also works for a harness that
// requires sign-in. A harness that does not advertise
// sessionCapabilities.options answers nil, nil.
func ProbeConfigOptions(ctx context.Context, cmd *exec.Cmd, cwd string) ([]acp.SessionConfigOption, error) {
	// The probe claims no durable process-group identity: nothing reaps it,
	// and supervise's group kill ends the whole tree on teardown.
	s, err := startHarness(ctx, cmd, cwd, "", nil, false)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stopTimeout := context.AfterFunc(ctx, s.shutdown)
	options, err := probeOptions(ctx, s, cwd)
	if !stopTimeout() {
		err = errors.Join(err, ctx.Err())
	}
	// Teardown always runs: a probe that leaked a harness process tree would
	// outlive the hub operation that started it.
	return options, errors.Join(err, s.Close())
}

func probeOptions(ctx context.Context, s *Session, cwd string) ([]acp.SessionConfigOption, error) {
	init, err := s.initialize(ctx)
	if err != nil {
		return nil, err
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
