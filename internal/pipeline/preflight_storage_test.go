package pipeline

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/sandbox"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/project"
)

func TestRunnerPreflightPassesAndCleansUp(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	lh := homeTemp(t)
	r := New(config.Default(), openStore(t, lh), nil)
	repo := goRepo(t)
	write(t, filepath.Join(repo, "README.md"), "# hello\n")
	write(t, filepath.Join(repo, ".gitignore"), "deps/\n")
	for _, args := range [][]string{
		{"add", "README.md", ".gitignore"},
		{"commit", "-q", "-m", "docs"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write(t, filepath.Join(repo, "deps", "ready.txt"), "linked-ok\n")
	write(t, filepath.Join(repo, "uncommitted.go"), "package x\nfunc (\n")

	p := &project.Project{
		Name:   "Preflight Pass",
		Repo:   repo,
		Syntax: "gofmt -l -e",
		Gate:   "cat deps/ready.txt && test ! -f uncommitted.go",
		Links:  []string{"deps"},
	}
	if err := project.Save(r.Store, p); err != nil {
		t.Fatal(err)
	}
	pf, err := r.Preflight(context.Background(), p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !pf.Passed || pf.Commit == "" || pf.At.IsZero() {
		t.Fatalf("preflight = %+v", pf)
	}
	if pf.Syntax == nil || !pf.Syntax.Passed || pf.Syntax.ExitCode != 0 || pf.Syntax.Command != "gofmt -l -e" {
		t.Fatalf("syntax = %+v", pf.Syntax)
	}
	if pf.Gate == nil || !pf.Gate.Passed || pf.Gate.ExitCode != 0 || !strings.Contains(pf.Gate.Output, "linked-ok") {
		t.Fatalf("gate = %+v", pf.Gate)
	}
	loaded, err := project.Load(r.Store, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Preflight == nil || !loaded.Preflight.Passed || loaded.Preflight.Gate == nil || !strings.Contains(loaded.Preflight.Gate.Output, "linked-ok") {
		t.Fatalf("stored preflight = %+v", loaded.Preflight)
	}
	assertPreflightWorktreeGone(t, repo, lh)
}

func TestRunnerPreflightFailureRecordsBothChecks(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	lh := homeTemp(t)
	r := New(config.Default(), openStore(t, lh), nil)
	repo := goRepo(t)
	write(t, filepath.Join(repo, "broken.go"), "package x\n\nfunc Broken( {\n")
	for _, args := range [][]string{
		{"add", "broken.go"},
		{"commit", "-q", "-m", "break syntax"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	p := &project.Project{
		Name:   "Preflight Fail",
		Repo:   repo,
		Syntax: "gofmt -l -e",
		Gate:   "echo preflight-gate-failed && exit 3",
	}
	if err := project.Save(r.Store, p); err != nil {
		t.Fatal(err)
	}
	pf, err := r.Preflight(context.Background(), p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pf.Passed {
		t.Fatalf("expected preflight failure, got %+v", pf)
	}
	if pf.Syntax == nil || pf.Syntax.Passed || pf.Syntax.ExitCode == 0 || !strings.Contains(pf.Syntax.Output, "broken.go") {
		t.Fatalf("syntax on broken file = %+v", pf.Syntax)
	}
	if pf.Gate == nil || pf.Gate.Passed || pf.Gate.ExitCode != 3 || !strings.Contains(pf.Gate.Output, "preflight-gate-failed") {
		t.Fatalf("gate failure = %+v", pf.Gate)
	}
	loaded, err := project.Load(r.Store, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Preflight == nil || loaded.Preflight.Passed || loaded.Preflight.Syntax == nil || loaded.Preflight.Syntax.Passed || loaded.Preflight.Gate == nil || loaded.Preflight.Gate.Passed {
		t.Fatalf("stored failing preflight = %+v", loaded.Preflight)
	}
	assertPreflightWorktreeGone(t, repo, lh)
}

func assertPreflightWorktreeGone(t *testing.T, repo, home string) {
	t.Helper()
	wts, err := exec.Command("git", "-C", repo, "worktree", "list").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(wts)), "\n"); len(lines) != 1 {
		t.Fatalf("worktrees left behind:\n%s", wts)
	}
	if ents, err := os.ReadDir(filepath.Join(home, "preflight")); err == nil && len(ents) > 0 {
		t.Fatalf("preflight directory not cleaned: %v", ents)
	}
}
