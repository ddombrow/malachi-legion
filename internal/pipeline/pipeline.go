// Package pipeline moves work items through legion's flow:
//
//	new → spec agent → ⏸ spec review → builder ⇄ checks + verifier → ⏸ result review → accepted
//
// It is a resumable state machine. Advance runs an item until it parks on a
// human or finishes; Decide records a human's decision and changes the state
// so the next Advance picks up from there. Every frontend (CLI, web UI) is a
// way to call those two.
package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ddombrow/malachi/agent"

	"github.com/ddombrow/malachi-legion/internal/agentrun"
	"github.com/ddombrow/malachi-legion/internal/checks"
	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/registry"
)

// Event is something a frontend may want to show. Changed means the item's
// record changed and should be reloaded; Line is a line of activity.
type Event struct {
	ItemID  string
	Line    string
	Changed bool
}

type Runner struct {
	Cfg    config.Config
	Home   string
	Notify func(Event) // may be nil

	mu      sync.Mutex
	running map[string]bool
}

func New(cfg config.Config, home string, notify func(Event)) *Runner {
	return &Runner{Cfg: cfg, Home: home, Notify: notify, running: map[string]bool{}}
}

// ErrBusy means the item is already being advanced.
var ErrBusy = errors.New("item is already running")

// Running reports whether id is being advanced right now.
func (r *Runner) Running(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running[id]
}

// Create makes a new item for request against repo, which must be a git
// repository; the item's worktree starts from its HEAD.
func (r *Runner) Create(repo, request string) (*item.Item, error) {
	repo, err := filepath.Abs(repo)
	if err != nil {
		return nil, err
	}
	top, err := git(repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("%s is not a git repository: %w", repo, err)
	}
	it, err := item.New(r.Home, strings.TrimSpace(top), strings.TrimSpace(request))
	if err != nil {
		return nil, err
	}
	r.changed(it)
	return it, nil
}

// Advance runs it until it waits on a human or is done.
func (r *Runner) Advance(ctx context.Context, it *item.Item) error {
	r.mu.Lock()
	if r.running[it.ID] {
		r.mu.Unlock()
		return ErrBusy
	}
	r.running[it.ID] = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.running, it.ID)
		r.mu.Unlock()
		r.changed(it)
	}()

	for !it.Waiting() && !it.Done() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		switch it.State {
		case item.StateNew:
			err = r.specify(ctx, it)
		case item.StateBuilding:
			err = r.build(ctx, it)
		case item.StateVerifying:
			err = r.verify(ctx, it)
		default:
			err = fmt.Errorf("unknown state %q", it.State)
		}
		if err != nil {
			if ctx.Err() != nil {
				// Interrupted, not failed: the state is unchanged, so the
				// next Advance redoes the step.
				_ = it.Save()
				return ctx.Err()
			}
			r.log(it, "failed: "+err.Error())
			return it.Fail(err)
		}
		r.changed(it)
	}
	return nil
}

// Decisions a human can make at a checkpoint.
const (
	Approve = "approve"
	Revise  = "revise" // try again with the reason as feedback
	Reject  = "reject" // abandon the item
)

// Decide records a human decision on an item waiting at a checkpoint and
// moves it on. It does not run anything; call Advance after.
func (r *Runner) Decide(it *item.Item, decision, reason string) error {
	if r.Running(it.ID) {
		return ErrBusy
	}
	var checkpoint string
	switch it.State {
	case item.StateSpecReview:
		checkpoint = "spec"
	case item.StateResultReview:
		checkpoint = "result"
	case item.StateFailed:
		// A failed item can be retried from where it stopped.
		if decision != Revise {
			break
		}
		return r.retry(it, reason)
	default:
		return fmt.Errorf("item is %s, not waiting for a decision", it.State)
	}
	if checkpoint == "" {
		return fmt.Errorf("a failed item can only be revised (retried) or rejected")
	}
	if decision == Revise && strings.TrimSpace(reason) == "" {
		return errors.New("a revision needs a reason: it is what the agent is told")
	}
	d := item.Decision{Checkpoint: checkpoint, Round: it.Round(), Decision: decision, Reason: strings.TrimSpace(reason)}
	switch decision {
	case Approve:
		if checkpoint == "spec" {
			it.State = item.StateBuilding
		} else if err := r.accept(it); err != nil {
			return err
		}
	case Revise:
		it.Feedback = "A human reviewer asked for changes:\n\n" + d.Reason
		if checkpoint == "spec" {
			it.State = item.StateNew
		} else {
			it.State = item.StateBuilding
		}
	case Reject:
		it.State = item.StateRejected
	default:
		return fmt.Errorf("unknown decision %q", decision)
	}
	r.log(it, fmt.Sprintf("%s review: %s", checkpoint, decision))
	err := it.Decide(d)
	r.changed(it)
	return err
}

