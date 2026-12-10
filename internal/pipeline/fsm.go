package pipeline

import (
	"fmt"
	"time"

	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/store"
)

// An item's state, its build round and whether its current step failed
// change only through fire, and fire only makes the moves in transitions.
// Steps and human decisions say what happened (a Trigger); the table says
// where that leads. TestOnlyFireSetsState keeps it that way.

// Trigger is something that happened to an item.
type Trigger string

const (
	EvSpecReady       Trigger = "spec_ready"       // a spec, for the check writer
	EvSpecInvalid     Trigger = "spec_invalid"     // legion sends the spec back to its agent
	EvChecksReady     Trigger = "checks_ready"     // the spec and its checks, for the human
	EvChecksInvalid   Trigger = "checks_invalid"   // legion sends the checks back to their writer
	EvApprove         Trigger = "approve"          // a human approves
	EvRevise          Trigger = "revise"           // a human asks for changes
	EvReject          Trigger = "reject"           // a human abandons the item
	EvBuilt           Trigger = "built"            // the builder finished a round
	EvVerifyPassed    Trigger = "verify_passed"    // checks, gate and verifier pass
	EvVerifyFailed    Trigger = "verify_failed"    // they do not
	EvChecksDefective Trigger = "checks_defective" // the verifier blames the checks, so they go back to their writer
	EvReviewPassed    Trigger = "review_passed"    // the final reviewer passes it
	EvReviewFailed    Trigger = "review_failed"    // the final reviewer does not
	EvFail            Trigger = "fail"             // the step could not finish
	EvRetry           Trigger = "retry"            // a human retries the failed step
	EvReview          Trigger = "review"           // a human asks for the final review of a result
)

type transition struct {
	From  item.State
	Event Trigger
	To    item.State
	// When, if set, must hold for this move; the first that holds wins.
	When func(*Runner, *item.Item) bool
	// NewRound sends the work to the builder for another round.
	NewRound bool
}

// working are the states legion does work in; a step there can fail.
var working = []item.State{item.StateNew, item.StateChecking, item.StateBuilding, item.StateVerifying, item.StateReviewing}

func roundsLeft(r *Runner, it *item.Item) bool { return it.Round < r.Cfg.MaxBuildRounds }

func finalReview(r *Runner, _ *item.Item) bool { return r.Cfg.FinalReview }

func specAttemptsLeft(r *Runner, it *item.Item) bool {
	return it.SpecAttempts < r.Cfg.MaxSpecAttempts
}

// checkAttemptsLeft: the check writer has had fewer runs than allowed since
// the spec last changed.
func checkAttemptsLeft(r *Runner, it *item.Item) bool {
	return checkAttempts(it) < r.Cfg.MaxCheckAttempts
}

// checkAttempts counts the check writer's runs since the last spec run.
func checkAttempts(it *item.Item) int {
	n := 0
	for i := len(it.Runs) - 1; i >= 0 && it.Runs[i].Agent != "spec"; i-- {
		if it.Runs[i].Agent == "checker" {
			n++
		}
	}
	return n
}

func failed(_ *Runner, it *item.Item) bool { return it.Failed() }

// reviewAsked is the human's request for this round's final review, or nil
// if the review came on its own.
func reviewAsked(it *item.Item) *item.Decision {
	if n := len(it.Decisions); n > 0 {
		if d := &it.Decisions[n-1]; d.Checkpoint == "result" && d.Decision == Review && d.Round == it.Round {
			return d
		}
	}
	return nil
}

// buildAgain: a failed final review goes back to the builder while rounds
// are left, unless a human asked for it, who gets its answer instead.
func buildAgain(r *Runner, it *item.Item) bool { return roundsLeft(r, it) && reviewAsked(it) == nil }

