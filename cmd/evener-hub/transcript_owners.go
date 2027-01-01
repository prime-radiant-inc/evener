//go:build linux || darwin

package hub

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

// The installation boundary prevents new legacy launches. Keep every possible
// earlier runtime until its native process generation exits, even if it drops
// its reservation or the hub can no longer see its rendezvous.
type transcriptOwners struct {
	legacy map[*daemonprocess.TranscriptProcess]map[string]bool
}

func (o *transcriptOwners) close() {
	for p := range o.legacy {
		_ = p.Close()
	}
	o.legacy = nil
}

// A false result defers this entire wake. A cold delivery can outlast the
// current journal edge, so protected sets only grow until exit.
func (o *transcriptOwners) refresh(ctx context.Context, past *hubcore.PastIndex, families *transcriptFamilyLookup, runDir string) (bool, error) {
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
		handled, safe, err := o.inspectLaunch(p, protected, runDir)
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
func (o *transcriptOwners) inspectLaunch(p *daemonprocess.TranscriptProcess, protected map[string]bool, runDir string) (handled, safe bool, err error) {
	var coordinated bool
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
			start, _ := p.StartTime()
			entry := transcriptServeEntry(runDir, argv[2:], p.PID(), start)
			coordinated = entry.CoordinatesTranscriptWrites
			handled, safe = true, coordinated || protectTranscriptServe(argv[2:], entry, protected)
		case "launch-check", "acp-mcp-helper", "_code-worker":
			handled, safe = true, true
		case "hub":
			handled, safe = true, transcriptHubIndependent(argv[2:])
		}
	})
	if err == nil && coordinated {
		delete(o.legacy, p)
		_ = p.Close()
	}
	return handled, safe, err
}

// Attach only proxies RPC. A serving hub can share our projects via state_glob
// regardless of its state root, and its config can change after startup.
func transcriptHubIndependent(args []string) bool {
	return len(args) > 0 && args[0] == "attach"
}

func transcriptServeEntry(runDir string, args []string, pid int, start time.Time) rendezvous.Entry {
	var override string
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if dir, _, ok := parseHubFlagValue(args, i, "run-dir"); ok {
			override = dir
		}
	}
	if override != "" {
		// The server's launch directory need not be the hub's.
		if !filepath.IsAbs(override) {
			return rendezvous.Entry{}
		}
		runDir = override
	}
	if runDir == "" {
		return rendezvous.Entry{}
	}
	entry, err := readTranscriptRegistration(rendezvous.ArtifactPath(runDir, pid), pid)
	if err != nil || entry.StartedAt.Before(start) {
		return rendezvous.Entry{}
	}
	if start.IsZero() {
		entry.CoordinatesTranscriptWrites = false
	}
	return entry
}

// A delayed delivery can outlive both the registration and the session locks.
// Remember the concrete sessions we observe for this process generation.
func protectTranscriptServe(args []string, entry rendezvous.Entry, protected map[string]bool) bool {
	for _, id := range forceStopAliases(entry) {
		if identifier.ValidateSessionID(id) == nil {
			protected[id] = true
		}
	}
	var resume string
	var resumeLast bool
	for i, arg := range args {
		flag, value, inline := strings.Cut(arg, "=")
		switch flag {
		case "--resume-last", "-resume-last":
			enabled, err := strconv.ParseBool(value)
			resumeLast = !inline || err != nil || enabled
		case "--resume-with", "-resume-with":
			return len(protected) != 0
		case "--resume", "-resume":
			if !inline {
				if i+1 == len(args) {
					return false
				}
				value = args[i+1]
			}
			resume = value
		}
	}
	// ResolveSessionMeta gives --resume-last precedence over any explicit ID.
	if resumeLast {
		return len(protected) != 0
	}
	if resume != "" {
		if identifier.ValidateSessionID(resume) != nil {
			return false
		}
		protected[resume] = true
	}
	return true
}

func (o *transcriptOwners) protects(members []hubcore.PastEntry, unlaunched map[string]bool) bool {
	for _, protected := range o.legacy {
		for id := range unlaunched {
			if protected[id] {
				return true
			}
		}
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
