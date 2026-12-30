package sandbox

import (
	"context"
	"errors"
)

// stubProbeSystem answers only the calls the developer-tools probe makes.
type stubProbeSystem struct {
	xcodeSelectOut string
	xcodeSelectErr error
	env            map[string]string
	loginHome      string
}

func (stubProbeSystem) goos() string                    { return "darwin" }
func (s stubProbeSystem) getenv(name string) string     { return s.env[name] }
func (s stubProbeSystem) loginHomeDir() (string, error) { return s.loginHome, nil }
func (s stubProbeSystem) environ() []string {
	out := make([]string, 0, len(s.env))
	for name, value := range s.env {
		out = append(out, name+"="+value)
	}
	return out
}
func (stubProbeSystem) userHomeDir() (string, error)                 { return "/Users/tester", nil }
func (stubProbeSystem) lookPath(string) (string, error)              { return "", errors.New("not found") }
func (stubProbeSystem) nonDirectoryFile(string) bool                 { return false }
func (stubProbeSystem) userConfigDir() (string, error)               { return "", errors.New("no") }
func (stubProbeSystem) readFile(string) ([]byte, error)              { return nil, errors.New("no") }
func (stubProbeSystem) run(context.Context, string, ...string) error { return errors.New("no") }
func (stubProbeSystem) combinedOutput(context.Context, string, ...string) ([]byte, error) {
	return nil, errors.New("no")
}
func (s stubProbeSystem) output(_ context.Context, name string, _ ...string) ([]byte, error) {
	if name == xcodeSelectPath {
		return []byte(s.xcodeSelectOut), s.xcodeSelectErr
	}
	return nil, errors.New("no")
}
