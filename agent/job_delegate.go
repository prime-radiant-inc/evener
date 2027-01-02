package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
)

var delegateWorktreeControlPolicy func(*execenv.LocalExecutionEnvironment, string) error

type delegateArgs struct {
	Task                string
	AgentType           string
	Model               string
	ReasoningEffort     string
	DelegationAllowance *int
	WatchParent         bool
	ForkContext         bool
	Isolation           string
	Name                string
	Sandbox             string
	SandboxNet          *bool
	ResultSchema        map[string]any
	TaskList            []taskpkg.TaskTemplate
	Tools               []string
}

// delegateWorktreeReport is the isolation lane's state as the delegate tool
// results (create, send, stop) carry it on the wire.
type delegateWorktreeReport struct {
	Path    string `json:"path"`
	Branch  string `json:"branch"`
	HeadSHA string `json:"head_sha"`
	Ahead   int    `json:"ahead_commits"`
	Dirty   bool   `json:"dirty"`
	// Unchanged means no commits past the base on HEAD or the branch, and nothing
	// modified, staged or untracked. Ignored files do not count, and disposal
	// deletes them with the folder.
	Unchanged bool `json:"unchanged,omitempty"`
	// DisposalHint carries the completion nudge. It MUST be exported: an
	// unexported field is silently dropped by encoding/json. Empty (and
	// omitted) unless the receiving session has the dispose op and owns the
	// delegate.
	DisposalHint string `json:"disposal_hint,omitempty"`
}

type delegateSandboxReport struct {
	Mode    string `json:"mode"`
	Network bool   `json:"network"`
}

type delegateResult struct {
	DelegateID               string
	ChildSessionID           string
	Type                     string
	Status                   jobstore.Status
	Name                     string
	Reason                   string
	ExhaustionBudget         string
	ExhaustionLimit          int
	Resumable                *bool
	RunningInBackground      bool
	TimedOut                 bool
	TranscriptRef            string
	Output                   string
	Truncated                bool
	StructuredResult         any
	StructuredResultValid    bool
	StructuredResultValidSet bool
	StructuredResultReason   string
	Worktree                 *delegateWorktreeReport
	Sandbox                  *delegateSandboxReport
	AgentType                string
	Tools                    []string
	Model                    string
	Warnings                 []string
	Err                      error
	// ArtifactsDir is the delegation's durable per-delegate artifacts directory
	// (<stateDir>/sessions/<childSessionID>/artifacts), set on creation and
	// named in the delegate tool's creation result so the controller can hand
	// the path to the delegate and to later seats.
	ArtifactsDir string
}

type sendMessageResult struct {
	Target                   string
	DelegateID               string
	Type                     string
	Status                   jobstore.Status
	Reason                   string
	ExhaustionBudget         string
	ExhaustionLimit          int
	Resumable                *bool
	RunningInBackground      bool
	TimedOut                 bool
	Action                   string
	TranscriptRef            string
	Output                   string
	Truncated                bool
	StructuredResult         any
	StructuredResultValid    bool
	StructuredResultValidSet bool
	StructuredResultSource   delegatestore.StructuredResultSource
	StructuredResultReason   string
	Worktree                 *delegateWorktreeReport
	Warnings                 []string
	Task                     string
	Description              string
	AgentType                string
	Tools                    []string
	RequestedModel           string
	ResolvedProfileID        string
	ResolvedModel            string
	ReasoningEffort          string
	RunStartedAt             string
	RunEndedAt               string
	LatestActivityAt         string
	CumulativeUsage          *schema.CumulativeUsage
	Name                     string
	// Earlier holds results of the same delegate the caller had not yet
	// received, oldest first, that an inline reply carries ahead of its own.
	Earlier []delegatestore.TerminalPacket
	Err     error
}

func (s *Session) resolveDelegateRestoreProfileRef(base *provider.Profile, profileID, model string) (*provider.Profile, error) {
	ref := profileID + "/" + model
	if s.resolveProfile != nil {
		resolved, err := s.resolveProfile(ref)
		if err != nil {
			return nil, err
		}
		if resolved == nil {
			return nil, fmt.Errorf("profile %q unavailable", ref)
		}
		if resolved.ID() != base.ID() {
			resolved = resolved.WithCommunicateOverridesFrom(base)
		}
		return resolved, nil
	}
	if profileID != base.ID() {
		return nil, fmt.Errorf("profile %q unavailable", ref)
	}
	return base.WithModel(model), nil
}

