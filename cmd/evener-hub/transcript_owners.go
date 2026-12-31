//go:build linux || darwin

package hub

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/daemonprocess"
)

// The installation boundary prevents new legacy launches. Keep every possible
// earlier runtime until its native process generation exits, even if it drops
// its reservation or the hub can no longer see its rendezvous.
type transcriptOwners struct {
	legacy map[*daemonprocess.TranscriptProcess]map[string]bool
	oldest time.Time
}

func (o *transcriptOwners) close() {
	for p := range o.legacy {
		_ = p.Close()
	}
	o.legacy = nil
}

// A false result defers this entire wake. A cold delivery can outlast the
// current journal edge, so protected sets only grow until exit.
func (o *transcriptOwners) refresh(ctx context.Context, past *hubcore.PastIndex, families *transcriptFamilyLookup) (bool, error) {
	o.oldest = time.Time{}
	if o.legacy == nil {
		processes, err := daemonprocess.TranscriptCensus(ctx)
		if err != nil {
			return false, err
		}
		o.legacy = make(map[*daemonprocess.TranscriptProcess]map[string]bool, len(processes))
		for _, p := range processes {
			o.legacy[p] = make(map[string]bool)
		}
	}
	for p, protected := range o.legacy {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		exited, err := p.Exited()
		if err != nil {
			return false, err
		}
		if exited {
			delete(o.legacy, p)
			_ = p.Close()
			continue
		}
		handled, safe, err := o.inspectLaunch(p, protected)
		if err != nil || handled && !safe {
			return false, ctx.Err()
		}
		if handled {
			continue
		}
		var root hubcore.PastEntry
		owned, err := p.OwnsSession(func(argv []string) (string, string) {
			dir, id := transcriptResumeTarget(past, argv)
			if id != "" {
				root, _ = past.Lookup(id)
				if root.StateDir != dir {
					return "", ""
				}
			}
			return dir, id
		})
		if err != nil || !owned {
			return false, ctx.Err()
		}
		members, err := families.resolve(ctx, root)
		if err != nil {
			return false, err
		}
		for _, member := range members {
			protected[member.Row().ID] = true
		}
	}
	return true, ctx.Err()
}

// Unrecognized CLI launches still require a verified session reservation.
func (o *transcriptOwners) inspectLaunch(p *daemonprocess.TranscriptProcess, protected map[string]bool) (handled, safe bool, err error) {
	err = p.InspectLaunch(func(argv []string) {
		if len(argv) == 0 {
			return
		}
		// A replaced Mac executable can no longer be opened by path.
		// Normal managed launches still use the evener command name.
		if !p.IsCLI() && filepath.Base(argv[0]) != "evener" {
			handled, safe = true, true
			return
		}
		if len(argv) < 2 {
			return
		}
		switch argv[1] {
		case "serve":
			start, err := p.StartTime()
			handled, safe = true, err == nil && o.serve(argv[2:], start, protected)
		case "launch-check", "acp-mcp-helper", "_code-worker":
			handled, safe = true, true
		case "hub":
			handled, safe = true, transcriptHubIndependent(argv[2:])
		}
	})
	return handled, safe, err
}

// Attach only proxies RPC. A serving hub can share our projects via state_glob
// regardless of its state root, and its config can change after startup.
func transcriptHubIndependent(args []string) bool {
	return len(args) > 0 && args[0] == "attach"
}

// A fresh serve, including its clear successors, creates only newer sessions.
// An explicit resume also protects every candidate family containing its ID.
func (o *transcriptOwners) serve(args []string, start time.Time, protected map[string]bool) bool {
	if start.IsZero() {
		return false
	}
	for i, arg := range args {
		flag, value, inline := strings.Cut(arg, "=")
		switch flag {
		case "--resume-last", "-resume-last", "--resume-with", "-resume-with":
			return false
		case "--resume", "-resume":
			if !inline && i+1 < len(args) {
				value = args[i+1]
			}
			if identifier.ValidateSessionID(value) != nil {
				return false
			}
			protected[value] = true
		}
	}
	if o.oldest.IsZero() || start.Before(o.oldest) {
		o.oldest = start
	}
	return true
}

func (o *transcriptOwners) before(idle time.Time) time.Time {
	if !o.oldest.IsZero() && o.oldest.Before(idle) {
		return o.oldest
	}
	return idle
}

func (o *transcriptOwners) protects(members []hubcore.PastEntry) bool {
	for _, protected := range o.legacy {
		for _, member := range members {
			row := member.Row()
			if protected[row.ID] || row.IsSubagent && (protected[row.ParentSessionID] || protected[row.JobTreeRootSessionID]) {
				return true
			}
		}
	}
	return false
}

// transcriptResumeTarget recognizes only the one-shot CLI's explicit resume.
// A positional subcommand, implicit project lookup, fork, or unknown switch
// can change which histories the process can affect. This is a candidate for
// native ownership verification, never proof from arguments alone.
func transcriptResumeTarget(past *hubcore.PastIndex, argv []string) (dir, id string) {
	for i := 1; i < len(argv); i++ {
		switch argv[i] {
		case "--api-log=off", "--no-default-marketplaces", "--disable-memory":
		case "--resume", "--state-dir", "--model", "--sandbox", "--max-rounds":
			flag := argv[i]
			i++
			if i == len(argv) || argv[i] == "" || strings.HasPrefix(argv[i], "-") {
				return "", ""
			}
			switch flag {
			case "--state-dir":
				if dir != "" {
					return "", ""
				}
				dir = argv[i]
			case "--resume":
				if id != "" {
					return "", ""
				}
				id = argv[i]
			}
		default:
			if i != len(argv)-1 || strings.HasPrefix(argv[i], "-") {
				return "", ""
			}
		}
	}
	if identifier.ValidateSessionID(id) != nil || !filepath.IsAbs(dir) || dir != filepath.Clean(dir) ||
		filepath.Dir(dir) != filepath.Dir(past.StateGlob()) || identifier.ValidateProjectID(filepath.Base(dir)) != nil {
		return "", ""
	}
	entry, ok := past.Lookup(id)
	if !ok || entry.StateDir != dir || entry.Row().IsSubagent || entry.Row().ACPHarness != "" {
		return "", ""
	}
	return dir, id
}