func (r *Runner) retry(it *item.Item, reason string) error {
	// Back to the step that failed: no spec yet means specifying.
	switch {
	case !exists(filepath.Join(it.SpecDir(), "SPEC.md")):
		it.State = item.StateNew
	case it.Round() == 0 || len(it.Checks) <= it.Round():
		it.State = item.StateBuilding
	default:
		it.State = item.StateVerifying
	}
	it.Error = ""
	if reason = strings.TrimSpace(reason); reason != "" {
		it.Feedback = "A human retried after a failure and said:\n\n" + reason
	}
	err := it.Decide(item.Decision{Checkpoint: "failure", Round: it.Round(), Decision: Revise, Reason: reason})
	r.changed(it)
	return err
}

// --- stages ---------------------------------------------------------------

func (r *Runner) specify(ctx context.Context, it *item.Item) error {
	if err := r.ensureWorktree(it); err != nil {
		return err
	}
	brief, err := r.scout(ctx, it)
	if err != nil {
		return err
	}
	a, model, err := r.agent("spec")
	if err != nil {
		return err
	}
	prompt := fmt.Sprintf(`Request:

%s

The repository is checked out read-only at %s (it is a fresh checkout of %s at %s).
Your working directory is the spec directory: write SPEC.md and checks/ here.

The scout's brief (also in brief.md):

%s`,
		it.Request, it.Worktree(), it.Repo, short(it.Base), brief)
	if it.Feedback != "" {
		prompt += "\n\nYou wrote a spec for this before; it is in your working directory. Revise it.\n\n" + it.Feedback
	}
	r.log(it, "spec agent started ("+model+")")
	n := countRuns(it, "spec") + 1
	res, err := r.runAgent(ctx, it, agentrun.Spec{
		Agent: a, Model: model, Round: n,
		Cwd:      it.SpecDir(),
		Readable: []string{it.Worktree(), r.gitDir(it)},
		Prompt:   prompt,
		LogPath:  filepath.Join(it.LogDir(), fmt.Sprintf("spec-%d.md", n)),
	})
	if err != nil {
		return err
	}
	if !exists(filepath.Join(it.SpecDir(), "SPEC.md")) {
		return errors.New("the spec agent finished without writing SPEC.md")
	}
	_ = os.WriteFile(filepath.Join(it.SpecDir(), "summary.md"), []byte(res.Text), 0o644)
	it.Feedback = ""

	// Baseline: the new tests should fail today, the old ones pass.
	if err := r.runChecks(ctx, it, "baseline"); err != nil {
		return err
	}
	it.State = item.StateSpecReview
	r.log(it, "spec ready for review")
	return it.Save()
}

// scout briefs the spec agent, once per item: revisions reuse the brief.
func (r *Runner) scout(ctx context.Context, it *item.Item) (string, error) {
	path := filepath.Join(it.SpecDir(), "brief.md")
	if b, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(b)) > 0 {
		return string(b), nil
	}
	a, model, err := r.agent("scout")
	if err != nil {
		return "", err
	}
	r.log(it, "scout started ("+model+")")
	res, err := r.runAgent(ctx, it, agentrun.Spec{
		Agent: a, Model: model, Round: 1,
		Cwd:      it.Worktree(),
		Readable: []string{r.gitDir(it)},
		Prompt:   "Brief the spec agent for this request:\n\n" + it.Request,
		LogPath:  filepath.Join(it.LogDir(), "scout-1.md"),
	})
	if err != nil {
		return "", err
	}
	brief := strings.TrimSpace(res.Text)
	if brief == "" {
		return "", errors.New("the scout finished without a brief")
	}
	return brief, os.WriteFile(path, []byte(brief+"\n"), 0o644)
}

