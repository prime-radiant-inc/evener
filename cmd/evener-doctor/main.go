// Package doctor is the read-only forensic data plane of evener's doctoring
// system: a thin main over the agent/doctor package. It resolves a session
// selector and inspects settled on-disk state — transcript, private API log,
// meta, jobs.jsonl, and the client-mutation store —
// with the same folds and types the evener runtime uses, so a schema change either
// flows through automatically or fails to compile.
//
// It ships as the `evener doctor` subcommand.
//
// Usage:
//
//	evener doctor locate     <selector>
//	evener doctor transcript <selector> [--count <tool>] [--health] [--format outline|markdown] [--range last:N|start:N|N-M] [--text-max N] [--full-text]
//	evener doctor apilog     <selector> [--empty] [--errors] [--cache-spikes [--threshold N]] [--summary] [--validate] [--health]
//	evener doctor jobs       <selector> [--job <id>]
//	evener doctor mutations  <selector>
//	evener doctor watches    <selector> [--watch <id>] [--self-loops]
//	evener doctor tree       <selector> [--depth N] [--observers]
//	evener doctor turnids    [--since DUR] [--bucket B | --all] [--json]  (no selector — sweeps every session under the state root)
//	evener doctor sessions   [--since DUR] [--bucket B | --all] [--json]  (no selector — enumerates every session, or one --bucket's, under the state root)
//	evener doctor audit      --runbook NAME (--sessions <sel,...> | --since DUR) [--json]  (no selector — batch runbook driver over a session set)
//	evener doctor schedules  [--hub-config PATH | --schedules-dir PATH] [--state-dir PATH] [--json]  (no selector — read-only scheduled-jobs health check)
//	evener doctor harnesses  [--harness ID] [--json]  (no selector, no --state-dir — ACP harness launch readiness and latest launch failure for the host state root)
//
// A selector is "", local:<id>, proj:<project-id>:<id>, or a bare <id> (searched across buckets). Common flags:
// --state-dir <path> (overrides EVENER_STATE_DIR / XDG default) and --json.
package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	_ "time/tzdata" // Embed IANA timezone database so schedule zones resolve without host zoneinfo.

	"github.com/BurntSushi/toml"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/bundled"
	"primeradiant.com/evener/internal/plugins"
)

func Run(args []string, _ io.Reader, stdout, stderr io.Writer) int {
	return run(args, stdout, stderr)
}

var doctorLocate = doctor.Locate

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "locate":
		return cmdLocate(rest, stdout, stderr)
	case "reconstruct":
		return cmdReconstruct(rest, stdout, stderr)
	case "transcript":
		return cmdTranscript(rest, stdout, stderr)
	case "apilog":
		return cmdAPILog(rest, stdout, stderr)
	case "jobs":
		return cmdJobs(rest, stdout, stderr)
	case "mutations":
		return cmdMutations(rest, stdout, stderr)
	case "watches":
		return cmdWatches(rest, stdout, stderr)
	case "tree":
		return cmdTree(rest, stdout, stderr)
	case "turnids":
		return cmdTurnIDs(rest, stdout, stderr)
	case "sessions":
		return cmdSessions(rest, stdout, stderr)
	case "audit":
		return cmdAudit(rest, stdout, stderr)
	case "plugins":
		return cmdPlugins(rest, stdout, stderr)
	case "schedules":
		return cmdSchedules(rest, stdout, stderr)
	case "lifecycle":
		return cmdLifecycle(rest, stdout, stderr)
	case "harnesses":
		return cmdHarnesses(rest, stdout, stderr)
	case "-h", "--help", "help":
		return usage(stdout)
	default:
		if code := writef(stderr, "evener doctor: unknown subcommand %q\n\n", sub); code != 0 {
			return code
		}
		if code := usage(stderr); code != 0 {
			return code
		}
		return 2
	}
}

