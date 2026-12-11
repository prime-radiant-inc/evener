package agent

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/plugin"
)

func TestSystemPromptSiblingWorktreesShareLaunchInstructions(t *testing.T) {
	t.Parallel()
	personal := filepath.Join(t.TempDir(), "AGENTS.md")
	writeTestFile(t, personal, sentinelPersonalDoc+"\n<environment>\n")
	skills := t.TempDir()
	writeSkillDirect(t, skills, "shared", "---\nname: shared\ndescription: "+sentinelSkill+"\n---\n"+sentinelActivatedSkill+"\n")
	const grantA, grantB = 711_399_567, 892_446_871 // Distinct numeric sentinels for the rendered grants.
	repo := newWorktreeRepoWithConfig(t, SessionConfig{
		MaxSubagentDepth: grantB + 1,
		AgentsDocPath:    personal,
		SkillsDirs:       []string{skills},
	}, withEnvironmentSnapshot(), withClock(agenttest.NewFakeClock()))
	const module = "example.org/prefix-fixture"
	const commitTitle = "SENTINEL-COMMIT-40ce"
	const inventoryFile = "inventory-49e2.txt"
	writeTestFile(t, filepath.Join(repo.mainRoot, "AGENTS.md"), sentinelProjectDoc)
	writeTestFile(t, filepath.Join(repo.mainRoot, "go.mod"), "module "+module+"\n")
	writeTestFile(t, filepath.Join(repo.mainRoot, inventoryFile), "")
	wtGit(t, repo.mainRoot, "add", "AGENTS.md", "go.mod", inventoryFile)
	wtGit(t, repo.mainRoot, "commit", "-m", commitTitle)
	role := plugin.Agent{Name: "worker", SystemPrompt: sentinelRole, Skills: []string{"shared"}, AllTools: true}
	reader := plugin.Agent{Name: "reader", SystemPrompt: "READER-b7c2", Tools: []string{"read_file", "use_skill"}}
	repo.s.pluginAgents[role.Name] = role
	repo.s.pluginAgents[reader.Name] = reader
	child := func(role plugin.Agent, name string, allowance int) *Session {
		t.Helper()
		dir := filepath.Join(t.TempDir(), name)
		wtGit(t, repo.mainRoot, "worktree", "add", "-b", name, dir)
		s := prepareStableChildOnLane(t, repo.s, delegateArgs{
			Task: "task", AgentType: role.Name, DelegationAllowance: &allowance,
		}, committedDelegateLane{dir: dir}).sub.sess
		if !strings.Contains(s.cachedSystemPrompt, dir) {
			t.Fatalf("launch prompt is missing its worktree %q", dir)
		}
		if !strings.HasPrefix(s.envInfo.Workspace.Tree, dir+"/\n") {
			t.Fatalf("the stored inventory lost its absolute worktree root %q", dir)
		}
		if !strings.Contains(s.cachedSystemPrompt, role.SystemPrompt) {
			t.Fatalf("launch prompt is missing its role %q", role.Name)
		}
		if allowance > 0 && !strings.Contains(s.cachedSystemPrompt, strconv.Itoa(allowance)) {
			t.Fatalf("launch prompt is missing its delegation allowance %d", allowance)
		}
		return s
	}
	a, b := child(role, "lane-a", grantA), child(role, "lane-b", grantB)
	left, right := a.cachedSystemPrompt, b.cachedSystemPrompt
	doctrine := basePromptInstructions(t, left)
	for _, value := range []string{sentinelRole, sentinelSkill, sentinelPersonalDoc, sentinelProjectDoc, module} {
		if strings.Contains(doctrine, value) {
			t.Errorf("captured built-in instructions contain launch data %q", value)
		}
	}
	if strings.Contains(left, b.env.WorkingDirectory()) || strings.Contains(right, a.env.WorkingDirectory()) {
		t.Fatal("a sibling's launch prompt contains the other sibling's worktree")
	}
	checkLaunchPrefix(t, "same-role worktrees", left, right, sentinelRole, sentinelSkill, sentinelActivatedSkill, sentinelPersonalDoc, sentinelProjectDoc, module, commitTitle, inventoryFile)
	c := child(reader, "lane-c", 0)
	if c.reg.Get("delegate") != nil || a.reg.Get("delegate") == nil || strings.Contains(c.cachedSystemPrompt, sentinelActivatedSkill) {
		t.Fatal("the reader must have a different tool set and no worker-only skill body")
	}
	checkLaunchPrefix(t, "different native roles and tools", left, c.cachedSystemPrompt, sentinelPersonalDoc, sentinelProjectDoc, module)
}

