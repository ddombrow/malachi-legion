package registry

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/store"
)

// Agent settings come in three layers: legion's definitions, the global
// overrides on the agents screen, and a project's overrides on its own
// settings page, each setting by itself. A project also maps tiers to its
// own models. Each layer stores only what differs from the one below it,
// so a change below still reaches every setting a layer above left alone.

// ProjectOverride is one agent's overrides in a project; nil inherits.
type ProjectOverride struct {
	Tier, Model, Thinking, Role *string
	Tools                       *[]string
	MaxCost                     *float64
	Questions                   *[]config.Question
}

func (o ProjectOverride) empty() bool {
	return o.Tier == nil && o.Model == nil && o.Thinking == nil && o.Role == nil && o.Tools == nil && o.MaxCost == nil && o.Questions == nil
}

func (o ProjectOverride) apply(a Agent) Agent {
	if o.Tier != nil {
		a.Tier = *o.Tier
	}
	if o.Model != nil {
		a.Model = *o.Model
	}
	if o.Thinking != nil {
		a.Thinking = *o.Thinking
	}
	if o.Role != nil {
		a.Role = *o.Role
	}
	if o.Tools != nil {
		a.Tools = *o.Tools
	}
	if o.MaxCost != nil {
		a.MaxCost = *o.MaxCost
	}
	if o.Questions != nil {
		a.Questions = *o.Questions
	}
	return a
}

// Setup is the agent configuration for one project ("" for none): the
// tiers' models and every agent, all three layers applied.
type Setup struct {
	// Cfg has the global overrides in Agents and the project's tiers in
	// Models.
	Cfg     config.Config
	Project string
	over    map[string]ProjectOverride
	tiers   map[string]string // the project's own, by tier
}

// Load reads the setup for project pid; "" is the global one.
func Load(cfg config.Config, st *store.Store, pid string) (Setup, error) {
	s := Setup{Project: pid}
	var err error
	if s.Cfg, err = WithOverrides(cfg, st); err != nil {
		return s, err
	}
	s.Cfg.Models = maps.Clone(cfg.Models)
	if pid == "" {
		return s, nil
	}
	if s.tiers, err = ProjectTiers(st, pid); err != nil {
		return s, err
	}
	for t, m := range s.tiers {
		if _, ok := s.Cfg.Models[t]; ok {
			s.Cfg.Models[t] = m
		}
	}
	s.over, err = projectOverrides(st, pid)
	return s, err
}

// Inherited is the agent as the project finds it: legion's definition with
// the global overrides.
func (s Setup) Inherited(name string) (Agent, error) { return Get(s.Cfg, name) }

// Get is the agent as the project's runs get it.
func (s Setup) Get(name string) (Agent, error) {
	a, err := Get(s.Cfg, name)
	if err != nil {
		return a, err
	}
	return s.over[name].apply(a), nil
}