func usage(w io.Writer) int {
	return writef(w, `evener doctor — read-only forensic inspector for evener sessions, jobs, and watches

USAGE:
  evener doctor <subcommand> <selector> [flags]

SUBCOMMANDS:
  locate      resolve a selector to its transcript/API-log/meta/jobs/mutations paths
  reconstruct stage a lost transcript from an AgentsView archive and surviving metadata (never changes live state)
  transcript  render a session's turns; --count <tool> prints the structural call count; --health prints mechanical per-session health metrics
  apilog      API-call diagnostics: per-call tokens/latency, empties, errors, cache spikes; --health prints a one-line API-health verdict
  jobs        job inspector: every job the session ran, with status, reason, exit code, output bytes, and timings
  mutations   client-mutation store: the journal of every client mutation the daemon accepted or rejected, plus the durable input queue
  watches     watch/delivery inspector: distinct deliveries, provenance, breaker telemetry (self-influence depth, runaway drops)
  tree        parent ↔ delegate/observer session tree across buckets
  turnids     sweep every session for reserved turn ids minted inside the transcript's entry-index namespace (no selector — the whole state root is the question)
  sessions    enumerate every session (or one --bucket's), sorted by last activity, for batch forensic studies (no selector)
  audit       run a runbook's mechanical checks across a session set, emitting deduped, contract-valid Findings (no selector — see "evener doctor audit -h")
  plugins     plugin-store health check: registry/disk drift, marketplace health, component validity, auto-upgrade sanity (no selector — see "evener doctor plugins -h")
  schedules   scheduled-jobs health check: next fire, overdue/stuck runs, missing/drifted sessions, TOML and state errors (no selector — see "evener doctor schedules -h")
  lifecycle   the declared state machines: states, classes, terminality and legal transitions (no selector)
  harnesses   ACP harness launch readiness and each profile's latest launch failure, for the host state root (no selector, no --state-dir)

SELECTOR:
  "" | current  (rejected — name a session)   local:<id>   proj:<project-id>:<id>   <id> (searched across buckets)

COMMON FLAGS:
  --state-dir <path>   state root (default: %s, then %s, then ~/.local/state)
  --json               emit JSON instead of the human summary

Run "evener doctor <subcommand> -h" for subcommand flags.
`, envvars.EVENERStateDir.Name, envvars.XDGStateHome.Name)
}

func writef(w io.Writer, format string, args ...any) int {
	if _, err := fmt.Fprintf(w, format, args...); err != nil {
		return 1
	}
	return 0
}

func writeln(w io.Writer, args ...any) int {
	if _, err := fmt.Fprintln(w, args...); err != nil {
		return 1
	}
	return 0
}

func writeText(w io.Writer, text string) int {
	if _, err := fmt.Fprint(w, text); err != nil {
		return 1
	}
	return 0
}

// stateFlags registers the flags every subcommand shares and returns the set.
func stateFlags(name string, stderr io.Writer) (*flag.FlagSet, *string, *bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateDir := fs.String("state-dir", "", fmt.Sprintf("state root (default: %s / %s / ~/.local/state)", envvars.EVENERStateDir.Name, envvars.XDGStateHome.Name))
	asJSON := fs.Bool("json", false, "emit JSON instead of the human summary")
	return fs, stateDir, asJSON
}

// parseSelectorAndFlags parses flags while supporting the documented
// `evener-doctor <cmd> <selector> [flags]` form (selector first — the form the
// skill docs and the doctor persona use), as well as `<cmd> [flags] <selector>`.
// Go's flag package stops at the first non-flag arg, so a bare leading selector
// is peeled off before parsing the rest. Returns the selector and a process exit
// code (0 to proceed, 2 on a flag parse error).
func parseSelectorAndFlags(fs *flag.FlagSet, args []string) (string, int) {
	var selector string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		selector = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return "", 2
	}
	if selector == "" && fs.NArg() > 0 {
		selector = fs.Arg(0)
	}
	return selector, 0
}

func emitJSON(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		_ = writeln(w, "evener doctor: encode json:", err)
		return 1
	}
	return 0
}

