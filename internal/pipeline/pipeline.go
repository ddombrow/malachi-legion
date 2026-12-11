// Package pipeline moves work items through legion's flow:
//
//	new → scout → spec agent ⇄ legion's spec validation → ⏸ spec review
//	    → builder ⇄ checks + gate + verifier → final review → ⏸ result review → accepted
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
	"github.com/ddombrow/malachi/coding"

	"github.com/ddombrow/malachi-legion/internal/agentrun"
	"github.com/ddombrow/malachi-legion/internal/checks"
	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/project"
	"github.com/ddombrow/malachi-legion/internal/registry"
	"github.com/ddombrow/malachi-legion/internal/store"
)

// Event is something a frontend may want to show. Changed means the item's
// record changed and should be reloaded; Line is a line of activity.
type Event struct {
	ItemID    string
	Line      string
	Changed   bool
	Attention *Attention // set when the item stopped for a human
}

type Runner struct {
	Cfg    config.Config
	Store  *store.Store // the records; item directories are under Store.Home
	Notify func(Event)  // may be nil

	// provider and malachiHome replace the real ones in tests.
	provider    agent.Provider
	malachiHome string

	mu      sync.Mutex
	running map[string]bool
	current map[string]item.Run // what each running item is doing now

	// Preflights: one lock per project, so two runs for one project do not
	// race over its record; checking counts the runs in progress per project.
	preflightMu    sync.Mutex
	preflightLocks map[string]*sync.Mutex
	checking       map[string]int
	preflightWG    sync.WaitGroup
}

func New(cfg config.Config, st *store.Store, notify func(Event)) *Runner {
	return &Runner{Cfg: cfg, Store: st, Notify: notify, running: map[string]bool{}, current: map[string]item.Run{},
		preflightLocks: map[string]*sync.Mutex{}, checking: map[string]int{}}
}

// Current returns what the item is doing right now, as a run whose Outcome
// is "running", or false when nothing is.
func (r *Runner) Current(id string) (item.Run, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.current[id]
	return run, ok
}

func (r *Runner) setCurrent(it *item.Item, run item.Run) {
	run.Outcome = "running"
	r.mu.Lock()
	r.current[it.ID] = run
	r.mu.Unlock()
	r.changed(it)
}

