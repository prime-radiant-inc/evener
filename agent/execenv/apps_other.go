//go:build !darwin && !linux

package execenv

import "os"

func (e *LocalExecutionEnvironment) installAppsDir(f *os.File) error { return errSandboxUnsupported() }
func (e *LocalExecutionEnvironment) BindAppsDir(state, rel string) error {
	return errSandboxUnsupported()
}
func (e *LocalExecutionEnvironment) OpenHTMLApp(rel string) (*os.File, error) {
	return nil, errSandboxUnsupported()
}