func fail(stderr io.Writer, sub string, err error) int {
	if code := writef(stderr, "evener doctor %s: %v\n", sub, err); code != 0 {
		return code
	}
	return 1
}

func cmdLocate(args []string, stdout, stderr io.Writer) int {
	fs, stateDir, asJSON := stateFlags("locate", stderr)
	sel, code := parseSelectorAndFlags(fs, args)
	if code != 0 {
		return code
	}
	base, err := doctor.ResolveStateBase(*stateDir)
	if err != nil {
		return fail(stderr, "state", err)
	}
	paths, err := doctorLocate(base, sel)
	if err != nil {
		return fail(stderr, "locate", err)
	}
	if *asJSON {
		return emitJSON(stdout, paths)
	}
	bucket := paths.ProjectID
	if bucket == "" {
		bucket = "(override root)"
	}
	return writef(stdout, "session %s\n  ref:        %s\n  transcript: %s\n  api log:    %s\n  meta:       %s\n  jobs:       %s\n  mutations:  %s\n  bucket:     %s\n",
		paths.SessionID, paths.TranscriptRef, paths.TranscriptPath, paths.APILogPath, paths.MetaPath, paths.JobsPath, paths.MutationsPath, bucket)
}

func cmdTranscript(args []string, stdout, stderr io.Writer) int {
	fs, stateDir, asJSON := stateFlags("transcript", stderr)
	count := fs.String("count", "", "print the structural invocation count of this tool name and exit")
	health := fs.Bool("health", false, "print mechanical per-session health metrics (tool errors, identical-run loops, truncation, steering, jobs, stale notifications) and exit")
	format := fs.String("format", "markdown", "render format: outline | markdown")
	rangeArg := fs.String("range", "", "window of read_transcript turn numbers: last:N | start:N | N-M")
	textMax := fs.Int("text-max", doctor.DefaultTextMax, "byte cap on each turn's rendered text and each tool-result preview")
	fullText := fs.Bool("full-text", false, "render every turn's text and tool-result preview whole, with no byte cap; takes precedence over --text-max. Reads past the cap that hides a repetition loop inside one response, whose repeated calls are salvaged into turn text and so are counted by no tool-call metric -- narrow with --range first, a turn can run to tens of kilobytes")
	sel, code := parseSelectorAndFlags(fs, args)
	if code != 0 {
		return code
	}
	base, err := doctor.ResolveStateBase(*stateDir)
	if err != nil {
		return fail(stderr, "state", err)
	}

	if *count != "" {
		res, err := doctor.Count(context.Background(), base, sel, *count)
		if err != nil {
			return fail(stderr, "transcript", err)
		}
		if *asJSON {
			return emitJSON(stdout, res)
		}
		return writeln(stdout, doctor.RenderCount(res))
	}

	if *health {
		res, err := doctor.TranscriptHealth(context.Background(), base, sel)
		if err != nil {
			return fail(stderr, "transcript", err)
		}
		if *asJSON {
			return emitJSON(stdout, res)
		}
		return writeText(stdout, doctor.RenderHealth(res))
	}

	// A non-positive cap reads as "no cap" by the usual CLI convention, but the
	// library spells unbounded as --full-text; silently applying the 200-byte
	// default instead would hide the very loop this flag exists to expose. The
	// check guards only this render: --full-text takes precedence over
	// --text-max, and --count/--health never consume the cap at all.
	if !*fullText && *textMax <= 0 {
		return fail(stderr, "transcript", errors.New("--text-max must be positive; use --full-text to render turns with no cap"))
	}

	opts := doctor.TranscriptOpts{Format: *format, Range: *rangeArg, TextMax: *textMax}
	if *fullText {
		opts.TextMax = doctor.TextMaxFull
	}
	res, err := doctor.Transcript(context.Background(), base, sel, opts)
	if err != nil {
		return fail(stderr, "transcript", err)
	}
	if *asJSON {
		return emitJSON(stdout, res)
	}
	return writeText(stdout, doctor.RenderTranscript(res, *format))
}

