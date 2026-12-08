// Package config holds legion's settings: where state lives, which model
// serves each tier, and the knobs of the pipeline.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/coding"
)

// Tiers name what a model is for, so agents ask for a tier, never a model,
// and swapping a model is one line of config.
const (
	TierStrong    = "strong"    // scarce: spec writing, escalations
	TierWork      = "work"      // the workhorse: building, verifying
	TierCheap     = "cheap"     // summaries, small chores
	TierDecision  = "decision"  // classification (stretch)
	TierEmbedding = "embedding" // memory of past items (stretch)
)

type Config struct {
	// Models maps a tier to a malachi model reference ("provider/model").
	Models map[string]string `json:"models"`
	// Prices are USD per million tokens, by model reference. A model without
	// one has no known cost, and no budget can be enforced on it.
	Prices map[string]Price `json:"prices,omitempty"`
	// Agents override the registry's built-in definitions by name. legion
	// imports these into its database once; after that the agents screen
	// edits them there, and this field is not read.
	Agents map[string]AgentOverride `json:"agents,omitempty"`
	// Repos holds per-repository settings, keyed by path ("~/" allowed).
	// Projects (internal/project) have taken over: legion imports these as
	// projects once, and uses them only for a repository with no project.
	Repos map[string]Repo `json:"repos,omitempty"`
	// MaxBuildRounds bounds build → verify loops before a human is asked.
	MaxBuildRounds int `json:"maxBuildRounds"`
	// MaxSpecAttempts bounds how often legion sends a spec back to the spec
	// agent on its own (invalid checks) before showing it to a human anyway.
	MaxSpecAttempts int `json:"maxSpecAttempts"`
	// MaxCheckAttempts bounds the check writer's runs for one version of
	// the spec: legion sends invalid checks back, and the verifier
	// defective ones, until then.
	MaxCheckAttempts int `json:"maxCheckAttempts"`
	// FinalReview has the strong-tier reviewer judge work that passed
	// everything else, against the original request, before a human sees it.
	FinalReview bool `json:"finalReview"`
	// CheckTimeoutSeconds bounds one run of an item's checks.
	CheckTimeoutSeconds int `json:"checkTimeoutSeconds"`
	// NotifyCommand runs under "sh -c" when an item needs a human, with the
	// LEGION_ITEM, LEGION_TITLE, LEGION_PROJECT, LEGION_NEED and LEGION_URL
	// environment variables set. Only legion serve runs it.
	NotifyCommand string `json:"notifyCommand,omitempty"`
}

type AgentOverride struct {
	Tier string `json:"tier,omitempty"`
	// Model pins one agent to a model, bypassing its tier: for example a
	// verifier from a different model family than the builder.
	Model    string   `json:"model,omitempty"`
	Thinking string   `json:"thinking,omitempty"`
	Tools    []string `json:"tools,omitempty"`
	// MaxCost aborts a run of this agent once it has cost this many USD.
	MaxCost float64 `json:"maxCost,omitempty"`
	// Role replaces the role prompt that opens the agent's system prompt.
	Role string `json:"role,omitempty"`
	// Questions replace a classifier's questions.
	Questions []Question `json:"questions,omitempty"`
}

// Question is one typed question a classifier asks a decision model about
// a work order. Name keys its answer.
type Question struct {
	Name         string `json:"name"`
	Type         string `json:"type"` // choice, score, yesno
	Instructions string `json:"instructions"`
	// Options are a choice's answers, in order (choice).
	Options []Option `json:"options,omitempty"`
	// Levels are a score's scale, lowest first (score).
	Levels []string `json:"levels,omitempty"`
	// Yes and No say what each answer means (yesno; optional).
	Yes string `json:"yes,omitempty"`
	No  string `json:"no,omitempty"`
}

// Option is one answer to a choice question and what it means.
type Option struct {
	Name    string `json:"name"`
	Meaning string `json:"meaning,omitempty"`
}

// Repo is how legion checks work in one repository. Commands run from the
// worktree root in the sandbox, with no network.
type Repo struct {
	// Syntax checks that the spec's test files parse; legion appends their
	// paths. Run before a human sees the spec. Example: "gofmt -l -e".
	Syntax string `json:"syntax,omitempty"`
	// Gate is the repository's own quality bar, run by legion on every
	// round, independent of the spec's checks. Example: "just ci".
	Gate string `json:"gate,omitempty"`
	// Links are gitignored directories symlinked from the main checkout
	// into each worktree, read-only, so the gate can run offline. Example:
	// "web/node_modules". They are never committed.
	Links []string `json:"links,omitempty"`
}

