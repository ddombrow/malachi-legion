package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ddombrow/malachi/coding"

	"github.com/ddombrow/malachi-legion/internal/agentrun"
	"github.com/ddombrow/malachi-legion/internal/checks"
	"github.com/ddombrow/malachi-legion/internal/item"
)

// The check writer turns the spec's acceptance criteria into tests. It works
// in a checkout of its own, of the base commit, and runs what it writes
// there, sandboxed, so tests that fail for the wrong reason (a fixture the
// code rejects, an API called wrongly) are its to find, not the builder's.
// legion keeps the new files it leaves: test files at their repository
// paths, and checkScript.

// checkScript is where the check writer leaves check.sh in its checkout,
// and where every worktree runs it from.
const checkScript = checks.Script

// checkout is the check writer's checkout of the base commit, under the
// item's directory; it lasts one run of the step.
func checkout(it *item.Item) string { return filepath.Join(it.Dir(), "checkwt") }

func (r *Runner) writeChecks(ctx context.Context, it *item.Item) error {
	if err := r.ensureWorktree(it); err != nil {
		return err
	}
	dir, err := r.newCheckout(it)
	if err != nil {
		return err
	}
	defer r.dropCheckout(it, dir)

	a, model, err := r.agent(it, "checker")
	if err != nil {
		return err
	}
	n := countRuns(it, "checker") + 1
	readable := append([]string{it.SpecDir(), r.gitDir(it.Repo)}, r.linkTargets(it)...)
	if it.Round > 0 {
		readable = append(readable, it.Worktree()) // the build the checks met
	}
	r.log(it, "check writer started ("+model+")")
	res, err := r.runAgent(ctx, it, agentrun.Spec{
		Agent: a, Model: model, Round: n,
		Answer:   checkerAnswer(),
		Cwd:      dir,
		Readable: readable,
		Prompt:   r.checkerPrompt(it, dir),
		LogPath:  filepath.Join(it.LogDir(), fmt.Sprintf("checker-%d.md", n)),
	})
	if err != nil {
		return err
	}
	it.Feedback = ""
	if err := writeChecksReport(it, res.Answer); err != nil {
		return err
	}

	problems, err := r.collectChecks(ctx, it, dir, n)
	if err != nil {
		return err
	}
	if exists(filepath.Join(it.ChecksDir(), "check.sh")) {
		// The baseline: the checks against the code before any build.
		if err := r.runChecks(ctx, it, "baseline", dir); err != nil {
			return err
		}
		problems = append(problems, baselineProblems(ReadBaseline(it))...)
	}
	if len(problems) > 0 {
		list := strings.Join(problems, "\n")
		if checkAttemptsLeft(r, it) {
			r.log(it, "checks sent back to their writer")
			it.SpecProblem = ""
			it.Feedback = "Before showing your checks to the human, legion checked them and found problems. Fix them:\n\n" + list
		} else {
			r.log(it, "checks still invalid after the check writer's attempts; showing them anyway")
			it.SpecProblem = list
		}
		return r.fire(it, EvChecksInvalid, "")
	}
	it.SpecProblem = ""
	r.log(it, "spec ready for review")
	return r.fire(it, EvChecksReady, "")
}

func (r *Runner) checkerPrompt(it *item.Item, dir string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `Request:

%s

The spec is at %s; a scout's notes on the relevant code are at %s.

Your working directory is a clean checkout of %s at %s. Write the checks here: test files at their paths in the repository, and %s. Run them with `+"`bash %s`"+` from here.`,
		it.Request, filepath.Join(it.SpecDir(), "SPEC.md"), filepath.Join(it.SpecDir(), "brief.md"),
		it.Repo, short(it.Base), checkScript, checkScript)
	if len(checks.Files(it.ChecksDir())) > 0 || exists(filepath.Join(it.ChecksDir(), "check.sh")) {
		b.WriteString("\n\nChecks written for this item before are already in place here; revise them to fit the spec as it is now.")
	}
	var notes []string
	for _, d := range it.Decisions {
		if d.Checkpoint == "spec" && d.Decision == Revise && d.Reason != "" {
			notes = append(notes, "- "+d.Reason)
		}
	}
	if len(notes) > 0 {
		b.WriteString("\n\nThe human's notes on earlier versions of the spec and its checks (the spec has been revised for them):\n\n" + strings.Join(notes, "\n"))
	}
	if it.Feedback != "" {
		b.WriteString("\n\n" + it.Feedback)
	}
	return b.String()
}

