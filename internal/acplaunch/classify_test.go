package acplaunch

import (
	"errors"
	"fmt"
	"testing"

	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpprofile"
)

func TestClassifyFirstMatchWins(t *testing.T) {
	registered := acpdiag.Resolution{}
	launch := func(le *acpclient.LaunchError, sentinel error) error {
		if sentinel != nil {
			return fmt.Errorf("%w: %w", sentinel, le)
		}
		return le
	}
	cases := []struct {
		name       string
		res        acpdiag.Resolution
		found      bool
		installed  bool
		resolved   bool
		sandbox    bool
		inspectErr error
		err        error
		want       acpdiag.Class
	}{
		{name: "sandbox refusal beats missing program", sandbox: true, found: true, res: acpdiag.Resolution{Missing: &acpprofile.MissingFact{Program: "pi"}}, want: acpdiag.ClassSandboxRefused},
		{name: "inspect error", inspectErr: errors.New("parse"), want: acpdiag.ClassRegistryUnreadable},
		{name: "not found", found: false, want: acpdiag.ClassNotEnabled},
		{name: "missing program", found: true, res: acpdiag.Resolution{Missing: &acpprofile.MissingFact{Program: "pi"}}, want: acpdiag.ClassProgramMissing},
		{
			name: "missing program beats absent connector", found: true,
			res:  acpdiag.Resolution{Missing: &acpprofile.MissingFact{Program: "pi"}, ConnectorVersion: "1"},
			want: acpdiag.ClassProgramMissing,
		},
		{name: "connector recipe without connector", found: true, res: acpdiag.Resolution{ConnectorVersion: "1"}, want: acpdiag.ClassConnectorUnavailable},
		{name: "launch blocked", found: true, res: acpdiag.Resolution{Connector: "/c", ConnectorVersion: "1", LaunchBlocked: true}, want: acpdiag.ClassConnectorUnavailable},
		{name: "unresolved but healthy", found: true, res: acpdiag.Resolution{Connector: "/c", ConnectorVersion: "1"}, want: acpdiag.ClassUnknown},
		{
			name: "start failed", found: true, resolved: true, res: registered,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSpawn}, acpclient.ErrStartFailed), want: acpdiag.ClassSpawnFailed,
		},
		{
			name: "login required", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew}, acpclient.ErrAuthenticationRequired), want: acpdiag.ClassLoginRequired,
		},
		{
			name: "start auth required", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew}, acpclient.ErrStartAuthRequired), want: acpdiag.ClassLoginRequired,
		},
		{
			name: "protocol mismatch", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepInitialize, ProtocolMismatch: true}, nil), want: acpdiag.ClassProtocolMismatch,
		},
		{
			name: "peer error then exit", found: true, resolved: true,
			err:  launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew, Peer: &acpclient.PeerError{Code: -1}}, nil),
			want: acpdiag.ClassHarnessError,
		},
		{
			name: "peer error then evener stops it", found: true, resolved: true,
			err:  launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew, Peer: &acpclient.PeerError{Code: -1}, Exit: acpclient.Exit{ByEvener: true}}, nil),
			want: acpdiag.ClassHarnessError,
		},
		{
			name: "deadline", found: true, resolved: true,
			err:  launch(&acpclient.LaunchError{Step: acpclient.StepInitialize, DeadlineExceeded: true, Exit: acpclient.Exit{ByEvener: true}}, nil),
			want: acpdiag.ClassTimedOut,
		},
		{name: "manual command did not resolve", found: true, res: acpdiag.Resolution{Source: "manual", Command: "/absent"}, want: acpdiag.ClassSpawnFailed},
		{name: "manual command resolved", found: true, installed: true, res: acpdiag.Resolution{Source: "manual", Command: "/bin/sh"}, want: acpdiag.ClassUnknown},
		{
			name: "exited without evener", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew, Exit: acpclient.Exit{Confirmed: true, Code: 2}}, nil), want: acpdiag.ClassExited,
		},
		{
			name: "spawn step failed on the evener side", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSpawn, Exit: acpclient.Exit{Confirmed: true}}, nil), want: acpdiag.ClassUnknown,
		},
		{
			name: "exit never confirmed", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew}, nil), want: acpdiag.ClassUnknown,
		},
		{
			name: "evener killed it", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew, Exit: acpclient.Exit{ByEvener: true}}, nil), want: acpdiag.ClassUnknown,
		},
		{name: "not a launch error", found: true, resolved: true, err: errors.New("other"), want: acpdiag.ClassUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classify(tc.res, tc.sandbox, tc.found, tc.installed, tc.resolved, tc.inspectErr, tc.err); got != tc.want {
				t.Fatalf("classify = %q, want %q", got, tc.want)
			}
		})
	}
}
