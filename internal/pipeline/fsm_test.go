package pipeline

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
)

func machine(t *testing.T, rounds int, finalReview bool) (*Runner, *item.Item) {
	t.Helper()
	cfg := config.Default()
	cfg.MaxBuildRounds, cfg.FinalReview, cfg.MaxSpecAttempts, cfg.MaxCheckAttempts = rounds, finalReview, 2, 2
	r := New(cfg, openStore(t, t.TempDir()), nil)
	it, err := item.New(r.Store, "", t.TempDir(), "x")
	if err != nil {
		t.Fatal(err)
	}
	return r, it
}

// fireAll fires evs in order.
func fireAll(r *Runner, it *item.Item, evs ...Trigger) error {
	for _, ev := range evs {
		if err := r.fire(it, ev, ""); err != nil {
			return err
		}
	}
	return nil
}

type step struct {
	ev    Trigger
	state item.State
	round int
}

func walk(t *testing.T, r *Runner, it *item.Item, steps []step) {
	t.Helper()
	for i, s := range steps {
		if err := r.fire(it, s.ev, ""); err != nil {
			t.Fatalf("step %d (%s): %v", i, s.ev, err)
		}
		if it.State != s.state || it.Round != s.round {
			t.Fatalf("step %d (%s): %s round %d, want %s round %d", i, s.ev, it.State, it.Round, s.state, s.round)
		}
	}
}

// Rounds move only when work goes back to the builder, and run out.
func TestRounds(t *testing.T) {
	r, it := machine(t, 2, true)
	walk(t, r, it, []step{
		{EvSpecInvalid, item.StateNew, 0},
		{EvSpecReady, item.StateChecking, 0},
		{EvChecksReady, item.StateSpecReview, 0},
		{EvApprove, item.StateBuilding, 1},
		{EvBuilt, item.StateVerifying, 1},
		{EvVerifyFailed, item.StateBuilding, 2},
		{EvBuilt, item.StateVerifying, 2},
		{EvVerifyFailed, item.StateResultReview, 2}, // rounds used up
		{EvRevise, item.StateBuilding, 3},           // a human may ask for more
		{EvBuilt, item.StateVerifying, 3},
		{EvVerifyPassed, item.StateReviewing, 3},
		{EvReviewFailed, item.StateResultReview, 3},
		{EvApprove, item.StateAccepted, 3},
	})
	if len(it.Transitions) != 13 || it.Transitions[3].From != item.StateSpecReview || it.Transitions[3].Event != string(EvApprove) {
		t.Fatalf("transitions not recorded: %+v", it.Transitions)
	}
}

// Checks go back to their writer, not the spec agent: when legion finds
// them invalid, and when the verifier finds them defective, until the
// writer's attempts for this spec are used up.
func TestChecksDefectiveAndNoFinalReview(t *testing.T) {
	r, it := machine(t, 3, false)
	walk(t, r, it, []step{
		{EvSpecReady, item.StateChecking, 0},
		{EvChecksInvalid, item.StateChecking, 0}, // attempts left
		{EvChecksReady, item.StateSpecReview, 0},
		{EvApprove, item.StateBuilding, 1},
		{EvBuilt, item.StateVerifying, 1},
		{EvChecksDefective, item.StateChecking, 1},
		{EvChecksReady, item.StateSpecReview, 1},
		{EvApprove, item.StateBuilding, 2},
		{EvBuilt, item.StateVerifying, 2},
		{EvVerifyPassed, item.StateResultReview, 2}, // no final review
	})

	it.Runs = []item.Run{{Agent: "spec"}, {Agent: "checker"}, {Agent: "checker"}}
	it.State = item.StateVerifying // test setup, not the pipeline
	walk(t, r, it, []step{{EvChecksDefective, item.StateResultReview, 2}})
	it.State = item.StateChecking
	walk(t, r, it, []step{{EvChecksInvalid, item.StateSpecReview, 2}}) // shown to the human, flagged

	// A revised spec gives the writer its attempts back.
	it.Runs = append(it.Runs, item.Run{Agent: "spec"})
	if !checkAttemptsLeft(r, it) {
		t.Fatal("no check attempts after a new spec run")
	}
}

