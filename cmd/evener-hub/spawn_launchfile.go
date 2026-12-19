package hub

import (
	"io"
	"os"
	"slices"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpdiag"
)

// acpLaunchFile owns the file a fresh ACP worker saves its failure diagnostic
// to, from naming it to removing it. The zero value is a launch with no such
// file.
//
// The name is fixed before the daemon log is adopted under its session id, so
// every failure path before rendezvous reads the same file. The path travels
// in the environment, which a worker from an earlier release ignores; a flag
// it does not know would stop it before it starts.
type acpLaunchFile struct{ path string }

// newACPLaunchFile names the launch file beside the daemon log at logPath for
// an ACP fresh start, and names nothing for any other launch.
func newACPLaunchFile(req hubcore.SpawnRequest, logPath string) acpLaunchFile {
	if req.ACPHarness == "" {
		return acpLaunchFile{}
	}
	return acpLaunchFile{path: logPath + ".diagnostic.json"}
}

// environ returns env (the hub's own environment when nil) with the launch
// file's name added for the worker. A launch without a file gets env back
// unchanged.
func (f acpLaunchFile) environ(env []string) []string {
	if f.path == "" {
		return env
	}
	if env == nil {
		env = os.Environ()
	}
	return append(slices.Clone(env), envvars.EVENERACPDiagnosticFile.Assignment(f.path))
}

// launchFileFate is what a launch's outcome does with its launch file.
type launchFileFate int

const (
	// launchFileDiscard covers success, caller cancellation, and a worker that
	// never ran: nothing is recorded.
	launchFileDiscard launchFileFate = iota
	// launchFileRecord is a worker that exited before rendezvous.
	launchFileRecord
	// launchFileRecordTimedOut is a worker the hub stopped at its rendezvous
	// deadline.
	launchFileRecordTimedOut
)

// settle records the diagnostic a failed worker left in the file, as the fate
// says, notes it in the hub log, and removes the file. It never changes the
// launch's outcome: a launch with no file, or a worker that wrote nothing, is a
// no-op. The hub owns the file's lifetime, so it is removed on every path,
// whether or not it parsed or could be recorded. The log lines carry the
// profile id, class, step and exit code only, never harness output.
func (f acpLaunchFile) settle(hubLog io.Writer, fate launchFileFate) {
	if f.path == "" {
		return
	}
	defer func() { _ = os.Remove(f.path) }()
	var record func(root, path string) (acpdiag.Diagnostic, bool, error)
	switch fate {
	case launchFileRecord:
		record = acpdiag.RecordLaunchFile
	case launchFileRecordTimedOut:
		record = acpdiag.RecordTimedOutLaunchFile
	default:
		return
	}
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		_, _ = io.WriteString(hubLog, hubLogLine("harness diagnostic not recorded: %v", err))
		return
	}
	d, ok, err := record(root, f.path)
	if err != nil {
		_, _ = io.WriteString(hubLog, hubLogLine("harness diagnostic id=%s not recorded: %v", d.ID, err))
		return
	}
	if ok {
		_, _ = io.WriteString(hubLog, hubLogLine("harness diagnostic id=%s class=%s step=%s exit=%d", d.ID, d.Class, d.Step, d.Exit.Code))
	}
}