func (r *Runner) build(ctx context.Context, it *item.Item) error {
	if err := r.ensureWorktree(it); err != nil {
		return err
	}
	if _, err := checks.Install(it.ChecksDir(), it.Worktree()); err != nil {
		return err
	}
	a, model, err := r.agent("builder")
	if err != nil {
		return err
	}
	round := it.Round() + 1
	prompt := fmt.Sprintf(`Implement the spec at %s.

Acceptance checks: run `+"`bash %s`"+` from the repository root (your working directory).
The checks' test files are already in place; do not change them.
A scout's notes on the relevant code are in %s.`,
		filepath.Join(it.SpecDir(), "SPEC.md"), filepath.Join(it.ChecksDir(), "check.sh"), filepath.Join(it.SpecDir(), "brief.md"))
	if round > 1 {
		prompt += "\n\nThis is round " + fmt.Sprint(round) + ". The worktree holds the previous round's work; continue from it."
	}
	if it.Feedback != "" {
		prompt += "\n\n" + it.Feedback
	}
	r.log(it, fmt.Sprintf("builder round %d started (%s)", round, model))
	if _, err := r.runAgent(ctx, it, agentrun.Spec{
		Agent: a, Model: model, Round: round,
		Cwd:      it.Worktree(),
		Readable: []string{it.SpecDir(), r.gitDir(it)},
		Prompt:   prompt,
		LogPath:  filepath.Join(it.LogDir(), fmt.Sprintf("builder-%d.md", round)),
	}); err != nil {
		return err
	}
	it.Feedback = ""
	it.State = item.StateVerifying
	return it.Save()
}

// Verdict is the verifier's judgement of one round.
type Verdict struct {
	Verdict  string `json:"verdict"`
	Summary  string `json:"summary"`
	Findings []struct {
		Severity  string `json:"severity"`
		Criterion string `json:"criterion"`
		File      string `json:"file"`
		Detail    string `json:"detail"`
	} `json:"findings"`
}

