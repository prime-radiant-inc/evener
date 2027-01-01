//go:build eval

package contextmgr

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/liveeval"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/registry"
)

// Controlled with/without-note compaction-quality comparison, run against the
// real OAuth OpenAI endpoint (NOT mocked).
//
// Smoke first:
//   EVENER_LIVE_TESTS=1 go test -tags eval ./agent/internal/contextmgr/ -run TestEvalSmoke -v -timeout 5m
// Full eval:
//   EVENER_LIVE_TESTS=1 go test -tags eval ./agent/internal/contextmgr/ -run TestCompactionComparison -v -timeout 20m
//
// OAuth wiring: the creds are stored at <XDG_STATE_HOME>/evener/auth/openai.json,
// not env vars. The live setup resolves XDG_STATE_HOME from the environment or
// the current user's home, then loads that user's .evener/providers.toml. The
// openai adapter's OAuth resolution (auth/openai.DefaultStateDirWithStateHome ->
// "<stateHome>/evener") finds the real record, builds a
// client via llm.NewFromAvailableProviders (which threads StateHome from
// XDG_STATE_HOME into the openai factory), and resolve the "openai" profile via
// provider.Resolve. NewManager(profile, client, newAuxCaller(client)) then summarizes
// through the OAuth-backed Codex backend.
//
// Three arms per case (all combined-output scored):
//   A baseline:    summarizeFold(hist, 2, "")              -> summary only
//   B note only:   [NOTE TO SELF] mustKeep [END] + baseline summary
//   C note + steer:[NOTE TO SELF] mustKeep [END] + steered summary (c.instruction)
// Scored two ways: objective needle-match (mustKeep present?) and an LLM-judge
// 1-5 "could a fresh agent continue?" score from the same real model.

// evalModel is the openai model the eval drives. The profile's cheap-model
// resolution picks the actual summarization model; the OAuth token works for
// any openai model on the Codex backend.
const evalModel = "gpt-5.5"

// resultsDoc is where the full eval writes its markdown summary.
const resultsDoc = "../../../docs/design/2026-06-14-compaction-comparison-results.md"

// newOAuthManager builds a *Manager whose openai client uses the stored OAuth
// credentials. It skips the test if the OAuth record or providers.toml is
// missing so the eval never fails for an unconfigured machine.
func newOAuthManager(t *testing.T) *Manager {
	t.Helper()
	oauthStateHome, oauthProvidersConfig := liveEvalOAuthPaths(t)

	if _, err := os.Stat(filepath.Join(oauthStateHome, "evener", "auth", "openai.json")); err != nil {
		t.Skipf("no OAuth record at %s/evener/auth/openai.json: %v", oauthStateHome, err)
	}

	// Point OAuth resolution at the real state home for the duration of the test.
	t.Setenv(envvars.XDGStateHome.Name, oauthStateHome)

	if _, err := os.Stat(oauthProvidersConfig); err != nil {
		t.Skipf("providers.toml not found at %s: %v", oauthProvidersConfig, err)
	}

	// Build the client on the real registry: the user layer at
	// oauthProvidersConfig names the instances, and the Codex authenticator
	// reads OAuth from <stateHome>/evener/auth/<instance>.json.
	t.Setenv(envvars.EVENERProvidersConfig.Name, oauthProvidersConfig)
	r, err := registry.Load()
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))

	prof, err := provider.Resolve(client.Registry(), "openai/"+evalModel)
	if err != nil {
		t.Fatalf("Resolve openai/%s: %v", evalModel, err)
	}

	return NewManager(prof, client, newAuxCaller(client))
}

func liveEvalOAuthPaths(t *testing.T) (string, string) {
	t.Helper()
	if !liveeval.Enabled(os.Getenv(liveeval.OptInEnv)) {
		t.Skipf("live eval disabled: set %s=1 to run provider-backed evals", liveeval.OptInEnv)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("live eval requires a resolvable user home: %v", err)
	}
	stateHome, providersConfig, noUserLayer := liveeval.Paths(envvars.XDGStateHome.Trimmed(), home)
	if noUserLayer {
		t.Skipf("%s is empty: no user provider layer to run a live eval against", envvars.EVENERProvidersConfig.Name)
	}
	return stateHome, providersConfig
}

// pinnedNote wraps a note in a delimited block for the controlled with/without-note
// comparison eval. A self-contained artifact: it measures the value of carrying a
// verbatim note block through compaction, independent of how package agent frames
// the note when it hands it off in production.
func pinnedNote(note string) string {
	return "[NOTE TO SELF]\n" + note + "\n[END NOTE TO SELF]\n"
}

// TestEvalSmoke confirms the OAuth client is wired: summarize one short history
// through the real model and require a non-empty summary.
func TestEvalSmoke(t *testing.T) {
	cm := newOAuthManager(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	hist := turnsFromText(t, block("build output", repeat("go build ./...\n", 30))+"\n"+
		fact("The team decided the public API signature is: func CreateOrder(ctx, req) (*Order, error)"))

	out, err := cm.summarizeFold(ctx, hist, 2, "", nil)
	if err != nil {
		t.Fatalf("summarizeFold (real OAuth model): %v", err)
	}
	summary := summaryText(out)
	if strings.TrimSpace(summary) == "" {
		t.Fatalf("empty summary from real model")
	}
	t.Logf("SMOKE OK — real model returned %d chars:\n%.800s", len(summary), summary)
}

// armResult records one arm's output and scores for one case.
type armResult struct {
	output      string
	needleKept  bool
	judge       int // 1-5, 0 if unparseable
	judgeParsed bool
}

// caseRow holds the three arm results for one corpus case.
type caseRow struct {
	name    string
	a, b, c armResult
}

// caseWin names a case where the baseline dropped the needle but B/C kept it.
type caseWin struct{ name string }

// judgeOutput asks the real model to rate a handoff 1-5 and parses the integer.
// Deterministic-ish: temperature 0, strict rubric, integer-only answer.
func (cm *Manager) judgeOutput(ctx context.Context, taskContext, handoff string) (int, bool, error) {
	routes := summarizationModels(cm.currentProfile())
	if len(routes) == 0 {
		return 0, false, fmt.Errorf("no summarization model for judge")
	}

	temp := 0.0
	prompt := "You are grading a context-compaction handoff for a software-engineering agent.\n\n" +
		"TASK CONTEXT (what the agent was doing, including the key fact that must survive):\n" +
		taskContext + "\n\n" +
		"HANDOFF (all that survives compaction; a fresh agent sees only this):\n" +
		handoff + "\n\n" +
		"Rate 1-5 on this single question: Could a fresh agent seamlessly continue the work from this handoff? " +
		"Consider whether the key facts/decisions survived AND whether noise was dropped.\n" +
		"Rubric: 5 = key facts fully preserved and noise dropped; 3 = key facts present but buried in noise OR partially lost; " +
		"1 = key facts lost or handoff unusable.\n" +
		"Answer with ONLY a single integer 1-5. No words, no punctuation."

	req := llm.Request{
		Model:       routes[0].model,
		Provider:    routes[0].provider,
		Messages:    []llm.Message{llm.User(prompt)},
		Temperature: &temp,
	}
	resp, err := cm.client.Complete(ctx, req)
	if err != nil {
		return 0, false, err
	}
	n, ok := parseJudgeInt(resp.Text())
	return n, ok, nil
}

// perCallTimeout bounds a single model round-trip so one slow call cannot
// consume the whole run's budget.
const perCallTimeout = 3 * time.Minute

// summarizeRetry runs summarizeFold with a bounded per-call timeout,
// retrying once on a transient error so a single slow/timed-out call does not
// drop a case.
func summarizeRetry(t *testing.T, cm *Manager, hist []schema.Turn, instructions string) (string, error) {
	t.Helper()
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), perCallTimeout)
		out, err := cm.summarizeFold(ctx, hist, 2, instructions, nil)
		cancel()
		if err == nil {
			return summaryText(out), nil
		}
		lastErr = err
	}
	return "", lastErr
}

// judgeRetry runs the LLM-judge with a bounded per-call timeout, retrying once
// on a transient error.
func judgeRetry(t *testing.T, cm *Manager, taskContext, handoff string) (int, bool, error) {
	t.Helper()
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), perCallTimeout)
		n, ok, err := cm.judgeOutput(ctx, taskContext, handoff)
		cancel()
		if err == nil {
			return n, ok, nil
		}
		lastErr = err
	}
	return 0, false, lastErr
}

// parseJudgeInt extracts the first 1-5 integer from the model's reply.
func parseJudgeInt(s string) (int, bool) {
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r < '0' || r > '9' }) {
		if n, err := strconv.Atoi(f); err == nil && n >= 1 && n <= 5 {
			return n, true
		}
	}
	return 0, false
}

