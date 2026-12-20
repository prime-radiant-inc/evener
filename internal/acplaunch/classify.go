package acplaunch

import (
	"errors"

	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpdiag"
)

// classify applies the class table in order; the first match wins. registered
// is true when the registry has an enabled row for the id, and installed is
// true when the inventory says the row can launch. While the profile did not
// resolve, only the inventory facts speak, so the class agrees with the
// Settings row. Once it resolved, the launch error does.
// sandboxRefused means the hub refused the launch before any harness ran, so it
// outranks every other fact.
func classify(r acpdiag.Resolution, sandboxRefused, registered, installed, resolved bool, inspectErr, err error) acpdiag.Class {
	if sandboxRefused {
		return acpdiag.ClassSandboxRefused
	}
	if !resolved {
		switch {
		case inspectErr != nil:
			return acpdiag.ClassRegistryUnreadable
		case !registered:
			return acpdiag.ClassNotEnabled
		case r.Missing != nil:
			return acpdiag.ClassProgramMissing
		case r.ConnectorVersion != "" && (r.Connector == "" || r.LaunchBlocked):
			return acpdiag.ClassConnectorUnavailable
		case r.Source == "manual" && !installed:
			// The entry's command did not resolve to an executable.
			return acpdiag.ClassSpawnFailed
		}
		return acpdiag.ClassUnknown
	}
	var le *acpclient.LaunchError
	switch {
	case errors.Is(err, acpclient.ErrStartFailed):
		return acpdiag.ClassSpawnFailed
	case errors.Is(err, acpclient.ErrAuthenticationRequired):
		return acpdiag.ClassLoginRequired
	case !errors.As(err, &le):
		return acpdiag.ClassUnknown
	case le.ProtocolMismatch:
		return acpdiag.ClassProtocolMismatch
	case le.Peer != nil:
		return acpdiag.ClassHarnessError
	case le.DeadlineExceeded:
		return acpdiag.ClassTimedOut
	case le.Step != acpclient.StepSpawn && le.Exit.Confirmed && !le.Exit.ByEvener:
		return acpdiag.ClassExited
	}
	return acpdiag.ClassUnknown
}