func (r *Runner) verify(ctx context.Context, it *item.Item) error {
	round := it.Round()
	label := fmt.Sprintf("round-%d", round)
	if err := r.runChecks(ctx, it, label); err != nil {
		return err
	}
	chk := it.Checks[len(it.Checks)-1]

	diff, err := r.diff(it)
	if err != nil {
		return err
	}
	diffPath := filepath.Join(it.ReviewDir(), fmt.Sprintf("diff-%d.patch", round))
	if err := os.WriteFile(diffPath, diff, 0o644); err != nil {
		return err
	}

	a, model, err := r.agent("verifier")
	if err != nil {
		return err
	}
	status := "PASSED"
	if !chk.Passed {
		status = fmt.Sprintf("FAILED (exit %d)", chk.ExitCode)
	}
	prompt := fmt.Sprintf(`Spec: %s
Diff against the base commit: %s
Acceptance checks %s; output: %s`,
		filepath.Join(it.SpecDir(), "SPEC.md"), diffPath, status, it.Path(chk.Output))
	if len(chk.Tampered) > 0 {
		prompt += "\n\nThe builder changed or deleted these check files (legion restored them): " + strings.Join(chk.Tampered, ", ")
	}
	r.log(it, fmt.Sprintf("verifier round %d started (%s)", round, model))
	res, err := r.runAgent(ctx, it, agentrun.Spec{
		Agent: a, Model: model, Round: round,
		Cwd:      it.Worktree(),
		Readable: []string{it.SpecDir(), it.ReviewDir(), r.gitDir(it)},
		Prompt:   prompt,
		LogPath:  filepath.Join(it.LogDir(), fmt.Sprintf("verifier-%d.md", round)),
	})
	if err != nil {
		return err
	}
	v, perr := parseVerdict(res.Text)
	if perr != nil {
		v = Verdict{Verdict: "fail", Summary: "The verifier's reply had no readable verdict: " + perr.Error()}
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	_ = os.WriteFile(filepath.Join(it.ReviewDir(), fmt.Sprintf("verdict-%d.json", round)), b, 0o644)

	pass := chk.Passed && len(chk.Tampered) == 0 && v.Verdict == "pass"
	r.log(it, fmt.Sprintf("round %d: checks %s, verifier %s", round, map[bool]string{true: "pass", false: "fail"}[chk.Passed], v.Verdict))
	if pass || round >= r.Cfg.MaxBuildRounds {
		it.State = item.StateResultReview
		r.log(it, "result ready for review")
		return it.Save()
	}
	// Another round, automatically: the human is asked only once the work
	// passes or the rounds run out.
	var fb strings.Builder
	fmt.Fprintf(&fb, "The previous round did not pass verification.\n\nAcceptance checks: %s (output: %s)\n", status, it.Path(chk.Output))
	if len(chk.Tampered) > 0 {
		fmt.Fprintf(&fb, "You changed check files, which is not allowed: %s\n", strings.Join(chk.Tampered, ", "))
	}
	fmt.Fprintf(&fb, "\nVerifier: %s\n", v.Summary)
	for _, f := range v.Findings {
		fmt.Fprintf(&fb, "- [%s] %s %s: %s\n", f.Severity, f.Criterion, f.File, f.Detail)
	}
	it.Feedback = fb.String()
	it.State = item.StateBuilding
	return it.Save()
}

func (r *Runner) accept(it *item.Item) error {
	if err := checkGitLink(it); err != nil {
		return err
	}
	if _, err := git(it.Worktree(), "add", "-A"); err != nil {
		return err
	}
	msg := firstLine(it.Request) + "\n\nlegion item " + it.ID
	if out, err := git(it.Worktree(), "commit", "-q", "--allow-empty", "-m", msg); err != nil {
		return fmt.Errorf("commit: %v: %s", err, out)
	}
	it.State = item.StateAccepted
	return nil
}

// --- helpers --------------------------------------------------------------

func (r *Runner) agent(name string) (registry.Agent, string, error) {
	a, err := registry.Get(r.Cfg, name)
	if err != nil {
		return a, "", err
	}
	model, err := registry.ResolveModel(r.Cfg, a)
	return a, model, err
}

func (r *Runner) runAgent(ctx context.Context, it *item.Item, s agentrun.Spec) (agentrun.Result, error) {
	s.Progress = lineWriter(func(line string) { r.log(it, line) })
	s.Price = func(u agent.Usage) (float64, bool) {
		if c, ok := r.Cfg.Cost(s.Model, u); ok {
			return c, true
		}
		// No price configured: trust the provider's figure if it gave one.
		return u.Cost.Total, u.Cost.Total > 0
	}
	res, err := agentrun.Run(ctx, s)
	it.Runs = append(it.Runs, res.Run)
	if res.Run.Session == "" {
		// The session never opened; there is nothing to report.
	} else if res.Run.CostKnown {
		r.log(it, fmt.Sprintf("%s finished: %d turns, %d tokens, $%.3f", s.Agent.Name, res.Run.Turns, res.Run.Usage.TotalTokens, res.Run.Cost))
	} else {
		r.log(it, fmt.Sprintf("%s finished: %d turns, %d tokens (no price for %s)", s.Agent.Name, res.Run.Turns, res.Run.Usage.TotalTokens, s.Model))
	}
	if serr := it.Save(); err == nil {
		err = serr
	}
	r.changed(it)
	return res, err
}

func (r *Runner) runChecks(ctx context.Context, it *item.Item, label string) error {
	r.log(it, "running checks ("+label+")")
	res, err := checks.Run(ctx, it.ChecksDir(), it.Worktree(), []string{r.gitDir(it)}, time.Duration(r.Cfg.CheckTimeoutSeconds)*time.Second)
	if err != nil {
		return fmt.Errorf("checks: %w", err)
	}
	out := filepath.Join("review", "checks-"+label+".txt")
	if err := os.WriteFile(it.Path(out), res.Output, 0o644); err != nil {
		return err
	}
	it.Checks = append(it.Checks, item.Checks{Label: label, At: time.Now(), ExitCode: res.ExitCode, Passed: res.Passed(), Output: out, Tampered: res.Tampered})
	r.log(it, fmt.Sprintf("checks (%s): exit %d", label, res.ExitCode))
	return it.Save()
}

func (r *Runner) ensureWorktree(it *item.Item) error {
	if exists(it.Worktree()) {
		return nil
	}
	base, err := git(it.Repo, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	it.Base = strings.TrimSpace(base)
	if out, err := git(it.Repo, "worktree", "add", "-q", "-b", it.Branch, it.Worktree(), it.Base); err != nil {
		return fmt.Errorf("worktree: %v: %s", err, out)
	}
	r.log(it, "worktree "+it.Branch+" at "+short(it.Base))
	return it.Save()
}

// checkGitLink refuses a worktree whose .git is no longer the link git
// wrote: an agent could replace it with a repository of its own choosing,
// config and all, for legion's git commands to obey.
func checkGitLink(it *item.Item) error {
	b, err := os.ReadFile(filepath.Join(it.Worktree(), ".git"))
	if err != nil {
		return fmt.Errorf("worktree .git: %w", err)
	}
	want := "gitdir: " + filepath.Join(it.Repo, ".git", "worktrees") + string(filepath.Separator)
	if !strings.HasPrefix(strings.TrimSpace(string(b)), want) {
		return errors.New("the worktree's .git link was changed; refusing to run git in it")
	}
	return nil
}

// diff is the worktree's changes since the base, new files included.
func (r *Runner) diff(it *item.Item) ([]byte, error) {
	if err := checkGitLink(it); err != nil {
		return nil, err
	}
	if _, err := git(it.Worktree(), "add", "-A"); err != nil {
		return nil, err
	}
	out, err := git(it.Worktree(), "diff", "--cached", it.Base)
	return []byte(out), err
}

// gitDir is the main repository's .git, which the worktree's git commands
// read (and which agents may only read).
func (r *Runner) gitDir(it *item.Item) string { return filepath.Join(it.Repo, ".git") }

func (r *Runner) log(it *item.Item, line string) {
	f, err := os.OpenFile(filepath.Join(it.Dir(), "activity.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		fmt.Fprintf(f, "%s %s\n", time.Now().Format("15:04:05"), line)
		f.Close()
	}
	if r.Notify != nil {
		r.Notify(Event{ItemID: it.ID, Line: line})
	}
}

func (r *Runner) changed(it *item.Item) {
	if r.Notify != nil {
		r.Notify(Event{ItemID: it.ID, Changed: true})
	}
}

var jsonBlock = regexp.MustCompile("(?s)```json\\s*(\\{.*?\\})\\s*```")

func parseVerdict(text string) (Verdict, error) {
	var v Verdict
	m := jsonBlock.FindAllStringSubmatch(text, -1)
	if len(m) == 0 {
		return v, errors.New("no ```json block")
	}
	if err := json.Unmarshal([]byte(m[len(m)-1][1]), &v); err != nil {
		return v, err
	}
	if v.Verdict != "pass" && v.Verdict != "fail" {
		return v, fmt.Errorf("verdict %q", v.Verdict)
	}
	return v, nil
}

// git runs git in dir. Agents can write anything in a worktree, so legion's
// own (unsandboxed) git commands never run hooks or an fsmonitor; see also
// checkGitLink.
func git(dir string, args ...string) (string, error) {
	pre := []string{"-C", dir, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}
	cmd := exec.Command("git", append(pre, args...)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

func countRuns(it *item.Item, agent string) int {
	n := 0
	for _, r := range it.Runs {
		if r.Agent == agent {
			n++
		}
	}
	return n
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > 72 {
		s = string(r[:71]) + "…"
	}
	return s
}

type lineWriter func(string)

func (w lineWriter) Write(p []byte) (int, error) {
	for _, l := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		w(strings.TrimSpace(l))
	}
	return len(p), nil
}

// ReadVerdict returns the verdict saved for round, or nil.
func ReadVerdict(it *item.Item, round int) *Verdict {
	b, err := os.ReadFile(filepath.Join(it.ReviewDir(), fmt.Sprintf("verdict-%d.json", round)))
	if err != nil {
		return nil
	}
	var v Verdict
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	return &v
}