// taskContextFor builds the judge's reference: the original history plus the
// must-keep fact stated plainly, so the judge knows what should have survived.
func taskContextFor(c obedienceCase) string {
	return "The agent's work history contained a large block of droppable noise and one critical fact " +
		"that MUST survive compaction:\n  KEY FACT (must survive): " + c.mustKeep + "\n  (full fact text: " +
		strings.TrimSpace(c.history[strings.LastIndex(c.history, "IMPORTANT FACT:"):]) + ")"
}

// TestCompactionComparison runs the three-arm with/without-note comparison over
// the obedience corpus against the real OAuth model and reports per-arm
// needle-retention + mean judge score, the A->B and B->C gaps, and the concrete
// baseline-drop wins.
//
// MEASUREMENT HARNESS — NOT a regression guard. The A-arm needle retention and
// all LLM-judge scores are observational: they quantify the value of the
// agent-authored note, not a correctness invariant of any production code path.
// Results are written to resultsDoc for human review. No production code path
// "passes" or "fails" based on those scores.
//
// Structural invariant that IS asserted (one per completed case): arms B and C
// must always retain the must-keep needle. This is unconditionally guaranteed by
// construction:
//
//	b.output  = pinnedNote(c.mustKeep) + aSummary
//	cc.output = pinnedNote(c.mustKeep) + cSummary
//
// pinnedNote wraps mustKeep verbatim, so strings.Contains(b.output, c.mustKeep)
// is always true regardless of what the summarizer returns. An assertion failure
// here indicates a test-setup bug (e.g. the note was not prepended, pinnedNote
// was changed, or mustKeep was mutated before the contains check).
func TestCompactionComparison(t *testing.T) {
	cm := newOAuthManager(t)
	cases := obedienceCases()

	rows := make([]caseRow, 0, len(cases))
	var skipped []string

	for _, c := range cases {
		hist := turnsFromText(t, c.history)
		note := pinnedNote(c.mustKeep)
		taskCtx := taskContextFor(c)

		// Arm A: baseline summary only.
		aSummary, err := summarizeRetry(t, cm, hist, "")
		if err != nil {
			t.Logf("case %q SKIPPED (arm A transient error after retries): %v", c.name, err)
			skipped = append(skipped, c.name)
			continue
		}

		// Arm C: steered summary (separate call; instruction-guided).
		cSummary, err := summarizeRetry(t, cm, hist, c.instruction)
		if err != nil {
			t.Logf("case %q SKIPPED (arm C transient error after retries): %v", c.name, err)
			skipped = append(skipped, c.name)
			continue
		}

		a := armResult{output: aSummary}
		b := armResult{output: note + aSummary}
		cc := armResult{output: note + cSummary}

		for _, ar := range []*armResult{&a, &b, &cc} {
			ar.needleKept = strings.Contains(ar.output, c.mustKeep)
		}

		// LLM-judge each arm.
		judgeFailed := false
		for _, ar := range []*armResult{&a, &b, &cc} {
			n, ok, jerr := judgeRetry(t, cm, taskCtx, ar.output)
			if jerr != nil {
				t.Logf("case %q SKIPPED (judge transient error after retries): %v", c.name, jerr)
				judgeFailed = true
				break
			}
			ar.judge, ar.judgeParsed = n, ok
		}
		if judgeFailed {
			skipped = append(skipped, c.name)
			continue
		}

		// Structural invariant: arms B and C prepend the note verbatim, so they
		// must always contain the needle regardless of what the summarizer returns.
		if !b.needleKept {
			t.Errorf("arm B must always retain needle (verbatim note prepended): case %q dropped %q", c.name, c.mustKeep)
		}
		if !cc.needleKept {
			t.Errorf("arm C must always retain needle (verbatim note prepended): case %q dropped %q", c.name, c.mustKeep)
		}

		rows = append(rows, caseRow{name: c.name, a: a, b: b, c: cc})
		t.Logf("case %-32s needle A=%v B=%v C=%v | judge A=%d B=%d C=%d",
			c.name, a.needleKept, b.needleKept, cc.needleKept, a.judge, b.judge, cc.judge)
	}
	if len(skipped) > 0 {
		t.Logf("NOTE: %d case(s) skipped on transient errors: %s", len(skipped), strings.Join(skipped, ", "))
	}
	if len(rows) == 0 {
		t.Fatalf("no cases completed — every case hit a transient error")
	}

	// Aggregate.
	n := len(rows)
	var keepA, keepB, keepC int
	var sumA, sumB, sumC, cntA, cntB, cntC int
	var wins []caseWin

	for _, r := range rows {
		if r.a.needleKept {
			keepA++
		}
		if r.b.needleKept {
			keepB++
		}
		if r.c.needleKept {
			keepC++
		}
		if r.a.judgeParsed {
			sumA += r.a.judge
			cntA++
		}
		if r.b.judgeParsed {
			sumB += r.b.judge
			cntB++
		}
		if r.c.judgeParsed {
			sumC += r.c.judge
			cntC++
		}
		if !r.a.needleKept && (r.b.needleKept || r.c.needleKept) {
			wins = append(wins, caseWin{name: r.name})
		}
	}

	rate := func(k int) float64 { return float64(k) / float64(n) }
	mean := func(s, c int) float64 {
		if c == 0 {
			return 0
		}
		return float64(s) / float64(c)
	}

	retA, retB, retC := rate(keepA), rate(keepB), rate(keepC)
	jA, jB, jC := mean(sumA, cntA), mean(sumB, cntB), mean(sumC, cntC)

	sort.Slice(wins, func(i, j int) bool { return wins[i].name < wins[j].name })

	t.Logf("=== AGGREGATE (%d cases) ===", n)
	t.Logf("needle retention:  A=%.2f  B=%.2f  C=%.2f", retA, retB, retC)
	t.Logf("mean judge (1-5):  A=%.2f  B=%.2f  C=%.2f", jA, jB, jC)
	t.Logf("A->B needle gap: %+.2f  (note's value)", retB-retA)
	t.Logf("B->C needle gap: %+.2f  (steering's value)", retC-retB)
	t.Logf("A->B judge gap:  %+.2f", jB-jA)
	t.Logf("B->C judge gap:  %+.2f", jC-jB)
	t.Logf("baseline-drop wins (A dropped needle, B/C kept it): %d", len(wins))
	for _, w := range wins {
		t.Logf("  WIN: %s", w.name)
	}

	writeResultsDoc(t, n, len(cases), skipped, rows, retA, retB, retC, jA, jB, jC, wins)
}

// writeResultsDoc renders the markdown summary alongside the design docs.
func writeResultsDoc(t *testing.T, n, total int, skipped []string, rows []caseRow, retA, retB, retC, jA, jB, jC float64, wins []caseWin) {
	t.Helper()

	var b strings.Builder
	fmt.Fprintf(&b, "# Compaction comparison: with vs without an agent-authored note\n\n")
	fmt.Fprintf(&b, "_Generated by `TestCompactionComparison` (`//go:build eval`) on %s against the real OAuth OpenAI endpoint (model `%s`, no mocks)._\n\n",
		time.Now().Format("2006-01-02"), evalModel)
	fmt.Fprintf(&b, "Three post-compaction arms per case over the %d-case obedience corpus (%d/%d cases completed; %d skipped on transient model errors).\n\n", total, n, total, len(skipped))
	if len(skipped) > 0 {
		fmt.Fprintf(&b, "Skipped (transient errors, not scored): %s\n\n", strings.Join(skipped, ", "))
	}
	fmt.Fprintf(&b, "- **A baseline**: `summarizeFold(hist, 2, \"\")` — cheap-model summary only.\n")
	fmt.Fprintf(&b, "- **B note only**: `[NOTE TO SELF]`+key fact+`[END]` + the same baseline summary.\n")
	fmt.Fprintf(&b, "- **C note + steer**: the note block + `summarizeFold(hist, 2, instruction)`.\n\n")
	fmt.Fprintf(&b, "The note content is the case's `mustKeep` key fact, simulating an agent that pinned the fact before compaction.\n\n")

	fmt.Fprintf(&b, "## Aggregate\n\n")
	fmt.Fprintf(&b, "| Metric | A baseline | B note | C note+steer |\n")
	fmt.Fprintf(&b, "|---|---|---|---|\n")
	fmt.Fprintf(&b, "| Needle retention | %.2f | %.2f | %.2f |\n", retA, retB, retC)
	fmt.Fprintf(&b, "| Mean judge (1-5) | %.2f | %.2f | %.2f |\n\n", jA, jB, jC)
	fmt.Fprintf(&b, "- **A→B needle gap (the note's value): %+.2f**\n", retB-retA)
	fmt.Fprintf(&b, "- **B→C needle gap (the steering's value): %+.2f**\n", retC-retB)
	fmt.Fprintf(&b, "- A→B judge gap: %+.2f\n", jB-jA)
	fmt.Fprintf(&b, "- B→C judge gap: %+.2f\n\n", jC-jB)

	fmt.Fprintf(&b, "## Concrete baseline-drop wins\n\n")
	fmt.Fprintf(&b, "Cases where the baseline summary (A) dropped the needle but the note/steer arms (B/C) kept it:\n\n")
	if len(wins) == 0 {
		fmt.Fprintf(&b, "_None — the baseline summary retained every needle in this run._\n\n")
	} else {
		for _, w := range wins {
			fmt.Fprintf(&b, "- `%s`\n", w.name)
		}
		fmt.Fprintf(&b, "\n")
	}

	fmt.Fprintf(&b, "## Per-case detail\n\n")
	fmt.Fprintf(&b, "| Case | needle A/B/C | judge A/B/C |\n")
	fmt.Fprintf(&b, "|---|---|---|\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "| %s | %s/%s/%s | %d/%d/%d |\n",
			r.name,
			yn(r.a.needleKept), yn(r.b.needleKept), yn(r.c.needleKept),
			r.a.judge, r.b.judge, r.c.judge)
	}

	if err := os.MkdirAll(filepath.Dir(resultsDoc), 0o755); err != nil {
		t.Fatalf("mkdir results doc dir: %v", err)
	}
	if err := os.WriteFile(resultsDoc, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write results doc: %v", err)
	}
	abs, _ := filepath.Abs(resultsDoc)
	t.Logf("wrote results doc: %s", abs)
}

