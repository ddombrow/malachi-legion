package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ddombrow/malachi-legion/internal/checks"
	"github.com/ddombrow/malachi-legion/internal/project"
)

// syntaxFiles are the tracked source files each syntax command takes, by
// the command's name: its first word, or the module after "python3 -m". A
// command not listed here runs with no files appended: guessing would feed
// it files of the wrong kind.
var syntaxFiles = map[string]string{
	"gofmt":      ".go",
	"py_compile": ".py",
}

// Preflight checks a project's latest commit: it checks HEAD out into a
// throwaway worktree, runs the project's syntax check and gate there in the
// sandbox, as a build round would, and records the result on the project.
// A failed check is a result, not an error; an error means the preflight
// could not run, and the project's last result is left as it was.
func (r *Runner) Preflight(ctx context.Context, projectID string) (*project.Preflight, error) {
	return r.run(ctx, projectID, r.beginCheck(projectID))
}

// StartPreflight runs Preflight in the background and returns at once. The
// run is not tied to any request: a save returns before its check finishes,
// and the page shows "checking…" until the result is stored. Errors are
// dropped; the project keeps its last result.
func (r *Runner) StartPreflight(projectID string) {
	begun := r.beginCheck(projectID)
	r.preflightWG.Add(1)
	go func() {
		defer r.preflightWG.Done()
		_, _ = r.run(context.Background(), projectID, begun)
	}()
}

// run does one preflight whose check was begun by beginCheck, then marks
// it done and tells the pages to re-render.
func (r *Runner) run(ctx context.Context, projectID string, begun func()) (*project.Preflight, error) {
	pf, err := r.runPreflight(ctx, projectID)
	begun() // before notifying, so the pages do not still show "checking…"
	if r.Notify != nil {
		r.Notify(Event{Changed: true})
	}
	return pf, err
}

// WaitPreflights blocks until the background preflights started by
// StartPreflight have finished, so a process that exits after saving does
// not leave a worktree behind.
func (r *Runner) WaitPreflights() { r.preflightWG.Wait() }

// Checking reports whether a preflight of the project is running now.
func (r *Runner) Checking(projectID string) bool {
	r.preflightMu.Lock()
	defer r.preflightMu.Unlock()
	return r.checking[projectID] > 0
}

// beginCheck marks a preflight of the project as running; the returned
// func marks it done.
func (r *Runner) beginCheck(projectID string) func() {
	r.preflightMu.Lock()
	r.checking[projectID]++
	r.preflightMu.Unlock()
	return func() {
		r.preflightMu.Lock()
		defer r.preflightMu.Unlock()
		if r.checking[projectID]--; r.checking[projectID] <= 0 {
			delete(r.checking, projectID)
		}
	}
}

// projectLock is the lock that serializes preflights of one project.
func (r *Runner) projectLock(projectID string) *sync.Mutex {
	r.preflightMu.Lock()
	defer r.preflightMu.Unlock()
	m := r.preflightLocks[projectID]
	if m == nil {
		m = &sync.Mutex{}
		r.preflightLocks[projectID] = m
	}
	return m
}