func (r *Runner) clearCurrent(it *item.Item) {
	r.mu.Lock()
	delete(r.current, it.ID)
	r.mu.Unlock()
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
// repository; the item's worktree starts from its HEAD. The item belongs to
// the repository's project, if it has one, and only if that project passes
// its preflight at HEAD: see ready.
func (r *Runner) Create(ctx context.Context, repo, request string) (*item.Item, error) {
	top, err := project.Toplevel(repo)
	if err != nil {
		return nil, err
	}
	pid := ""
	if p := project.ForRepo(r.Store, top); p != nil {
		pid = p.ID
		if err := r.ready(ctx, p); err != nil {
			return nil, err
		}
	}
	it, err := item.New(r.Store, pid, top, strings.TrimSpace(request))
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

	for !it.Waiting() && !it.Done() && !it.Failed() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		switch it.State {
		case item.StateNew:
			err = r.specify(ctx, it)
		case item.StateChecking:
			err = r.writeChecks(ctx, it)
		case item.StateBuilding:
			err = r.build(ctx, it)
		case item.StateVerifying:
			err = r.verify(ctx, it)
		case item.StateReviewing:
			err = r.review(ctx, it)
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
			if ferr := r.fire(it, EvFail, err.Error()); ferr != nil {
				return errors.Join(err, ferr)
			}
			return err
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
	Review  = "review" // at result review: have the final reviewer judge it first
)

// Decide records a human decision on an item waiting at a checkpoint, or
// on a failed step, and moves it on. It does not run anything; call
// Advance after.
func (r *Runner) Decide(it *item.Item, decision, reason string) error {
	if r.Running(it.ID) {
		return ErrBusy
	}
	reason = strings.TrimSpace(reason)
	if it.Failed() {
		switch decision {
		case Revise:
			return r.retry(it, reason)
		case Reject:
			if err := r.fire(it, EvReject, reason); err != nil {
				return err
			}
			r.log(it, "failure: reject")
			err := it.Decide(item.Decision{Checkpoint: "failure", Round: it.Round, Decision: Reject, Reason: reason})
			r.changed(it)
			return err
		}
		return fmt.Errorf("a failed item can only be retried (revise) or rejected")
	}
	var checkpoint string
	switch it.State {
	case item.StateSpecReview:
		checkpoint = "spec"
	case item.StateResultReview:
		checkpoint = "result"
	default:
		return fmt.Errorf("item is %s, not waiting for a decision", it.State)
	}
	if decision == Revise && reason == "" {
		return errors.New("a revision needs a reason: it is what the agent is told")
	}
	// The decision belongs to the round it was made in.
	d := item.Decision{Checkpoint: checkpoint, Round: it.Round, Decision: decision, Reason: reason}
	if checkpoint == "spec" {
		// A human has looked: legion's own spec retries start over.
		it.SpecAttempts = 0
	}
	var ev Trigger
	switch decision {
	case Approve:
		ev = EvApprove
		if checkpoint == "spec" && d.Reason != "" {
			// Notes on approving are for the builder, who comes next.
			it.Feedback = "The human approved the spec and its checks, and noted:\n\n" + d.Reason
		}
		if checkpoint == "result" {
			if ok, problems := r.Readiness(it); !ok {
				if d.Reason == "" {
					return fmt.Errorf("the work has not passed (%s); accepting it anyway needs a reason", strings.Join(problems, "; "))
				}
				d.Override = true
			}
			if err := r.accept(it, d); err != nil {
				return err
			}
		}
	case Revise:
		ev = EvRevise
		it.Feedback = "A human reviewer asked for changes:\n\n" + d.Reason
	case Reject:
		ev = EvReject
	case Review:
		if checkpoint != "result" {
			return errors.New("only a result can be sent to the final reviewer")
		}
		if ReadReview(it, it.Round) != nil {
			return fmt.Errorf("round %d already has a final review", it.Round)
		}
		ev = EvReview
	default:
		return fmt.Errorf("unknown decision %q", decision)
	}
	if err := r.fire(it, ev, ""); err != nil {
		return err
	}
	r.log(it, fmt.Sprintf("%s review: %s", checkpoint, decision))
	err := it.Decide(d)
	r.changed(it)
	return err
}

// retry runs the failed step again: the same state, the same round.
func (r *Runner) retry(it *item.Item, reason string) error {
	if reason != "" {
		it.Feedback = "A human retried after a failure and said:\n\n" + reason
	}
	if err := r.fire(it, EvRetry, reason); err != nil {
		return err
	}
	r.log(it, fmt.Sprintf("retrying %s (round %d)", it.State, it.Round))
	err := it.Decide(item.Decision{Checkpoint: "failure", Round: it.Round, Decision: Revise, Reason: reason})
	r.changed(it)
	return err
}

// --- stages ---------------------------------------------------------------

func (r *Runner) specify(ctx context.Context, it *item.Item) error {
	if err := r.ensureWorktree(it); err != nil {
		return err
	}
	// A spec run that wrote its spec and then failed (a usage limit, a
	// lost connection) need not run again: check what it wrote and show
	// it. Feedback, a human's or legion's, still sends it back.
	if it.Feedback == "" && exists(filepath.Join(it.SpecDir(), "SPEC.md")) {
		if last := lastRun(it, "spec"); last != nil && last.Outcome != "ok" {
			r.log(it, "the last spec run failed after writing a spec; checking that spec instead of running again")
			return r.finishSpec(it)
		}
	}
	brief, err := r.scout(ctx, it)
	if err != nil {
		return err
	}
	a, model, err := r.agent(it, "spec")
	if err != nil {
		return err
	}
	prompt := fmt.Sprintf(`Request:

%s

The repository is checked out read-only at %s (it is a fresh checkout of %s at %s).
Your working directory is the spec directory: write SPEC.md here.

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
		Readable: []string{it.Worktree(), r.gitDir(it.Repo)},
		Prompt:   prompt,
		LogPath:  filepath.Join(it.LogDir(), fmt.Sprintf("spec-%d.md", n)),
	})
	if err != nil {
		return err
	}
	_ = os.WriteFile(filepath.Join(it.SpecDir(), "summary.md"), []byte(res.Text), 0o644)
	it.Feedback = ""
	it.SpecAttempts++
	return r.finishSpec(it)
}

// finishSpec checks that the spec run wrote a spec, and hands it to the
// check writer.
func (r *Runner) finishSpec(it *item.Item) error {
	if !exists(filepath.Join(it.SpecDir(), "SPEC.md")) {
		if specAttemptsLeft(r, it) {
			r.log(it, "spec sent back: there is no SPEC.md")
			it.Feedback = "You finished without writing SPEC.md. Write it."
			return r.fire(it, EvSpecInvalid, "") // still new: the next step re-runs the spec agent
		}
		return errors.New("the spec agent wrote no SPEC.md")
	}
	r.log(it, "spec written; the check writer is next")
	return r.fire(it, EvSpecReady, "")
}

// scout briefs the spec agent, once per item: revisions reuse the brief.
func (r *Runner) scout(ctx context.Context, it *item.Item) (string, error) {
	path := filepath.Join(it.SpecDir(), "brief.md")
	if b, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(b)) > 0 {
		return string(b), nil
	}
	a, model, err := r.agent(it, "scout")
	if err != nil {
		return "", err
	}
	r.log(it, "scout started ("+model+")")
	res, err := r.runAgent(ctx, it, agentrun.Spec{
		Agent: a, Model: model, Round: 1,
		Cwd:      it.Worktree(),
		Readable: []string{r.gitDir(it.Repo)},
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
	if _, err := checks.InstallScript(it.ChecksDir(), it.Worktree()); err != nil {
		return err
	}
	a, model, err := r.agent(it, "builder")
	if err != nil {
		return err
	}
	round := it.Round
	prompt := builderPrompt(it, round)
	r.log(it, fmt.Sprintf("builder round %d started (%s)", round, model))
	res, err := r.runAgent(ctx, it, agentrun.Spec{
		Agent: a, Model: model, Round: round,
		Cwd:      it.Worktree(),
		Readable: append([]string{it.SpecDir(), r.gitDir(it.Repo)}, r.linkTargets(it)...),
		Prompt:   prompt,
		LogPath:  logPath(it, "builder", round),
	})
	if err != nil {
		return err
	}
	// Its report stays in logs/, which the verifier and reviewer never see.
	_ = os.WriteFile(filepath.Join(it.LogDir(), fmt.Sprintf("builder-%d-report.md", round)), []byte(res.Text), 0o644)
	it.Feedback = ""
	return r.fire(it, EvBuilt, "")
}

func builderPrompt(it *item.Item, round int) string {
	prompt := fmt.Sprintf(`Implement the spec at %s.

Acceptance checks: run `+"`bash %s`"+` from the repository root (your working directory).
The checks' test files and that script are already in place; do not change them.
A scout's notes on the relevant code are in %s.`,
		filepath.Join(it.SpecDir(), "SPEC.md"), checks.Script, filepath.Join(it.SpecDir(), "brief.md"))
	if round > 1 {
		prompt += "\n\nThis is round " + fmt.Sprint(round) + ". The worktree holds the previous round's work; continue from it."
	}
	// A verdict that found the checks defective went to their writer, but
	// it may also have found faults in the build, which only a builder can
	// fix; nothing else would tell this round about them.
	if v := ReadVerdict(it, round-1); round > 1 && v != nil && v.ChecksDefective && len(v.Findings) > 0 {
		prompt += fmt.Sprintf("\n\nThe verifier of round %d found the checks themselves defective, and they have been rewritten since. Its findings follow: those about the checks are dealt with, but any about your work still apply. Fix those.\n\nVerifier: %s\n%s",
			round-1, v.Summary, findings(*v))
	}
	if it.Feedback != "" {
		prompt += "\n\n" + it.Feedback
	}
	return prompt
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
	// ChecksDefective is the verifier saying the acceptance checks
	// themselves are broken, so the spec, not the build, must change.
	ChecksDefective bool `json:"checksDefective,omitempty"`
	// Questions are the final reviewer's, for the human.
	Questions []string `json:"questions,omitempty"`
}

func (r *Runner) verify(ctx context.Context, it *item.Item) error {
	round := it.Round
	label := fmt.Sprintf("round-%d", round)
	if err := r.runChecks(ctx, it, label, it.Worktree()); err != nil {
		return err
	}
	chk := *it.Latest("")
	gate, err := r.runGate(ctx, it, label)
	if err != nil {
		return err
	}

	diff, err := r.diff(it)
	if err != nil {
		return err
	}
	diffPath := filepath.Join(it.ReviewDir(), fmt.Sprintf("diff-%d.patch", round))
	if err := os.WriteFile(diffPath, diff, 0o644); err != nil {
		return err
	}

	a, model, err := r.agent(it, "verifier")
	if err != nil {
		return err
	}
	prompt := fmt.Sprintf(`Spec: %s
Diff against the base commit: %s
Acceptance checks %s; output: %s`,
		filepath.Join(it.SpecDir(), "SPEC.md"), diffPath, status(&chk), it.Path(chk.Output))
	if gate != nil {
		prompt += fmt.Sprintf("\nThe repository's own quality gate (%s) %s; output: %s", r.Settings(it).Gate, status(gate), it.Path(gate.Output))
	}
	if len(chk.Tampered) > 0 {
		prompt += "\n\nThe builder changed or deleted these check files (legion restored them): " + strings.Join(chk.Tampered, ", ")
	}
	r.log(it, fmt.Sprintf("verifier round %d started (%s)", round, model))
	res, err := r.runAgent(ctx, it, agentrun.Spec{
		Agent: a, Model: model, Round: round,
		Answer:   verdictAnswer(false),
		Cwd:      it.Worktree(),
		Readable: append([]string{it.SpecDir(), it.ReviewDir(), r.gitDir(it.Repo)}, r.linkTargets(it)...),
		Prompt:   prompt,
		LogPath:  logPath(it, "verifier", round),
	})
	if err != nil {
		return err
	}
	v := saveVerdict(it, "verdict", round, res.Answer, "verifier")

	gatePass := gate == nil || gate.Passed
	r.log(it, fmt.Sprintf("round %d: checks %s, gate %s, verifier %s", round, passFail(chk.Passed), map[bool]string{true: passFail(gatePass), false: "none"}[gate != nil], v.Verdict))

	// Broken checks are their writer's to fix; more builder rounds cannot
	// help.
	if v.ChecksDefective {
		if checkAttemptsLeft(r, it) {
			r.log(it, "the verifier found the checks defective; back to the check writer")
			it.Feedback = fmt.Sprintf("While verifying build round %d, the verifier found your checks themselves defective. Fix them. The builder's work from that round is at %s, read-only, if you need to see how your checks met it; your working directory is still the unbuilt code.\n\nVerifier: %s\n%s", round, it.Worktree(), v.Summary, findings(v))
		} else {
			r.log(it, "the verifier found the checks defective, and the check writer's attempts are used up; result ready for review")
		}
		return r.fire(it, EvChecksDefective, "")
	}

	if chk.Passed && len(chk.Tampered) == 0 && gatePass && v.Verdict == "pass" {
		if !finalReview(r, it) {
			r.log(it, "result ready for review")
		}
		return r.fire(it, EvVerifyPassed, "")
	}
	if !roundsLeft(r, it) {
		r.log(it, "rounds used up; result ready for review")
		return r.fire(it, EvVerifyFailed, "")
	}
	// Another round, automatically: the human is asked only once the work
	// passes or the rounds run out.
	var fb strings.Builder
	fmt.Fprintf(&fb, "The previous round did not pass verification.\n\nAcceptance checks: %s (output: %s)\n", status(&chk), it.Path(chk.Output))
	if gate != nil {
		fmt.Fprintf(&fb, "Quality gate (%s): %s (output: %s)\n", r.Settings(it).Gate, status(gate), it.Path(gate.Output))
	}
	if len(chk.Tampered) > 0 {
		fmt.Fprintf(&fb, "You changed check files, which is not allowed: %s\n", strings.Join(chk.Tampered, ", "))
	}
	fmt.Fprintf(&fb, "\nVerifier: %s\n%s", v.Summary, findings(v))
	it.Feedback = fb.String()
	return r.fire(it, EvVerifyFailed, "")
}

// review is the strong model's final pass, once everything else passed: it
// judges the work against the original request, not just the spec.
func (r *Runner) review(ctx context.Context, it *item.Item) error {
	round := it.Round
	a, model, err := r.agent(it, "reviewer")
	if err != nil {
		return err
	}
	spec, _ := os.ReadFile(filepath.Join(it.SpecDir(), "SPEC.md"))
	diffPath := filepath.Join(it.ReviewDir(), fmt.Sprintf("diff-%d.patch", round))
	diff, _ := os.ReadFile(diffPath)
	diffText := string(diff)
	const maxInline = 60_000
	if len(diffText) > maxInline {
		diffText = diffText[:maxInline] + fmt.Sprintf("\n[… cut at %d bytes; the whole diff is at %s]\n", maxInline, diffPath)
	}
	prompt := fmt.Sprintf("The human's original request:\n\n%s\n\n---\n\nThe approved spec:\n\n%s\n\n---\n\n%s\n\nThe diff against the base commit:\n\n```diff\n%s\n```",
		it.Request, spec, r.reviewStatus(it, round), diffText)
	r.log(it, fmt.Sprintf("final review of round %d started (%s)", round, model))
	res, err := r.runAgent(ctx, it, agentrun.Spec{
		Agent: a, Model: model, Round: round,
		Answer:   verdictAnswer(true),
		Cwd:      it.Worktree(),
		Readable: []string{it.SpecDir(), it.ReviewDir(), r.gitDir(it.Repo)},
		Prompt:   prompt,
		LogPath:  logPath(it, "reviewer", round),
	})
	if err != nil {
		return err
	}
	v := saveVerdict(it, "review", round, res.Answer, "reviewer")
	r.log(it, fmt.Sprintf("final review of round %d: %s", round, v.Verdict))
	if v.Verdict == "pass" {
		r.log(it, "result ready for review")
		return r.fire(it, EvReviewPassed, "")
	}
	if buildAgain(r, it) {
		it.Feedback = fmt.Sprintf("The work passed its checks, but the final reviewer, who compared it with the human's original request, did not accept it.\n\nReviewer: %s\n%s", v.Summary, findings(v))
	} else if reviewAsked(it) != nil {
		r.log(it, "result ready for review")
	} else {
		r.log(it, "rounds used up; result ready for review")
	}
	return r.fire(it, EvReviewFailed, "")
}

// reviewStatus tells the final reviewer where the round stands. A review
// the human asked for comes on work that has not passed: the reviewer gets
// what failed, what the verifier found, and the human's reasoning for
// accepting it anyway.
func (r *Runner) reviewStatus(it *item.Item, round int) string {
	v := ReadVerdict(it, round)
	asked := reviewAsked(it)
	if asked == nil {
		var said string
		if v != nil {
			said = v.Summary
		}
		return "The acceptance checks and the repository's quality gate pass. The verifier said: " + said
	}
	var b strings.Builder
	_, problems := r.Readiness(it)
	var failing []string
	for _, p := range problems {
		if p != "no final review" {
			failing = append(failing, p)
		}
	}
	if len(failing) == 0 {
		failing = []string{"nothing legion checks"}
	}
	fmt.Fprintf(&b, "This round has not passed everything: %s. The human is weighing accepting it anyway and asked for your review first. Judge whether the work meets the original request despite that. Weigh the human's reasoning, and say plainly where it is wrong.\n\n", strings.Join(failing, "; "))
	if v != nil {
		fmt.Fprintf(&b, "The verifier said: %s\n%s\n", v.Summary, findings(*v))
	}
	if asked.Reason != "" {
		fmt.Fprintf(&b, "The human's reasoning:\n\n%s", asked.Reason)
	} else {
		b.WriteString("The human gave no reasoning.")
	}
	return b.String()
}

// Readiness reports whether the latest round passed everything legion
// checks, and if not, what did not.
func (r *Runner) Readiness(it *item.Item) (ok bool, problems []string) {
	round := it.Round
	if c := it.Latest(""); c == nil || !c.Passed {
		problems = append(problems, "acceptance checks fail")
	} else if len(c.Tampered) > 0 {
		problems = append(problems, "the builder changed check files")
	}
	if r.Settings(it).Gate != "" {
		if g := it.Latest("gate"); g == nil || !g.Passed {
			problems = append(problems, "the quality gate fails")
		}
	}
	if v := ReadVerdict(it, round); v == nil || v.Verdict != "pass" {
		problems = append(problems, "the verifier did not pass it")
	}
	if r.Cfg.FinalReview {
		if v := ReadReview(it, round); v == nil {
			problems = append(problems, "no final review")
		} else if v.Verdict != "pass" {
			problems = append(problems, "the final reviewer did not pass it")
		}
	}
	return len(problems) == 0, problems
}

func (r *Runner) accept(it *item.Item, d item.Decision) error {
	if err := r.stage(it); err != nil {
		return err
	}
	msg := r.commitMessage(it, d)
	if out, err := git(it.Worktree(), "commit", "-q", "--allow-empty", "-m", msg); err != nil {
		return fmt.Errorf("commit: %v: %s", err, out)
	}
	return nil
}

var commitLine = regexp.MustCompile(`(?m)^\s*\**Commit:?\**:?\s*(.+?)\s*$`)

// commitMessage takes its subject from the builder's report ("Commit: …"),
// else the spec's goal, and its body from the goal.
func (r *Runner) commitMessage(it *item.Item, d item.Decision) string {
	goal := specGoal(filepath.Join(it.SpecDir(), "SPEC.md"))
	var subject string
	if b, err := os.ReadFile(filepath.Join(it.LogDir(), fmt.Sprintf("builder-%d-report.md", it.Round))); err == nil {
		if m := commitLine.FindAllStringSubmatch(string(b), -1); len(m) > 0 {
			subject = strings.Trim(m[len(m)-1][1], "`*\"' ")
		}
	}
	if subject == "" {
		subject, _, _ = strings.Cut(goal, ". ")
	}
	if subject == "" {
		subject = it.Request
	}
	var b strings.Builder
	b.WriteString(clip(strings.TrimSuffix(strings.TrimSpace(subject), "."), 72))
	if goal != "" {
		b.WriteString("\n\n" + wrap(goal, 72))
	}
	if d.Override {
		b.WriteString("\n\n" + wrap("Accepted although it had not passed everything: "+d.Reason, 72))
	}
	b.WriteString("\n\nlegion item " + it.ID)
	return b.String()
}

// --- helpers --------------------------------------------------------------

// agent resolves name for it's project with the agent settings as they
// are now: edits on the agents screens apply from the next run.
func (r *Runner) agent(it *item.Item, name string) (registry.Agent, string, error) {
	setup, err := registry.Load(r.Cfg, r.Store, r.projectOf(it))
	if err != nil {
		return registry.Agent{}, "", err
	}
	a, err := setup.Get(name)
	if err != nil {
		return a, "", err
	}
	model, err := setup.Model(a)
	return a, model, err
}

// projectOf is it's project id: recorded, or for items from before
// projects, the project of its repository; "" for none.
func (r *Runner) projectOf(it *item.Item) string {
	if it.Project != "" {
		return it.Project
	}
	if p := project.ForRepo(r.Store, it.Repo); p != nil {
		return p.ID
	}
	return ""
}

func (r *Runner) runAgent(ctx context.Context, it *item.Item, s agentrun.Spec) (agentrun.Result, error) {
	s.Progress = lineWriter(func(line string) { r.log(it, line) })
	s.OnUpdate = func(run item.Run) { r.setCurrent(it, run) }
	s.Provider, s.Home = r.provider, r.malachiHome
	defer r.clearCurrent(it)
	// For replies the gateway does not price itself.
	s.Price = func(u agent.Usage) (float64, bool) { return r.Cfg.Cost(s.Model, u) }
	// The run records its role prompt by hash; keep the text it names.
	if h := registry.RoleHash(s.Agent.Role); h != "" {
		if err := r.Store.PutRole(h, s.Agent.Role); err != nil {
			return agentrun.Result{}, err
		}
	}
	res, err := agentrun.Run(ctx, s)
	it.Runs = append(it.Runs, res.Run)
	if res.Run.Session == "" {
		// The session never opened; there is nothing to report.
	} else if res.Run.CostKnown {
		r.log(it, fmt.Sprintf("%s finished: %d turns, %d tokens, $%.3f", s.Agent.Name, res.Run.Turns, res.Run.Usage.TotalTokens, res.Run.Cost))
	} else {
		r.log(it, fmt.Sprintf("%s finished: %d turns, %d tokens, at least $%.3f (some replies had no price: %s reported none and config.json has none)", s.Agent.Name, res.Run.Turns, res.Run.Usage.TotalTokens, res.Run.Cost, s.Model))
	}
	if serr := it.Save(); err == nil {
		err = serr
	}
	r.changed(it)
	return res, err
}

// runChecks runs the spec's checks in dir: the item's worktree, or for the
// baseline the check writer's clean checkout.
func (r *Runner) runChecks(ctx context.Context, it *item.Item, label, dir string) error {
	r.log(it, "running checks ("+label+")")
	r.setCurrent(it, item.Run{Agent: "checks", Round: it.Round, Started: time.Now()})
	defer r.clearCurrent(it)
	res, err := checks.Run(ctx, it.ChecksDir(), dir, append([]string{r.gitDir(it.Repo)}, r.linkTargets(it)...), r.timeout())
	if err != nil {
		return fmt.Errorf("checks: %w", err)
	}
	if label == "baseline" {
		// Before any build the test files are simply not there yet.
		res.Tampered = nil
	}
	out := filepath.Join("review", "checks-"+label+".txt")
	if err := os.WriteFile(it.Path(out), res.Output, 0o644); err != nil {
		return err
	}
	it.Checks = append(it.Checks, item.Checks{Label: label, At: time.Now(), ExitCode: res.ExitCode, Passed: res.Passed(), Output: out, Tampered: res.Tampered})
	r.log(it, fmt.Sprintf("checks (%s): exit %d", label, res.ExitCode))
	return it.Save()
}

// Settings are how work on it is checked: its project's settings, read
// fresh each time, else config.json's for its repository.
func (r *Runner) Settings(it *item.Item) config.Repo {
	if it.Project != "" {
		if p, err := project.Load(r.Store, it.Project); err == nil {
			return p.Settings()
		}
	} else if p := project.ForRepo(r.Store, it.Repo); p != nil {
		return p.Settings()
	}
	return r.Cfg.Repo(it.Repo)
}

// runGate runs the repository's quality gate, if it has one.
func (r *Runner) runGate(ctx context.Context, it *item.Item, label string) (*item.Checks, error) {
	gate := r.Settings(it).Gate
	if gate == "" {
		return nil, nil
	}
	return r.runCommand(ctx, it, it.Worktree(), "gate", label, gate, "bash", "-c", gate)
}

// runCommand runs a command of legion's own in dir (the worktree, or the
// check writer's checkout), sandboxed, and records it; command is how the
// record shows it.
func (r *Runner) runCommand(ctx context.Context, it *item.Item, dir, kind, label, command, name string, args ...string) (*item.Checks, error) {
	r.log(it, fmt.Sprintf("running %s (%s)", kind, label))
	r.setCurrent(it, item.Run{Agent: kind, Round: it.Round, Started: time.Now()})
	defer r.clearCurrent(it)
	code, output, err := checks.Exec(ctx, dir, append([]string{r.gitDir(it.Repo)}, r.linkTargets(it)...), r.timeout(), name, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", kind, err)
	}
	out := filepath.Join("review", kind+"-"+label+".txt")
	if err := os.WriteFile(it.Path(out), output, 0o644); err != nil {
		return nil, err
	}
	it.Checks = append(it.Checks, item.Checks{Kind: kind, Label: label, Command: command, At: time.Now(), ExitCode: code, Passed: code == 0, Output: out})
	r.log(it, fmt.Sprintf("%s (%s): exit %d", kind, label, code))
	return &it.Checks[len(it.Checks)-1], it.Save()
}

func (r *Runner) timeout() time.Duration {
	return time.Duration(r.Cfg.CheckTimeoutSeconds) * time.Second
}

// linkTargets are the main checkout's directories linked into worktrees.
func (r *Runner) linkTargets(it *item.Item) []string {
	var out []string
	for _, l := range r.Settings(it).Links {
		if p := filepath.Join(it.Repo, l); exists(p) {
			out = append(out, p)
		}
	}
	return out
}

// stage adds the worktree's changes to the index, never the linked
// directories.
func (r *Runner) stage(it *item.Item) error {
	if err := checkGitLink(it); err != nil {
		return err
	}
	// check.sh is installed for running, never committed.
	args := []string{"add", "-A", "--", ".", ":(exclude)" + filepath.Dir(checks.Script)}
	for _, l := range r.Settings(it).Links {
		args = append(args, ":(exclude)"+filepath.ToSlash(l))
	}
	if out, err := git(it.Worktree(), args...); err != nil {
		return fmt.Errorf("git add: %v: %s", err, out)
	}
	return nil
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
	if err := r.link(it, it.Worktree()); err != nil {
		return err
	}
	return it.Save()
}

// link links the main checkout's linked directories into the worktree wt.
func (r *Runner) link(it *item.Item, wt string) error {
	for _, l := range r.Settings(it).Links {
		src, dst := filepath.Join(it.Repo, l), filepath.Join(wt, l)
		if !exists(src) || exists(dst) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.Symlink(src, dst); err != nil {
			return err
		}
	}
	return nil
}

// checkGitLink refuses a worktree whose .git is no longer the link git
// wrote: an agent could replace it with a repository of its own choosing,
// config and all, for legion's git commands to obey.
func checkGitLink(it *item.Item) error { return gitLinkOK(it.Worktree(), it.Repo) }

// gitLinkOK checks that the worktree wt's .git is still a link into repo's
// worktrees.
func gitLinkOK(wt, repo string) error {
	b, err := os.ReadFile(filepath.Join(wt, ".git"))
	if err != nil {
		return fmt.Errorf("worktree .git: %w", err)
	}
	want := "gitdir: " + filepath.Join(repo, ".git", "worktrees") + string(filepath.Separator)
	if !strings.HasPrefix(strings.TrimSpace(string(b)), want) {
		return errors.New("the worktree's .git link was changed; refusing to run git in it")
	}
	return nil
}

// diff is the worktree's changes since the base, new files included.
func (r *Runner) diff(it *item.Item) ([]byte, error) {
	if err := r.stage(it); err != nil {
		return nil, err
	}
	out, err := git(it.Worktree(), "diff", "--cached", it.Base)
	return []byte(out), err
}

// gitDir is the main repository's .git, which the worktree's git commands
// read (and which agents may only read).
// gitDir is the repository's git directory, which sandboxed runs may read.
func (r *Runner) gitDir(repo string) string { return filepath.Join(repo, ".git") }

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

// verdictAnswer is the schema the verifier (review false) or the final
// reviewer (review true) answers in, through malachi's answer tool: a
// Verdict, with checksDefective for the verifier and questions for the
// reviewer.
func verdictAnswer(review bool) *coding.AnswerSpec {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	props := map[string]any{
		"verdict": map[string]any{"type": "string", "enum": []any{"pass", "fail"}},
		"summary": str("One or two sentences."),
		"findings": map[string]any{"type": "array", "items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"severity":  map[string]any{"type": "string", "enum": []any{"blocking", "minor"}},
				"criterion": str("The spec's acceptance criterion it concerns, if any."),
				"file":      str("The file it is in, if any."),
				"detail":    str("What is wrong and what would fix it."),
			},
			"required":             []any{"severity", "detail"},
			"additionalProperties": false,
		}},
	}
	desc := "Your verdict on this round's work. Call it once, last."
	if review {
		props["questions"] = map[string]any{"type": "array", "items": str("A decision the human should make on purpose, answerable in a sentence.")}
		desc = "Your final review. Call it once, last."
	} else {
		props["checksDefective"] = map[string]any{"type": "boolean", "description": "The acceptance checks themselves are broken, so the spec must change."}
	}
	return &coding.AnswerSpec{Description: desc, Schema: map[string]any{
		"type":                 "object",
		"properties":           props,
		"required":             []any{"verdict", "summary", "findings"},
		"additionalProperties": false,
	}}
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

// clip shortens s to n runes at a word boundary.
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n])
		if i := strings.LastIndex(s, " "); i > n/2 {
			s = s[:i]
		}
	}
	return s
}

