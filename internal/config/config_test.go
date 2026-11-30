package config

import (
	"testing"

	"github.com/ddombrow/malachi/agent"
)

func TestCost(t *testing.T) {
	c := Default()
	u := agent.Usage{Input: 500_000, Output: 10_000, CacheRead: 250_000}
	// Cache reads unpriced: charged as input. 0.75M×$4 + 0.01M×$20.
	if got, ok := c.Cost("opencode-go/gemini-4-argon", u); !ok || got != 3.2 {
		t.Fatalf("cost = %v, %v; want 3.2", got, ok)
	}
	c.Prices["m"] = Price{Input: 4, Output: 20, CacheRead: 1}
	if got, _ := c.Cost("m", u); got != 2.45 {
		t.Fatalf("cost with cache price = %v; want 2.45", got)
	}
	if _, ok := c.Cost("unpriced", u); ok {
		t.Fatal("unpriced model has a cost")
	}
}