// All is every agent as the project's runs get them, by name.
func (s Setup) All() []Agent {
	var out []Agent
	for _, b := range builtin {
		a, _ := s.Get(b.Name)
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Resolved is an agent with the model it serves on.
type Resolved struct {
	Agent
	Serves string `json:"serves"`
}

// Resolved is every agent in this setup with its model.
func (s Setup) Resolved() []Resolved {
	var out []Resolved
	for _, a := range s.All() {
		m, _ := s.Model(a)
		out = append(out, Resolved{a, m})
	}
	return out
}

// Model is the model a serves on in this setup.
func (s Setup) Model(a Agent) (string, error) { return ResolveModel(s.Cfg, a) }

// Overridden reports whether the project overrides agent name.
func (s Setup) Overridden(name string) bool { return !s.over[name].empty() }

// OwnTier returns the project's own model for tier, if it maps one.
func (s Setup) OwnTier(tier string) (string, bool) { m, ok := s.tiers[tier]; return m, ok }

// --- storage --------------------------------------------------------------

func projectOverrides(st *store.Store, pid string) (map[string]ProjectOverride, error) {
	rows, err := st.DB.Query(`SELECT name, tier, model, thinking, tools, max_cost, role, questions FROM project_agents WHERE project = ?`, pid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ProjectOverride{}
	for rows.Next() {
		var name string
		var tier, model, thinking, tools, role, questions sql.NullString
		var maxCost sql.NullFloat64
		if err := rows.Scan(&name, &tier, &model, &thinking, &tools, &maxCost, &role, &questions); err != nil {
			return nil, err
		}
		o := ProjectOverride{Tier: str(tier), Model: str(model), Thinking: str(thinking), Role: str(role)}
		if maxCost.Valid {
			o.MaxCost = &maxCost.Float64
		}
		if tools.Valid {
			t := []string{}
			if err := json.Unmarshal([]byte(tools.String), &t); err != nil {
				return nil, fmt.Errorf("project %s agent %s tools: %w", pid, name, err)
			}
			o.Tools = &t
		}
		if questions.Valid {
			var q []config.Question
			if err := json.Unmarshal([]byte(questions.String), &q); err != nil {
				return nil, fmt.Errorf("project %s agent %s questions: %w", pid, name, err)
			}
			o.Questions = &q
		}
		out[name] = o
	}
	return out, rows.Err()
}

func str(n sql.NullString) *string {
	if !n.Valid {
		return nil
	}
	return &n.String
}

// SaveProject validates s for agent name in project pid and stores what
// differs from what the project inherits.
func SaveProject(st *store.Store, cfg config.Config, pid, name string, s Settings) error {
	if pid == "" {
		return Save(st, cfg, name, s)
	}
	setup, err := Load(cfg, st, pid)
	if err != nil {
		return err
	}
	in, err := setup.Inherited(name)
	if err != nil {
		return err
	}
	if s, err = normalize(setup.Cfg.Models, in, s); err != nil {
		return err
	}
	var o ProjectOverride
	if s.Tier != in.Tier {
		o.Tier = &s.Tier
	}
	if s.Model != in.Model {
		o.Model = &s.Model
	}
	if s.Thinking != in.Thinking {
		o.Thinking = &s.Thinking
	}
	if s.Role != in.Role {
		o.Role = &s.Role
	}
	if !sameTools(s.Tools, in.Tools) {
		o.Tools = &s.Tools
	}
	if s.MaxCost != in.MaxCost {
		o.MaxCost = &s.MaxCost
	}
	if !sameQuestions(s.Questions, in.Questions) {
		o.Questions = &s.Questions
	}
	if o.empty() {
		return ResetProject(st, pid, name)
	}
	var tools, questions any
	if o.Tools != nil {
		b, _ := json.Marshal(*o.Tools)
		tools = string(b)
	}
	if o.Questions != nil {
		b, _ := json.Marshal(*o.Questions)
		questions = string(b)
	}
	_, err = st.DB.Exec(`INSERT INTO project_agents (project, name, tier, model, thinking, tools, max_cost, role, questions, updated)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (project, name) DO UPDATE SET tier = excluded.tier, model = excluded.model, thinking = excluded.thinking,
			tools = excluded.tools, max_cost = excluded.max_cost, role = excluded.role, questions = excluded.questions, updated = excluded.updated`,
		pid, name, nullable(o.Tier), nullable(o.Model), nullable(o.Thinking), tools, nullableF(o.MaxCost), nullable(o.Role), questions, store.Time(time.Now()))
	return err
}

func nullable(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullableF(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// ResetProject drops a project's overrides of agent name.
func ResetProject(st *store.Store, pid, name string) error {
	if pid == "" {
		return Reset(st, name)
	}
	if _, err := Default(name); err != nil {
		return err
	}
	_, err := st.DB.Exec(`DELETE FROM project_agents WHERE project = ? AND name = ?`, pid, name)
	return err
}

// ProjectTiers are the tiers project pid maps to its own models.
func ProjectTiers(st *store.Store, pid string) (map[string]string, error) {
	rows, err := st.DB.Query(`SELECT tier, model FROM project_tiers WHERE project = ?`, pid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var t, m string
		if err := rows.Scan(&t, &m); err != nil {
			return nil, err
		}
		out[t] = m
	}
	return out, rows.Err()
}

// SaveProjectTiers sets project pid's models for tiers: a tier left empty,
// or set to config.json's model, follows config.json.
func SaveProjectTiers(st *store.Store, cfg config.Config, pid string, tiers map[string]string) error {
	for t := range tiers {
		if _, ok := cfg.Models[t]; !ok {
			return fmt.Errorf("no tier %q: config.json's models name the tiers", t)
		}
	}
	return st.Tx(func(tx *sql.Tx) error {
		for t, global := range cfg.Models {
			m := strings.TrimSpace(tiers[t])
			if m == "" || m == global {
				if _, err := tx.Exec(`DELETE FROM project_tiers WHERE project = ? AND tier = ?`, pid, t); err != nil {
					return err
				}
				continue
			}
			if !strings.Contains(m, "/") {
				return fmt.Errorf("%s tier: model %q: want provider/model", t, m)
			}
			if _, err := tx.Exec(`INSERT INTO project_tiers (project, tier, model, updated) VALUES (?, ?, ?, ?)
				ON CONFLICT (project, tier) DO UPDATE SET model = excluded.model, updated = excluded.updated`, pid, t, m, store.Time(time.Now())); err != nil {
				return err
			}
		}
		return nil
	})
}

// Overriders maps each agent to the projects that override it.
func Overriders(st *store.Store) (map[string][]string, error) {
	rows, err := st.DB.Query(`SELECT name, project FROM project_agents ORDER BY project`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var n, p string
		if err := rows.Scan(&n, &p); err != nil {
			return nil, err
		}
		out[n] = append(out[n], p)
	}
	return out, rows.Err()
}
