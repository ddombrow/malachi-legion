package item

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ddombrow/malachi-legion/internal/store"
)

// Load reads the item whose id is id or starts with it.
func Load(st *store.Store, id string) (*Item, error) {
	if id == "" {
		return nil, errors.New("no item id")
	}
	rows, err := st.DB.Query(`SELECT id FROM items WHERE id = ?1 OR substr(id, 1, length(?1)) = ?1 ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	var match []string
	for rows.Next() {
		var x string
		if err := rows.Scan(&x); err != nil {
			rows.Close()
			return nil, err
		}
		if x == id {
			match = []string{x}
			break
		}
		match = append(match, x)
	}
	rows.Close()
	switch len(match) {
	case 0:
		return nil, fmt.Errorf("no item %q", id)
	case 1:
		return load(st, match[0])
	}
	return nil, fmt.Errorf("%q matches %d items", id, len(match))
}

// List returns item ids, oldest first.
func List(st *store.Store) ([]string, error) {
	rows, err := st.DB.Query(`SELECT id FROM items ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func load(st *store.Store, id string) (*Item, error) {
	it := &Item{st: st, dir: filepath.Join(itemsDir(st.Home), id)}
	var created, updated string
	err := st.DB.QueryRow(`SELECT id, project, repo, base, branch, request, state, round, created, updated, error, feedback, spec_attempts, spec_problem
		FROM items WHERE id = ?`, id).Scan(&it.ID, &it.Project, &it.Repo, &it.Base, &it.Branch, &it.Request, &it.State, &it.Round, &created, &updated, &it.Error, &it.Feedback, &it.SpecAttempts, &it.SpecProblem)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("no item %q", id)
	}
	if err != nil {
		return nil, err
	}
	if it.Created, err = store.ParseTime(created); err != nil {
		return nil, err
	}
	if it.Updated, err = store.ParseTime(updated); err != nil {
		return nil, err
	}

	err = each(st, `SELECT agent, round, model, thinking, tier, tools, max_cost, role, started, ended, usage, cost, cost_known, cost_source, turns, session, log, outcome, error FROM runs WHERE item = ? ORDER BY seq`, id, func(rows *sql.Rows) error {
		var r Run
		var started, ended, usage, tools string
		if err := rows.Scan(&r.Agent, &r.Round, &r.Model, &r.Thinking, &r.Tier, &tools, &r.MaxCost, &r.Role, &started, &ended, &usage, &r.Cost, &r.CostKnown, &r.CostSource, &r.Turns, &r.Session, &r.Log, &r.Outcome, &r.Error); err != nil {
			return err
		}
		if err := times(&r.Started, started, &r.Ended, ended); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(usage), &r.Usage); err != nil {
			return fmt.Errorf("run usage: %w", err)
		}
		if err := json.Unmarshal([]byte(tools), &r.Tools); err != nil {
			return fmt.Errorf("run tools: %w", err)
		}
		if len(r.Tools) == 0 {
			r.Tools = nil
		}
		it.Runs = append(it.Runs, r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = each(st, `SELECT kind, label, command, at, exit_code, passed, output, tampered FROM checks WHERE item = ? ORDER BY seq`, id, func(rows *sql.Rows) error {
		var c Checks
		var at, tampered string
		if err := rows.Scan(&c.Kind, &c.Label, &c.Command, &at, &c.ExitCode, &c.Passed, &c.Output, &tampered); err != nil {
			return err
		}
		if err := times(&c.At, at); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(tampered), &c.Tampered); err != nil {
			return fmt.Errorf("checks tampered: %w", err)
		}
		if len(c.Tampered) == 0 {
			c.Tampered = nil // as recorded: none
		}
		it.Checks = append(it.Checks, c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = each(st, `SELECT checkpoint, round, decision, reason, override, at FROM decisions WHERE item = ? ORDER BY seq`, id, func(rows *sql.Rows) error {
		var d Decision
		var at string
		if err := rows.Scan(&d.Checkpoint, &d.Round, &d.Decision, &d.Reason, &d.Override, &at); err != nil {
			return err
		}
		if err := times(&d.At, at); err != nil {
			return err
		}
		it.Decisions = append(it.Decisions, d)
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = each(st, `SELECT from_state, to_state, event, round, note, at FROM transitions WHERE item = ? ORDER BY seq`, id, func(rows *sql.Rows) error {
		var t Transition
		var at string
		if err := rows.Scan(&t.From, &t.To, &t.Event, &t.Round, &t.Note, &at); err != nil {
			return err
		}
		if err := times(&t.At, at); err != nil {
			return err
		}
		it.Transitions = append(it.Transitions, t)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return it, nil
}

// Save writes the whole record in one transaction.
func (it *Item) Save() error {
	it.Updated = time.Now()
	return it.st.Tx(func(tx *sql.Tx) error { return it.write(tx) })
}

func (it *Item) write(tx *sql.Tx) error {
	_, err := tx.Exec(`INSERT INTO items (id, project, repo, base, branch, request, state, round, created, updated, error, feedback, spec_attempts, spec_problem)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET project = excluded.project, repo = excluded.repo, base = excluded.base, branch = excluded.branch,
			request = excluded.request, state = excluded.state, round = excluded.round, created = excluded.created, updated = excluded.updated, error = excluded.error,
			feedback = excluded.feedback, spec_attempts = excluded.spec_attempts, spec_problem = excluded.spec_problem`,
		it.ID, it.Project, it.Repo, it.Base, it.Branch, it.Request, string(it.State), it.Round, store.Time(it.Created), store.Time(it.Updated),
		it.Error, it.Feedback, it.SpecAttempts, it.SpecProblem)
	if err != nil {
		return err
	}
	// Runs, checks and decisions are rewritten whole: a handful per item.
	for _, t := range []string{"runs", "checks", "decisions", "transitions"} {
		if _, err := tx.Exec(`DELETE FROM `+t+` WHERE item = ?`, it.ID); err != nil {
			return err
		}
	}
	for i, r := range it.Runs {
		usage, err := json.Marshal(r.Usage)
		if err != nil {
			return err
		}
		tools, err := json.Marshal(nonNil(r.Tools))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO runs (item, seq, agent, round, model, thinking, tier, tools, max_cost, role, started, ended, usage, cost, cost_known, cost_source, turns, session, log, outcome, error)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			it.ID, i, r.Agent, r.Round, r.Model, r.Thinking, r.Tier, string(tools), r.MaxCost, r.Role, store.Time(r.Started), store.Time(r.Ended), string(usage), r.Cost, r.CostKnown, r.CostSource, r.Turns, r.Session, r.Log, r.Outcome, r.Error); err != nil {
			return err
		}
	}
	for i, c := range it.Checks {
		tampered, err := json.Marshal(nonNil(c.Tampered))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO checks (item, seq, kind, label, command, at, exit_code, passed, output, tampered) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			it.ID, i, c.Kind, c.Label, c.Command, store.Time(c.At), c.ExitCode, c.Passed, c.Output, string(tampered)); err != nil {
			return err
		}
	}
	for i, d := range it.Decisions {
		if _, err := tx.Exec(`INSERT INTO decisions (item, seq, checkpoint, round, decision, reason, override, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			it.ID, i, d.Checkpoint, d.Round, d.Decision, d.Reason, d.Override, store.Time(d.At)); err != nil {
			return err
		}
	}
	for i, t := range it.Transitions {
		if _, err := tx.Exec(`INSERT INTO transitions (item, seq, from_state, to_state, event, round, note, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			it.ID, i, string(t.From), string(t.To), t.Event, t.Round, t.Note, store.Time(t.At)); err != nil {
			return err
		}
	}
	return nil
}

// ImportLegacy moves items recorded as item.json files, from before the
// database, into it. Each file is renamed item.json.imported once its
// record is in, so the database stays the one source of truth.
func ImportLegacy(st *store.Store) (int, error) {
	ents, err := os.ReadDir(itemsDir(st.Home))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range ents {
		path := filepath.Join(itemsDir(st.Home), e.Name(), "item.json")
		b, err := os.ReadFile(path)
		if !e.IsDir() || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return n, err
		}
		if _, err := load(st, e.Name()); err != nil {
			it := &Item{st: st, dir: filepath.Join(itemsDir(st.Home), e.Name())}
			if err := json.Unmarshal(b, it); err != nil {
				return n, fmt.Errorf("%s: %w", path, err)
			}
			if it.ID != e.Name() {
				return n, fmt.Errorf("%s: id %q does not match its directory", path, it.ID)
			}
			// Keep Updated as recorded: Save would stamp it now.
			if err := st.Tx(func(tx *sql.Tx) error { return it.write(tx) }); err != nil {
				return n, fmt.Errorf("import %s: %w", it.ID, err)
			}
			n++
		}
		if err := os.Rename(path, path+".imported"); err != nil {
			return n, err
		}
	}
	return n, nil
}

func each(st *store.Store, q, id string, f func(*sql.Rows) error) error {
	rows, err := st.DB.Query(q, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := f(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// times parses pairs of (destination, column).
func times(pairs ...any) error {
	for i := 0; i < len(pairs); i += 2 {
		t, err := store.ParseTime(pairs[i+1].(string))
		if err != nil {
			return err
		}
		*pairs[i].(*time.Time) = t
	}
	return nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