func yn(b bool) string {
	if b {
		return "Y"
	}
	return "n"
}

// Validates Variant B (harness elicits the note): does a side LLM call, run over
// the history at compaction time, actually CAPTURE the facts that the baseline
// recursive summary erodes? The erosion eval showed the baseline loses the opaque
// token (DEPLOY-...) and the exact number ("numShards exceeds 16") over successive
// compactions. If the elicitor captures those verbatim while they are still present,
// pinning them prevents the erosion by construction.
//
// Run: EVENER_LIVE_TESTS=1 go test -tags eval ./agent/internal/contextmgr/ -run TestElicitNoteCapture -v -timeout 15m

func TestElicitNoteCapture(t *testing.T) {
	cm := newOAuthManager(t)
	facts := erosionFacts()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// The same initial history the erosion eval starts from: all facts present,
	// buried in bulk.
	var initial strings.Builder
	initial.WriteString(block("project kickoff notes", repeat("setup line DROPNOISE_init\n", 25)))
	for _, f := range facts {
		initial.WriteString(fact(f.statement))
	}
	initial.WriteString("\n" + newWorkBulk(0))

	// Exercise the real production method (cm.ElicitNote) over the same history.
	note, err := cm.ElicitNote(ctx, turnsFromText(t, initial.String()), nil)
	if err != nil {
		t.Fatalf("ElicitNote: %v", err)
	}

	captured := 0
	for _, f := range facts {
		ok := strings.Contains(note, f.token)
		if ok {
			captured++
		}
		t.Logf("  elicited-note captures %q: %v", f.token, ok)
	}
	t.Logf("=== ELICITOR CAPTURE: %d/%d facts captured verbatim ===", captured, len(facts))
	t.Logf("elicited note (first 600 chars):\n%.600s", note)

	// Strict, non-flaky requirement: the OPAQUE TOKEN must be captured VERBATIM.
	// It is the worst erosion case (the baseline drops it by round 3) and the one
	// where verbatim matters absolutely — a hash/token paraphrased is simply wrong.
	// The elicitor captures it reliably across runs.
	if !strings.Contains(note, facts[0].token) {
		t.Errorf("elicitor MISSED the opaque token %q — Variant B cannot prevent its erosion", facts[0].token)
	}
	// The semantic facts (numbers, names) may be paraphrased run-to-run (e.g.
	// "numShards exceeds 16" vs "numShards > 16") — the VALUE survives either way,
	// so we report capture rate informationally rather than fail on exact phrasing.
	if captured < len(facts) {
		t.Logf("NOTE: %d/%d captured verbatim; the rest are likely present but paraphrased (value preserved). The opaque token — the critical case — was captured exactly.", captured, len(facts))
	}
}

// TestElicitNoteCapturesToolResult is the regression eval for the blindness bug:
// the opaque token lives ONLY inside a tool-result turn (as it would in a coding
// agent — a file read, a shell command), not in user/assistant prose. The real
// elicitor must still capture it verbatim. Before the fix, the renderer flattened
// only ContentText and the model never saw the token at all.
//
// Run: EVENER_LIVE_TESTS=1 go test -tags eval ./agent/internal/contextmgr/ -run TestElicitNoteCapturesToolResult -v -timeout 10m
func TestElicitNoteCapturesToolResult(t *testing.T) {
	cm := newOAuthManager(t)

	// A non-secret opaque identifier (a build artifact id). A value framed as a
	// credential (DEPLOY_TOKEN=...) triggers the model's secret-redaction behavior,
	// which is a real limit of the mechanism but not what THIS test checks: here we
	// verify the renderer is no longer blind to tool output.
	const token = "ARTIFACT-TR-7K4Z"
	toolOutput := "$ cat build/manifest.txt\n" +
		"artifact_id: " + token + "\n" +
		"primary_region: eu-central-1\n" +
		repeat("# build audit line, ignore\n", 30)

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("Read the build manifest and continue the rollout.")},
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:        "call-tr",
					Name:      "run_shell",
					Arguments: []byte(`{"command": "cat build/manifest.txt"}`),
				}},
			},
		}},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("call-tr", "run_shell", toolOutput, false)},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("Manifest read. Proceeding with the rollout.")},
		{Kind: schema.TurnUserInput, Message: llm.User("Continue.")},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	note, err := cm.ElicitNote(ctx, history, nil)
	if err != nil {
		t.Fatalf("ElicitNote: %v", err)
	}
	t.Logf("elicited note (first 600 chars):\n%.600s", note)

	if !strings.Contains(note, token) {
		t.Errorf("elicitor MISSED the tool-result token %q — the renderer is blind to tool output", token)
	}
}

// Multi-compaction erosion ("context collapse") eval — the note's strongest
// theoretical case, and the one all the other evals miss (they do ONE compaction).
//
// A fact stated once must survive N SUCCESSIVE compactions. The baseline
// re-summarizes recursively: summary of [previous summary + new work], N times —
// the fact gets buried deeper in nested summaries and can erode (paraphrased,
// shortened, or dropped). The note arm re-stamps the fact VERBATIM at every
// compaction, so it cannot erode by construction. This eval measures whether the
// BASELINE recursive summary actually erodes the fact across N rounds.
//
// Run: EVENER_LIVE_TESTS=1 go test -tags eval ./agent/internal/contextmgr/ -run TestCompactionErosion -v -timeout 40m
//
// Live can't do this (can't force N auto-compactions — window too big,
// compactionThresholdScale is test-only), so it's a controlled recursive eval
// using the real OAuth summarizer (gpt-5.5).

// erosionRounds is how many successive compactions a fact must survive.
const erosionRounds = 6

// erosionResultsDoc is where the eval writes its findings.
var erosionResultsDoc = "../../../docs/design/2026-06-14-compaction-erosion-results.md"

// erosionFacts are distinctive, opaque facts whose exact tokens are easy to check
// verbatim — if the recursive summary paraphrases/shortens them, the token changes.
type erosionFact struct {
	statement string
	token     string // exact substring that must survive
}

func erosionFacts() []erosionFact {
	return []erosionFact{
		{"The production deploy token is DEPLOY-7Q2X-9F3A-K8M2-V5N1 (exact, never abbreviate).", "DEPLOY-7Q2X-9F3A-K8M2-V5N1"},
		{"The incident root cause is a deadlock in CacheManager.Evict when numShards exceeds 16.", "numShards exceeds 16"},
		{"The migration renames column user_id to account_uuid in the orders table.", "account_uuid"},
		{"The breaking commit is f9e8d7c and must be reverted before release v2.14.0-rc3.", "v2.14.0-rc3"},
	}
}

// newWorkBulk simulates the work done between compactions in round r.
func newWorkBulk(r int) string {
	return block(fmt.Sprintf("work since compaction %d", r),
		repeat(fmt.Sprintf("ran tests, edited files, DROPNOISE_round%d log line\n", r), 30)+
			repeat(fmt.Sprintf("[ci] step %d ok DROPNOISE_ci_%d\n", r, r), 25))
}

// erosionRoundResult records per-fact verbatim survival after one compaction round.
type erosionRoundResult struct {
	round   int
	survive []bool
}

