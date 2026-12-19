package acpdiag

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
	ClassSandboxRefused       Class = "sandbox_refused"
	ClassUnknown              Class = "unknown"
)
