package execenv

// inertCommandRuntime starts, produces no output, and exits zero, so a test can
// observe the runtime choice without forking.
type inertCommandRuntime struct{}

func (inertCommandRuntime) Args() []string                 { return nil }
func (inertCommandRuntime) Configure(commandRuntimeConfig) {}
func (inertCommandRuntime) Start() error                   { return nil }
func (inertCommandRuntime) Wait() error                    { return nil }
func (inertCommandRuntime) PID() int                       { return 0 }
func (inertCommandRuntime) ExitCode(error) (int, bool)     { return 0, false }
func (inertCommandRuntime) Terminate()                     {}
func (inertCommandRuntime) Kill()                          {}