// wrap fills s into lines of at most n columns.
func wrap(s string, n int) string {
	var b strings.Builder
	col := 0
	for _, w := range strings.Fields(s) {
		if col > 0 && col+1+len([]rune(w)) > n {
			b.WriteByte('\n')
			col = 0
		} else if col > 0 {
			b.WriteByte(' ')
			col++
		}
		b.WriteString(w)
		col += len([]rune(w))
	}
	return b.String()
}

// specGoal is the text of SPEC.md's Goal section, on one line.
func specGoal(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var goal []string
	in := false
	for _, l := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(l)
		h := strings.ToLower(strings.Trim(t, "#*: "))
		switch {
		case strings.HasPrefix(t, "#") && h == "goal":
			in = true
		case strings.HasPrefix(t, "#") && in:
			return strings.Join(goal, " ")
		case strings.HasPrefix(strings.ToLower(t), "**goal**"):
			in = true
			goal = append(goal, strings.TrimSpace(strings.TrimLeft(t[len("**goal**"):], ": ")))
		case in && t != "":
			goal = append(goal, t)
		}
	}
	return strings.TrimSpace(strings.Join(goal, " "))
}

func status(c *item.Checks) string {
	if c.Passed {
		return "PASSED"
	}
	return fmt.Sprintf("FAILED (exit %d)", c.ExitCode)
}

