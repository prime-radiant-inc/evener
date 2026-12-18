package acpdiag

import (
	"errors"
	"fmt"
	"testing"

	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpprofile"
)

func TestClassifyFirstMatchWins(t *testing.T) {
	registered := Resolution{}
	launch := func(le *acpclient.LaunchError, sentinel error) error {
		if sentinel != nil {
			return fmt.Errorf("%w: %w", sentinel, le)
		}
		return le
	}
	cases := []struct {
		name       string
		res        Resolution
		found      bool
		resolved   bool
		inspectErr error
		err        error
		want       Class
	}{
		{name: "inspect error", inspectErr: errors.New("parse"), want: ClassRegistryUnreadable},
		{name: "not found", found: false, want: ClassNotEnabled},
		{name: "missing program", found: true, res: Resolution{Missing: &acpprofile.MissingFact{Program: "pi"}}, want: ClassProgramMissing},
		{
			name: "missing program beats absent connector", found: true,
			res:  Resolution{Missing: &acpprofile.MissingFact{Program: "pi"}, ConnectorVersion: "1"},
			want: ClassProgramMissing,
		},
		{name: "connector recipe without connector", found: true, res: Resolution{ConnectorVersion: "1"}, want: ClassConnectorUnavailable},
		{name: "launch blocked", found: true, res: Resolution{Connector: "/c", ConnectorVersion: "1", LaunchBlocked: true}, want: ClassConnectorUnavailable},
		{name: "unresolved but healthy", found: true, res: Resolution{Connector: "/c", ConnectorVersion: "1"}, want: ClassUnknown},
		{
			name: "start failed", found: true, resolved: true, res: registered,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSpawn}, acpclient.ErrStartFailed), want: ClassSpawnFailed,
		},
		{
			name: "login required", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew}, acpclient.ErrAuthenticationRequired), want: ClassLoginRequired,
		},
		{
			name: "start auth required", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew}, acpclient.ErrStartAuthRequired), want: ClassLoginRequired,
		},
		{
			name: "protocol mismatch", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepInitialize, ProtocolMismatch: true}, nil), want: ClassProtocolMismatch,
		},
		{
			name: "peer error then exit", found: true, resolved: true,
			err:  launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew, Peer: &acpclient.PeerError{Code: -1}}, nil),
			want: ClassHarnessError,
		},
		{
			name: "peer error then evener stops it", found: true, resolved: true,
			err:  launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew, Peer: &acpclient.PeerError{Code: -1}, Exit: acpclient.Exit{ByEvener: true}}, nil),
			want: ClassHarnessError,
		},
		{
			name: "deadline", found: true, resolved: true,
			err:  launch(&acpclient.LaunchError{Step: acpclient.StepInitialize, DeadlineExceeded: true, Exit: acpclient.Exit{ByEvener: true}}, nil),
			want: ClassTimedOut,
		},
		{name: "manual command did not resolve", found: true, res: Resolution{Source: "manual", Command: "/absent"}, want: ClassSpawnFailed},
		{
			name: "exited without evener", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew, Exit: acpclient.Exit{Confirmed: true, Code: 2}}, nil), want: ClassExited,
		},
		{
			name: "spawn step failed on the evener side", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSpawn, Exit: acpclient.Exit{Confirmed: true}}, nil), want: ClassUnknown,
		},
		{
			name: "exit never confirmed", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew}, nil), want: ClassUnknown,
		},
		{
			name: "evener killed it", found: true, resolved: true,
			err: launch(&acpclient.LaunchError{Step: acpclient.StepSessionNew, Exit: acpclient.Exit{ByEvener: true}}, nil), want: ClassUnknown,
		},
		{name: "not a launch error", found: true, resolved: true, err: errors.New("other"), want: ClassUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classify(tc.res, tc.found, tc.resolved, tc.inspectErr, tc.err); got != tc.want {
				t.Fatalf("classify = %q, want %q", got, tc.want)
			}
		})
	}
}