func cmdAPILog(args []string, stdout, stderr io.Writer) int {
	fs, stateDir, asJSON := stateFlags("apilog", stderr)
	empty := fs.Bool("empty", false, "only empty responses (no text, no tool calls)")
	errorsOnly := fs.Bool("errors", false, "only failed calls")
	cacheSpikes := fs.Bool("cache-spikes", false, "only calls whose uncached input >= --threshold")
	threshold := fs.Int("threshold", 0, "uncached-input-token floor for --cache-spikes (default 50000)")
	summary := fs.Bool("summary", false, "render only the per-session aggregate")
	recompute := fs.Bool("recompute", false, "re-extract text/tool-call counts from stored response bodies for rows recorded as empty (TextLength=0, ToolCalls=0) but with a stored body -- historical records from before the accumulated-item settlement fix; adds recomputed_txt/recomputed_tools columns and a recomputed_nonempty total")
	validate := fs.Bool("validate", false, "whole-history integrity scan: strictly decode every record offset zero..EOF via apilog.Decoder and report every corrupt/malformed/oversized/unsupported record with its offset (explicit diagnostics, proportional to file size; ignores --empty/--errors/--cache-spikes/--threshold/--summary; exits nonzero if any problem is found)")
	health := fs.Bool("health", false, "one-line API-health verdict: attempts, recorded_empty (see its caveat), retry_storm_groups (attempt groups with >=3 attempts), unsettled_groups, errors_by_class (quota/permanent/retryable — quota is meaningful only for logs from a current build, see its caveat) and exit; ignores --recompute/--empty/--errors/--summary; --validate takes precedence over --health")
	sel, code := parseSelectorAndFlags(fs, args)
	if code != 0 {
		return code
	}
	base, err := doctor.ResolveStateBase(*stateDir)
	if err != nil {
		return fail(stderr, "state", err)
	}

	if *validate {
		res, err := doctor.ValidateAPILog(base, sel)
		if err != nil {
			return fail(stderr, "apilog", err)
		}
		if *asJSON {
			code = emitJSON(stdout, res)
		} else {
			code = writeText(stdout, doctor.RenderAPILogValidation(res))
		}
		if code != 0 {
			return code
		}
		if !res.Clean {
			return 1
		}
		return 0
	}

	if *health {
		res, err := doctor.APIHealth(context.Background(), base, sel)
		if err != nil {
			return fail(stderr, "apilog", err)
		}
		if *asJSON {
			return emitJSON(stdout, res)
		}
		return writeText(stdout, doctor.RenderAPIHealth(res))
	}

	opts := doctor.APILogOpts{
		EmptyOnly:      *empty,
		ErrorsOnly:     *errorsOnly,
		CacheSpikes:    *cacheSpikes,
		SpikeThreshold: *threshold,
		SummaryOnly:    *summary,
		Recompute:      *recompute,
	}
	res, err := doctor.APILog(context.Background(), base, sel, opts)
	if err != nil {
		return fail(stderr, "apilog", err)
	}
	if *asJSON {
		return emitJSON(stdout, res)
	}
	return writeText(stdout, doctor.RenderAPILog(res, opts))
}

func cmdJobs(args []string, stdout, stderr io.Writer) int {
	fs, stateDir, asJSON := stateFlags("jobs", stderr)
	jobID := fs.String("job", "", "scope to one job_id")
	sel, code := parseSelectorAndFlags(fs, args)
	if code != 0 {
		return code
	}
	base, err := doctor.ResolveStateBase(*stateDir)
	if err != nil {
		return fail(stderr, "state", err)
	}
	res, err := doctor.Jobs(context.Background(), base, sel, doctor.JobOpts{JobID: *jobID})
	if err != nil {
		return fail(stderr, "jobs", err)
	}
	if *asJSON {
		return emitJSON(stdout, res)
	}
	return writeText(stdout, doctor.RenderJobs(res))
}