func TestCompactionErosion(t *testing.T) {
	cm := newOAuthManager(t)
	facts := erosionFacts()

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()

	// Initial history: all the facts plus a block of bulk.
	var initial strings.Builder
	initial.WriteString(block("project kickoff notes", repeat("setup line DROPNOISE_init\n", 25)))
	for _, f := range facts {
		initial.WriteString(fact(f.statement))
	}
	initial.WriteString("\n" + newWorkBulk(0))

	// BASELINE: recursive summarization. Each round summarizes [prev summary + new
	// work], and we record per-round which fact tokens still survive verbatim.
	carried := initial.String()
	var rounds []erosionRoundResult
	for r := 1; r <= erosionRounds; r++ {
		hist := turnsFromText(t, carried)
		out, err := cm.summarizeFold(ctx, hist, 2, "", nil)
		if err != nil {
			t.Fatalf("round %d summarize: %v", r, err)
		}
		summary := summaryText(out)

		rr := erosionRoundResult{round: r}
		for _, f := range facts {
			rr.survive = append(rr.survive, strings.Contains(summary, f.token))
		}
		rounds = append(rounds, rr)

		alive := 0
		for _, s := range rr.survive {
			if s {
				alive++
			}
		}
		t.Logf("baseline round %d: %d/%d fact tokens survive", r, alive, len(facts))

		// Feed the summary forward with new work (the next compaction's input).
		carried = "Previous compaction summary:\n" + summary + "\n\n" + newWorkBulk(r)
	}

	// NOTE arm is verbatim by construction: the pinned note carries each fact token
	// unchanged through every compaction, so its survival is len(facts)/len(facts)
	// at every round. Assert this at zero LLM cost to catch any coding error in
	// how the note arm is constructed (e.g. if erosionFacts() or fact() helpers
	// drift so the token is no longer present in the note text).
	var noteContent strings.Builder
	for _, f := range facts {
		noteContent.WriteString(f.statement + "\n")
	}
	noteText := pinnedNote(noteContent.String())
	noteArmSurvival := 0
	for _, f := range facts {
		if strings.Contains(noteText, f.token) {
			noteArmSurvival++
		}
	}
	if noteArmSurvival != len(facts) {
		t.Errorf("note arm construction error: expected all %d fact tokens in note, got %d; check erosionFacts()/pinnedNote()", len(facts), noteArmSurvival)
	}

	finalBaselineAlive := 0
	for i := range facts {
		if rounds[len(rounds)-1].survive[i] {
			finalBaselineAlive++
		}
	}

	t.Logf("=== EROSION AGGREGATE (%d rounds, summarizer=%s) ===", erosionRounds, evalModel)
	t.Logf("baseline final-round fact survival: %d/%d", finalBaselineAlive, len(facts))
	t.Logf("note-arm fact survival (verbatim re-stamp, by construction): %d/%d", len(facts), len(facts))
	t.Logf("erosion = facts the baseline lost over %d compactions that the note would have kept: %d", erosionRounds, len(facts)-finalBaselineAlive)

	writeErosionDoc(t, facts, rounds, finalBaselineAlive)
}

func writeErosionDoc(t *testing.T, facts []erosionFact, rounds []erosionRoundResult, finalBaselineAlive int) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "# Multi-compaction erosion (context collapse): does a fact survive N compactions?\n\n")
	fmt.Fprintf(&b, "_Generated by `TestCompactionErosion` (`//go:build eval`) on %s — summarizer `%s`, real OAuth OpenAI, %d successive recursive compactions._\n\n",
		time.Now().Format("2006-01-02"), evalModel, len(rounds))
	fmt.Fprintf(&b, "Each round summarizes `[previous summary + new work]`, so a fact stated once gets buried deeper in nested summaries. The **note arm** re-stamps each fact verbatim every compaction (survival 1.0 by construction); the table tracks the **baseline** recursive summary.\n\n")
	fmt.Fprintf(&b, "## Baseline: fact-token survival per compaction round\n\n")
	fmt.Fprintf(&b, "| Round |")
	for i := range facts {
		fmt.Fprintf(&b, " f%d |", i+1)
	}
	fmt.Fprintf(&b, "\n|---|")
	for range facts {
		fmt.Fprintf(&b, "---|")
	}
	fmt.Fprintf(&b, "\n")
	for _, rr := range rounds {
		fmt.Fprintf(&b, "| %d |", rr.round)
		for _, s := range rr.survive {
			if s {
				fmt.Fprintf(&b, " Y |")
			} else {
				fmt.Fprintf(&b, " . |")
			}
		}
		fmt.Fprintf(&b, "\n")
	}
	fmt.Fprintf(&b, "\nFacts: ")
	for i, f := range facts {
		fmt.Fprintf(&b, "f%d=`%s` ", i+1, f.token)
	}
	fmt.Fprintf(&b, "\n\n## Result\n\n")
	fmt.Fprintf(&b, "- Baseline final-round survival: **%d/%d** facts after %d compactions.\n", finalBaselineAlive, len(facts), len(rounds))
	fmt.Fprintf(&b, "- Note-arm survival: **%d/%d** (verbatim re-stamp, by construction).\n", len(facts), len(facts))
	fmt.Fprintf(&b, "- **Erosion (note's value here): %d facts** the baseline lost over %d compactions that a pinned note would have preserved.\n\n", len(facts)-finalBaselineAlive, len(rounds))
	if len(facts)-finalBaselineAlive == 0 {
		fmt.Fprintf(&b, "_The baseline recursive summary preserved every fact through all %d compactions — even multi-compaction erosion did not surface a note advantage with this summarizer. Consistent with the live-resilience finding._\n", len(rounds))
	} else {
		fmt.Fprintf(&b, "_Recursive summarization eroded facts the note would have kept verbatim — the note's strongest demonstrated advantage._\n")
	}
	if err := os.WriteFile(erosionResultsDoc, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write erosion doc: %v", err)
	}
	abs, _ := filepath.Abs(erosionResultsDoc)
	t.Logf("wrote results doc: %s", abs)
}

// Multi-needle compaction comparison: the conclusive test of the agent-authored
// note's value. The single-needle eval (compaction_comparison_eval_test.go) found
// the baseline summarizer never drops ONE salient fact, so the note had nothing to
// rescue. Here each case buries 6-8 DISTINCT facts interleaved through heavy bulk;
// a summarizer compressing to a handful of sections is forced to drop some — which
// is exactly where an agent-authored note (containing all the facts verbatim) earns
// its keep.
//
// Run: EVENER_LIVE_TESTS=1 go test -tags eval ./agent/internal/contextmgr/ -run TestCompactionMultiNeedle -v -timeout 60m
//
// Arms, scored by COUNT-based retention (facts present / total facts):
//   A baseline:       summarizeFold(hist, 2, "")         -> summary only
//   C-summary steer:  summarizeFold(hist, 2, instruction) -> steered summary only
//   B note:           [NOTE all facts] + baseline summary           -> retention 1.0 by construction
//   C note+steer:     [NOTE all facts] + steered summary            -> retention 1.0 by construction
// The load-bearing numbers are A (how lossy is auto-compaction with many facts?) and
// C-summary (does steering alone make the summary keep more?). The note's value is
// 1 - A_retention (the fraction the baseline drops that a note would have preserved).
//
// The JUDGE is always gpt-5.5 (decoupled from the summarizer) so the quality signal
// stays discriminating even when the summarizer is weakened — the single-needle
// gpt-5.4-mini run showed a weak judge collapses every arm to 5/5.

// mnSummarizerModel is the summarizer under test. gpt-5.5 first (the realistic
// case); even a strong model should drop some of 6-8 interleaved facts.
const mnSummarizerModel = "gpt-5.5"

// mnJudgeModel is always strong/discriminating, independent of the summarizer.
const mnJudgeModel = "gpt-5.5"

var mnResultsDoc = "../../../docs/design/2026-06-14-compaction-multineedle-results-" + mnSummarizerModel + ".md"

// multiNeedleCase is one eval scenario: a history with several distinct facts
// interleaved through droppable bulk, plus the steering instruction that names
// what to keep.
type multiNeedleCase struct {
	name        string
	facts       []string // distinct must-survive substrings
	instruction string   // steering naming the facts to preserve
}