func passFail(ok bool) string { return map[bool]string{true: "pass", false: "fail"}[ok] }

func tail(path string, n int) string {
	b, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func findings(v Verdict) string {
	var b strings.Builder
	for _, f := range v.Findings {
		fmt.Fprintf(&b, "- [%s] %s %s: %s\n", f.Severity, f.Criterion, f.File, f.Detail)
	}
	for _, q := range v.Questions {
		fmt.Fprintf(&b, "- question: %s\n", q)
	}
	return b.String()
}

// saveVerdict reads an agent's answer and saves it as <name>-<round>.json.
// No answer counts as a fail.
func saveVerdict(it *item.Item, name string, round int, answer json.RawMessage, who string) Verdict {
	var v Verdict
	switch {
	case answer == nil:
		v = Verdict{Verdict: "fail", Summary: "The " + who + " gave no verdict."}
	case json.Unmarshal(answer, &v) != nil:
		v = Verdict{Verdict: "fail", Summary: "The " + who + "'s verdict was unreadable."}
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	_ = os.WriteFile(filepath.Join(it.ReviewDir(), fmt.Sprintf("%s-%d.json", name, round)), b, 0o644)
	return v
}

type lineWriter func(string)

func (w lineWriter) Write(p []byte) (int, error) {
	for _, l := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		w(strings.TrimSpace(l))
	}
	return len(p), nil
}

// ReadVerdict returns the verifier's verdict for round, or nil.
func ReadVerdict(it *item.Item, round int) *Verdict { return readVerdict(it, "verdict", round) }

// ReadReview returns the final reviewer's verdict for round, or nil.
func ReadReview(it *item.Item, round int) *Verdict { return readVerdict(it, "review", round) }

func readVerdict(it *item.Item, name string, round int) *Verdict {
	b, err := os.ReadFile(filepath.Join(it.ReviewDir(), fmt.Sprintf("%s-%d.json", name, round)))
	if err != nil {
		return nil
	}
	var v Verdict
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	return &v
}

// specApproved reports whether a human approved the spec as it stands:
// the latest decision on it is an approval.
func specApproved(it *item.Item) bool {
	for i := len(it.Decisions) - 1; i >= 0; i-- {
		if it.Decisions[i].Checkpoint == "spec" {
			return it.Decisions[i].Decision == Approve
		}
	}
	return false
}

// lastRun is agent's latest run, or nil.
func lastRun(it *item.Item, agent string) *item.Run {
	for i := len(it.Runs) - 1; i >= 0; i-- {
		if it.Runs[i].Agent == agent {
			return &it.Runs[i]
		}
	}
	return nil
}

// logPath is the transcript file for agent's run in round: name-N.md, or
// name-N-try2.md and on for a retried run, so no attempt's log is lost.
func logPath(it *item.Item, agent string, round int) string {
	p := filepath.Join(it.LogDir(), fmt.Sprintf("%s-%d.md", agent, round))
	for n := 2; exists(p); n++ {
		p = filepath.Join(it.LogDir(), fmt.Sprintf("%s-%d-try%d.md", agent, round, n))
	}
	return p
}