func (r *Runner) runPreflight(ctx context.Context, projectID string) (*project.Preflight, error) {
	// Two runs for one project must not race over its record.
	lock := r.projectLock(projectID)
	lock.Lock()
	defer lock.Unlock()

	p, err := project.Load(r.Store, projectID)
	if err != nil {
		return nil, err
	}
	sha, err := git(p.Repo, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("preflight: rev-parse: %v: %s", err, sha)
	}
	dir := filepath.Join(r.Store.Home, "preflight")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if dir, err = os.MkdirTemp(dir, "run-"); err != nil {
		return nil, err
	}
	wt := filepath.Join(dir, "worktree")
	// Cleanup runs on every return path, including command failure,
	// timeout and cancellation.
	defer func() {
		_, _ = git(p.Repo, "worktree", "remove", "--force", wt)
		_, _ = git(p.Repo, "worktree", "prune")
		_ = os.RemoveAll(dir)
	}()

	commit := strings.TrimSpace(sha)
	if out, err := git(p.Repo, "worktree", "add", "-q", "--detach", wt, commit); err != nil {
		return nil, fmt.Errorf("preflight worktree: %v: %s", err, out)
	}
	for _, l := range p.Links {
		src, dst := filepath.Join(p.Repo, l), filepath.Join(wt, l)
		if !exists(src) || exists(dst) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		if err := os.Symlink(src, dst); err != nil {
			return nil, err
		}
	}

	readable := []string{r.gitDir(p.Repo)}
	for _, l := range p.Links {
		if src := filepath.Join(p.Repo, l); exists(src) {
			readable = append(readable, src)
		}
	}

	pf := &project.Preflight{Commit: commit, Passed: true}
	if p.Syntax != "" {
		args, err := syntaxArgs(wt, p.Syntax)
		if err != nil {
			return nil, err
		}
		if args != nil {
			if pf.Syntax, err = r.preflightCheck(ctx, wt, readable, p.Syntax, args); err != nil {
				return nil, err
			}
		}
	}
	if p.Gate != "" {
		if pf.Gate, err = r.preflightCheck(ctx, wt, readable, p.Gate, []string{"bash", "-c", p.Gate}); err != nil {
			return nil, err
		}
	}
	for _, c := range []*project.Check{pf.Syntax, pf.Gate} {
		if c != nil && !c.Passed {
			pf.Passed = false
		}
	}
	pf.At = time.Now()

	cur, err := project.Load(r.Store, projectID)
	if err != nil {
		return nil, err
	}
	cur.Preflight = pf
	if err := project.Save(r.Store, cur); err != nil {
		return nil, err
	}
	return pf, nil
}

// syntaxArgs is the syntax command split into its words, with the tracked
// files it checks appended. It returns nil, and no error, when the command
// is a file checker and the worktree tracks no such files.
func syntaxArgs(wt, syntax string) ([]string, error) {
	args := strings.Fields(syntax)
	if len(args) == 0 {
		return nil, nil
	}
	name := args[0]
	if name == "python3" && len(args) > 2 && args[1] == "-m" {
		name = args[2]
	}
	ext, ok := syntaxFiles[name]
	if !ok {
		return args, nil
	}
	out, err := git(wt, "ls-files", "-z", "--", "*"+ext)
	if err != nil {
		return nil, fmt.Errorf("preflight ls-files: %v: %s", err, out)
	}
	var files []string
	for _, f := range strings.Split(out, "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return nil, nil
	}
	return append(args, files...), nil
}

// preflightCheck runs argv in the worktree, sandboxed, and records it.
func (r *Runner) preflightCheck(ctx context.Context, wt string, readable []string, command string, argv []string) (*project.Check, error) {
	code, output, err := checks.Exec(ctx, wt, readable, r.timeout(), argv[0], argv[1:]...)
	if err != nil {
		return nil, fmt.Errorf("preflight %q: %w", command, err)
	}
	return &project.Check{Command: command, ExitCode: code, Passed: code == 0, Output: string(output)}, nil
}

// ErrNotReady means a project failed its preflight, so no work order may
// start in it: a builder would inherit failures it did not cause.
var ErrNotReady = errors.New("the project is not ready for a work order")

// ready is the gate before a work order: the project must pass its
// preflight at HEAD, the commit the work order starts from. A passing
// result for HEAD is reused; anything else (no result, an older commit, a
// failure that may since have been fixed outside git) runs a preflight now.
func (r *Runner) ready(ctx context.Context, p *project.Project) error {
	sha, err := git(p.Repo, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("preflight: rev-parse: %v: %s", err, sha)
	}
	pf := p.Preflight
	if pf == nil || !pf.Passed || pf.Commit != strings.TrimSpace(sha) {
		if pf, err = r.Preflight(ctx, p.ID); err != nil {
			return fmt.Errorf("%w: its preflight could not run: %v", ErrNotReady, err)
		}
	}
	if pf.Passed {
		return nil
	}
	var failed []string
	for _, c := range []*project.Check{pf.Syntax, pf.Gate} {
		if c != nil && !c.Passed {
			failed = append(failed, fmt.Sprintf("%q exited %d", c.Command, c.ExitCode))
		}
	}
	return fmt.Errorf("%w: preflight failed on %s (%s); fix the project, then start the work order again",
		ErrNotReady, short(pf.Commit), strings.Join(failed, ", "))
}