// cmdMutations reports the session's durable client-mutation store — the
// journal of every client mutation the daemon accepted and every one it
// rejected. It takes no filters: the whole store is the evidence.
func cmdMutations(args []string, stdout, stderr io.Writer) int {
	fs, stateDir, asJSON := stateFlags("mutations", stderr)
	sel, code := parseSelectorAndFlags(fs, args)
	if code != 0 {
		return code
	}
	base, err := doctor.ResolveStateBase(*stateDir)
	if err != nil {
		return fail(stderr, "state", err)
	}
	res, err := doctor.Mutations(base, sel)
	if err != nil {
		return fail(stderr, "mutations", err)
	}
	if *asJSON {
		return emitJSON(stdout, res)
	}
	return writeText(stdout, doctor.RenderMutations(res))
}

func cmdWatches(args []string, stdout, stderr io.Writer) int {
	fs, stateDir, asJSON := stateFlags("watches", stderr)
	watchID := fs.String("watch", "", "scope to one watch_id")
	selfLoops := fs.Bool("self-loops", false, "only watches where the runaway fuse fired (bounded self-influence is normal and not returned)")
	sel, code := parseSelectorAndFlags(fs, args)
	if code != 0 {
		return code
	}
	base, err := doctor.ResolveStateBase(*stateDir)
	if err != nil {
		return fail(stderr, "state", err)
	}
	res, err := doctor.Watches(context.Background(), base, sel, doctor.WatchOpts{WatchID: *watchID, SelfLoopsOnly: *selfLoops})
	if err != nil {
		return fail(stderr, "watches", err)
	}
	if *asJSON {
		return emitJSON(stdout, res)
	}
	return writeText(stdout, doctor.RenderWatches(res))
}

func cmdTree(args []string, stdout, stderr io.Writer) int {
	fs, stateDir, asJSON := stateFlags("tree", stderr)
	depth := fs.Int("depth", 0, "max depth (0 = unlimited)")
	observers := fs.Bool("observers", false, "include observer edges, not just delegate edges")
	sel, code := parseSelectorAndFlags(fs, args)
	if code != 0 {
		return code
	}
	base, err := doctor.ResolveStateBase(*stateDir)
	if err != nil {
		return fail(stderr, "state", err)
	}
	res, err := doctor.Tree(context.Background(), base, sel, doctor.TreeOpts{Depth: *depth, Observers: *observers})
	if err != nil {
		return fail(stderr, "tree", err)
	}
	if *asJSON {
		return emitJSON(stdout, res)
	}
	return writeText(stdout, doctor.RenderTree(res))
}

// cmdTurnIDs sweeps every session under the state root for reserved turn ids
// minted inside the transcript's entry-index namespace — the pre-namespace
// shape that makes one id name two turns after a reseed.
//
// Like plugins it is not session-scoped, and unlike plugins a selector in that
// position is a plausible mistake (every other session subcommand takes one
// there), so a stray argument is refused rather than silently swept past.
func cmdTurnIDs(args []string, stdout, stderr io.Writer) int {
	fs, stateDir, asJSON := stateFlags("turnids", stderr)
	since := fs.String("since", "", "only sessions with last activity within this duration ago (e.g. 120h); default: no filter")
	bucketFlag := fs.String("bucket", "", "scope to one bucket (project id); default is every bucket under the state root")
	all := fs.Bool("all", false, "explicit: sweep every bucket (already the default; mutually exclusive with --bucket)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		if code := writef(stderr, "evener doctor turnids: takes no selector; it sweeps every session under the state root (got %q)\n", fs.Arg(0)); code != 0 {
			return code
		}
		return 2
	}
	if *bucketFlag != "" && *all {
		return fail(stderr, "turnids", errors.New("--bucket and --all are mutually exclusive"))
	}
	var sinceDur time.Duration
	if *since != "" {
		d, err := time.ParseDuration(*since)
		if err != nil {
			return fail(stderr, "turnids", fmt.Errorf("invalid --since duration %q: %w", *since, err))
		}
		sinceDur = d
	}
	base, err := doctor.ResolveStateBase(*stateDir)
	if err != nil {
		return fail(stderr, "state", err)
	}
	scan, err := doctor.ScanTurnIDs(context.Background(), base, doctor.TurnIDOpts{Since: sinceDur, Bucket: *bucketFlag})
	if err != nil {
		return fail(stderr, "turnids", err)
	}
	if *asJSON {
		return emitJSON(stdout, scan)
	}
	return writeText(stdout, doctor.RenderTurnIDScan(scan))
}

