//go:build linux || darwin

package daemonprocess

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/procgroup"
)

var errTranscriptVisibility = errors.New("incomplete transcript process evidence")
var errProtectedProcess = errors.New("process outside normal transcript launches")

// TranscriptProcess is an overestimate of one surviving runtime. Its caller
// serializes inspection, exit checks and Close. It never stores arguments.
type TranscriptProcess struct {
	pid    int
	handle processHandle
	image  transcriptImageID
	cli    *os.File // pins the verified image against inode reuse across exec
}

func (p *TranscriptProcess) PID() int { return p.pid }

func (p *TranscriptProcess) Exited() (bool, error) { return p.handle.exited() }

func (p *TranscriptProcess) Close() error {
	var err error
	if p.cli != nil {
		err = p.cli.Close()
	}
	return errors.Join(err, p.handle.close())
}

// TranscriptCensus runs after the managed launch boundary: no new legacy
// runtime can start. Only a complete pass transfers ownership of the handles.
// The caller must retry errors and separately account for inherited writers.
func TranscriptCensus(ctx context.Context) ([]*TranscriptProcess, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pids, err := transcriptPIDs(ctx)
	if err != nil {
		return nil, err
	}
	return transcriptCensus(ctx, pids, os.Getpid())
}

func transcriptCensus(ctx context.Context, pids []int, self int) ([]*TranscriptProcess, error) {
	seen := make(map[int]bool, len(pids))
	for _, pid := range pids {
		if pid <= 0 || seen[pid] {
			return nil, errTranscriptVisibility
		}
		seen[pid] = true
	}
	if !seen[self] {
		return nil, errTranscriptVisibility
	}
	current, err := transcriptRunningID(self)
	if err != nil || current == (transcriptImageID{}) {
		return nil, errTranscriptVisibility
	}
	var survivors []*TranscriptProcess
	for _, pid := range pids {
		if pid == self {
			continue
		}
		if err = ctx.Err(); err != nil {
			break
		}
		var h processHandle
		h, err = nativeBind(pid)
		if errors.Is(err, ErrExited) {
			err = nil
			continue
		}
		if err != nil {
			break
		}
		p := &TranscriptProcess{pid: pid, handle: h}
		keep, probeErr := p.probe(ctx, current)
		gone, exitErr := p.Exited()
		if gone || exitErr != nil || probeErr != nil || !keep {
			_ = p.Close()
			if exitErr != nil || (!gone && probeErr != nil) {
				err = errTranscriptVisibility
				break
			}
			continue
		}
		survivors = append(survivors, p)
	}
	if err = errors.Join(err, ctx.Err()); err != nil {
		for _, p := range survivors {
			_ = p.Close()
		}
		return nil, err
	}
	return survivors, nil
}

func (p *TranscriptProcess) probe(ctx context.Context, current transcriptImageID) (bool, error) {
	local, err := transcriptLocalUser(p.pid)
	if err != nil || !local {
		return false, err
	}
	p.image, err = transcriptRunningID(p.pid)
	if errors.Is(err, errProtectedProcess) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if p.image == current {
		return false, p.verify()
	}
	if file, err := transcriptOpenImage(p.pid, p.image); err == nil {
		class := transcriptClassify(&transcriptReader{ctx, file, 8 << 20}, p.image)
		if class == transcriptCLI {
			p.cli = file
		} else {
			_ = file.Close()
		}
		return class != transcriptUnrelated, p.verify()
	}
	// Keep the generation even if the image file is inaccessible or replaced.
	return true, nil
}

// A pidfd survives exec. Bracket every narrow observation with the running
// image and credentials, then check generation last to catch PID reuse.
func (p *TranscriptProcess) verify() error {
	id, err := transcriptRunningID(p.pid)
	if err != nil || id != p.image {
		return errTranscriptVisibility
	}
	local, err := transcriptLocalUser(p.pid)
	if err != nil || !local {
		return errTranscriptVisibility
	}
	if gone, err := p.Exited(); err != nil || gone {
		return errTranscriptVisibility
	}
	return nil
}

// IsCLI reports whether the census identified the executable as an Evener CLI.
func (p *TranscriptProcess) IsCLI() bool { return p.cli != nil }

