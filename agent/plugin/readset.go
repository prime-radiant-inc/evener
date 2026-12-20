package plugin

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"syscall"
	"time"

	"primeradiant.com/evener/internal/apptranscript"
)

// ReadStamp is the stat identity of one validation input whose state can
// change Broken: the manifest, agent and command components, and hook files.
// Validation records such paths wherever they resolve — including outside
// the plugin directory through manifest overrides, plugin-root expansions,
// and symlinks — plus the class of any failed stat. The hub's notices gate
// keys its cached broken-plugin answer on that recorded read set.
type ReadStamp struct {
	Path      string
	Exists    bool
	StatError string
	Mode      os.FileMode
	ModTime   time.Time
	Size      int64
	Change    string
}

// readRecorder collects the (path, stat) identity of every manifest,
// component, and hook input recorded during a load. A nil recorder records
// nothing and leaves the load exactly as it was before validation kept a read
// set.
type readRecorder struct {
	recorded []ReadStamp
	seen     map[string]bool
}

// StatErrorClass names the class of a stat error so a missing path and a
// path whose lookup failed another way — permission denied, a non-directory
// in the route, a symlink loop — are distinct identities. The empty string
// means the stat succeeded.
func StatErrorClass(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "not-exist"
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	case errors.Is(err, syscall.ENOTDIR):
		return "not-directory"
	case errors.Is(err, syscall.ELOOP):
		return "loop"
	default:
		return "error"
	}
}

// NewReadStamp builds the identity of path from a stat result. A failed stat
// records the error class, not a generic missing identity, so a path moving
// between missing and unreadable or blocked paths moves the identity too.
func NewReadStamp(path string, info os.FileInfo, err error) ReadStamp {
	stamp := ReadStamp{Path: path}
	if err != nil {
		stamp.StatError = StatErrorClass(err)
		return stamp
	}
	if info == nil {
		stamp.StatError = "error"
		return stamp
	}
	stamp.Exists = true
	stamp.Mode = info.Mode()
	stamp.ModTime = info.ModTime()
	stamp.Size = info.Size()
	stamp.Change = apptranscript.FileChangeIdentity(info)
	return stamp
}

// add records path's identity once, at its first consultation. Recording the
// first stat, before the read it describes, means an edit landing while the
// load runs shows up as a difference between the recorded stamp and the
// gate's post-stat instead of being pinned as the identity the answer was
// read under.
func (r *readRecorder) add(path string, info os.FileInfo, err error) {
	if r == nil || r.seen[path] {
		return
	}
	if r.seen == nil {
		r.seen = map[string]bool{}
	}
	r.seen[path] = true
	r.recorded = append(r.recorded, NewReadStamp(path, info, err))
}

// stat calls pluginStat and records the path's identity.
func (r *readRecorder) stat(path string) (os.FileInfo, error) {
	info, err := pluginStat(path)
	r.add(path, info, err)
	return info, err
}

// record stats path for its identity alone.
func (r *readRecorder) record(path string) {
	if r == nil || r.seen[path] {
		return
	}
	info, err := pluginStat(path)
	r.add(path, info, err)
}

// readFile records path before reading it through pluginReadFile.
func (r *readRecorder) readFile(path string) ([]byte, error) {
	r.record(path)
	return pluginReadFile(path)
}

// readDir records the directory before enumerating it through pluginReadDir.
func (r *readRecorder) readDir(path string) ([]os.DirEntry, error) {
	r.record(path)
	return pluginReadDir(path)
}

// stamps returns the recorded identities in consultation order, nil for a
// nil recorder.
func (r *readRecorder) stamps() []ReadStamp {
	if r == nil {
		return nil
	}
	return slices.Clone(r.recorded)
}