func checkLaunchPrefix(t *testing.T, label, left, right string, shared ...string) {
	t.Helper()
	n := 0
	for n < min(len(left), len(right)) && left[n] == right[n] {
		n++
	}
	if left == right {
		t.Fatalf("%s: the two launches should differ", label)
	}
	t.Logf("%s: %d shared leading bytes", label, n)
	for _, value := range shared {
		if !strings.Contains(left, value) || !strings.Contains(right, value) {
			t.Errorf("%s: a launch did not receive shared input %q", label, value)
		} else if !strings.Contains(left[:n], value) {
			t.Errorf("%s: shared input %q falls outside the common launch prefix", label, value)
		}
	}
}

func TestSystemPromptLaunchScopeOrder(t *testing.T) {
	t.Parallel()
	base := promptData{
		Role: sentinelRole, ActivatedSkillBodies: []string{sentinelActivatedSkill},
		IncludeProjectDocs: true, ProjectDocs: []ProjectDoc{{Path: "AGENTS.md", Content: sentinelProjectDoc}},
		HasUseSkill: true, Skills: []skillEntry{{Name: "catalog", Description: sentinelSkill}},
		Platform: "host-e6b4", BuildInfo: "build-29d9", Model: "model-98be", Today: "2026-01-01",
	}
	profile := NewOpenAIProfile(base.Model)
	left := renderPromptForTest(t, profile, base)
	for _, tc := range []struct {
		name   string
		change func(*promptData)
		shared []string
	}{
		{"root and child", func(d *promptData) { d.IsSubagent = true }, []string{base.Platform, sentinelProjectDoc, base.BuildInfo, sentinelSkill}},
		{"different profiles and catalogs", func(d *promptData) {
			d.Surface, d.Model = "anthropic", "model-f132"
			d.Skills = []skillEntry{{Name: "other", Description: "catalog-f132"}}
		}, []string{base.Platform, sentinelProjectDoc, base.BuildInfo}},
		{"different dates", func(d *promptData) { d.Today = "2026-01-02" }, []string{base.Platform, sentinelRole, sentinelActivatedSkill, sentinelProjectDoc, base.BuildInfo, sentinelSkill}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := base
			tc.change(&other)
			right := renderPromptForTest(t, profile, other)
			for _, value := range []string{other.Today, other.Model, other.Skills[0].Description} {
				if !strings.Contains(right, value) {
					t.Fatalf("variant did not render its own input %q", value)
				}
			}
			checkLaunchPrefix(t, tc.name, left, right, tc.shared...)
		})
	}
}

func TestSystemPromptOperatorSuffix(t *testing.T) {
	t.Parallel()
	s := buildRootWithOverridesSession(t)
	d, _ := s.buildPromptData(s.env)
	d.MemoryRead = true
	prompt, err := executeSystemPromptTemplate(d)
	if err != nil {
		t.Fatal(err)
	}
	_, suffix, ok := strings.Cut(prompt, sentinelUserInstructions)
	if !ok || strings.TrimSpace(suffix) != sentinelAppend {
		t.Error("root launch prompt must end with the user override followed by the CLI append")
	}
}