type probedSandboxHostFactsKey struct{}

// WithProbedSandboxHostFacts attaches full host facts already probed by the
// launcher to ctx so session initialization reuses them instead of probing the
// host again for CodeMode or delegate tool schemas. Callers must supply full
// probed HostFacts, never a partial policy projection.
// SessionConfig.testOnly.sandboxProber still takes precedence in tests.
func WithProbedSandboxHostFacts(ctx context.Context, facts sandbox.HostFacts) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, probedSandboxHostFactsKey{}, facts)
}

func probedSandboxHostFacts(ctx context.Context) (sandbox.HostFacts, bool) {
	if ctx == nil {
		return sandbox.HostFacts{}, false
	}
	facts, ok := ctx.Value(probedSandboxHostFactsKey{}).(sandbox.HostFacts)
	return facts, ok
}

func (s *Session) seedSandboxHostFacts(facts sandbox.HostFacts) {
	if s == nil {
		return
	}
	s.sandboxHostFactsOnce.Do(func() {
		s.sandboxHostFactsValue = facts
		s.sandboxHostFactsValue.SessionStateDir = s.cfg.StateDir
		s.sandboxHostFactsValue.AddSessionCredentialDirs(s.cfg.MCPOAuthStoreRoot, s.cfg.RendezvousDir)
	})
}

func (s *Session) sandboxHostFactsForEnv(env execenv.ExecutionEnvironment) sandbox.HostFacts {
	if s == nil {
		return sandbox.RealProber{}.Probe()
	}
	s.sandboxHostFactsOnce.Do(func() {
		if s.cfg.testOnly.sandboxProber != nil {
			s.sandboxHostFactsValue = s.cfg.testOnly.sandboxProber.Probe()
		} else if facts, ok := probedSandboxHostFacts(s.cfg.LifetimeContext); ok {
			s.sandboxHostFactsValue = facts
		} else {
			// go is resolved on the PATH the environment gives spawned commands,
			// the PATH its LoginPATH holds, so the resolver and the session agree
			// on which go that is and no login shell is started to learn it.
			var prober sandbox.Prober = sandbox.RealProber{}
			if local, ok := env.(*execenv.LocalExecutionEnvironment); ok {
				prober = sandbox.RealProber{CommandPATH: local.LoginPATH}
			}
			s.sandboxHostFactsValue = prober.Probe()
		}
		s.sandboxHostFactsValue.SessionStateDir = s.cfg.StateDir
		s.sandboxHostFactsValue.AddSessionCredentialDirs(s.cfg.MCPOAuthStoreRoot, s.cfg.RendezvousDir)
	})
	return s.sandboxHostFactsValue
}

func validGrantRange(own int) string {
	if own <= 1 {
		return "0"
	}
	return fmt.Sprintf("0..%d", own-1)
}

func validateDelegateGrant(requested, own int) (bool, string) {
	return requested < own, validGrantRange(own)
}

// defaultDelegateGrant is the allowance a delegate receives when its creator
// names none: one level below the creator's own, so delegates delegate in
// turn by default and the chain still shortens to a leaf.
func defaultDelegateGrant(own int) int {
	return max(0, own-1)
}

// canGrantDelegation reports whether a session with this allowance can start
// a child that itself delegates. Only a positive allowance carries the
// delegation tools, and the grant rule's largest legal grant is
// defaultDelegateGrant, so that grant decides whether any legal grant is
// positive. Advertised capabilities derive from it, so a roster cannot claim
// what a spawn withholds.
func canGrantDelegation(own int) bool {
	return defaultDelegateGrant(own) > 0
}

// grantedAllowance is the delegate's resolved allowance; createDelegate fills
// in the default before anything reads it.
func (a delegateArgs) grantedAllowance() int {
	if a.DelegationAllowance == nil {
		return 0
	}
	return *a.DelegationAllowance
}

func (a delegateArgs) grantsDelegation() bool { return a.grantedAllowance() > 0 }

func delegateStartFailed(err error) delegateResult {
	return delegateResult{
		Type:   jobstore.DelegateResourceType,
		Status: jobstore.StatusFailed,
		Reason: "start_failed",
		Err:    err,
	}
}

func sendMessageFailed(target string, err error) sendMessageResult {
	return sendMessageResult{
		Target: target,
		Err:    err,
	}
}

