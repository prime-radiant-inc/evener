package acplaunch

import (
	"errors"

	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpdiag"
)

// classify applies the class table in order; the first match wins. registered
// is true when the registry has an enabled row for the id. While the profile
// did not resolve, only the inventory facts speak, so the class agrees with
// the Settings row. Once it resolved, the launch error does.
func classify(r acpdiag.Resolution, registered, resolved bool, inspectErr, err error) acpdiag.Class {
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
		case r.Source == "manual" && r.AgentPath == "":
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