// StateRoot resolves a peer hub's launch state root without exposing its environment.
func (p *TranscriptProcess) StateRoot() (string, error) {
	if err := p.verify(); err != nil {
		return "", err
	}
	data, err := transcriptEnvironment(p.pid)
	if err != nil || p.verify() != nil {
		return "", errTranscriptVisibility
	}
	lookup := func(name string) string {
		prefix := []byte(name + "=")
		for entry := range bytes.SplitSeq(data, []byte{0}) {
			if len(entry) == 0 {
				break
			}
			if value, ok := bytes.CutPrefix(entry, prefix); ok {
				return string(value)
			}
		}
		return ""
	}
	return userdirs.StateRoot(lookup(envvars.XDGStateHome.Name), func() (string, error) {
		return lookup(envvars.Home.Name), nil
	})
}

// StartTime reports the bound generation's native start time. Linux boot
// time and start ticks round down, so a process may appear slightly older.
func (p *TranscriptProcess) StartTime() (time.Time, error) {
	if err := p.verify(); err != nil {
		return time.Time{}, err
	}
	started, ok := procgroup.ProcessStartTime(p.pid)
	if !ok || p.verify() != nil {
		return time.Time{}, errTranscriptVisibility
	}
	return started, nil
}

// InspectArgs calls visit only for a verified Evener command. Do not retain
// argv or use the result unless InspectArgs returns nil.
func (p *TranscriptProcess) InspectArgs(visit func(argv []string)) error {
	if !p.IsCLI() {
		return errTranscriptVisibility
	}
	return p.InspectLaunch(visit)
}

// InspectLaunch exposes a same-user launch even when its executable file is
// unavailable. Arguments do not prove command identity. Never log or retain
// argv, and discard the observation unless InspectLaunch returns nil.
func (p *TranscriptProcess) InspectLaunch(visit func(argv []string)) error {
	if err := p.verify(); err != nil {
		return err
	}
	argv, err := transcriptArguments(p.pid)
	if err != nil || p.verify() != nil {
		return errTranscriptVisibility
	}
	visit(argv)
	return p.verify()
}

// OwnsSession additionally requires the command's live canonical API-log
// lock. resolve may decline by returning empty strings; it must not retain argv.
func (p *TranscriptProcess) OwnsSession(resolve func(argv []string) (stateDir, sessionID string)) (bool, error) {
	var owned bool
	var lockErr error
	err := p.InspectArgs(func(argv []string) {
		dir, id := resolve(argv)
		if !filepath.IsAbs(dir) || schema.ValidateSessionID(id) != nil {
			return
		}
		path := schema.SessionAPILogPath(dir, id)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return
		}
		owned, lockErr = transcriptOwnsLog(Target{PID: p.pid, StateDir: dir, SessionID: id})
		after, err := os.Lstat(path)
		owned = owned && err == nil && os.SameFile(info, after)
	})
	if err != nil || lockErr != nil {
		return false, errTranscriptVisibility
	}
	return owned, nil
}

type transcriptClass uint8

const (
	transcriptUnknown transcriptClass = iota
	transcriptUnrelated
	transcriptCLI
)

// Bound random reads of executable metadata, including scans by debug/buildinfo.
type transcriptReader struct {
	ctx  context.Context
	file *os.File
	left int
}

func (r *transcriptReader) ReadAt(b []byte, off int64) (int, error) {
	if len(b) > r.left || r.ctx.Err() != nil {
		return 0, errTranscriptVisibility
	}
	r.left -= len(b)
	return r.file.ReadAt(b, off)
}

func transcriptGoClass(r io.ReaderAt) transcriptClass {
	info, err := buildinfo.Read(r)
	if err != nil || info.Path == "" || info.Path == "command-line-arguments" {
		return transcriptUnknown
	}
	if info.Path == "primeradiant.com/evener/cmd/evener" {
		return transcriptCLI
	}
	for _, prefix := range []string{"primeradiant.com/evener", "primeradiant.com/serf", "github.com/prime-radiant/serf"} {
		if strings.HasPrefix(info.Path, prefix) || strings.HasPrefix(info.Main.Path, prefix) {
			return transcriptUnknown
		}
		for _, dep := range info.Deps {
			if strings.HasPrefix(dep.Path, prefix) {
				return transcriptUnknown
			}
		}
	}
	return transcriptUnrelated
}
