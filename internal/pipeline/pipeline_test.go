package pipeline

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/sandbox"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/project"
	"github.com/ddombrow/malachi-legion/internal/registry"
	"github.com/ddombrow/malachi-legion/internal/store"
)

func TestMain(m *testing.M) {
	sandbox.MaybeRunHelper()
	os.Exit(m.Run())
}

func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.email", "t@example.com"},
		{"config", "user.name", "t"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-q", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

// The machinery around the agents: worktree, sandboxed checks with the spec's
// files restored, tamper detection, decisions, and the commit on accept.
func TestChecksAndDecisions(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	// Under the home directory, as legion's state really is, so the sandbox's
	// read confinement is exercised.
	home, _ := os.UserHomeDir()
	lh, err := os.MkdirTemp(home, ".legion-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(lh) })
	repo := gitRepo(t)
	r := New(config.Default(), openStore(t, lh), nil)

	it, err := r.Create(context.Background(), repo, "make b.txt say two")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ensureWorktree(it); err != nil {
		t.Fatal(err)
	}
	// What a spec agent would have written.
	write(t, filepath.Join(it.SpecDir(), "SPEC.md"), "# spec\n")
	// It finds the repository from its own place, as check writers' scripts do.
	write(t, filepath.Join(it.ChecksDir(), "check.sh"), "set -e\ncd \"$(dirname \"$0\")/..\"\ntest -f legion_check.txt\ngrep -qx two b.txt\n")
	write(t, filepath.Join(it.ChecksDir(), "files", "legion_check.txt"), "pristine\n")

	ctx := context.Background()
	if err := r.runChecks(ctx, it, "baseline", it.Worktree()); err != nil {
		t.Fatal(err)
	}
	if c := it.Checks[0]; c.Passed {
		t.Fatalf("baseline passed before any work: %+v", c)
	}

	// The "builder": does the work and tampers with a check file.
	write(t, filepath.Join(it.Worktree(), "b.txt"), "two\n")
	write(t, filepath.Join(it.Worktree(), "legion_check.txt"), "weakened\n")
	if err := r.runChecks(ctx, it, "round-1", it.Worktree()); err != nil {
		t.Fatal(err)
	}
	c := it.Checks[1]
	if !c.Passed || len(c.Tampered) != 1 || c.Tampered[0] != "legion_check.txt" {
		t.Fatalf("round-1 = %+v, want pass with legion_check.txt tampered", c)
	}
	if b, _ := os.ReadFile(filepath.Join(it.Worktree(), "legion_check.txt")); string(b) != "pristine\n" {
		t.Fatalf("check file not restored: %q", b)
	}

	// A builder that weakens check.sh itself is caught too, and the real
	// script is what runs.
	write(t, filepath.Join(it.Worktree(), ".checks", "check.sh"), "exit 0\n")
	write(t, filepath.Join(it.Worktree(), "b.txt"), "three\n")
	if err := r.runChecks(ctx, it, "round-2", it.Worktree()); err != nil {
		t.Fatal(err)
	}
	if c := it.Checks[2]; c.Passed || len(c.Tampered) != 1 || c.Tampered[0] != ".checks/check.sh" {
		t.Fatalf("round-2 = %+v, want a failure with check.sh tampered", c)
	}
	write(t, filepath.Join(it.Worktree(), "b.txt"), "two\n")

	// Sandboxed: the checks cannot write outside the worktree.
	write(t, filepath.Join(it.ChecksDir(), "check.sh"), "echo x > "+filepath.Join(it.SpecDir(), "pwned")+"\n")
	if err := r.runChecks(ctx, it, "escape", it.Worktree()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(it.SpecDir(), "pwned")); err == nil {
		t.Fatal("checks wrote outside the worktree")
	}

	diff, err := r.diff(it)
	if err != nil || !strings.Contains(string(diff), "+two") {
		t.Fatalf("diff = %q, %v", diff, err)
	}
	if strings.Contains(string(diff), "check.sh") {
		t.Fatalf("the installed check.sh is in the diff:\n%s", diff)
	}

	it.State, it.Round = item.StateResultReview, 1 // as the machine leaves it after round 1
	if err := r.Decide(it, Revise, ""); err == nil {
		t.Fatal("revise without a reason was accepted")
	}
	if err := r.Decide(it, Approve, "looks right"); err != nil {
		t.Fatal(err)
	}
	if it.State != item.StateAccepted || len(it.Decisions) != 1 {
		t.Fatalf("state %s, decisions %+v", it.State, it.Decisions)
	}
	out, err := exec.Command("git", "-C", repo, "log", "--format=%s", it.Branch).CombinedOutput()
	if err != nil || !strings.HasPrefix(string(out), "make b.txt say two") {
		t.Fatalf("branch log = %q, %v", out, err)
	}
}

func TestGitLinkTamper(t *testing.T) {
	lh := t.TempDir()
	r := New(config.Default(), openStore(t, lh), nil)
	it, err := r.Create(context.Background(), gitRepo(t), "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ensureWorktree(it); err != nil {
		t.Fatal(err)
	}
	if err := checkGitLink(it); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(it.Worktree(), ".git"), "gitdir: /tmp/evil\n")
	if err := checkGitLink(it); err == nil {
		t.Fatal("a replaced .git link was accepted")
	}
}

// The verdict comes from the answer; none, or one that does not decode,
// is a fail.
func TestSaveVerdict(t *testing.T) {
	r := New(config.Default(), openStore(t, homeTemp(t)), nil)
	it, err := r.Create(context.Background(), gitRepo(t), "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(it.ReviewDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	v := saveVerdict(it, "verdict", 1, json.RawMessage(`{"verdict":"pass","summary":"ok","findings":[]}`), "verifier")
	if v.Verdict != "pass" || v.Summary != "ok" {
		t.Fatalf("%+v", v)
	}
	if got := ReadVerdict(it, 1); got == nil || got.Summary != "ok" {
		t.Fatalf("saved %+v", got)
	}
	if v := saveVerdict(it, "verdict", 2, nil, "verifier"); v.Verdict != "fail" || !strings.Contains(v.Summary, "no verdict") {
		t.Fatalf("no answer: %+v", v)
	}
	if v := saveVerdict(it, "verdict", 3, json.RawMessage(`{"verdict":7}`), "verifier"); v.Verdict != "fail" || !strings.Contains(v.Summary, "unreadable") {
		t.Fatalf("bad answer: %+v", v)
	}
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// goRepo is a git repository holding a small Go module.
func goRepo(t *testing.T) string {
	t.Helper()
	dir := gitRepo(t)
	write(t, filepath.Join(dir, "go.mod"), "module example.com/x\n\ngo 1.22\n")
	write(t, filepath.Join(dir, "x.go"), "package x\n\nfunc One() int { return 1 }\n")
	write(t, filepath.Join(dir, "x_test.go"), "package x\n")
	for _, args := range [][]string{{"add", "."}, {"commit", "-q", "-m", "module"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

func openStore(t *testing.T, home string) *store.Store {
	t.Helper()
	st, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// homeTemp is a legion home under the user's home, as ~/.legion is, so
// the sandbox treats its worktrees as it treats real ones. Where the home
// cannot be written, as inside a sandbox (legion's gate testing legion),
// it is an ordinary temp dir; the tests that need the home's place need
// the sandbox too, and skip there.
func homeTemp(t *testing.T) string {
	t.Helper()
	home, _ := os.UserHomeDir()
	lh, err := os.MkdirTemp(home, ".legion-test-")
	if err != nil {
		return t.TempDir()
	}
	t.Cleanup(func() { os.RemoveAll(lh) })
	return lh
}

func TestAcceptNeedsReasonAndUsesBuilderSubject(t *testing.T) {
	lh := homeTemp(t)
	repo := gitRepo(t)
	cfg := config.Default()
	cfg.FinalReview = false
	cfg.Repos = map[string]config.Repo{repo: {Links: []string{"deps"}}}
	write(t, filepath.Join(repo, "deps", "lib.txt"), "dep\n") // untracked, like node_modules
	r := New(cfg, openStore(t, lh), nil)
	it, err := r.Create(context.Background(), repo, "a long request that should not become the commit subject at all")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ensureWorktree(it); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(it.Worktree(), "deps")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("deps not linked: %v", err)
	}
	write(t, filepath.Join(it.SpecDir(), "SPEC.md"), "# Spec\n\n## Goal\n\nMake b.txt say two, so that readers see two.\n\n## Scope\n\nb.txt\n")
	write(t, filepath.Join(it.Worktree(), "b.txt"), "two\n")
	write(t, filepath.Join(it.LogDir(), "builder-1-report.md"), "Did it.\n\nCommit: Make b.txt say two\n")
	it.Runs = append(it.Runs, item.Run{Agent: "builder", Round: 1})
	it.Checks = append(it.Checks, item.Checks{Label: "round-1", Passed: false, Output: "review/x.txt"})
	it.State, it.Round = item.StateResultReview, 1 // as the machine leaves it after round 1

	if err := r.Decide(it, Approve, ""); err == nil || !strings.Contains(err.Error(), "needs a reason") {
		t.Fatalf("accepting failing work without a reason: %v", err)
	}
	if err := r.Decide(it, Approve, "the check is wrong"); err != nil {
		t.Fatal(err)
	}
	if !it.Decisions[len(it.Decisions)-1].Override {
		t.Fatal("override not recorded")
	}
	msg, _ := exec.Command("git", "-C", repo, "log", "-1", "--format=%B", it.Branch).CombinedOutput()
	if !strings.HasPrefix(string(msg), "Make b.txt say two\n\nMake b.txt say two, so that readers see two.") || !strings.Contains(string(msg), "the check is wrong") {
		t.Fatalf("commit message:\n%s", msg)
	}
	files, _ := exec.Command("git", "-C", repo, "show", "--name-only", "--format=", it.Branch).CombinedOutput()
	if strings.Contains(string(files), "deps") || !strings.Contains(string(files), "b.txt") {
		t.Fatalf("committed files:\n%s", files)
	}
}

// When the verifier says the checks are broken, the item goes back to the
// spec agent instead of round after round of building.
func TestDefectiveChecksGoBackToTheirWriter(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	cfg := config.Default()
	r := New(cfg, openStore(t, homeTemp(t)), nil)
	r.malachiHome = t.TempDir()
	r.provider = fake.New(fake.ToolCalls("The tests do not parse.", fake.Call{ID: "v", Name: "answer", Args: map[string]any{
		"verdict": "fail", "summary": "chat_test.go has a raw newline in a string", "findings": []any{}, "checksDefective": true}}))
	it, err := r.Create(context.Background(), gitRepo(t), "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ensureWorktree(it); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(it.SpecDir(), "SPEC.md"), "## Goal\n\nx\n")
	write(t, filepath.Join(it.ChecksDir(), "check.sh"), "exit 2\n")
	it.Runs = append(it.Runs, item.Run{Agent: "builder", Round: 1})
	it.SpecAttempts = 0
	it.State = item.StateVerifying

	var seen []item.Run
	r.Notify = func(e Event) {
		if run, ok := r.Current(it.ID); ok && e.Changed {
			seen = append(seen, run)
		}
	}
	if err := r.verify(context.Background(), it); err != nil {
		t.Fatal(err)
	}
	if it.State != item.StateChecking || !strings.Contains(it.Feedback, "raw newline") {
		t.Fatalf("state %s, feedback %q", it.State, it.Feedback)
	}
	var agents []string
	for _, s := range seen {
		agents = append(agents, s.Agent)
		if s.Outcome != "running" {
			t.Fatalf("current run outcome %q", s.Outcome)
		}
	}
	if !strings.Contains(strings.Join(agents, ","), "checks") || !strings.Contains(strings.Join(agents, ","), "verifier") {
		t.Fatalf("live runs seen: %v", agents)
	}
	if _, ok := r.Current(it.ID); ok {
		t.Fatal("a current run is left after the step")
	}
}

// Settings saved on the agents screen reach the next run.
func TestAgentSettingsApplyLive(t *testing.T) {
	r := New(config.Default(), openStore(t, t.TempDir()), nil)
	it := &item.Item{}
	_, before, err := r.agent(it, "verifier")
	if err != nil {
		t.Fatal(err)
	}
	def, _ := registry.Default("verifier")
	s := registry.SettingsOf(def)
	s.Model = "opencode-go/pinned-model"
	if err := registry.Save(r.Store, r.Cfg, "verifier", s); err != nil {
		t.Fatal(err)
	}
	if _, after, _ := r.agent(it, "verifier"); after != "opencode-go/pinned-model" || after == before {
		t.Fatalf("model before %s, after %s", before, after)
	}
	// A work order in a project gets the project's settings; one in
	// another project, or found only by its repository, its own.
	if err := registry.SaveProjectTiers(r.Store, r.Cfg, "gusto", map[string]string{config.TierWork: "opencode-go/gusto-work"}); err != nil {
		t.Fatal(err)
	}
	ps := registry.SettingsOf(def)
	if err := registry.SaveProject(r.Store, r.Cfg, "gusto", "verifier", ps); err != nil { // unpins
		t.Fatal(err)
	}
	if _, m, _ := r.agent(&item.Item{Project: "gusto"}, "verifier"); m != "opencode-go/gusto-work" {
		t.Fatalf("project item verifier on %s", m)
	}
	if _, m, _ := r.agent(&item.Item{Project: "gusto"}, "builder"); m != "opencode-go/gusto-work" {
		t.Fatalf("project item builder on %s", m)
	}
	if _, m, _ := r.agent(&item.Item{Project: "other"}, "verifier"); m != "opencode-go/pinned-model" {
		t.Fatalf("other project's verifier on %s", m)
	}
	repo := gitRepo(t)
	if p := (&project.Project{Name: "gusto", Repo: repo}); project.Save(r.Store, p) != nil || p.ID != "gusto" {
		t.Fatalf("project %+v", p)
	}
	if _, m, _ := r.agent(&item.Item{Repo: repo}, "builder"); m != "opencode-go/gusto-work" {
		t.Fatalf("legacy item in gusto's repo on %s", m)
	}
}

// A failed step is retried as that step, in the same round: a spec run
// that failed after writing its spec goes back to the spec step, never
// straight into building.
func TestRetryAfterFailedSpecRun(t *testing.T) {
	r := New(config.Default(), openStore(t, homeTemp(t)), nil)
	it, err := r.Create(context.Background(), gitRepo(t), "x")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(it.SpecDir(), "SPEC.md"), "## Goal\n\nx\n")
	it.Runs = append(it.Runs, item.Run{Agent: "spec", Round: 1, Outcome: "error", Error: "HTTP 429"})
	if err := r.fire(it, EvFail, "HTTP 429"); err != nil {
		t.Fatal(err)
	}
	if err := r.Decide(it, Approve, ""); err == nil {
		t.Fatal("approved a failed step")
	}
	if err := r.Decide(it, Revise, ""); err != nil {
		t.Fatal(err)
	}
	if it.State != item.StateNew || it.Failed() || it.Round != 0 {
		t.Fatalf("retried into %s round %d (failed %v), want new round 0", it.State, it.Round, it.Failed())
	}
}

// The spec step after such a failure takes the spec that was written to the
// check writer instead of paying for the spec agent again.
func TestWrittenSpecIsCheckedNotRewritten(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	r := New(config.Default(), openStore(t, homeTemp(t)), nil)
	r.malachiHome = t.TempDir()
	r.provider = fake.New() // any model call fails the test's run
	it, err := r.Create(context.Background(), gitRepo(t), "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ensureWorktree(it); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(it.SpecDir(), "brief.md"), "the brief\n")
	write(t, filepath.Join(it.SpecDir(), "SPEC.md"), "## Goal\n\nx\n")
	write(t, filepath.Join(it.ChecksDir(), "check.sh"), "exit 1\n")
	it.Runs = append(it.Runs, item.Run{Agent: "spec", Round: 1, Outcome: "error", Error: "HTTP 429"})
	if err := r.specify(context.Background(), it); err != nil {
		t.Fatal(err)
	}
	if it.State != item.StateChecking || countRuns(it, "spec") != 1 {
		t.Fatalf("state %s after %d spec runs", it.State, countRuns(it, "spec"))
	}
}

// A verdict that sent the checks back may also have found faults in the
// build; the next builder hears about them, and about a note on approval.
func TestBuilderHearsWhatAVerdictForChecksAlsoFound(t *testing.T) {
	r, it := machine(t, 3, true)
	if err := os.MkdirAll(it.ReviewDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	saveVerdict(it, "verdict", 2, json.RawMessage(`{"verdict":"fail","summary":"bash misses TMPDIR; a check races cleanup","checksDefective":true,
		"findings":[{"severity":"blocking","criterion":"5","file":"coding/tools_bash.go","detail":"use opts.env"}]}`), "verifier")
	saveVerdict(it, "verdict", 1, json.RawMessage(`{"verdict":"fail","summary":"plain failure","findings":[{"severity":"blocking","detail":"old news"}]}`), "verifier")

	p := builderPrompt(it, 3)
	if !strings.Contains(p, "use opts.env") || !strings.Contains(p, "round 2 found the checks themselves defective") {
		t.Fatalf("round 3 was not told what round 2's verifier found:\n%s", p)
	}
	if p := builderPrompt(it, 2); strings.Contains(p, "old news") {
		t.Fatalf("a plain failure's findings were repeated; they reach the builder as feedback:\n%s", p)
	}
	if p := builderPrompt(it, 1); strings.Contains(p, "Verifier:") {
		t.Fatalf("round 1 got a verdict:\n%s", p)
	}

	walk(t, r, it, []step{{EvSpecReady, item.StateChecking, 0}, {EvChecksReady, item.StateSpecReview, 0}})
	if err := r.Decide(it, Approve, "foreground bash must use opts.env"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(builderPrompt(it, it.Round), "approved the spec and its checks, and noted:\n\nforeground bash must use opts.env") {
		t.Fatalf("the approval's note did not reach the builder:\n%s", builderPrompt(it, it.Round))
	}
}

// The reviewer a human asked for is told what did not pass and why the
// human may accept it anyway; one that came on its own is told it passed.
func TestReviewerHearsWhyTheHumanAsked(t *testing.T) {
	r, it := machine(t, 3, true)
	if err := os.MkdirAll(it.ReviewDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	walk(t, r, it, []step{{EvSpecReady, item.StateChecking, 0}, {EvChecksReady, item.StateSpecReview, 0}, {EvApprove, item.StateBuilding, 1}})
	saveVerdict(it, "verdict", 1, json.RawMessage(`{"verdict":"fail","summary":"a run can start mid-change",
		"findings":[{"severity":"blocking","criterion":"1","detail":"busy() releases runMu"}]}`), "verifier")

	if s := r.reviewStatus(it, 1); !strings.Contains(s, "pass") || strings.Contains(s, "weighing") {
		t.Fatalf("an automatic review was told something else:\n%s", s)
	}
	walk(t, r, it, []step{{EvBuilt, item.StateVerifying, 1}})
	it.State = item.StateResultReview // test setup
	if err := r.Decide(it, Review, "SetCodeMode has the same gap; fixing all setters next"); err != nil {
		t.Fatal(err)
	}
	s := r.reviewStatus(it, 1)
	for _, want := range []string{"the verifier did not pass it", "busy() releases runMu", "SetCodeMode has the same gap", "weighing accepting it anyway"} {
		if !strings.Contains(s, want) {
			t.Errorf("the reviewer was not told %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "no final review") {
		t.Errorf("the missing review itself was listed as a problem:\n%s", s)
	}
}