// line is the report as a tool result prints it.
func (r *delegateWorktreeReport) line() string {
	return fmt.Sprintf("worktree: path=%s, branch=%s, head=%s, %d commits ahead, dirty=%t, unchanged=%t",
		r.Path, r.Branch, r.HeadSHA, r.Ahead, r.Dirty, r.Unchanged)
}

// descriptorWorktreeReport describes a delegate's lane. A running delegate can
// still write to it, so only a finished run's lane is reported unchanged.
func (s *Session) descriptorWorktreeReport(desc delegatestore.Descriptor, running bool) *delegateWorktreeReport {
	report := s.delegateWorktreeReport(desc.Isolation, desc.WorkingDir)
	if report != nil {
		report.Unchanged = report.Unchanged && !running
		report.DisposalHint = s.delegateDisposalHint(desc, filepath.Base(report.Path), report.Dirty, report.Unchanged)
	}
	return report
}

func (s *Session) delegateWorktreeReport(isolation, workingDir string) *delegateWorktreeReport {
	if s == nil || strings.TrimSpace(isolation) != "worktree" {
		return nil
	}
	lanePath := strings.TrimSpace(workingDir)
	if lanePath == "" {
		return nil
	}
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return nil
	}
	controlEnv, mainRoot, done, ok := worktree.LaneControlEnv(local, s.currentStateDir(), lanePath)
	if !ok {
		return nil
	}
	defer done()
	if controlEnv.SandboxReRootError() != nil {
		return nil
	}
	if err := s.useDelegateWorktreeControlPolicy(controlEnv, mainRoot); err != nil {
		return nil
	}
	run := s.newWorktreeGitRunner(context.Background(), controlEnv)
	_, sidecar, err := worktree.LaneRecord(s.currentStateDir(), filepath.Base(lanePath), lanePath)
	if err != nil {
		return nil
	}
	headOut, err := run("-C", lanePath, "rev-parse", "HEAD")
	if err != nil {
		return nil
	}
	headSHA := strings.TrimSpace(headOut)
	if headSHA == "" {
		return nil
	}
	clean, _, err := worktree.CleanTree(run, lanePath)
	if err != nil {
		return nil
	}
	ahead, branchCounted, ok := worktree.AheadCount(run, lanePath, sidecar.BaseSHA, sidecar.BranchOrName())
	if !ok {
		return nil
	}
	return &delegateWorktreeReport{
		Path: lanePath, Branch: sidecar.Branch, HeadSHA: headSHA, Ahead: ahead, Dirty: !clean, Unchanged: clean && branchCounted && ahead == 0,
	}
}

// saveIgnoredFilesClause is the parent's half of a delegate naming ignored
// files to keep: disposal deletes them with the folder.
const saveIgnoredFilesClause = " First copy out any ignored file the delegate asked you to keep."

func (s *Session) delegateDisposalHint(desc delegatestore.Descriptor, delegateID string, dirty, unchanged bool) string {
	if s == nil || !worktree.IsDelegateID(delegateID) {
		return ""
	}
	if desc.ParentDelegateID != "" {
		controller := s.delegateController
		if controller == nil || !controller.delegateOwnerCanInstructTool(s, desc, "manage_worktree") {
			return ""
		}
	} else if delegateCreatorSessionID(desc.VisibleSessionID, desc.OwnerSessionID) != s.id || !s.canInstructTool("manage_worktree") {
		return ""
	}
	if dirty {
		return fmt.Sprintf("Inspect or resume this delegate before disposal; manage_worktree op=dispose id=%s refuses dirty worktrees, and force_dirty discards uncommitted changes.", delegateID) + saveIgnoredFilesClause
	}
	if unchanged {
		return fmt.Sprintf("This delegate's worktree is unchanged. Once it needs no follow-up, dispose it: manage_worktree op=dispose id=%s. Disposal permanently ends the delegate.", delegateID) + saveIgnoredFilesClause
	}
	return fmt.Sprintf("Once this delegate needs no follow-up, dispose its worktree: manage_worktree op=dispose id=%s. Add keep_branch=true to keep unmerged commits on its branch. Disposal permanently ends the delegate.", delegateID) + saveIgnoredFilesClause
}

func (s *Session) useDelegateWorktreeControlPolicy(env *execenv.LocalExecutionEnvironment, mainRoot string) error {
	if delegateWorktreeControlPolicy != nil {
		return delegateWorktreeControlPolicy(env, mainRoot)
	}
	return env.UseControlPolicy(mainRoot)
}
