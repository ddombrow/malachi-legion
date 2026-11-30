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
	"github.com/ddombrow/malachi-legion/internal/item"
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
	r := New(config.Default(), lh, nil)

	it, err := r.Create(repo, "make b.txt say two")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ensureWorktree(it); err != nil {
		t.Fatal(err)
	}
	// What a spec agent would have written.
	write(t, filepath.Join(it.SpecDir(), "SPEC.md"), "# spec\n")
	write(t, filepath.Join(it.ChecksDir(), "check.sh"), "set -e\ntest -f legion_check.txt\ngrep -qx two b.txt\n")
	write(t, filepath.Join(it.ChecksDir(), "files", "legion_check.txt"), "pristine\n")

	ctx := context.Background()
	if err := r.runChecks(ctx, it, "baseline"); err != nil {
		t.Fatal(err)
	}
	if c := it.Checks[0]; c.Passed {
		t.Fatalf("baseline passed before any work: %+v", c)
	}

	// The "builder": does the work and tampers with a check file.
	write(t, filepath.Join(it.Worktree(), "b.txt"), "two\n")
	write(t, filepath.Join(it.Worktree(), "legion_check.txt"), "weakened\n")
	if err := r.runChecks(ctx, it, "round-1"); err != nil {
		t.Fatal(err)
	}
	c := it.Checks[1]
	if !c.Passed || len(c.Tampered) != 1 || c.Tampered[0] != "legion_check.txt" {
		t.Fatalf("round-1 = %+v, want pass with legion_check.txt tampered", c)
	}
	if b, _ := os.ReadFile(filepath.Join(it.Worktree(), "legion_check.txt")); string(b) != "pristine\n" {
		t.Fatalf("check file not restored: %q", b)
	}

	// Sandboxed: the checks cannot write outside the worktree.
	write(t, filepath.Join(it.ChecksDir(), "check.sh"), "echo x > "+filepath.Join(it.SpecDir(), "pwned")+"\n")
	if err := r.runChecks(ctx, it, "escape"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(it.SpecDir(), "pwned")); err == nil {
		t.Fatal("checks wrote outside the worktree")
	}

	diff, err := r.diff(it)
	if err != nil || !strings.Contains(string(diff), "+two") {
		t.Fatalf("diff = %q, %v", diff, err)
	}

	it.State = item.StateResultReview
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
	r := New(config.Default(), lh, nil)
	it, err := r.Create(gitRepo(t), "x")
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

func TestParseVerdict(t *testing.T) {
	v, err := parseVerdict("thoughts\n```json\n{\"verdict\":\"fail\"}\n```\nmore\n```json\n{\"verdict\": \"pass\", \"summary\": \"ok\"}\n```")
	if err != nil || v.Verdict != "pass" || v.Summary != "ok" {
		t.Fatalf("%+v %v", v, err)
	}
	if _, err := parseVerdict("no block"); err == nil {
		t.Fatal("want error")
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
