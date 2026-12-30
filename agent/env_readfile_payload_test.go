package agent

import (
	"context"
	"errors"

	"primeradiant.com/evener/agent/execenv"
)

// w3sub_readFileEnv is a minimal execenv whose ReadFile returns a caller-supplied
// payload, so the read_file handler's image/document side-channel branches can be
// driven without a real filesystem-backed environment.
type w3sub_readFileEnv struct {
	output string
}

func (e *w3sub_readFileEnv) Initialize() error        { return nil }
func (e *w3sub_readFileEnv) Cleanup()                 {}
func (e *w3sub_readFileEnv) WorkingDirectory() string { return "/work" }
func (e *w3sub_readFileEnv) Platform() string         { return "linux" }
func (e *w3sub_readFileEnv) OSVersion() string        { return "test" }
func (e *w3sub_readFileEnv) ReadFile(string, *int, *int) (string, error) {
	return e.output, nil
}
func (e *w3sub_readFileEnv) WriteFile(string, string) (string, error) {
	return "", errors.New("not implemented")
}
func (e *w3sub_readFileEnv) EditFile(string, string, string, bool) (string, error) {
	return "", errors.New("not implemented")
}
func (e *w3sub_readFileEnv) FileExists(string) bool { return false }
func (e *w3sub_readFileEnv) Glob(context.Context, string, string, ...bool) ([]string, error) {
	return nil, errors.New("not implemented")
}
func (e *w3sub_readFileEnv) Grep(_ context.Context, _ string, _ string, _ string, _ bool, _ int, _ string, _ ...int) (string, error) {
	return "", errors.New("not implemented")
}
func (e *w3sub_readFileEnv) ListDirectory(string, int) ([]execenv.DirEntry, error) {
	return nil, errors.New("not implemented")
}
func (e *w3sub_readFileEnv) ExecCommand(context.Context, string, int, string, map[string]string) (execenv.ExecResult, error) {
	return execenv.ExecResult{}, errors.New("not implemented")
}