// Repo returns the settings for the repository at path. Without any, a Go
// module gets a gofmt syntax check and no gate.
func (c Config) Repo(path string) Repo {
	home, _ := os.UserHomeDir()
	for k, r := range c.Repos {
		if strings.HasPrefix(k, "~/") {
			k = filepath.Join(home, k[2:])
		}
		if filepath.Clean(k) == filepath.Clean(path) {
			return r
		}
	}
	var r Repo
	if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
		r.Syntax = "gofmt -l -e"
	}
	return r
}

// Price is USD per million tokens. Cache prices left at zero are charged at
// the input price: an overestimate, never an under-.
type Price struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead,omitempty"`
	CacheWrite float64 `json:"cacheWrite,omitempty"`
}

// Cost prices usage on model; ok is false when the model has no price.
// ReportsCost reports whether model's malachi provider puts each reply's
// cost in its usage (its reportsCost setting: OpenCode Go's list price,
// OpenRouter's charge), so its runs need no entry in Prices for a cost cap
// to hold. It reads malachi's settings each time, so an edit there counts
// at once.
var ReportsCost = func(model string) bool {
	settings, err := coding.LoadSettings(coding.Home())
	if err != nil {
		return false
	}
	pc, _, err := settings.ResolveModel(model)
	return err == nil && pc.ReportsCost != nil && *pc.ReportsCost
}

// CostReporting lists the malachi providers that report each reply's cost.
func CostReporting() []string {
	settings, err := coding.LoadSettings(coding.Home())
	if err != nil {
		return nil
	}
	var out []string
	for name, pc := range settings.ProviderConfigs() {
		if pc.ReportsCost != nil && *pc.ReportsCost {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// Priced reports whether runs on model get a price: from the gateway, or
// from Prices.
func (c Config) Priced(model string) bool {
	if _, ok := c.Prices[model]; ok {
		return true
	}
	return ReportsCost(model)
}

func (c Config) Cost(model string, u agent.Usage) (cost float64, ok bool) {
	p, ok := c.Prices[model]
	if !ok {
		return 0, false
	}
	cr, cw := p.CacheRead, p.CacheWrite
	if cr == 0 {
		cr = p.Input
	}
	if cw == 0 {
		cw = p.Input
	}
	return (float64(u.Input)*p.Input + float64(u.Output)*p.Output +
		float64(u.CacheRead)*cr + float64(u.CacheWrite)*cw) / 1e6, true
}

func Default() Config {
	return Config{
		Models: map[string]string{
			TierStrong:    "opencode-go/gemini-4-argon",
			TierWork:      "opencode-go/grok-4.7",
			TierCheap:     "opencode-go/gpt-6-luna",
			TierDecision:  "opencode-go/gemini-decision-1",
			TierEmbedding: "opencode-go/gemini-embedding-2",
		},
		// List prices from OpenCode Go's model list. Grok and GPT charge more
		// past a long context (grok 4/12 over 200k tokens, gpt 0.2/0.75 over
		// 272k); these are the prices below it.
		Prices: map[string]Price{
			"opencode-go/gemini-4-argon": {Input: 4, Output: 20, CacheRead: 0.2},
			"opencode-go/grok-4.7":       {Input: 2, Output: 6, CacheRead: 0.5},
			"opencode-go/gpt-6-luna":     {Input: 0.1, Output: 0.5, CacheRead: 0.01, CacheWrite: 0.125},
			// From OpenCode Go's list_cost on recorded replies (malachi's
			// testdata): 6 tokens for $0.0000012; 234 for $0.0000234.
			// Decision replies are probabilities, with no output tokens.
			"opencode-go/gemini-embedding-2": {Input: 0.2},
			"opencode-go/gemini-decision-1":  {Input: 0.1},
		},
		MaxBuildRounds:      3,
		MaxSpecAttempts:     3,
		MaxCheckAttempts:    3,
		FinalReview:         true,
		CheckTimeoutSeconds: 600,
	}
}

// Home is legion's state directory: $LEGION_HOME, else ~/.legion.
func Home() string {
	if h := os.Getenv("LEGION_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".legion")
}

// Load reads Home()/config.json over the defaults. A missing file is the
// defaults.
func Load() (Config, error) {
	c := Default()
	b, err := os.ReadFile(filepath.Join(Home(), "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("config.json: %w", err)
	}
	// Unmarshal merges into the defaults' maps; these guard "null".
	if c.Models == nil {
		c.Models = map[string]string{}
	}
	if c.Prices == nil {
		c.Prices = map[string]Price{}
	}
	for tier, model := range Default().Models {
		if c.Models[tier] == "" {
			c.Models[tier] = model
		}
	}
	for model, p := range Default().Prices {
		if _, ok := c.Prices[model]; !ok {
			c.Prices[model] = p
		}
	}
	return c, nil
}

// Model resolves a tier to its model reference.
func (c Config) Model(tier string) (string, error) {
	m, ok := c.Models[tier]
	if !ok || m == "" {
		return "", fmt.Errorf("no model configured for tier %q", tier)
	}
	return m, nil
}