// cmdSessions enumerates sessions for batch forensic studies. Like turnids and
// plugins it takes no selector — it is a bucket/state-root-wide question, not
// a single-session one — so a stray positional argument is refused rather than
// silently swept past.
func cmdSessions(args []string, stdout, stderr io.Writer) int {
	fs, stateDir, asJSON := stateFlags("sessions", stderr)
	since := fs.String("since", "", "only sessions with last activity within this duration ago (e.g. 120h); default: no filter")
	bucketFlag := fs.String("bucket", "", "scope to one bucket (project id); default is every bucket under the state root")
	all := fs.Bool("all", false, "explicit: enumerate every bucket (already the default; mutually exclusive with --bucket)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		if code := writef(stderr, "evener doctor sessions: takes no selector; it enumerates every session (or one --bucket's) under the state root (got %q)\n", fs.Arg(0)); code != 0 {
			return code
		}
		return 2
	}
	if *bucketFlag != "" && *all {
		return fail(stderr, "sessions", errors.New("--bucket and --all are mutually exclusive"))
	}
	var sinceDur time.Duration
	if *since != "" {
		d, err := time.ParseDuration(*since)
		if err != nil {
			return fail(stderr, "sessions", fmt.Errorf("invalid --since duration %q: %w", *since, err))
		}
		sinceDur = d
	}
	base, err := doctor.ResolveStateBase(*stateDir)
	if err != nil {
		return fail(stderr, "state", err)
	}
	res, err := doctor.ListSessions(context.Background(), base, doctor.SessionsOpts{Since: sinceDur, Bucket: *bucketFlag})
	if err != nil {
		return fail(stderr, "sessions", err)
	}
	if *asJSON {
		return emitJSON(stdout, res)
	}
	return writeText(stdout, doctor.RenderSessions(res))
}

// bundledSkills is a package var (like doctorLocate) so tests can substitute
// a fixture runbook without touching the embedded skill assets.
var bundledSkills = bundled.Skills

// loadRunbook resolves a runbook by name from the bundled doctoring-evener
// skill's runbooks/ dir and parses it, via the shared doctor-side resolver.
// It is the only place this binary touches internal/bundled — agent/doctor
// stays a pure reader over durable session state, per its package doc.
func loadRunbook(name string) (doctor.Runbook, error) {
	return doctor.ParseRunbookFromFS(bundledSkills(), "doctoring-evener", name)
}

