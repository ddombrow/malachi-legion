// Package config holds legion's settings: where state lives, which model
// serves each tier, and the knobs of the pipeline.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ddombrow/malachi/agent"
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
	// Agents override the registry's built-in definitions by name.
	Agents map[string]AgentOverride `json:"agents,omitempty"`
	// MaxBuildRounds bounds build → verify loops before a human is asked.
	MaxBuildRounds int `json:"maxBuildRounds"`
	// CheckTimeoutSeconds bounds one run of an item's checks.
	CheckTimeoutSeconds int `json:"checkTimeoutSeconds"`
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
			TierStrong:    "opencode-go/kimi-k3.1-pro",
			TierWork:      "opencode-go/glm-5.3",
			TierCheap:     "opencode-go/glm-5.3-flash",
			TierDecision:  "opencode-go/gemini-decision-1",
			TierEmbedding: "opencode-go/qwen3-embedding-8b",
		},
		Prices: map[string]Price{
			"opencode-go/gemini-4-argon": {Input: 4, Output: 20},
		},
		MaxBuildRounds:      3,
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
