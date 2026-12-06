package registry

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ddombrow/malachi/coding"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/store"
)

// Agent settings edited on the agents screen are overrides of the built-in
// definitions, kept in the database. An override holds only what differs
// from the default, so a default changed in code still reaches agents that
// were never customised in that respect.

// ThinkingLevels are malachi's standard levels (coding/config.go).
var ThinkingLevels = []string{"off", "minimal", "low", "medium", "high", "xhigh"}

// ToolNames are the malachi built-ins an agent may be given.
func ToolNames() []string { return slices.Clone(coding.BuiltinToolNames) }

// Default returns the named agent as legion defines it, without overrides.
func Default(name string) (Agent, error) { return Get(config.Config{}, name) }

// RoleHash identifies a role prompt's text.
func RoleHash(role string) string {
	if role == "" {
		return ""
	}
	h := sha256.Sum256([]byte(role))
	return hex.EncodeToString(h[:])
}

// Overrides reads every agent's stored override.
func Overrides(st *store.Store) (map[string]config.AgentOverride, error) {
	rows, err := st.DB.Query(`SELECT name, tier, model, thinking, tools, max_cost, role, questions FROM agents`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]config.AgentOverride{}
	for rows.Next() {
		var name string
		var o config.AgentOverride
		var tools, questions sql.NullString
		if err := rows.Scan(&name, &o.Tier, &o.Model, &o.Thinking, &tools, &o.MaxCost, &o.Role, &questions); err != nil {
			return nil, err
		}
		if questions.Valid {
			if err := json.Unmarshal([]byte(questions.String), &o.Questions); err != nil {
				return nil, fmt.Errorf("agent %s questions: %w", name, err)
			}
		}
		if tools.Valid {
			o.Tools = []string{}
			if err := json.Unmarshal([]byte(tools.String), &o.Tools); err != nil {
				return nil, fmt.Errorf("agent %s tools: %w", name, err)
			}
		}
		out[name] = o
	}
	return out, rows.Err()
}

// WithOverrides returns cfg with its agent overrides read from st: the
// configuration a run should use.
func WithOverrides(cfg config.Config, st *store.Store) (config.Config, error) {
	o, err := Overrides(st)
	if err != nil {
		return cfg, err
	}
	cfg.Agents = o
	return cfg, nil
}

// Settings are an agent's full settings as the agents screen edits them.
type Settings struct {
	Tier     string   `json:"tier"`
	Model    string   `json:"model"` // "" uses the tier's model
	Thinking string   `json:"thinking"`
	Tools    []string `json:"tools"`
	MaxCost  float64  `json:"maxCost"`
	Role     string   `json:"role"`
	// Questions are a classifier's.
	Questions []config.Question `json:"questions,omitempty"`
}

// SettingsOf are a's settings.
func SettingsOf(a Agent) Settings {
	return Settings{Tier: a.Tier, Model: a.Model, Thinking: a.Thinking, Tools: a.Tools, MaxCost: a.MaxCost, Role: a.Role, Questions: a.Questions}
}

// Save validates s and stores what differs from name's default. Settings
// that do not apply to the agent's kind are left at their defaults.
func Save(st *store.Store, cfg config.Config, name string, s Settings) error {
	def, err := Default(name)
	if err != nil {
		return err
	}
	if s, err = normalize(cfg.Models, def, s); err != nil {
		return err
	}
	var o config.AgentOverride
	if s.Tier != def.Tier {
		o.Tier = s.Tier
	}
	o.Model = s.Model
	if s.Thinking != def.Thinking {
		o.Thinking = s.Thinking
	}
	if !sameTools(s.Tools, def.Tools) {
		o.Tools = s.Tools
	}
	if s.MaxCost != def.MaxCost {
		o.MaxCost = s.MaxCost
	}
	if s.Role != def.Role {
		o.Role = s.Role
	}
	if !sameQuestions(s.Questions, def.Questions) {
		o.Questions = s.Questions
	}
	return put(st, name, o)
}

