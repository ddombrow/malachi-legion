// Package item stores work items: a record in legion's database holding
// every agent run, every check legion ran and every human decision, and a
// directory per item holding the request, the spec and checks, the
// builder's worktree, logs and what reviewers are shown. The records are the product as much as the code is:
// they are what later classifiers and memory learn from.
package item

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ddombrow/malachi/agent"

	"github.com/ddombrow/malachi-legion/internal/store"
)

type State string

const (
	StateNew          State = "new"
	StateChecking     State = "checking"    // the check writer turns the spec into tests
	StateSpecReview   State = "spec_review" // waiting on a human
	StateBuilding     State = "building"
	StateVerifying    State = "verifying"
	StateReviewing    State = "reviewing"     // the strong-tier final review
	StateResultReview State = "result_review" // waiting on a human
	StateAccepted     State = "accepted"
	StateRejected     State = "rejected"
	// StateFailed is only in records from before the state machine: a
	// failure is now a flag (Error) on the step that failed.
	StateFailed State = "failed"
)

type Item struct {
	ID string `json:"id"`
	// Project is the id of the project the item was created in; empty for
	// items from before projects, which go by Repo.
	Project string `json:"project,omitempty"`
	Repo    string `json:"repo"`
	Base    string `json:"base"`   // commit the worktree started from
	Branch  string `json:"branch"` // legion/<id>
	Request string `json:"request"`
	State   State  `json:"state"`
	// Round is the build round the item is in: 0 until a human approves
	// the spec, and one more each time the work goes back to the builder.
	// Only the pipeline's state machine changes it, with State.
	Round     int        `json:"round"`
	Created   time.Time  `json:"created"`
	Updated   time.Time  `json:"updated"`
	Runs      []Run      `json:"runs"`
	Checks    []Checks   `json:"checks"`
	Decisions []Decision `json:"decisions"`
	// Transitions are every change of State, Round or failure, in order:
	// the path the item took.
	Transitions []Transition `json:"transitions"`
	// Error is set when the step in State failed; retrying clears it.
	Error string `json:"error,omitempty"`
	// Feedback is waiting for the next spec or builder run: a human's
	// revision request or the verifier's findings.
	Feedback string `json:"feedback,omitempty"`
	// SpecAttempts counts spec runs since a human last decided on the spec;
	// legion sends invalid specs back on its own only so many times.
	SpecAttempts int `json:"specAttempts"`
	// SpecProblem is what legion still found wrong with the spec's checks
	// when it gave up sending them back; shown to the human reviewer.
	SpecProblem string `json:"specProblem,omitempty"`

	st  *store.Store
	dir string
}

// Run is one agent session.
type Run struct {
	Agent    string `json:"agent"`
	Round    int    `json:"round"`
	Model    string `json:"model"`
	Thinking string `json:"thinking"`
	// How the agent was set up for this run: settings change in the UI.
	Tier    string      `json:"tier,omitempty"`
	Tools   []string    `json:"tools,omitempty"`
	MaxCost float64     `json:"maxCost,omitempty"`
	Role    string      `json:"role,omitempty"` // sha256 of the role prompt; text in the role_texts table
	Started time.Time   `json:"started"`
	Ended   time.Time   `json:"ended"`
	Usage   agent.Usage `json:"usage"`
	// Cost sums the replies' prices: the gateway's own figure where it
	// reported one, else config.json's price. CostKnown is false when some
	// reply had neither, making Cost a floor. CostSource says which priced
	// it: gateway, prices or mixed ("" for none).
	Cost       float64 `json:"cost"`
	CostKnown  bool    `json:"costKnown"`
	CostSource string  `json:"costSource,omitempty"`
	Turns      int     `json:"turns"`
	Session    string  `json:"session,omitempty"` // malachi session file
	Log        string  `json:"log"`
	Outcome    string  `json:"outcome"` // ok, error, aborted
	Error      string  `json:"error,omitempty"`
}

// Checks is one command legion ran itself, in the sandbox: the spec's
// acceptance checks, the repository's gate, or the syntax check.
type Checks struct {
	Kind  string `json:"kind,omitempty"` // "" (acceptance checks), gate, syntax
	Label string `json:"label"`          // baseline, round-N, spec-N
	// Command is what legion ran for a gate or syntax check: project
	// settings can change between runs.
	Command  string    `json:"command,omitempty"`
	At       time.Time `json:"at"`
	ExitCode int       `json:"exitCode"`
	Passed   bool      `json:"passed"`
	Output   string    `json:"output"`   // file, relative to the item dir
	Tampered []string  `json:"tampered"` // check files the builder changed
}

