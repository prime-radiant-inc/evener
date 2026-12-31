//go:build linux || darwin

package hub

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	agentsandbox "primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostlock"
	"primeradiant.com/evener/identifier"
)

// The worker owns both directory streams. Deleted sessions and even entire
// buckets can be absent from PastIndex while they still contain stages.
type transcriptStageReaper struct {
	projects, sessions *os.File
	inspect            hostlock.FilesystemInspector
}

func (r *transcriptStageReaper) close() {
	if r.sessions != nil {
		_ = r.sessions.Close()
		r.sessions = nil
	}
	if r.projects != nil {
		_ = r.projects.Close()
		r.projects = nil
	}
}

// step counts every name against the entry budget, including rejected names.
// Consume the cursor before attempting a stage so a busy slot cannot starve
// another project. Start a fresh pass on the wake after EOF.
func (r *transcriptStageReaper) step(ctx context.Context, projectsRoot string, entryBudget int) (bool, error) {
	if r.projects != nil && r.projects.Name() != projectsRoot {
		r.close()
	}
	if err := ctx.Err(); err != nil {
		r.close()
		return false, err
	}
	if entryBudget <= 0 || !filepath.IsAbs(projectsRoot) || filepath.Clean(projectsRoot) != projectsRoot {
		return false, nil
	}
	var err error
	if r.projects == nil {
		r.projects, err = r.openTranscriptReapDir(projectsRoot)
		if r.projects == nil {
			return false, err
		}
	} else if r.sessions != nil {
		// A parked directory can move outside the project tree between wakes.
		current, err := r.openTranscriptReapDir(r.sessions.Name())
		if current == nil {
			_ = r.sessions.Close()
			r.sessions = nil
			return false, err
		}
		scanned, scanErr := r.sessions.Stat()
		named, nameErr := current.Stat()
		_ = current.Close()
		if !os.SameFile(scanned, named) {
			_ = r.sessions.Close()
			r.sessions = nil
			return false, errors.Join(scanErr, nameErr)
		}
	}
	for entryBudget > 0 {
		if err := ctx.Err(); err != nil {
			r.close()
			return false, err
		}
		dir := r.sessions
		if dir == nil {
			dir = r.projects
		}
		names, err := dir.Readdirnames(1)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			if dir == r.projects {
				r.close()
				return false, err
			}
			_ = r.sessions.Close()
			r.sessions = nil
			if err != nil {
				return false, err
			}
			continue
		}
		entryBudget--
		name := names[0]
		if dir == r.projects {
			if identifier.ValidateProjectID(name) == nil {
				r.sessions, err = r.openTranscriptReapDir(schema.SessionsDir(filepath.Join(projectsRoot, name)))
				if err != nil {
					return false, err
				}
			}
			continue
		}
		if tried, err := transcript.ReapIdleStage(dir, name); tried || err != nil {
			return tried, err
		}
	}
	return false, nil
}

func (r *transcriptStageReaper) openTranscriptReapDir(path string) (*os.File, error) {
	fd, err := agentsandbox.OpenNoSymlinks(path, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, agentsandbox.ErrSymlinkComponent) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(fd), path)
	if err := hostlock.CheckStorage(path, r.inspect); err != nil {
		_ = dir.Close()
		if errors.Is(err, hostlock.ErrNonlocalStorage) {
			return nil, nil
		}
		return nil, err
	}
	return dir, nil
}