// newCheckout makes the check writer's checkout: the base commit, the linked
// directories, and the item's checks so far, for the writer to revise.
func (r *Runner) newCheckout(it *item.Item) (string, error) {
	dir := checkout(it)
	r.dropCheckout(it, dir) // left by a run that was interrupted
	if out, err := git(it.Repo, "worktree", "add", "-q", "--detach", dir, it.Base); err != nil {
		return "", fmt.Errorf("check writer's checkout: %v: %s", err, out)
	}
	if err := r.link(it, dir); err != nil {
		return "", err
	}
	if _, err := checks.Install(it.ChecksDir(), dir); err != nil {
		return "", err
	}
	if exists(filepath.Join(it.ChecksDir(), "check.sh")) {
		if _, err := checks.InstallScript(it.ChecksDir(), dir); err != nil {
			return "", err
		}
	}
	return dir, nil
}

func (r *Runner) dropCheckout(it *item.Item, dir string) {
	_, _ = git(it.Repo, "worktree", "remove", "--force", dir)
	_, _ = git(it.Repo, "worktree", "prune")
	_ = os.RemoveAll(dir)
}

// collectChecks makes the new files the check writer left in dir the spec's
// checks, in place of the ones before, and returns what is wrong with them.
// Check files it dropped leave the build's worktree too.
func (r *Runner) collectChecks(ctx context.Context, it *item.Item, dir string, n int) ([]string, error) {
	if err := gitLinkOK(dir, it.Repo); err != nil {
		return nil, err
	}
	out, err := git(dir, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames")
	if err != nil {
		return nil, fmt.Errorf("git status: %v: %s", err, out)
	}
	var problems, files, changed []string
	script := false
	for _, e := range strings.Split(out, "\x00") {
		if len(e) < 4 {
			continue
		}
		code, path := e[:2], e[3:]
		switch {
		case r.linked(it, path):
		case code != "??":
			changed = append(changed, path)
		case path == checkScript:
			script = true
		case strings.HasPrefix(path, ".checks/"):
			problems = append(problems, fmt.Sprintf("- %s: only %s belongs in .checks/; legion ignored this file.", path, checkScript))
		default:
			files = append(files, path)
		}
	}
	if len(changed) > 0 {
		problems = append(problems, "- You changed or deleted existing files, which checks may not do (legion discarded those changes): "+strings.Join(changed, ", "))
	}
	if !script {
		problems = append(problems, "- There is no "+checkScript+".")
	}

	// Replace the checks: read everything first, so a file legion refuses
	// leaves the old checks as they were.
	contents := map[string][]byte{}
	read := func(rel string) ([]byte, bool) {
		p := filepath.Join(dir, rel)
		// Only regular files: a link could point anywhere legion can read.
		if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
			problems = append(problems, fmt.Sprintf("- %s is not a regular file; legion ignored it.", rel))
			return nil, false
		}
		b, err := os.ReadFile(p)
		return b, err == nil
	}
	var kept []string
	for _, f := range files {
		if strings.Contains(strings.ToLower(f), "legion") {
			problems = append(problems, fmt.Sprintf("- %s is named after the factory. Name test files after what they test, as the project names its tests.", f))
		}
		if b, ok := read(f); ok {
			contents[f] = b
			kept = append(kept, f)
		}
	}
	var sh []byte
	if script {
		if b, ok := read(checkScript); ok {
			sh = b
		}
	}
	old := checks.Files(it.ChecksDir())
	if err := os.RemoveAll(it.ChecksDir()); err != nil {
		return nil, err
	}
	for _, f := range kept {
		dst := filepath.Join(it.ChecksDir(), "files", f)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dst, contents[f], 0o644); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(it.ChecksDir(), 0o755); err != nil {
		return nil, err
	}
	if sh != nil {
		if err := os.WriteFile(filepath.Join(it.ChecksDir(), "check.sh"), sh, 0o755); err != nil {
			return nil, err
		}
	}
	// The build's worktree gets the new checks now, so the next round does
	// not count the old copies there as the builder's tampering.
	for _, f := range old {
		if _, ok := contents[filepath.ToSlash(f)]; !ok {
			_ = os.Remove(filepath.Join(it.Worktree(), f))
		}
	}
	if exists(it.Worktree()) {
		if _, err := checks.Install(it.ChecksDir(), it.Worktree()); err != nil {
			return nil, err
		}
		if sh != nil {
			if _, err := checks.InstallScript(it.ChecksDir(), it.Worktree()); err != nil {
				return nil, err
			}
		}
	}
	r.log(it, fmt.Sprintf("checks: %d test file(s)%s", len(kept), map[bool]string{true: "", false: ", no check.sh"}[sh != nil]))

	if syn := r.Settings(it).Syntax; syn != "" && len(kept) > 0 {
		f := strings.Fields(syn)
		c, err := r.runCommand(ctx, it, dir, "syntax", fmt.Sprintf("checks-%d", n), syn+" "+strings.Join(kept, " "), f[0], append(f[1:], kept...)...)
		if err != nil {
			return nil, err
		}
		if !c.Passed {
			problems = append(problems, fmt.Sprintf("- The test files do not parse (`%s`):\n\n```\n%s\n```", syn, tail(it.Path(c.Output), 40)))
		}
	}
	return problems, nil
}

