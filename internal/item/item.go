// Package item stores work items: one directory per item holding the
// request, the spec and checks, the builder's worktree, every agent run and
// every human decision. The records are the product as much as the code is:
// they are what later classifiers and memory learn from.
package item

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ddombrow/malachi/agent"
)

type State string

const (
	StateNew          State = "new"
	StateSpecReview   State = "spec_review" // waiting on a human
	StateBuilding     State = "building"
	StateVerifying    State = "verifying"
	StateReviewing    State = "reviewing"     // the strong-tier final review
	StateResultReview State = "result_review" // waiting on a human
	StateAccepted     State = "accepted"
	StateRejected     State = "rejected"
	StateFailed       State = "failed"
)

type Item struct {
	ID        string     `json:"id"`
	Repo      string     `json:"repo"`
	Base      string     `json:"base"`   // commit the worktree started from
	Branch    string     `json:"branch"` // legion/<id>
	Request   string     `json:"request"`
	State     State      `json:"state"`
	Created   time.Time  `json:"created"`
	Updated   time.Time  `json:"updated"`
	Runs      []Run      `json:"runs"`
	Checks    []Checks   `json:"checks"`
	Decisions []Decision `json:"decisions"`
	Error     string     `json:"error,omitempty"`
	// Feedback is waiting for the next spec or builder run: a human's
	// revision request or the verifier's findings.
	Feedback string `json:"feedback,omitempty"`
	// SpecAttempts counts spec runs since a human last decided on the spec;
	// legion sends invalid specs back on its own only so many times.
	SpecAttempts int `json:"specAttempts"`
	// SpecProblem is what legion still found wrong with the spec's checks
	// when it gave up sending them back; shown to the human reviewer.
	SpecProblem string `json:"specProblem,omitempty"`

	dir string
}

// Run is one agent session.
type Run struct {
	Agent    string      `json:"agent"`
	Round    int         `json:"round"`
	Model    string      `json:"model"`
	Thinking string      `json:"thinking"`
	Started  time.Time   `json:"started"`
	Ended    time.Time   `json:"ended"`
	Usage    agent.Usage `json:"usage"`
	// Cost is legion's own pricing of Usage (config prices); CostKnown is
	// false when the model has no price.
	Cost      float64 `json:"cost"`
	CostKnown bool    `json:"costKnown"`
	Turns     int     `json:"turns"`
	Session   string  `json:"session,omitempty"` // malachi session file
	Log       string  `json:"log"`
	Outcome   string  `json:"outcome"` // ok, error, aborted
	Error     string  `json:"error,omitempty"`
}

// Checks is one command legion ran itself, in the sandbox: the spec's
// acceptance checks, the repository's gate, or the syntax check.
type Checks struct {
	Kind     string    `json:"kind,omitempty"` // "" (acceptance checks), gate, syntax
	Label    string    `json:"label"`          // baseline, round-N, spec-N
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

func itemsDir(home string) string { return filepath.Join(home, "items") }

// New creates an item directory for request against repo.
func New(home, repo, request string) (*Item, error) {
	now := time.Now()
	var b [2]byte
	_, _ = rand.Read(b[:])
	id := now.Format("20060102-1504") + "-" + hex.EncodeToString(b[:])
	if s := slug(request); s != "" {
		id += "-" + s
	}
	it := &Item{ID: id, Repo: repo, Branch: "legion/" + id, Request: request, State: StateNew, Created: now, dir: filepath.Join(itemsDir(home), id)}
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

// Load reads the item whose id is id or starts with it.
func Load(home, id string) (*Item, error) {
	ids, err := List(home)
	if err != nil {
		return nil, err
	}
	var match []string
	for _, x := range ids {
		if x == id {
			match = []string{x}
			break
		}
		if strings.HasPrefix(x, id) {
			match = append(match, x)
		}
	}
	switch len(match) {
	case 0:
		return nil, fmt.Errorf("no item %q", id)
	case 1:
	default:
		return nil, fmt.Errorf("%q matches %d items", id, len(match))
	}
	dir := filepath.Join(itemsDir(home), match[0])
	b, err := os.ReadFile(filepath.Join(dir, "item.json"))
	if err != nil {
		return nil, err
	}
	it := &Item{dir: dir}
	return it, json.Unmarshal(b, it)
}

// List returns item ids, oldest first.
func List(home string) ([]string, error) {
	ents, err := os.ReadDir(itemsDir(home))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range ents {
		if e.IsDir() {
			ids = append(ids, e.Name())
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func (it *Item) Save() error {
	it.Updated = time.Now()
	b, err := json.MarshalIndent(it, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(it.dir, "item.json.tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(it.dir, "item.json"))
}

func (it *Item) SetState(s State) error { it.State = s; return it.Save() }

func (it *Item) Fail(err error) error {
	it.State, it.Error = StateFailed, err.Error()
	_ = it.Save()
	return err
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

// Done reports whether the item has finished, one way or another.
func (it *Item) Done() bool {
	return it.State == StateAccepted || it.State == StateRejected || it.State == StateFailed
}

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

// Round is the number of builder runs so far.
func (it *Item) Round() int {
	n := 0
	for _, r := range it.Runs {
		if r.Agent == "builder" {
			n++
		}
	}
	return n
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
