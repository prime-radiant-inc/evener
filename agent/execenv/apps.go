package execenv

import "os"

// ContinueAppsDir carries this conversation's root across a workspace switch, not a delegate clone.
func (e *LocalExecutionEnvironment) ContinueAppsDir(from *LocalExecutionEnvironment) error {
	if from == nil || from.apps == nil || e.apps == from.apps {
		return nil
	}
	if e.apps != nil {
		return os.ErrInvalid
	}
	return e.installAppsDir(from.apps)
}

// CloseAppsDir releases the conversation's pinned descriptor on runtime teardown.
func (e *LocalExecutionEnvironment) CloseAppsDir() {
	if e.apps != nil {
		_ = e.apps.Close()
	}
}

// AppsDir reports the pinned authoring root, or "" when none is bound.
func (e *LocalExecutionEnvironment) AppsDir() string {
	if e.apps == nil {
		return ""
	}
	return e.apps.Name()
}