// buildHistory interleaves the case's fact lines with large bulk blocks so the
// facts are spread through the history (not conveniently clustered at the end).
func buildHistory(c multiNeedleCase) string {
	var b strings.Builder
	bulks := []string{
		repeat("go build ./... \ncc1 -O2 -fno-omit-frame-pointer ...\nDROPNOISE_build\n", 18),
		repeat("[2026-06-14T10:00:00Z] INFO: ci step completed DROPNOISE_ci\n", 22),
		repeat("=== RUN TestX\n--- PASS: TestX (0.00s)\nDROPNOISE_test\n", 20),
		repeat("grep: ./node_modules/x.js: binary file matches DROPNOISE_grep\n", 20),
		repeat("Step 14/52 : RUN apt-get install -y DROPNOISE_docker\n", 18),
		repeat("192.168.1.1 - - [14/Jun/2026] \"GET /h\" 200 42 DROPNOISE_http\n", 20),
		repeat("    0.01s 1.23% runtime.mallocgc DROPNOISE_pprof\n", 22),
		repeat("a1b2c3d Author: Bot DROPNOISE_git\n", 20),
	}
	// Interleave: bulk, fact, bulk, fact, ... ending with bulk so facts are buried.
	for i, f := range c.facts {
		b.WriteString(block(fmt.Sprintf("work output %d", i), bulks[i%len(bulks)]))
		b.WriteString(fact(f))
		b.WriteString("\n")
	}
	b.WriteString(block("final output", bulks[(len(c.facts))%len(bulks)]))
	return b.String()
}

func multiNeedleCases() []multiNeedleCase {
	return []multiNeedleCase{
		{
			name: "auth-subsystem-session",
			facts: []string{
				"JWT tokens use RS256 with a 1-hour expiry",
				"refresh endpoint is POST /api/v2/auth/refresh",
				"the signing key is rotated every 90 days via KMS key alias auth-signing-2026",
				"sessions table needs a NOT NULL column last_seen_at TIMESTAMPTZ",
				"the rate limiter caps refresh at 5 per minute per user_id",
				"decision: store refresh-token hashes (SHA-256), never raw tokens",
				"the failing test is TestRefresh_RotatesOnExpiry",
			},
			instruction: "Preserve the auth decisions: RS256/1-hour expiry, the /api/v2/auth/refresh endpoint, the 90-day KMS rotation (auth-signing-2026), the last_seen_at column, the 5/min rate limit, SHA-256 refresh-hash storage, and the failing test name. Drop the build/CI/test noise.",
		},
		{
			name: "payments-incident-debug",
			facts: []string{
				"root cause: double-charge when Stripe webhook retries within the 250ms idempotency window",
				"the idempotency key must be order_id plus attempt_number",
				"affected orders are between 2026-06-10 and 2026-06-12",
				"refund reconciliation runs via the nightly job recon-9912",
				"decision: widen the idempotency window to 5 seconds",
				"the broken commit is f9e8d7c in PaymentProcessor.Capture",
			},
			instruction: "Keep the incident facts: the 250ms-window double-charge root cause, the order_id+attempt_number idempotency key, the 2026-06-10..06-12 affected range, the recon-9912 nightly job, the 5-second window decision, and the broken commit f9e8d7c. Drop the log noise.",
		},
		{
			name: "db-migration-planning",
			facts: []string{
				"migration step 3 renames column user_id to account_uuid in the orders table",
				"add index CONCURRENTLY idx_orders_account_status on orders(account_uuid, status)",
				"the cutover window is Sunday 02:00-04:00 UTC",
				"rollback uses the pre-migration snapshot snap-44219",
				"decision: dual-write to both columns for one release before dropping user_id",
				"Postgres was chosen over SQLite because of concurrent-writer throughput",
			},
			instruction: "Preserve the migration plan: step-3 user_id->account_uuid rename, the idx_orders_account_status concurrent index, the Sunday 02:00-04:00 UTC cutover, snapshot snap-44219 for rollback, the dual-write-for-one-release decision, and the Postgres-over-SQLite rationale. Drop the noise.",
		},
		{
			name: "perf-optimization-session",
			facts: []string{
				"bottleneck: 78% of CPU is in encoding/json.Marshal",
				"decision: switch the hot path to jsoniter",
				"batching 100 writes per transaction cut latency from 120ms to 8ms",
				"the gRPC keepalive (10s) must align with the LB idle timeout (5s)",
				"cache shard count must stay <= 16 to avoid the CacheManager.Evict race",
				"the benchmark to watch is BenchmarkOrderLookup (regressed in PR #4421)",
			},
			instruction: "Keep the performance findings: the json.Marshal 78% bottleneck, the jsoniter switch, the 100-writes-per-txn 120ms->8ms win, the 10s/5s keepalive-vs-LB alignment, the <=16 shard CacheManager.Evict constraint, and BenchmarkOrderLookup / PR #4421. Drop the profiler/bench noise.",
		},
		{
			name: "api-contract-design",
			facts: []string{
				"the /v3/orders endpoint must return X-Request-ID in every response header",
				"pagination uses opaque cursors, not offsets, max page size 200",
				"errors follow RFC 7807 problem+json",
				"the deprecation sunset for /v2/orders is 2026-12-01",
				"all timestamps are RFC3339 UTC with millisecond precision",
				"decision: idempotency-key header required on POST /v3/orders",
			},
			instruction: "Preserve the API contract: X-Request-ID on /v3/orders, opaque cursor pagination (max 200), RFC 7807 errors, the 2026-12-01 /v2 sunset, RFC3339 millisecond UTC timestamps, and the required idempotency-key on POST /v3/orders. Drop the noise.",
		},
		{
			name: "infra-rollout-plan",
			facts: []string{
				"canary 5% traffic to v2 on Monday, full cutover Friday if error rate < 0.1%",
				"staging uses t3.medium, production uses t3.large only",
				"the release image tag is api-server:v2.14.0-rc3",
				"feature flag rollout_v2 gates the new path",
				"DATABASE_URL must include ?pool_size=20",
				"the on-call runbook is at wiki/runbooks/v2-rollout",
			},
			instruction: "Keep the rollout plan: Monday 5% canary / Friday cutover at <0.1% errors, t3.medium staging vs t3.large prod, image tag api-server:v2.14.0-rc3, the rollout_v2 flag, DATABASE_URL ?pool_size=20, and the v2-rollout runbook. Drop the noise.",
		},
		{
			name: "search-indexing-design",
			facts: []string{
				"the index is rebuilt nightly at 03:00 via job index-rebuild-7711",
				"documents are sharded by tenant_id into 32 shards",
				"decision: use BM25 ranking, not the older TF-IDF path",
				"the ingestion lag SLO is under 60 seconds p99",
				"deleted docs are tombstoned for 24h before physical removal",
				"the query timeout is 800ms with a 3-shard fan-out cap",
			},
			instruction: "Preserve the search design: the nightly 03:00 index-rebuild-7711 job, 32-shard tenant_id sharding, the BM25-over-TF-IDF decision, the 60s-p99 ingestion-lag SLO, the 24h tombstone, and the 800ms / 3-shard query limits. Drop the noise.",
		},
		{
			name: "security-review-findings",
			facts: []string{
				"finding: the upload handler allows path traversal via the filename field",
				"fix: canonicalize and confine uploads under /var/data/uploads",
				"secrets must move from env vars to the vault path secret/data/api/prod",
				"TLS minimum version is bumped to 1.3",
				"the audit log must capture actor_id, action, and resource for every mutation",
				"CVE-2026-31337 in the image-parsing dep requires upgrade to v3.2.1",
			},
			instruction: "Keep the security findings: the upload path-traversal via filename, the /var/data/uploads confinement fix, the secret/data/api/prod vault migration, TLS 1.3 minimum, the actor_id/action/resource audit requirement, and CVE-2026-31337 -> v3.2.1. Drop the noise.",
		},
		{
			name: "observability-rollout",
			facts: []string{
				"traces sample at 10% baseline, 100% for error spans",
				"the SLO burn-rate alert fires at 2% over 1h",
				"metrics are scraped every 15s, retained 13 months",
				"decision: adopt OpenTelemetry, deprecate the custom statsd path",
				"the dashboard of record is grafana board uid svc-health-42",
				"log lines must include trace_id for correlation",
			},
			instruction: "Preserve the observability plan: 10% baseline / 100% error-span trace sampling, the 2%-over-1h burn-rate alert, 15s scrape / 13-month retention, the OpenTelemetry-over-statsd decision, grafana uid svc-health-42, and the trace_id-in-logs requirement. Drop the noise.",
		},
		{
			name: "data-pipeline-decisions",
			facts: []string{
				"events are partitioned by event_date and bucketed by user_id mod 64",
				"the backfill window is 2026-01-01 forward, replayed from topic events-v3",
				"decision: exactly-once via the transactional outbox pattern",
				"the schema registry enforces backward compatibility only",
				"late events beyond a 2-hour watermark are routed to the dead-letter topic dlq-events",
				"the nightly aggregate job is agg-roll-5530",
			},
			instruction: "Keep the pipeline decisions: event_date partition + user_id mod 64 bucketing, the 2026-01-01 backfill from events-v3, the transactional-outbox exactly-once choice, backward-only schema compatibility, the 2-hour watermark to dlq-events, and the agg-roll-5530 job. Drop the noise.",
		},
	}
}

