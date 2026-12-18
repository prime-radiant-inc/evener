package acpdiag

import (
	"errors"

	"primeradiant.com/evener/internal/acpclient"
)

// Class names a distinct next step for the operator.
type Class string

const (
	ClassRegistryUnreadable   Class = "registry_unreadable"
	ClassNotEnabled           Class = "not_enabled"
	ClassProgramMissing       Class = "program_missing"
	ClassConnectorUnavailable Class = "connector_unavailable"
	ClassSpawnFailed          Class = "spawn_failed"
	ClassLoginRequired        Class = "login_required"
	ClassProtocolMismatch     Class = "protocol_mismatch"
	ClassHarnessError         Class = "harness_error"
	ClassTimedOut             Class = "timed_out"
	ClassExited               Class = "exited"
	ClassUnknown              Class = "unknown"
)

// classify applies the class table in order; the first match wins. registered
// is true when the registry has an enabled row for the id. While the profile
// did not resolve, only the inventory facts speak, so the class agrees with
// the Settings row. Once it resolved, the launch error does.
func classify(r Resolution, registered, resolved bool, inspectErr, err error) Class {
	if !resolved {
		switch {
		case inspectErr != nil:
			return ClassRegistryUnreadable
		case !registered:
			return ClassNotEnabled
		case r.Missing != nil:
			return ClassProgramMissing
		case r.ConnectorVersion != "" && (r.Connector == "" || r.LaunchBlocked):
			return ClassConnectorUnavailable
		case r.Source == "manual" && r.AgentPath == "":
			// The entry's command did not resolve to an executable.
			return ClassSpawnFailed
		}
		return ClassUnknown
	}
	var le *acpclient.LaunchError
	switch {
	case errors.Is(err, acpclient.ErrStartFailed):
		return ClassSpawnFailed
	case errors.Is(err, acpclient.ErrAuthenticationRequired):
		return ClassLoginRequired
	case !errors.As(err, &le):
		return ClassUnknown
	case le.ProtocolMismatch:
		return ClassProtocolMismatch
	case le.Peer != nil:
		return ClassHarnessError
	case le.DeadlineExceeded:
		return ClassTimedOut
	case le.Step != acpclient.StepSpawn && le.Exit.Confirmed && !le.Exit.ByEvener:
		return ClassExited
	}
	return ClassUnknown
}