// Decision is a human checkpoint outcome: the labels the system learns from.
type Decision struct {
	Checkpoint string `json:"checkpoint"` // spec, result
	Round      int    `json:"round"`
	Decision   string `json:"decision"` // approve, reject, revise, abandon
	Reason     string `json:"reason,omitempty"`
	// Override marks an approval of work that had not passed everything.
	Override bool      `json:"override,omitempty"`
	At       time.Time `json:"at"`
}

// Transition is one move of the pipeline's state machine.
type Transition struct {
	From  State  `json:"from"`
	To    State  `json:"to"`
	Event string `json:"event"`
	Round int    `json:"round"` // after the move
	// Note is the error for a failure, the reason for a retry.
	Note string    `json:"note,omitempty"`
	At   time.Time `json:"at"`
}

func itemsDir(home string) string { return filepath.Join(home, "items") }

// DirFor is the directory of item id under home, for callers holding an
// item that came from legion serve rather than the database.
func DirFor(home, id string) string { return filepath.Join(itemsDir(home), id) }

// New creates an item for request against repo, in project ("" for none):
// its record and its directory.
func New(st *store.Store, project, repo, request string) (*Item, error) {
	now := time.Now()
	var b [2]byte
	_, _ = rand.Read(b[:])
	id := now.Format("20060102-1504") + "-" + hex.EncodeToString(b[:])
	if s := slug(request); s != "" {
		id += "-" + s
	}
	it := &Item{ID: id, Project: project, Repo: repo, Branch: "legion/" + id, Request: request, State: StateNew, Created: now, st: st, dir: filepath.Join(itemsDir(st.Home), id)}
	for _, d := range []string{it.SpecDir(), it.ChecksDir(), it.LogDir(), it.ReviewDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	if err := os.WriteFile(filepath.Join(it.dir, "request.md"), []byte(request+"\n"), 0o644); err != nil {
		return nil, err
	}
	return it, it.Save()
}

func (it *Item) Decide(d Decision) error {
	d.At = time.Now()
	it.Decisions = append(it.Decisions, d)
	return it.Save()
}

func (it *Item) Dir() string { return it.dir }

// SpecDir holds SPEC.md. Agents other than the spec writer only read it.
func (it *Item) SpecDir() string { return filepath.Join(it.dir, "spec") }

// ChecksDir holds check.sh and files/, the test files copied into the
// worktree (at their repo-relative paths) before every check run.
func (it *Item) ChecksDir() string { return filepath.Join(it.dir, "spec", "checks") }

// Worktree is the builder's git worktree.
func (it *Item) Worktree() string { return filepath.Join(it.dir, "wt") }

func (it *Item) LogDir() string { return filepath.Join(it.dir, "logs") }

// ReviewDir holds what the verifier is shown: diffs and check output. It is
// apart from the logs so the verifier never sees the builder's reasoning.
func (it *Item) ReviewDir() string { return filepath.Join(it.dir, "review") }

// Waiting reports whether the item is parked on a human.
func (it *Item) Waiting() bool {
	return it.State == StateSpecReview || it.State == StateResultReview
}

// Done reports whether the item has finished: accepted or rejected.
func (it *Item) Done() bool {
	return it.State == StateAccepted || it.State == StateRejected
}

// Failed reports whether the step in State failed and waits for a retry.
func (it *Item) Failed() bool { return it.Error != "" }

// Latest returns the most recent run of the given kind ("" for acceptance
// checks), or nil.
func (it *Item) Latest(kind string) *Checks {
	for i := len(it.Checks) - 1; i >= 0; i-- {
		if it.Checks[i].Kind == kind {
			return &it.Checks[i]
		}
	}
	return nil
}

// Path returns a path inside the item directory.
func (it *Item) Path(name string) string { return filepath.Join(it.dir, name) }

// Cost totals the runs' known costs; complete is false if any run's model
// had no price.
func (it *Item) Cost() (total float64, complete bool) {
	complete = true
	for _, r := range it.Runs {
		total += r.Cost
		complete = complete && r.CostKnown
	}
	return total, complete
}

// Usage totals every run's usage.
func (it *Item) Usage() agent.Usage {
	var u agent.Usage
	for _, r := range it.Runs {
		u = u.Add(r.Usage)
	}
	return u
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	s = nonSlug.ReplaceAllString(strings.ToLower(s), "-")
	words := strings.FieldsFunc(s, func(r rune) bool { return r == '-' })
	if len(words) > 5 {
		words = words[:5]
	}
	return strings.Join(words, "-")
}