// linked reports whether path is one of the linked directories, or in one.
func (r *Runner) linked(it *item.Item, path string) bool {
	for _, l := range r.Settings(it).Links {
		l = filepath.ToSlash(filepath.Clean(l))
		if path == l || path == l+"/" || strings.HasPrefix(path, l+"/") {
			return true
		}
	}
	return false
}

// baselineProblems are what the baseline says is wrong with the checks:
// ones that already pass test nothing new, and ones that do not compile
// for reasons the work will not fix cannot pass at all.
func baselineProblems(b *Baseline) []string {
	switch {
	case b == nil:
	case b.Verdict == BaselinePasses:
		return []string{"- The checks already pass on the unbuilt code, so they test nothing the spec adds."}
	case b.Verdict == BaselineBroken:
		return []string{"- The checks do not compile, for reasons the spec's work will not fix:\n\n```\n" + strings.Join(b.Broken, "\n") + "\n```"}
	}
	return nil
}

// ChecksReport is the check writer's account of its checks.
type ChecksReport struct {
	Tests []struct {
		Criterion    string `json:"criterion"`
		Test         string `json:"test"`
		FailsBecause string `json:"failsBecause"`
	} `json:"tests"`
	Untested []struct {
		Criterion string `json:"criterion"`
		Why       string `json:"why"`
	} `json:"untested"`
	Questions []string `json:"questions"`
}

func checkerAnswer() *coding.AnswerSpec {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	obj := func(props map[string]any, required ...any) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	return &coding.AnswerSpec{
		Description: "Your account of the checks. Call it once, last.",
		Schema: obj(map[string]any{
			"tests": map[string]any{"type": "array", "items": obj(map[string]any{
				"criterion":    str("The spec's acceptance criterion, by number."),
				"test":         str("The test that covers it, e.g. internal/x/y_test.go TestZ."),
				"failsBecause": str("Why it fails on today's code: what the builder must add."),
			}, "criterion", "test", "failsBecause")},
			"untested": map[string]any{"type": "array", "items": obj(map[string]any{
				"criterion": str("A [checked] criterion you could not test."),
				"why":       str("Why not."),
			}, "criterion", "why")},
			"questions": map[string]any{"type": "array", "items": str("A decision the human should make, answerable in a sentence.")},
		}, "tests"),
	}
}

// writeChecksReport saves the check writer's answer as spec/checks.md, for
// the spec review.
func writeChecksReport(it *item.Item, answer json.RawMessage) error {
	path := filepath.Join(it.SpecDir(), "checks.md")
	if len(answer) == 0 {
		return os.WriteFile(path, []byte("The check writer gave no account of its checks.\n"), 0o644)
	}
	var rep ChecksReport
	if err := json.Unmarshal(answer, &rep); err != nil {
		return errors.Join(errors.New("the check writer's answer"), err)
	}
	var b strings.Builder
	b.WriteString("### What the checks test\n\n")
	for _, t := range rep.Tests {
		fmt.Fprintf(&b, "- **%s**: `%s`. Fails today: %s\n", t.Criterion, t.Test, t.FailsBecause)
	}
	if len(rep.Untested) > 0 {
		b.WriteString("\n### Not tested\n\n")
		for _, u := range rep.Untested {
			fmt.Fprintf(&b, "- **%s**: %s\n", u.Criterion, u.Why)
		}
	}
	if len(rep.Questions) > 0 {
		b.WriteString("\n### Questions\n\n")
		for _, q := range rep.Questions {
			fmt.Fprintf(&b, "- %s\n", q)
		}
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}
