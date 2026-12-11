package pipeline

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/sandbox"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
)

// checkWriterItem is an item whose spec is written, ready for the check
// writer, with the fake provider playing it.
func checkWriterItem(t *testing.T, cfg config.Config, scripts ...fake.Script) (*Runner, *item.Item) {
	t.Helper()
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	r := New(cfg, openStore(t, homeTemp(t)), nil)
	r.malachiHome = t.TempDir()
	r.provider = fake.New(scripts...)
	it, err := r.Create(context.Background(), goRepo(t), "add Two")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ensureWorktree(it); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(it.SpecDir(), "SPEC.md"), "## Acceptance criteria\n\n1. [checked] Two() returns 2.\n")
	write(t, filepath.Join(it.SpecDir(), "brief.md"), "x.go has One.\n")
	it.State = item.StateChecking // test setup: the spec step is done
	return r, it
}

func writeCall(id, path, content string) fake.Call {
	return fake.Call{ID: id, Name: "write", Args: map[string]any{"path": path, "content": content}}
}

func answerCall(args map[string]any) fake.Call {
	return fake.Call{ID: "a", Name: "answer", Args: args}
}

// The check writer writes and runs its checks in a clean checkout; legion
// keeps the new files, drops the ones it deleted, runs the baseline there,
// and hands the spec to the human.
func TestCheckWriterChecksReachTheHuman(t *testing.T) {
	r, it := checkWriterItem(t, config.Default(),
		fake.ToolCalls("Writing the checks.",
			writeCall("w1", "two_test.go", "package x\n\nimport \"testing\"\n\nfunc TestTwo(t *testing.T) {\n\tif Two() != 2 {\n\t\tt.Fatal(\"want 2\")\n\t}\n}\n"),
			writeCall("w2", checkScript, "go test ./...\n"),
			fake.Call{ID: "b", Name: "bash", Args: map[string]any{"command": "rm stale_test.go"}},
		),
		fake.ToolCalls("Done.", answerCall(map[string]any{
			"tests":     []any{map[string]any{"criterion": "1", "test": "two_test.go TestTwo", "failsBecause": "Two does not exist yet"}},
			"questions": []any{"Should Two take an argument?"},
		})),
	)
	// A check file from before, which the writer drops; a build had put it
	// in the worktree too.
	write(t, filepath.Join(it.ChecksDir(), "files", "stale_test.go"), "package x\n")
	write(t, filepath.Join(it.Worktree(), "stale_test.go"), "package x\n")

	if err := r.writeChecks(context.Background(), it); err != nil {
		t.Fatal(err)
	}
	if it.State != item.StateSpecReview || it.SpecProblem != "" {
		t.Fatalf("state %s, problem %q", it.State, it.SpecProblem)
	}
	if b, err := os.ReadFile(filepath.Join(it.ChecksDir(), "files", "two_test.go")); err != nil || !strings.Contains(string(b), "Two() != 2") {
		t.Fatalf("test file not kept: %q, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(it.ChecksDir(), "check.sh")); err != nil || string(b) != "go test ./...\n" {
		t.Fatalf("check.sh = %q, %v", b, err)
	}
	for _, p := range []string{filepath.Join(it.ChecksDir(), "files", "stale_test.go"), filepath.Join(it.Worktree(), "stale_test.go"), checkout(it)} {
		if exists(p) {
			t.Errorf("%s is still there", p)
		}
	}
	if out, _ := exec.Command("git", "-C", it.Repo, "worktree", "list").CombinedOutput(); strings.Contains(string(out), "checkwt") {
		t.Errorf("the checkout is still registered:\n%s", out)
	}
	b := ReadBaseline(it)
	if b == nil || b.Verdict != BaselineExpected || strings.Join(b.Missing, ",") != "Two" {
		t.Fatalf("baseline = %+v", b)
	}
	rep, _ := os.ReadFile(filepath.Join(it.SpecDir(), "checks.md"))
	for _, want := range []string{"two_test.go TestTwo", "Two does not exist yet", "Should Two take an argument?"} {
		if !strings.Contains(string(rep), want) {
			t.Errorf("checks.md lacks %q:\n%s", want, rep)
		}
	}
	if len(it.Transitions) == 0 || it.Transitions[len(it.Transitions)-1].Event != string(EvChecksReady) {
		t.Fatalf("transitions: %+v", it.Transitions)
	}
}

// Checks that change existing code, or already pass, go back to their
// writer with what is wrong; once its attempts are used up, the human sees
// them flagged.
func TestCheckWriterBadChecksGoBack(t *testing.T) {
	bad := func() []fake.Script {
		return []fake.Script{
			fake.ToolCalls("Writing the checks.",
				writeCall("w1", "x.go", "package x\n\nfunc One() int { return 1 }\n\nfunc Two() int { return 2 }\n"),
				writeCall("w2", "one_test.go", "package x\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {\n\tif One() != 1 {\n\t\tt.Fatal(\"want 1\")\n\t}\n}\n"),
				writeCall("w3", checkScript, "go test ./...\n"),
			),
			fake.ToolCalls("Done.", answerCall(map[string]any{"tests": []any{}})),
		}
	}
	cfg := config.Default()
	cfg.MaxCheckAttempts = 2
	r, it := checkWriterItem(t, cfg, append(bad(), bad()...)...)
	ctx := context.Background()

	if err := r.writeChecks(ctx, it); err != nil {
		t.Fatal(err)
	}
	if it.State != item.StateChecking {
		t.Fatalf("state %s, want checking again", it.State)
	}
	for _, want := range []string{"changed or deleted existing files", "x.go", "already pass"} {
		if !strings.Contains(it.Feedback, want) {
			t.Errorf("feedback lacks %q:\n%s", want, it.Feedback)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(it.Repo, "x.go")); strings.Contains(string(b), "Two") {
		t.Fatal("the check writer's change reached the repository")
	}
	if exists(filepath.Join(it.ChecksDir(), "files", "x.go")) {
		t.Fatal("a changed existing file was kept as a check")
	}

	// The second attempt is the last: the human sees what is still wrong.
	if err := r.writeChecks(ctx, it); err != nil {
		t.Fatal(err)
	}
	if it.State != item.StateSpecReview || !strings.Contains(it.SpecProblem, "already pass") {
		t.Fatalf("state %s, problem %q", it.State, it.SpecProblem)
	}
}