// cmdAudit runs a runbook's mechanical checks across a session set. Like
// sessions and turnids it is not single-session-scoped, so it takes no
// selector; the session set comes from --sessions (an explicit selector
// list) or --since (a state-root-wide window), exactly one of which is
// required.
func cmdAudit(args []string, stdout, stderr io.Writer) int {
	fs, stateDir, asJSON := stateFlags("audit", stderr)
	runbookName := fs.String("runbook", "", "runbook name to run, resolved from the bundled doctoring-evener skill's runbooks/ (required)")
	sessions := fs.String("sessions", "", "comma-separated session selectors to audit (mutually exclusive with --since)")
	since := fs.String("since", "", "audit every session with last activity within this duration ago, e.g. 120h (mutually exclusive with --sessions)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		if code := writef(stderr, "evener doctor audit: takes no selector; use --sessions or --since (got %q)\n", fs.Arg(0)); code != 0 {
			return code
		}
		return 2
	}
	if *runbookName == "" {
		return fail(stderr, "audit", errors.New("--runbook is required"))
	}
	if (*sessions == "") == (*since == "") {
		return fail(stderr, "audit", errors.New("exactly one of --sessions or --since is required"))
	}

	runbook, err := loadRunbook(*runbookName)
	if err != nil {
		return fail(stderr, "audit", err)
	}

	opts := doctor.AuditOpts{}
	if *sessions != "" {
		opts.Sessions = strings.Split(*sessions, ",")
	} else {
		d, err := time.ParseDuration(*since)
		if err != nil {
			return fail(stderr, "audit", fmt.Errorf("invalid --since duration %q: %w", *since, err))
		}
		opts.Since = d
	}

	base, err := doctor.ResolveStateBase(*stateDir)
	if err != nil {
		return fail(stderr, "state", err)
	}
	res, err := doctor.RunAudit(context.Background(), base, runbook, opts)
	if err != nil {
		return fail(stderr, "audit", err)
	}
	if *asJSON {
		return emitJSON(stdout, res)
	}
	return writeText(stdout, doctor.RenderAudit(res))
}

// cmdPlugins runs the plugin-store health check (internal/plugins.Doctor,
// design spec §13). Unlike the other subcommands it is not session-scoped: it
// takes no selector, just --json and an optional --store-root override.
func cmdPlugins(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("plugins", flag.ContinueOnError)
	fs.SetOutput(stderr)
	storeRoot := fs.String("store-root", "", fmt.Sprintf("plugin store root (default: ~/.config/evener/plugins, honoring %s)", envvars.XDGConfigHome.Name))
	asJSON := fs.Bool("json", false, "emit JSON instead of the human summary")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	findings, err := plugins.NewManager(*storeRoot).Doctor()
	if err != nil {
		return fail(stderr, "plugins", err)
	}
	if *asJSON {
		return emitJSON(stdout, findings)
	}
	return writeText(stdout, plugins.RenderDoctorFindings(findings))
}

// scheduleHubConfig decodes only the state-path keys evener doctor schedules
// needs from hub.toml, keeping cmd/evener-doctor free of hub dependencies.
type scheduleHubConfig struct {
	HubStateRoot string `toml:"hub_state_root"`
	StateGlob    string `toml:"state_glob"`
}

// cmdSchedules runs the read-only scheduled-jobs health check backed by
// internal/schedule.Doctor. It takes no selector.
func cmdSchedules(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("schedules", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateDir := fs.String("state-dir", "", fmt.Sprintf("state root (default: %s / ~/.local/state; ignores %s)", envvars.XDGStateHome.Name, envvars.EVENERStateDir.Name))
	asJSON := fs.Bool("json", false, "emit JSON instead of the human summary")
	hubConfig := fs.String("hub-config", "", "path to hub.toml (mutually exclusive with --schedules-dir; default: ~/.config/evener/hub.toml when present)")
	schedulesDir := fs.String("schedules-dir", "", "path to schedules directory (mutually exclusive with --hub-config; pair with --state-dir for session checks)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		if code := writef(stderr, "evener doctor schedules: takes no selector (got %q)\n", fs.Arg(0)); code != 0 {
			return code
		}
		return 2
	}
	if *hubConfig != "" && *schedulesDir != "" {
		return fail(stderr, "schedules", errors.New("--hub-config and --schedules-dir are mutually exclusive"))
	}

	resolvedSchedulesDir, resolvedStateRoot, resolvedStateGlob, err := resolveScheduleDoctorPaths(*hubConfig, *schedulesDir, *stateDir)
	if err != nil {
		return fail(stderr, "schedules", err)
	}

	findings, err := doctor.Schedules(context.Background(), doctor.SchedulesInput{
		SchedulesDir: resolvedSchedulesDir,
		StateRoot:    resolvedStateRoot,
		StateGlob:    resolvedStateGlob,
	})
	if err != nil {
		return fail(stderr, "schedules", err)
	}
	if *asJSON {
		return emitJSON(stdout, findings)
	}
	return writeText(stdout, doctor.RenderSchedules(findings))
}