// A failure stays on its step, in its round; only retry or reject move it,
// and retry goes back to that same step.
func TestFailureIsAFlag(t *testing.T) {
	r, it := machine(t, 3, true)
	walk(t, r, it, []step{
		{EvSpecReady, item.StateChecking, 0},
		{EvChecksReady, item.StateSpecReview, 0},
		{EvApprove, item.StateBuilding, 1},
	})
	if err := r.fire(it, EvFail, "HTTP 429"); err != nil {
		t.Fatal(err)
	}
	if !it.Failed() || it.State != item.StateBuilding || it.Round != 1 || it.Error != "HTTP 429" {
		t.Fatalf("after a failure: %s round %d error %q", it.State, it.Round, it.Error)
	}
	if err := r.fire(it, EvBuilt, ""); err == nil {
		t.Fatal("a failed step moved on without a retry")
	}
	if err := r.Decide(it, Revise, "try again"); err != nil {
		t.Fatal(err)
	}
	if it.Failed() || it.State != item.StateBuilding || it.Round != 1 {
		t.Fatalf("after retry: %s round %d failed %v", it.State, it.Round, it.Failed())
	}
	if err := r.fire(it, EvRetry, ""); err == nil {
		t.Fatal("retried a step that had not failed")
	}
	if err := r.fire(it, EvFail, "again"); err != nil {
		t.Fatal(err)
	}
	if err := r.Decide(it, Reject, "giving up"); err != nil {
		t.Fatal(err)
	}
	if it.State != item.StateRejected || it.Failed() {
		t.Fatalf("after reject: %s failed %v", it.State, it.Failed())
	}
	last := it.Decisions[len(it.Decisions)-1]
	if last.Checkpoint != "failure" || last.Decision != Reject || last.Reason != "giving up" || last.Round != 1 {
		t.Fatalf("the rejection's decision: %+v", last)
	}
}

func TestNoSuchMove(t *testing.T) {
	r, it := machine(t, 3, true)
	for _, ev := range []Trigger{EvApprove, EvBuilt, EvVerifyPassed, EvReviewFailed, EvRetry} {
		if err := r.fire(it, ev, ""); err == nil {
			t.Fatalf("%s applied to a new item", ev)
		}
	}
	if it.State != item.StateNew || it.Round != 0 || len(it.Transitions) != 0 {
		t.Fatal("a refused move changed the item")
	}
	if err := r.Decide(it, Approve, ""); err == nil {
		t.Fatal("decided on an item not waiting")
	}
}

// Every state the table leads to is one it leads from, or an end.
func TestTableIsClosed(t *testing.T) {
	from := map[item.State]bool{}
	for _, tr := range transitions {
		from[tr.From] = true
	}
	for _, tr := range transitions {
		if !from[tr.To] && tr.To != item.StateAccepted && tr.To != item.StateRejected {
			t.Errorf("%s leads to %s, which nothing leaves", tr.Event, tr.To)
		}
		if tr.From == item.StateFailed || tr.To == item.StateFailed {
			t.Errorf("the table uses the old failed state")
		}
	}
}

