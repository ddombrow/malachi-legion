// Package registry defines legion's agents: what each is for, which model
// tier serves it, and which malachi tools it gets. An agent asks for a tier,
// never a model; config maps tiers to models.
package registry

import (
	"embed"
	"fmt"
	"sort"

	"github.com/ddombrow/malachi-legion/internal/config"
)

//go:embed roles/*.md
var roles embed.FS

// Kinds of agent. A coding agent is a malachi session with tools; a
// classifier asks a decision model typed questions and gets probabilities
// back; an embedder is only a model, turning text into vectors.
const (
	KindCoding     = "coding"
	KindClassifier = "classifier"
	KindEmbedding  = "embedding"
)

type Agent struct {
	Name     string
	Kind     string
	Purpose  string
	Tier     string
	Model    string // pinned by config; empty means the tier's model
	Thinking string
	MaxCost  float64  // USD per run; enforced when the model has a price
	Tools    []string // malachi built-ins; see coding.Options.Tools
	Role     string   // opens the system prompt
	// Questions are what a classifier asks about each work order.
	Questions []config.Question
}

var builtin = []Agent{
	{
		Name:      "classifier",
		Kind:      KindClassifier,
		Purpose:   "asks a decision model typed questions about each work order, for routing and memory (not used by the pipeline yet)",
		Tier:      config.TierDecision,
		Questions: DefaultQuestions,
	},
	{
		Name:    "embedder",
		Kind:    KindEmbedding,
		Purpose: "turns work orders and specs into vectors, so legion can find past work like a new order (not used by the pipeline yet)",
		Tier:    config.TierEmbedding,
	},
	{
		Name:     "scout",
		Purpose:  "explores the repository and briefs the spec agent, so the strong model reads less",
		Tier:     config.TierWork,
		Thinking: "low",
		MaxCost:  0.50,
		// Read-only: its brief is its final message, which legion saves.
		Tools: []string{"read", "grep", "glob"},
	},
	{
		Name:     "spec",
		Purpose:  "turns a request into SPEC.md, with acceptance criteria the check writer can test",
		Tier:     config.TierStrong,
		Thinking: "medium",
		MaxCost:  1.50,
		// No bash: it reads the code and writes the spec. The check writer
		// turns the spec into tests, and runs them.
		Tools: []string{"read", "grep", "glob", "write", "edit"},
	},
	{
		Name:     "checker",
		Purpose:  "turns the spec's acceptance criteria into tests, running them until they fail only for want of the work",
		Tier:     config.TierWork,
		Thinking: "medium",
		MaxCost:  0.75,
		// bash, sandboxed, in a clean checkout of the base commit: it runs
		// what it writes. legion keeps only the new files it leaves there.
		Tools: []string{"read", "grep", "glob", "bash", "edit", "write"},
	},
	{
		Name:     "builder",
		Purpose:  "implements the approved spec in its own worktree until the checks pass",
		Tier:     config.TierWork,
		Thinking: "medium",
		MaxCost:  1.00,
		Tools:    []string{"read", "grep", "glob", "bash", "edit", "write", "jobs"},
	},
	{
		Name:     "reviewer",
		Purpose:  "a final pass by the strong model: does work that passed everything meet the original request?",
		Tier:     config.TierStrong,
		Thinking: "medium",
		MaxCost:  0.40,
		// Read-only, and handed the request, spec and diff in its prompt, so
		// it needs few turns.
		Tools: []string{"read", "grep", "glob"},
	},
	{
		Name:     "verifier",
		Purpose:  "judges the builder's diff against the spec with fresh eyes",
		Tier:     config.TierWork,
		Thinking: "medium",
		MaxCost:  0.50,
		Tools:    []string{"read", "grep", "glob", "bash"},
	},
}

// Get returns the named agent with cfg's overrides applied.
func Get(cfg config.Config, name string) (Agent, error) {
	for _, a := range builtin {
		if a.Name != name {
			continue
		}
		if a.Kind == "" {
			a.Kind = KindCoding
		}
		if a.Kind == KindCoding { // only a session has a role prompt
			b, err := roles.ReadFile("roles/" + name + ".md")
			if err != nil {
				return a, err
			}
			a.Role = string(b)
		}
		if o, ok := cfg.Agents[name]; ok {
			if o.Tier != "" {
				a.Tier = o.Tier
			}
			a.Model = o.Model
			if o.Thinking != "" {
				a.Thinking = o.Thinking
			}
			if o.Tools != nil {
				a.Tools = o.Tools
			}
			if o.MaxCost > 0 {
				a.MaxCost = o.MaxCost
			}
			if o.Role != "" {
				a.Role = o.Role
			}
			if o.Questions != nil {
				a.Questions = o.Questions
			}
		}
		return a, nil
	}
	return Agent{}, fmt.Errorf("no agent %q", name)
}

// All lists the agents, overrides applied, by name.
func All(cfg config.Config) []Agent {
	var out []Agent
	for _, a := range builtin {
		a, _ = Get(cfg, a.Name)
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ResolveModel is the model a serves on: its pinned model, else its tier's.
func ResolveModel(cfg config.Config, a Agent) (string, error) {
	if a.Model != "" {
		return a.Model, nil
	}
	return cfg.Model(a.Tier)
}