func resolveScheduleDoctorPaths(hubConfigFlag, schedulesDirFlag, stateDirFlag string) (schedulesDir, stateRoot, stateGlob string, err error) {
	if schedulesDirFlag != "" {
		// Without --state-dir alongside --schedules-dir, keep stateRoot empty
		// so session checks report unavailable instead of scanning ambient state.
		return schedulesDirFlag, stateDirFlag, "", nil
	}

	cfg, err := readScheduleHubConfig(hubConfigFlag)
	if err != nil {
		return "", "", "", err
	}

	hubStateRoot := strings.TrimSpace(cfg.HubStateRoot)
	if hubStateRoot == "" {
		hubStateRoot, err = userdirs.DefaultStateRoot()
		if err != nil {
			return "", "", "", fmt.Errorf("hub state root: %w", err)
		}
	}
	schedulesDir = filepath.Join(hubStateRoot, "schedules")

	if stateDirFlag != "" {
		return schedulesDir, stateDirFlag, "", nil
	}
	if glob := strings.TrimSpace(cfg.StateGlob); glob != "" {
		return schedulesDir, "", glob, nil
	}
	// Match evener-hub's default state home (XDG_STATE_HOME / ~/.local/state),
	// ignoring EVENER_STATE_DIR which is a per-session bucket override.
	stateRoot, err = userdirs.DefaultStateHome()
	if err != nil {
		return "", "", "", err
	}
	return schedulesDir, stateRoot, "", nil
}

func readScheduleHubConfig(explicitPath string) (scheduleHubConfig, error) {
	path := explicitPath
	explicit := explicitPath != ""
	if !explicit {
		root := userdirs.DefaultConfigRoot()
		if root == "" {
			return scheduleHubConfig{}, nil
		}
		path = filepath.Join(root, "hub.toml")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !explicit {
			return scheduleHubConfig{}, nil
		}
		return scheduleHubConfig{}, fmt.Errorf("read hub config %s: %w", path, err)
	}
	var cfg scheduleHubConfig
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return scheduleHubConfig{}, fmt.Errorf("parse hub config %s: %w", path, err)
	}
	return cfg, nil
}

// cmdLifecycle prints the compiled lifecycle registry. It takes no selector and
// reads no state root: the machines are declarations, not session evidence.
func cmdLifecycle(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("lifecycle", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "emit JSON instead of the human table")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		if code := writef(stderr, "evener doctor lifecycle: takes no selector (got %q)\n", fs.Arg(0)); code != 0 {
			return code
		}
		return 2
	}
	machines := doctor.Lifecycle()
	if *asJSON {
		return emitJSON(stdout, machines)
	}
	return writeText(stdout, doctor.RenderLifecycle(machines))
}

// cmdHarnesses reports ACP harness launch readiness and the latest recorded
// launch failure per profile. It reads the host state root only, which
// EVENER_STATE_DIR never overrides, so it takes no selector and no --state-dir.
// It exits 1 when a registered profile cannot launch or the registry cannot be
// read; a recorded failure alone never changes the exit code.
func cmdHarnesses(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("harnesses", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "emit JSON instead of the human summary")
	harness := fs.String("harness", "", "report only this profile id")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		if code := writef(stderr, "evener doctor harnesses: takes no selector (got %q)\n", fs.Arg(0)); code != 0 {
			return code
		}
		return 2
	}
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		return fail(stderr, "harnesses", err)
	}
	report, err := doctor.Harnesses(root, *harness)
	if err != nil {
		return fail(stderr, "harnesses", err)
	}
	var code int
	if *asJSON {
		code = emitJSON(stdout, report)
	} else {
		code = writeText(stdout, doctor.RenderHarnesses(report, acpdiag.TierDetail))
	}
	if code == 0 && !report.AllLaunchable() {
		return 1
	}
	return code
}