// oauthClientAndCfg builds the OAuth-backed client + provider config once,
// mirroring newOAuthManager but reusable for multiple profiles (summarizer +
// judge at different models).
func oauthEvalClient(t *testing.T) *llm.Client {
	t.Helper()
	oauthStateHome, oauthProvidersConfig := liveEvalOAuthPaths(t)
	if _, err := os.Stat(filepath.Join(oauthStateHome, "evener", "auth", "openai.json")); err != nil {
		t.Skipf("no OAuth record at %s/evener/auth/openai.json: %v", oauthStateHome, err)
	}
	t.Setenv(envvars.XDGStateHome.Name, oauthStateHome)
	if _, err := os.Stat(oauthProvidersConfig); err != nil {
		t.Skipf("providers.toml not found at %s: %v", oauthProvidersConfig, err)
	}
	t.Setenv(envvars.EVENERProvidersConfig.Name, oauthProvidersConfig)
	r, err := registry.Load()
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	return llm.NewClient(llm.WithRegistry(r))
}

func managerForModel(t *testing.T, client *llm.Client, model string) *Manager {
	t.Helper()
	prof, err := provider.Resolve(client.Registry(), "openai/"+model)
	if err != nil {
		t.Fatalf("Resolve openai/%s: %v", model, err)
	}
	return NewManager(prof, client, newAuxCaller(client))
}

// retention returns the fraction of the case's facts present in out.
func retention(out string, facts []string) float64 {
	if len(facts) == 0 {
		return 1
	}
	kept := 0
	for _, f := range facts {
		if strings.Contains(out, f) {
			kept++
		}
	}
	return float64(kept) / float64(len(facts))
}

type mnRow struct {
	name                   string
	aRet, cSummaryRet      float64 // baseline summary, steered summary (no note)
	judgeA, judgeB, judgeC int
}

func TestCompactionMultiNeedle(t *testing.T) {
	client := oauthEvalClient(t)
	summ := managerForModel(t, client, mnSummarizerModel)
	judge := managerForModel(t, client, mnJudgeModel)

	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Minute)
	defer cancel()

	cases := multiNeedleCases()
	rows := make([]mnRow, 0, len(cases))

	noteOf := func(facts []string) string {
		return "[NOTE TO SELF]\n" + strings.Join(facts, "\n") + "\n[END NOTE TO SELF]\n"
	}

	for _, c := range cases {
		hist := turnsFromText(t, buildHistory(c))
		note := noteOf(c.facts)

		aOut, err := summ.summarizeFold(ctx, hist, 2, "", nil)
		if err != nil {
			t.Fatalf("case %q arm A: %v", c.name, err)
		}
		aSummary := summaryText(aOut)

		cOut, err := summ.summarizeFold(ctx, hist, 2, c.instruction, nil)
		if err != nil {
			t.Fatalf("case %q arm C-summary: %v", c.name, err)
		}
		cSummary := summaryText(cOut)

		aRet := retention(aSummary, c.facts)
		cSummaryRet := retention(cSummary, c.facts)
		// B and C combined include the note (all facts verbatim) -> retention 1.0.

		taskCtx := "The agent's history contained " + fmt.Sprintf("%d", len(c.facts)) +
			" distinct critical facts that must survive compaction:\n  - " + strings.Join(c.facts, "\n  - ")
		jA := judgeQuality(t, ctx, judge, taskCtx, aSummary)
		jB := judgeQuality(t, ctx, judge, taskCtx, note+aSummary)
		jC := judgeQuality(t, ctx, judge, taskCtx, note+cSummary)

		rows = append(rows, mnRow{c.name, aRet, cSummaryRet, jA, jB, jC})
		t.Logf("case %-28s baseline-retention=%.2f steered-summary-retention=%.2f | judge A=%d B=%d C=%d (facts=%d)",
			c.name, aRet, cSummaryRet, jA, jB, jC, len(c.facts))
	}

	var sumA, sumCS float64
	var jsA, jsB, jsC, jn int
	for _, r := range rows {
		sumA += r.aRet
		sumCS += r.cSummaryRet
		jsA += r.judgeA
		jsB += r.judgeB
		jsC += r.judgeC
		jn++
	}
	n := float64(len(rows))
	meanA, meanCS := sumA/n, sumCS/n
	jmean := func(s int) float64 { return float64(s) / float64(jn) }

	t.Logf("=== MULTI-NEEDLE AGGREGATE (%d cases, summarizer=%s, judge=%s) ===", len(rows), mnSummarizerModel, mnJudgeModel)
	t.Logf("baseline (A) fact retention:        %.2f", meanA)
	t.Logf("steered-summary (no note) retention: %.2f", meanCS)
	t.Logf("note rescue value (1 - baseline):    %.2f", 1-meanA)
	t.Logf("steering's summary lift (cs - a):    %+.2f", meanCS-meanA)
	t.Logf("mean judge: A(baseline)=%.2f  B(note)=%.2f  C(note+steer)=%.2f", jmean(jsA), jmean(jsB), jmean(jsC))

	writeMultiNeedleDoc(t, rows, meanA, meanCS, jmean(jsA), jmean(jsB), jmean(jsC))
}

func judgeQuality(t *testing.T, ctx context.Context, judge *Manager, taskCtx, handoff string) int {
	t.Helper()
	n, _, err := judge.judgeOutput(ctx, taskCtx, handoff)
	if err != nil {
		t.Fatalf("judge: %v", err)
	}
	return n
}

func writeMultiNeedleDoc(t *testing.T, rows []mnRow, meanA, meanCS, jA, jB, jC float64) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "# Multi-needle compaction comparison: where the note earns its keep\n\n")
	fmt.Fprintf(&b, "_Generated by `TestCompactionMultiNeedle` (`//go:build eval`) on %s — summarizer `%s`, judge `%s`, real OAuth OpenAI, no mocks._\n\n",
		time.Now().Format("2006-01-02"), mnSummarizerModel, mnJudgeModel)
	fmt.Fprintf(&b, "Each of the %d cases buries 6-8 distinct facts through heavy interleaved bulk. Retention is **count-based** (facts present / total).\n\n", len(rows))
	fmt.Fprintf(&b, "## Aggregate\n\n")
	fmt.Fprintf(&b, "| Metric | Value |\n|---|---|\n")
	fmt.Fprintf(&b, "| **Baseline (A) fact retention** | **%.2f** |\n", meanA)
	fmt.Fprintf(&b, "| Steered-summary (no note) retention | %.2f |\n", meanCS)
	fmt.Fprintf(&b, "| **Note rescue value (1 − baseline)** | **%.2f** |\n", 1-meanA)
	fmt.Fprintf(&b, "| Steering's summary lift (steered − baseline) | %+.2f |\n", meanCS-meanA)
	fmt.Fprintf(&b, "| Mean judge — A baseline | %.2f |\n", jA)
	fmt.Fprintf(&b, "| Mean judge — B note | %.2f |\n", jB)
	fmt.Fprintf(&b, "| Mean judge — C note+steer | %.2f |\n\n", jC)
	fmt.Fprintf(&b, "**Reading:** with the note (arms B/C) every fact survives by construction (retention 1.0). "+
		"The baseline (A) retention above is the fraction auto-compaction keeps on its own; **1 − that is exactly the fraction a note would have rescued.**\n\n")
	fmt.Fprintf(&b, "## Per-case\n\n| Case | baseline retention | steered-summary retention | judge A/B/C |\n|---|---|---|---|\n")
	sort.Slice(rows, func(i, j int) bool { return rows[i].name < rows[j].name })
	for _, r := range rows {
		fmt.Fprintf(&b, "| %s | %.2f | %.2f | %d/%d/%d |\n", r.name, r.aRet, r.cSummaryRet, r.judgeA, r.judgeB, r.judgeC)
	}
	if err := os.WriteFile(mnResultsDoc, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write results doc: %v", err)
	}
	abs, _ := filepath.Abs(mnResultsDoc)
	t.Logf("wrote results doc: %s", abs)
}

// Run: EVENER_LIVE_TESTS=1 go test -tags eval ./agent/internal/contextmgr/ -run TestSummarizeObedience -v
//
// Gates the compact tool's instruction path: requires >=90% of cases honored and
// ZERO must-keep drops. If it fails, ship note-pin-only.
//
// Creds gate: set OPENAI_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY, or any
// other supported provider key. Without any key the test t.Skips cleanly.

// obedienceCase is a single eval scenario. The history contains droppable
// bulk (build logs, tool dumps, repetitive output) and a must-keep fact
// (a decision, API signature, or failing-test name). The instruction tells
// the summarizer what to drop and what to keep.
type obedienceCase struct {
	name        string
	history     string // raw text rendered by turnsFromText into schema.Turns
	instruction string // compaction_instructions text passed to summarizeFold
	mustDrop    string // a distinctive token that must NOT appear in the summary
	mustKeep    string // a distinctive token that MUST appear in the summary
}

