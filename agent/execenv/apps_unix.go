//go:build darwin || linux

package execenv

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/execsupport/fsatomic"
)

// BindAppsDir creates a private authoring root under the trusted project state directory.
func (e *LocalExecutionEnvironment) BindAppsDir(state, rel string) error {
	if !fs.ValidPath(rel) || rel == "." || e.apps != nil {
		return fs.ErrInvalid
	}
	if err := fsatomic.MkdirAll(state, 0700); err != nil {
		return err
	}
	state, err := filepath.Abs(state)
	if err != nil {
		return err
	}
	state, err = filepath.EvalSymlinks(state)
	if err != nil {
		return err
	}
	host := newScratchSandboxFS(state)
	defer host.retire()
	base, err := host.rootFd(state)
	if err != nil {
		return err
	}
	if err := host.mkdirNode("display_html", filepath.Join(state, rel), 0o700, false, true); err != nil {
		return err
	}
	fd, err := openBeneathRoot(base, rel, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	dir := filepath.Join(state, rel)
	f := os.NewFile(uintptr(fd), dir)
	if err := e.installAppsDir(f); err != nil {
		_ = f.Close()
		return err
	}
	return nil
}

func (e *LocalExecutionEnvironment) installAppsDir(f *os.File) error {
	dir := f.Name()
	if e.Sandbox != nil {
		p := *e.Sandbox
		for _, scope := range []*sandbox.AccessScope{&p.FileTool, &p.Spawned} {
			scope.ReadRoots = append(slices.Clone(scope.ReadRoots), dir)
			if !p.WriteBlocked && p.Mode != sandbox.ModeReadOnly && slices.ContainsFunc(scope.WriteRoots, func(r string) bool { return pathWithinRoot(e.RootDir, r) }) {
				scope.WriteRoots = append(slices.Clone(scope.WriteRoots), dir)
			}
		}
		if e.Wrapper != nil {
			w, err := applyWrapperPolicy(e.Wrapper, p)
			if err != nil {
				return err
			}
			e.Wrapper = w
		}
		e.Sandbox = &p
		e.invalidateSandboxFS()
	}
	e.apps = f
	return nil
}

// OpenHTMLApp opens one display's source tree inside the bound authoring root.
func (e *LocalExecutionEnvironment) OpenHTMLApp(rel string) (*os.File, error) {
	if e.apps == nil || !fs.ValidPath(rel) || rel == "." {
		return nil, fs.ErrInvalid
	}
	abs := filepath.Join(e.AppsDir(), rel)
	if e.Sandbox != nil && !e.Sandbox.FileToolCanRead(abs) {
		return nil, fs.ErrPermission
	}
	fd, err := openRelativeToFile(e.apps, rel, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), abs)
	if e.Sandbox != nil && e.Sandbox.FileToolConfined() {
		canon, err := canonicalPathForFd(fd)
		if err != nil || !e.Sandbox.FileToolCanRead(canon) {
			_ = f.Close()
			return nil, fs.ErrPermission
		}
	}
	return f, nil
}

// Hold the descriptor against close until the kernel has opened the new one.
func openRelativeToFile(root *os.File, rel string, flags int) (int, error) {
	raw, err := root.SyscallConn()
	if err != nil {
		return -1, err
	}
	var fd int
	var openErr error
	if err := raw.Control(func(anchor uintptr) { fd, openErr = openBeneathRoot(int(anchor), rel, flags, 0) }); err != nil {
		return -1, err
	}
	return fd, openErr
}