// normalize validates s for an agent that would otherwise be inherited,
// whose kind decides which settings apply; the others are set to
// inherited's, so they never count as changes. models are the tiers.
func normalize(models map[string]string, inherited Agent, s Settings) (Settings, error) {
	s.Tier, s.Model, s.Thinking = strings.TrimSpace(s.Tier), strings.TrimSpace(s.Model), strings.TrimSpace(s.Thinking)
	if _, ok := models[s.Tier]; !ok {
		return s, fmt.Errorf("no tier %q: config.json's models name the tiers", s.Tier)
	}
	if s.Model != "" && !strings.Contains(s.Model, "/") {
		return s, fmt.Errorf("model %q: want provider/model, as in config.json", s.Model)
	}
	switch inherited.Kind {
	case KindEmbedding:
		s.Thinking, s.Tools, s.MaxCost, s.Role, s.Questions = inherited.Thinking, inherited.Tools, inherited.MaxCost, inherited.Role, inherited.Questions
		return s, nil
	case KindClassifier:
		s.Thinking, s.Tools, s.MaxCost, s.Role = inherited.Thinking, inherited.Tools, inherited.MaxCost, inherited.Role
		s.Questions = CleanQuestions(s.Questions)
		return s, ValidateQuestions(s.Questions)
	}
	s.Questions = inherited.Questions
	if !slices.Contains(ThinkingLevels, s.Thinking) {
		return s, fmt.Errorf("thinking %q: want one of %s", s.Thinking, strings.Join(ThinkingLevels, ", "))
	}
	for _, t := range s.Tools {
		if !slices.Contains(coding.BuiltinToolNames, t) {
			return s, fmt.Errorf("no malachi tool %q", t)
		}
	}
	s.Tools = order(s.Tools)
	if s.MaxCost <= 0 || s.MaxCost > 100 {
		return s, errors.New("a cost cap between $0 and $100 per run is needed: it is what keeps a run inside the budget")
	}
	s.Role = strings.ReplaceAll(s.Role, "\r\n", "\n")
	if strings.TrimSpace(s.Role) == "" {
		return s, errors.New("an agent needs a role prompt; reset to get the default back")
	}
	return s, nil
}

func sameTools(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	sort.Strings(a)
	sort.Strings(b)
	return slices.Equal(a, b)
}

func sameQuestions(a, b []config.Question) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y) || (len(a) == 0 && len(b) == 0)
}

// order keeps tools in malachi's order, without repeats.
func order(tools []string) []string {
	out := []string{}
	for _, t := range coding.BuiltinToolNames {
		if slices.Contains(tools, t) {
			out = append(out, t)
		}
	}
	return out
}

func put(st *store.Store, name string, o config.AgentOverride) error {
	if o.Tier == "" && o.Model == "" && o.Thinking == "" && o.Tools == nil && o.MaxCost == 0 && o.Role == "" && o.Questions == nil {
		return Reset(st, name)
	}
	var tools, questions any
	if o.Tools != nil {
		b, err := json.Marshal(o.Tools)
		if err != nil {
			return err
		}
		tools = string(b)
	}
	if o.Questions != nil {
		b, err := json.Marshal(o.Questions)
		if err != nil {
			return err
		}
		questions = string(b)
	}
	_, err := st.DB.Exec(`INSERT INTO agents (name, tier, model, thinking, tools, max_cost, role, questions, updated) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET tier = excluded.tier, model = excluded.model, thinking = excluded.thinking,
			tools = excluded.tools, max_cost = excluded.max_cost, role = excluded.role, questions = excluded.questions, updated = excluded.updated`,
		name, o.Tier, o.Model, o.Thinking, tools, o.MaxCost, o.Role, questions, store.Time(time.Now()))
	return err
}

// Reset drops name's override: the agent is back to legion's definition.
func Reset(st *store.Store, name string) error {
	if _, err := Default(name); err != nil {
		return err
	}
	_, err := st.DB.Exec(`DELETE FROM agents WHERE name = ?`, name)
	return err
}

// ImportLegacy copies config.json's agent overrides into the database,
// once.
func ImportLegacy(st *store.Store, cfg config.Config) error {
	const key = "config_agents_imported"
	if done, err := st.Meta(key); err != nil || done != "" {
		return err
	}
	names := make([]string, 0, len(cfg.Agents))
	for n := range cfg.Agents {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if _, err := Default(n); err != nil {
			continue // an agent legion no longer has
		}
		if err := put(st, n, cfg.Agents[n]); err != nil {
			return fmt.Errorf("importing agent %s: %w", n, err)
		}
	}
	return st.SetMeta(key, store.Time(time.Now()))
}

// CleanQuestions trims what a form sends: spaces, empty options and levels.
func CleanQuestions(qs []config.Question) []config.Question {
	out := make([]config.Question, 0, len(qs))
	for _, q := range qs {
		q.Name = strings.TrimSpace(q.Name)
		q.Type = strings.TrimSpace(q.Type)
		q.Instructions = strings.TrimSpace(q.Instructions)
		q.Yes, q.No = strings.TrimSpace(q.Yes), strings.TrimSpace(q.No)
		var opts []config.Option
		for _, o := range q.Options {
			o.Name, o.Meaning = strings.TrimSpace(o.Name), strings.TrimSpace(o.Meaning)
			if o.Name != "" || o.Meaning != "" {
				opts = append(opts, o)
			}
		}
		var levels []string
		for _, l := range q.Levels {
			if l = strings.TrimSpace(l); l != "" {
				levels = append(levels, l)
			}
		}
		// Keep only what the type uses.
		q.Options, q.Levels = nil, nil
		switch q.Type {
		case QuestionChoice:
			q.Options = opts
			q.Yes, q.No = "", ""
		case QuestionScore:
			q.Levels = levels
			q.Yes, q.No = "", ""
		}
		out = append(out, q)
	}
	return out
}