// Only fire (and the migration beside it) sets an item's state, round or
// error: everything else says what happened and lets the table decide.
func TestOnlyFireSetsState(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "items" || strings.HasPrefix(d.Name(), ".")) && path != root {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, filepath.Join("pipeline", "fsm.go")) {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		check := func(lhs ast.Expr) {
			sel, ok := lhs.(*ast.SelectorExpr)
			if !ok {
				return
			}
			x, _ := sel.X.(*ast.Ident)
			switch {
			case sel.Sel.Name == "State",
				sel.Sel.Name == "Round" && x != nil && x.Name == "it",
				sel.Sel.Name == "Error" && x != nil && x.Name == "it" && !strings.HasSuffix(path, filepath.Join("item", "db.go")):
				t.Errorf("%s: sets %s outside the state machine", fset.Position(lhs.Pos()), sel.Sel.Name)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch s := n.(type) {
			case *ast.AssignStmt:
				for _, l := range s.Lhs {
					check(l)
				}
			case *ast.IncDecStmt:
				check(s.X)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Items from before the machine get their round from finished work, and a
// failed state becomes the step that failed.
func TestMigrate(t *testing.T) {
	r, it := machine(t, 3, true)
	approved := []item.Decision{{Checkpoint: "spec", Decision: Approve}}
	it.State, it.Error, it.Decisions = item.StateFailed, "HTTP 429", approved
	it.Runs = []item.Run{
		{Agent: "spec", Round: 1, Outcome: "ok"},
		{Agent: "builder", Round: 1, Outcome: "ok"},
		{Agent: "verifier", Round: 1, Outcome: "ok"},
		{Agent: "builder", Round: 2, Outcome: "error"},
	}
	save(t, it)
	unapproved, err := item.New(r.Store, "", t.TempDir(), "y")
	if err != nil {
		t.Fatal(err)
	}
	unapproved.State = item.StateFailed
	unapproved.Runs = []item.Run{{Agent: "spec", Outcome: "error"}, {Agent: "builder", Round: 1, Outcome: "error"}}
	save(t, unapproved)
	waiting, err := item.New(r.Store, "", t.TempDir(), "z")
	if err != nil {
		t.Fatal(err)
	}
	waiting.State, waiting.Decisions = item.StateResultReview, approved
	waiting.Runs = []item.Run{{Agent: "builder", Round: 1, Outcome: "ok"}, {Agent: "builder", Round: 2, Outcome: "ok"}}
	save(t, waiting)

	if n, err := Migrate(r.Store); err != nil || n != 3 {
		t.Fatalf("migrated %d: %v", n, err)
	}
	for _, c := range []struct {
		id    string
		state item.State
		round int
		fail  bool
	}{
		{it.ID, item.StateBuilding, 2, true},
		{unapproved.ID, item.StateNew, 0, true},
		{waiting.ID, item.StateResultReview, 2, false},
	} {
		got, err := item.Load(r.Store, c.id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != c.state || got.Round != c.round || got.Failed() != c.fail || len(got.Transitions) != 1 {
			t.Errorf("%s: %s round %d failed %v (%d transitions), want %s round %d failed %v", c.id, got.State, got.Round, got.Failed(), len(got.Transitions), c.state, c.round, c.fail)
		}
	}
	if n, err := Migrate(r.Store); err != nil || n != 0 {
		t.Fatalf("migrated again: %d %v", n, err)
	}
}

func save(t *testing.T, it *item.Item) {
	t.Helper()
	if err := it.Save(); err != nil {
		t.Fatal(err)
	}
}

// A human may send a result that did not pass to the final reviewer; its
// verdict comes back to the human, never to the builder, rounds left or not.
func TestHumanAsksForTheFinalReview(t *testing.T) {
	r, it := machine(t, 3, true)
	walk(t, r, it, []step{
		{EvSpecReady, item.StateChecking, 0},
		{EvChecksReady, item.StateSpecReview, 0},
	})
	if err := r.Decide(it, Review, ""); err == nil {
		t.Fatal("a spec was sent to the final reviewer")
	}
	walk(t, r, it, []step{
		{EvApprove, item.StateBuilding, 1},
		{EvBuilt, item.StateVerifying, 1},
		{EvChecksDefective, item.StateChecking, 1},
		{EvChecksReady, item.StateSpecReview, 1},
		{EvApprove, item.StateBuilding, 2},
		{EvBuilt, item.StateVerifying, 2},
	})
	it.State = item.StateResultReview // test setup: rounds are left, but a human is looking
	if err := r.Decide(it, Review, "the race is the existing busy() pattern"); err != nil {
		t.Fatal(err)
	}
	if it.State != item.StateReviewing || it.Round != 2 {
		t.Fatalf("after asking: %s round %d", it.State, it.Round)
	}
	if d := reviewAsked(it); d == nil || d.Reason != "the race is the existing busy() pattern" {
		t.Fatalf("the request was not recorded: %+v", it.Decisions)
	}
	walk(t, r, it, []step{{EvReviewFailed, item.StateResultReview, 2}})

	// Once this round has a review, there is nothing more to ask for.
	saveVerdict(it, "review", 2, json.RawMessage(`{"verdict":"fail","summary":"no"}`), "reviewer")
	if err := r.Decide(it, Review, ""); err == nil {
		t.Fatal("asked for a second final review of the same round")
	}

	// A review nobody asked for still sends the work back while rounds are left.
	walk(t, r, it, []step{{EvRevise, item.StateBuilding, 3}, {EvBuilt, item.StateVerifying, 3}, {EvVerifyPassed, item.StateReviewing, 3}})
	r.Cfg.MaxBuildRounds = 4
	walk(t, r, it, []step{{EvReviewFailed, item.StateBuilding, 4}})
}
