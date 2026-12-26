package sshconn

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
)

// pushDeployHost is a fake push-deploy host: it answers the directory probe,
// executable resolution and binary install commands, and records the real
// arguments and bytes production code sent to each.
type pushDeployHost struct {
	t   *testing.T
	fr  *fakeRunner
	m   *Manager
	hos hostreg.Host

	pushArgv  []string
	pushed    []byte
	pushes    int
	dirProbe  []string
	resolve   []string
	resolves  int
	resolved  map[string]string
	overrides map[remoteOp]func(argv []string) ([]byte, error)
}

// newPushDeployHost builds a manager whose fake host supports the standard
// push-deploy operations. A test supplies the host, the Options it needs, and
// any per-operation answers or resolved targets.
func newPushDeployHost(t *testing.T, host hostreg.Host, opts Options) *pushDeployHost {
	t.Helper()
	h := &pushDeployHost{
		t:         t,
		hos:       host,
		resolved:  map[string]string{},
		overrides: map[remoteOp]func([]string) ([]byte, error){},
	}
	if host.EvenerPath != "" {
		h.resolved[host.EvenerPath] = host.EvenerPath
	}
	h.fr = &fakeRunner{runFn: h.run}
	h.m = newTestManager(t, testRegistry(t, host), h.fr, opts)
	return h
}

func (h *pushDeployHost) run(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
	op := classifyRemote(argv)
	switch op {
	case opInstallDirProbe:
		h.dirProbe = append([]string(nil), argv...)
	case opResolveExec:
		h.resolve = append([]string(nil), argv...)
		h.resolves++
	case opBinaryInstall:
		h.pushes++
		h.pushArgv = append([]string(nil), argv...)
		if stdin != nil {
			b, err := io.ReadAll(stdin)
			if err != nil {
				return nil, err
			}
			h.pushed = b
		}
	}
	if fn, ok := h.overrides[op]; ok {
		return fn(argv)
	}
	switch op {
	case opInstallDirProbe:
		return nil, nil
	case opResolveExec:
		return resolveAnswers(argv, h.resolved)
	case opBinaryInstall:
		return nil, nil
	default:
		return nil, fmt.Errorf("unexpected remote command: %v", argv)
	}
}

// answer sets the response for one remote operation, overriding the default.
func (h *pushDeployHost) answer(op remoteOp, fn func(argv []string) ([]byte, error)) {
	h.overrides[op] = fn
}

func (h *pushDeployHost) pushCommand() string {
	return strings.Join(h.pushArgv, " ")
}