var transitions = func() []transition {
	t := []transition{
		{From: item.StateNew, Event: EvSpecReady, To: item.StateChecking},
		{From: item.StateNew, Event: EvSpecInvalid, To: item.StateNew},

		{From: item.StateChecking, Event: EvChecksReady, To: item.StateSpecReview},
		{From: item.StateChecking, Event: EvChecksInvalid, To: item.StateChecking, When: checkAttemptsLeft},
		{From: item.StateChecking, Event: EvChecksInvalid, To: item.StateSpecReview},

		{From: item.StateSpecReview, Event: EvApprove, To: item.StateBuilding, NewRound: true},
		{From: item.StateSpecReview, Event: EvRevise, To: item.StateNew},
		{From: item.StateSpecReview, Event: EvReject, To: item.StateRejected},

		{From: item.StateBuilding, Event: EvBuilt, To: item.StateVerifying},

		{From: item.StateVerifying, Event: EvVerifyPassed, To: item.StateReviewing, When: finalReview},
		{From: item.StateVerifying, Event: EvVerifyPassed, To: item.StateResultReview},
		{From: item.StateVerifying, Event: EvVerifyFailed, To: item.StateBuilding, When: roundsLeft, NewRound: true},
		{From: item.StateVerifying, Event: EvVerifyFailed, To: item.StateResultReview},
		{From: item.StateVerifying, Event: EvChecksDefective, To: item.StateChecking, When: checkAttemptsLeft},
		{From: item.StateVerifying, Event: EvChecksDefective, To: item.StateResultReview},

		{From: item.StateReviewing, Event: EvReviewPassed, To: item.StateResultReview},
		{From: item.StateReviewing, Event: EvReviewFailed, To: item.StateBuilding, When: buildAgain, NewRound: true},
		{From: item.StateReviewing, Event: EvReviewFailed, To: item.StateResultReview},

		{From: item.StateResultReview, Event: EvApprove, To: item.StateAccepted},
		{From: item.StateResultReview, Event: EvRevise, To: item.StateBuilding, NewRound: true},
		{From: item.StateResultReview, Event: EvReject, To: item.StateRejected},
		{From: item.StateResultReview, Event: EvReview, To: item.StateReviewing},
	}
	// A step that fails stays where it is, flagged, until a human retries
	// it (the same step, the same round) or rejects the item.
	for _, s := range working {
		t = append(t,
			transition{From: s, Event: EvFail, To: s},
			transition{From: s, Event: EvRetry, To: s, When: failed},
			transition{From: s, Event: EvReject, To: item.StateRejected, When: failed},
		)
	}
	return t
}()

// fire makes the move ev leads to from its state, records it, and saves
// the item. note is the error for EvFail, the reason for EvRetry. A move
// the table does not have is an error, and changes nothing.
func (r *Runner) fire(it *item.Item, ev Trigger, note string) error {
	if it.Failed() && ev != EvRetry && ev != EvReject {
		return fmt.Errorf("item %s failed while %s; retry or reject it first", it.ID, it.State)
	}
	for _, t := range transitions {
		if t.From != it.State || t.Event != ev || (t.When != nil && !t.When(r, it)) {
			continue
		}
		from := it.State
		it.State = t.To
		if t.NewRound {
			it.Round++
		}
		switch ev {
		case EvFail:
			it.Error = note
		case EvRetry, EvReject:
			it.Error = ""
		}
		it.Transitions = append(it.Transitions, item.Transition{From: from, To: t.To, Event: string(ev), Round: it.Round, Note: note, At: time.Now()})
		if err := it.Save(); err != nil {
			return err
		}
		r.attend(it, t.To, ev, note)
		return nil
	}
	return fmt.Errorf("item %s is %s: %s does not apply", it.ID, it.State, ev)
}

// EvMigrate records the move an item from before the state machine made
// when Migrate gave it a round and turned a "failed" state into a flag.
const EvMigrate Trigger = "migrate"

// Migrate brings items from before the state machine onto it, once: their
// round comes from finished work (a builder run that failed is not a
// round), and a "failed" state becomes the step that failed, flagged.
func Migrate(st *store.Store) (int, error) {
	ids, err := item.List(st)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		it, err := item.Load(st, id)
		if err != nil {
			return n, err
		}
		if !migrate(it) {
			continue
		}
		if err := it.Save(); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func migrate(it *item.Item) bool {
	if len(it.Transitions) > 0 || it.Round > 0 {
		return false
	}
	built := 0 // rounds the builder finished
	for _, run := range it.Runs {
		if run.Agent == "builder" && run.Outcome == "ok" && run.Round > built {
			built = run.Round
		}
	}
	if built == 0 && it.State != item.StateFailed && it.State != item.StateBuilding {
		return false // never reached the builder: round 0 is right
	}
	from := it.State
	if it.State == item.StateFailed {
		it.State = failedStep(it)
		if it.Error == "" {
			it.Error = "failed (recorded before legion kept failures as a flag)"
		}
	}
	it.Round = built
	if it.State == item.StateBuilding {
		it.Round = built + 1 // the round being built
	}
	it.Transitions = append(it.Transitions, item.Transition{From: from, To: it.State, Event: string(EvMigrate), Round: it.Round,
		Note: "a record from before the state machine", At: time.Now()})
	return true
}

// failedStep is the step an old "failed" item stopped in: the spec step
// until a human approved the spec, else the step of the last run that did
// not finish.
func failedStep(it *item.Item) item.State {
	if !specApproved(it) {
		return item.StateNew
	}
	if n := len(it.Runs); n > 0 && it.Runs[n-1].Outcome != "ok" {
		switch it.Runs[n-1].Agent {
		case "builder":
			return item.StateBuilding
		case "verifier":
			return item.StateVerifying
		case "reviewer":
			return item.StateReviewing
		}
	}
	// A failure outside an agent (checks, git): the step after the last
	// one that finished.
	for i := len(it.Runs) - 1; i >= 0; i-- {
		switch it.Runs[i].Agent {
		case "builder":
			return item.StateVerifying
		case "verifier", "reviewer":
			return item.StateReviewing
		}
	}
	return item.StateBuilding
}
