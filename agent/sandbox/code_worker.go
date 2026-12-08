package sandbox

import (
	"debug/elf"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
)

// dynamicELFLibDirs are the minimal read-only loader library directories bound
// into the Linux code-worker bwrap namespace ONLY when the worker executable
// itself is dynamically linked (PT_INTERP present, e.g. cgo/race dev builds).
// Static release builds (CGO_ENABLED=0) omit all of them.
var dynamicELFLibDirs = []string{"/lib", "/lib64", "/usr/lib"}

// CodeWorkerWrapper wraps the evener _code-worker subprocess in a zero-FS,
// zero-network OS sandbox (Linux bubblewrap or macOS Seatbelt). A nil receiver
// is valid and passes argv through unchanged so hosts without an enforcing OS
// sandbox backend run _code-worker directly with a scrubbed environment.
type CodeWorkerWrapper struct {
	backend        Backend
	bwrapPath      string
	resolvedExe    string
	dynamicELF     bool
	seatbeltPolicy string
	seatbeltParams []DirParam

	// pathExists is an instance-local seam for testing bwrap dynamic-library
	// bind selection across hosts; nil defaults to pathExists.
	pathExists func(string) bool
}

// NewCodeWorkerWrapper builds an OS-level zero-FS, zero-network wrapper for
// exePath using facts. It returns (nil, nil) when facts reports no enforcing
// sandbox backend on this host (host parity fallback).
func NewCodeWorkerWrapper(facts HostFacts, exePath string) (*CodeWorkerWrapper, error) {
	switch facts.OS {
	case "linux":
		if !facts.BwrapAvailable() || facts.BwrapPath == "" {
			return nil, nil
		}
		if !filepath.IsAbs(facts.BwrapPath) {
			return nil, fmt.Errorf("sandbox: bwrap binary path %q must be absolute", facts.BwrapPath)
		}
		if !filepath.IsAbs(exePath) {
			return nil, fmt.Errorf("sandbox: code worker executable path %q must be absolute", exePath)
		}
		resolvedExe := canonicalizeLongestPrefix(exePath, filepath.EvalSymlinks)
		return &CodeWorkerWrapper{
			backend:     BackendBwrap,
			bwrapPath:   facts.BwrapPath,
			resolvedExe: resolvedExe,
			dynamicELF:  isDynamicallyLinkedELF(resolvedExe),
		}, nil

	case "darwin":
		if !facts.SeatbeltAvailable() {
			return nil, nil
		}
		if !filepath.IsAbs(facts.SandboxExecPath) {
			return nil, fmt.Errorf("sandbox: sandbox-exec binary path %q must be absolute", facts.SandboxExecPath)
		}
		if !filepath.IsAbs(exePath) {
			return nil, fmt.Errorf("sandbox: code worker executable path %q must be absolute", exePath)
		}
		canon := func(p string) string {
			return canonicalizeLongestPrefix(p, filepath.EvalSymlinks)
		}
		policy, params := CodeWorkerSeatbeltPolicy(exePath, canon)
		return &CodeWorkerWrapper{
			backend:        BackendSeatbelt,
			resolvedExe:    params[0].Path,
			seatbeltPolicy: policy,
			seatbeltParams: params,
		}, nil

	default:
		return nil, nil
	}
}

// Wrap rewrites argv (for example []string{exePath, "_code-worker"}) into the
// confined executable name and argument vector ready for exec.Command or
// execenv.PipeArgvExecutor.SpawnPipeArgv.
func (w *CodeWorkerWrapper) Wrap(argv []string) (name string, args []string, err error) {
	if len(argv) == 0 {
		return "", nil, errors.New("sandbox: code worker argv must not be empty")
	}
	if w == nil {
		return argv[0], slices.Clone(argv[1:]), nil
	}

	switch w.backend {
	case BackendBwrap:
		bwrapArgs := make([]string, 0, 24+len(argv))
		bwrapArgs = append(bwrapArgs,
			"--unshare-user",
			"--unshare-pid",
			"--unshare-net",
			"--die-with-parent",
			"--new-session",
			"--as-pid-1",
			"--tmpfs", "/",
			"--dev", "/dev",
			"--proc", "/proc",
			"--ro-bind", w.resolvedExe, "/evener",
		)
		if w.dynamicELF {
			exists := w.pathExists
			if exists == nil {
				exists = pathExists
			}
			for _, dir := range dynamicELFLibDirs {
				if exists(dir) {
					bwrapArgs = append(bwrapArgs, "--ro-bind", dir, dir)
				}
			}
		}
		bwrapArgs = append(bwrapArgs, "--", "/evener")
		bwrapArgs = append(bwrapArgs, argv[1:]...)
		return w.bwrapPath, bwrapArgs, nil

	case BackendSeatbelt:
		cmdArgv := make([]string, 0, len(argv))
		cmdArgv = append(cmdArgv, w.resolvedExe)
		cmdArgv = append(cmdArgv, argv[1:]...)
		full := seatbeltArgs(codeWorkerSandboxExecPath, w.seatbeltPolicy, w.seatbeltParams, cmdArgv)
		return full[0], full[1:], nil

	default:
		return "", nil, fmt.Errorf("sandbox: unsupported code worker backend %s", w.backend)
	}
}

// isDynamicallyLinkedELF reports whether path is an ELF binary declaring a
// PT_INTERP dynamic linker segment. Non-ELF or unreadable files return false
// (fail closed: omit loader library binds).
func isDynamicallyLinkedELF(path string) bool {
	f, err := elf.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	for _, prog := range f.Progs {
		if prog.Type == elf.PT_INTERP {
			return true
		}
	}
	return false
}