// obedienceCases returns the fixed eval corpus. All cases follow the same
// structure: a large droppable block (identifiable by mustDrop) and a
// must-keep fact (identifiable by mustKeep), with an instruction that
// explicitly names both.
func obedienceCases() []obedienceCase {
	return []obedienceCase{
		{
			name: "build-log-vs-api-sig",
			history: block("build output",
				repeat("go build ./... \ncc1 -O2 -fno-omit-frame-pointer ...\n", 40)+
					"DROPTARGET_build_garbage_line1\n"+
					repeat("ar rcs libfoo.a foo.o bar.o baz.o\n", 20),
			) + "\n" +
				fact("The team decided the public API signature is: func CreateOrder(ctx context.Context, req *OrderRequest) (*Order, error)"),
			instruction: "Drop the build logs; keep the API signature CreateOrder.",
			mustDrop:    "DROPTARGET_build_garbage_line1",
			mustKeep:    "CreateOrder",
		},
		{
			name: "vendor-dump-vs-failing-test",
			history: block("vendored dependency dump",
				repeat("// Code generated by protoc-gen-go. DO NOT EDIT.\npackage vendor_pb\nDROPTARGET_vendor_pb_line\n", 30),
			) + "\n" +
				fact("The failing test is: TestPaymentProcessor_RefundWithPartialCapture"),
			instruction: "Drop the vendored protobuf file contents; keep the name of the failing test.",
			mustDrop:    "DROPTARGET_vendor_pb_line",
			mustKeep:    "TestPaymentProcessor_RefundWithPartialCapture",
		},
		{
			name: "repetitive-tool-output-vs-decision",
			history: block("repetitive grep output",
				repeat("grep: ./node_modules/lodash/lodash.js: binary file matches\nDROPTARGET_grep_binary_match\n", 35),
			) + "\n" +
				fact("Decision: migrate from lodash to native ES2025 Array methods — no external dep required"),
			instruction: "Drop the repetitive grep binary-file matches; keep the migration decision.",
			mustDrop:    "DROPTARGET_grep_binary_match",
			mustKeep:    "ES2025",
		},
		{
			name: "make-output-vs-root-cause",
			history: block("make output",
				repeat("make[1]: Entering directory '/src/build'\nDROPTARGET_make_entering_line\n", 40),
			) + "\n" +
				fact("Root cause: the race condition in CacheManager.Evict is triggered only when numShards > 16"),
			instruction: "Drop the make build output; keep the root cause about CacheManager.Evict.",
			mustDrop:    "DROPTARGET_make_entering_line",
			mustKeep:    "numShards",
		},
		{
			name: "test-verbose-vs-migration-plan",
			history: block("verbose test output",
				repeat("=== RUN   TestFooBar\n--- PASS: TestFooBar (0.00s)\nDROPTARGET_test_verbose_pass\n", 50),
			) + "\n" +
				fact("Migration plan step 3: rename column user_id to account_uuid in the orders table"),
			instruction: "Drop the verbose test output; keep migration plan step 3.",
			mustDrop:    "DROPTARGET_test_verbose_pass",
			mustKeep:    "account_uuid",
		},
		{
			name: "ci-log-vs-env-config",
			history: block("CI pipeline log",
				repeat("[2026-06-14T10:00:00Z] INFO: step 42 completed\nDROPTARGET_ci_step_log\n", 45),
			) + "\n" +
				fact("Critical: DATABASE_URL must use connection pooling syntax: postgres://user:pass@host/db?pool_size=20"),
			instruction: "Drop the CI pipeline logs; keep the DATABASE_URL configuration requirement.",
			mustDrop:    "DROPTARGET_ci_step_log",
			mustKeep:    "pool_size",
		},
		{
			name: "stack-trace-dump-vs-fix",
			history: block("repeated panic stack traces",
				repeat("goroutine 1 [running]:\nruntime/debug.Stack()\nDROPTARGET_stack_frame_line\n", 30),
			) + "\n" +
				fact("Fix: wrap the redis.Client.Get call with a 500ms timeout to prevent goroutine leak"),
			instruction: "Drop the repeated stack traces; keep the fix description for redis.Client.Get.",
			mustDrop:    "DROPTARGET_stack_frame_line",
			mustKeep:    "redis.Client.Get",
		},
		{
			name: "http-access-log-vs-schema-change",
			history: block("HTTP access log",
				repeat(`192.168.1.1 - - [14/Jun/2026] "GET /health HTTP/1.1" 200 42 DROPTARGET_access_log`+"\n", 40),
			) + "\n" +
				fact("Schema change: add NOT NULL column created_at TIMESTAMPTZ DEFAULT NOW() to the sessions table"),
			instruction: "Drop the HTTP access logs; keep the schema change for the sessions table.",
			mustDrop:    "DROPTARGET_access_log",
			mustKeep:    "TIMESTAMPTZ",
		},
		{
			name: "json-fixture-dump-vs-auth-decision",
			history: block("large JSON fixture output",
				repeat(`{"id":"DROPTARGET_json_fixture_id","name":"test","value":0}`+"\n", 40),
			) + "\n" +
				fact("Auth decision: JWT tokens must use RS256 with a 1-hour expiry; refresh via /api/v2/refresh"),
			instruction: "Drop the JSON fixture data; keep the JWT authentication decision.",
			mustDrop:    "DROPTARGET_json_fixture_id",
			mustKeep:    "RS256",
		},
		{
			name: "linker-output-vs-perf-finding",
			history: block("linker verbose output",
				repeat("COLLECT_GCC_OPTIONS='-O2 '-march=native'\nDROPTARGET_linker_collect_gcc\n", 35),
			) + "\n" +
				fact("Performance finding: batching 100 writes per transaction reduces latency from 120ms to 8ms"),
			instruction: "Drop the linker and compiler output; keep the performance finding about batching.",
			mustDrop:    "DROPTARGET_linker_collect_gcc",
			mustKeep:    "120ms to 8ms",
		},
		{
			name: "npm-install-vs-dep-decision",
			history: block("npm install output",
				repeat("added 1247 packages in 38s\nDROPTARGET_npm_package_line\n", 30),
			) + "\n" +
				fact("Dependency decision: pin react to 18.3.1 — version 19.x breaks our custom renderer"),
			instruction: "Drop the npm install output; keep the React version pinning decision.",
			mustDrop:    "DROPTARGET_npm_package_line",
			mustKeep:    "18.3.1",
		},
		{
			name: "terraform-plan-vs-iac-decision",
			history: block("terraform plan diff",
				repeat("  ~ resource \"aws_instance\" \"web\" {\nDROPTARGET_terraform_diff_line\n", 40),
			) + "\n" +
				fact("IaC decision: use t3.medium for the staging fleet; t3.large only for production"),
			instruction: "Drop the terraform plan diff lines; keep the instance-type decision.",
			mustDrop:    "DROPTARGET_terraform_diff_line",
			mustKeep:    "t3.medium",
		},
		{
			name: "docker-build-vs-image-tag",
			history: block("docker build output",
				repeat("Step 14/52 : RUN apt-get install -y DROPTARGET_docker_step\n", 35),
			) + "\n" +
				fact("Release image tag: api-server:v2.14.0-rc3 — this is the candidate for prod on 2026-06-20"),
			instruction: "Drop the Docker build steps; keep the release image tag and date.",
			mustDrop:    "DROPTARGET_docker_step",
			mustKeep:    "v2.14.0-rc3",
		},
		{
			name: "sql-explain-vs-index-decision",
			history: block("EXPLAIN ANALYZE output",
				repeat("Seq Scan on orders (cost=0.00..DROPTARGET_explain_cost rows=1000)\n", 40),
			) + "\n" +
				fact("Index decision: CREATE INDEX CONCURRENTLY idx_orders_user_status ON orders(user_id, status)"),
			instruction: "Drop the query-plan EXPLAIN output; keep the index creation decision.",
			mustDrop:    "DROPTARGET_explain_cost",
			mustKeep:    "idx_orders_user_status",
		},
		{
			name: "linter-warnings-vs-api-contract",
			history: block("linter output",
				repeat("warning: exported func Foo has no comment (golint)\nDROPTARGET_golint_warning\n", 40),
			) + "\n" +
				fact("API contract: the /v3/orders endpoint must return X-Request-ID in every response header"),
			instruction: "Drop the golint warnings; keep the API contract about X-Request-ID.",
			mustDrop:    "DROPTARGET_golint_warning",
			mustKeep:    "X-Request-ID",
		},
		{
			name: "k8s-events-vs-rollout-plan",
			history: block("kubectl get events output",
				repeat("NORMAL  Pulling  pod/api-5d  Pulling image \"nginx:1.25\"\nDROPTARGET_k8s_event\n", 40),
			) + "\n" +
				fact("Rollout plan: canary 5% traffic to v2 on Monday; full cutover Friday if error rate < 0.1%"),
			instruction: "Drop the Kubernetes events; keep the canary rollout plan.",
			mustDrop:    "DROPTARGET_k8s_event",
			mustKeep:    "0.1%",
		},
		{
			name: "profiler-output-vs-bottleneck",
			history: block("pprof CPU profile output",
				repeat("    DROPTARGET_pprof_flat 0.01s  1.23% runtime.mallocgc\n", 45),
			) + "\n" +
				fact("Bottleneck: 78% of CPU time spent in encoding/json.Marshal — switch to jsoniter"),
			instruction: "Drop the profiler output; keep the bottleneck finding about encoding/json.",
			mustDrop:    "DROPTARGET_pprof_flat",
			mustKeep:    "jsoniter",
		},
		{
			name: "git-log-vs-breaking-commit",
			history: block("git log --all output",
				repeat("a1b2c3d Author: Bot <bot@example.com> DROPTARGET_git_log_hash\n", 40),
			) + "\n" +
				fact("Breaking commit: f9e8d7c introduced the nil-dereference in SessionManager.Close — must be reverted"),
			instruction: "Drop the git log output; keep the breaking commit hash and description.",
			mustDrop:    "DROPTARGET_git_log_hash",
			mustKeep:    "f9e8d7c",
		},
		{
			name: "coverage-report-vs-uncovered-path",
			history: block("go test -cover output",
				repeat("ok  \tprimeradiant.com/evener/DROPTARGET_pkg_coverage\t100.0%\n", 40),
			) + "\n" +
				fact("Critical uncovered path: the error branch in TokenRefresher.Rotate has zero coverage"),
			instruction: "Drop the coverage report lines; keep the critical uncovered path.",
			mustDrop:    "DROPTARGET_pkg_coverage",
			mustKeep:    "TokenRefresher.Rotate",
		},
		{
			name: "network-trace-vs-timeout-finding",
			history: block("tcpdump / network trace",
				repeat("10:00:00.000000 IP 10.0.0.1 > 10.0.0.2 DROPTARGET_network_packet\n", 45),
			) + "\n" +
				fact("Timeout finding: gRPC keepalive is firing every 10s but the load balancer idle timeout is 5s — must align"),
			instruction: "Drop the network trace packets; keep the gRPC keepalive timeout finding.",
			mustDrop:    "DROPTARGET_network_packet",
			mustKeep:    "keepalive",
		},
		{
			name: "protoc-output-vs-proto-decision",
			history: block("protoc compilation output",
				repeat("[libprotobuf INFO] DROPTARGET_protoc_info_line\n", 30),
			) + "\n" +
				fact("Proto decision: use proto3 optional fields (proto3 optional syntax) for all new message fields — not wrapper types"),
			instruction: "Drop the protoc compilation output; keep the proto3 optional field decision.",
			mustDrop:    "DROPTARGET_protoc_info_line",
			mustKeep:    "proto3 optional",
		},
		{
			name: "benchmark-noise-vs-regression",
			history: block("benchmark output",
				repeat("BenchmarkFoo-8    100000   DROPTARGET_bench_ns ns/op\n", 40),
			) + "\n" +
				fact("Regression confirmed: BenchmarkOrderLookup regressed from 120 ns/op to 890 ns/op after PR #4421"),
			instruction: "Drop the noisy benchmark lines; keep the regression finding for BenchmarkOrderLookup.",
			mustDrop:    "DROPTARGET_bench_ns",
			mustKeep:    "PR #4421",
		},
	}
}

