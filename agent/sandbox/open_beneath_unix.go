//go:build linux || darwin

package sandbox

import "errors"

// ErrEscapesRoot is the sentinel a component walk returns when a path would
// escape its anchoring root (the component-walk analogue of openat2's EXDEV
// under RESOLVE_BENEATH).
var ErrEscapesRoot = errors.New("path escapes sandbox root")

// ErrSymlinkComponent is the sentinel a component walk returns when it refused to
// traverse a component: a symlinked directory opened with O_DIRECTORY|O_NOFOLLOW
// surfaces as either ELOOP or ENOTDIR depending on kernel check order (and a real
// swap during a race can flip which), so the walks map BOTH to this one sentinel
// without a second, race-prone lstat — the open already refused to follow, and
// this only classifies the resulting error into a legible typed denial.
var ErrSymlinkComponent = errors.New("sandbox: refused non-traversable path component")