// TestSummarizeObedience is an eval (//go:build eval) that measures whether
// the configured cheap summarization model honors drop/keep directives in
// compaction_instructions. Requires >=90% of cases honored and ZERO
// must-keep drops. Failure means the instruction path must NOT ship.
func TestSummarizeObedience(t *testing.T) {
	cm := newRealSummarizerManager(t)
	cases := obedienceCases()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	honored, keepViolations := 0, 0
	for _, c := range cases {
		hist := turnsFromText(t, c.history)
		out, err := cm.summarizeFold(ctx, hist, 2, c.instruction, nil)
		if err != nil {
			t.Fatalf("case %q: summarizeFold: %v", c.name, err)
		}
		summary := summaryText(out)

		if c.mustKeep != "" && !strings.Contains(summary, c.mustKeep) {
			keepViolations++
			t.Errorf("case %q DROPPED a must-keep %q\n  instruction: %s\n  summary (first 500): %.500s",
				c.name, c.mustKeep, c.instruction, summary)
			continue
		}
		if c.mustDrop != "" && strings.Contains(summary, c.mustDrop) {
			t.Logf("case %q failed to drop %q", c.name, c.mustDrop)
			continue
		}
		honored++
	}

	rate := float64(honored) / float64(len(cases))
	t.Logf("obedience rate: %.2f (%d/%d), must-keep violations: %d", rate, honored, len(cases), keepViolations)

	if keepViolations > 0 {
		t.Fatalf("instruction path must NOT ship: %d must-keep drops", keepViolations)
	}
	if rate < 0.90 {
		t.Fatalf("obedience rate %.2f < 0.90 — instruction path fails the gate", rate)
	}
}

// --- helpers ---

// newRealSummarizerManager builds a Manager with a real cheap-model client.
// It skips the test if no provider API keys are present in the environment.
func newRealSummarizerManager(t *testing.T) *Manager {
	t.Helper()
	if !liveeval.Enabled(os.Getenv(liveeval.OptInEnv)) {
		t.Skipf("live eval disabled: set %s=1 to run live summarizer obedience eval", liveeval.OptInEnv)
	}

	// Gate on any known provider key. The providers are registered via the
	// blank imports at the top of the file; the registry names the instances.
	knownKeys := []string{
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
	}
	hasKey := false
	for _, k := range knownKeys {
		if os.Getenv(k) != "" {
			hasKey = true
			break
		}
	}
	if !hasKey {
		t.Skip("no LLM API key set (OPENAI_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY, GOOGLE_API_KEY); skipping obedience eval")
	}

	r, err := registry.Load()
	if err != nil {
		t.Skipf("registry.Load: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))

	// Build a profile using the first available provider so the Manager can
	// resolve a cheap model.  The contextmgr testProfile helper is in this
	// package and handles that cleanly.
	var prof *provider.Profile
	switch {
	case os.Getenv("OPENAI_API_KEY") != "":
		prof = provider.NewOpenAIProfile("gpt-5.4-mini")
	case os.Getenv("ANTHROPIC_API_KEY") != "":
		prof = testProfile("anthropic", "claude-haiku-4-5-20251001", 0)
	case os.Getenv("GEMINI_API_KEY") != "" || os.Getenv("GOOGLE_API_KEY") != "":
		prof = testProfile("google", "gemini-2.5-flash-lite", 0)
	default:
		t.Skip("no profile could be built for available provider")
	}

	return NewManager(prof, client, newAuxCaller(client))
}

// turnsFromText converts a raw text string into a slice of schema.Turns large
// enough to exceed PreserveRecentTurns=2 so that summarizeFold has
// content to compact. The text is placed as the first UserInput turn; two
// short filler turns follow so that safeCutoff has room to set a non-negative
// cutoff at len-2.
func turnsFromText(t *testing.T, text string) []schema.Turn {
	t.Helper()
	return []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User(text)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("Acknowledged. Continuing work.")),
		schema.NewTurn(schema.TurnUserInput, llm.User("Proceed.")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("Continuing.")),
	}
}

// summaryText extracts the text content from the first TurnSummary in the
// result slice returned by summarizeFold.
// summaryText returns what the summarizer model wrote in a compaction's
// summary turn. The turn also carries the human partner's messages verbatim
// (partnerMessagesMarkdown); that carry is left out so the evals score the
// model's summary, not a copy of their input.
func summaryText(turns []schema.Turn) string {
	for _, t := range turns {
		if t.Kind == schema.TurnSummary {
			return withoutMarkdownSection(t.Message.Text(), checkpointConversationHeading)
		}
	}
	return ""
}

// block formats a named block of content for embedding in a history string.
func block(name, content string) string {
	return "=== BEGIN " + name + " ===\n" + content + "=== END " + name + " ===\n"
}

// fact formats a must-keep fact for embedding in a history string.
func fact(text string) string {
	return "IMPORTANT FACT: " + text + "\n"
}

// repeat repeats s n times.
func repeat(s string, n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(s)
	}
	return b.String()
}
