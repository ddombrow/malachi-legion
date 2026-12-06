package agentrun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/sandbox"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/registry"
)

func TestMain(m *testing.M) {
	sandbox.MaybeRunHelper()
	os.Exit(m.Run())
}

// costly replies with a tool call that reports a million input tokens.
func costly(_ context.Context, _ agent.Request, b *ai.Builder) {
	i := b.ToolCallStart("c1", "glob")
	b.ToolCallDelta(i, `{"pattern":"*"}`)
	b.ToolCallEnd(i)
	b.Message().Usage = agent.Usage{Input: 1_000_000, TotalTokens: 1_000_000}
	b.Done(agent.StopToolUse)
}

func run(t *testing.T, maxCost float64, scripts ...fake.Script) (Result, error, *fake.Provider) {
	return runReadable(t, maxCost, nil, scripts...)
}

func runReadable(t *testing.T, maxCost float64, readable []string, scripts ...fake.Script) (Result, error, *fake.Provider) {
	t.Helper()
	cfg := config.Default()
	model := "opencode-go/test-model"
	cfg.Prices[model] = config.Price{Input: 4, Output: 20}
	a, err := registry.Get(cfg, "scout")
	if err != nil {
		t.Fatal(err)
	}
	a.MaxCost = maxCost
	dir := t.TempDir()
	p := fake.New(scripts...)
	res, err := Run(context.Background(), Spec{
		Agent: a, Model: model, Round: 1,
		Cwd:      dir,
		Readable: readable,
		Prompt:   "go",
		LogPath:  filepath.Join(dir, "log.md"),
		Price:    func(u agent.Usage) (float64, bool) { return cfg.Cost(model, u) },
		Home:     t.TempDir(),
		Provider: p,
	})
	return res, err, p
}

func TestOverBudgetStops(t *testing.T) {
	// $4 after the first reply, against a $1 cap: the second reply, which
	// would also cost $4, must never be asked for.
	res, err, p := run(t, 1, costly, costly, fake.Text("done"))
	if !errors.Is(err, ErrOverBudget) {
		t.Fatalf("err = %v, want ErrOverBudget", err)
	}
	if res.Run.Outcome != "over_budget" || !res.Run.CostKnown || res.Run.Cost != 4 {
		t.Fatalf("run = %+v", res.Run)
	}
	if n := p.Calls(); n != 1 {
		t.Fatalf("provider called %d times after the cap, want 1", n)
	}
}

func TestUnderBudgetFinishes(t *testing.T) {
	res, err, _ := run(t, 10, costly, fake.Text("the brief"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "the brief" || res.Run.Outcome != "ok" || res.Run.Cost != 4 || res.Run.Turns != 2 {
		t.Fatalf("res = %q %+v", res.Text, res.Run)
	}
}

// A readable root the sandbox already allows (here, one outside the home
// directory, as the target repo's .git can be) is not an error.
func TestReadableAlready(t *testing.T) {
	if _, err, _ := runReadable(t, 0, []string{t.TempDir()}, fake.Text("ok")); err != nil {
		t.Fatal(err)
	}
}

// billed replies with a tool call the gateway prices at cost dollars.
func billed(cost float64) fake.Script {
	return func(_ context.Context, _ agent.Request, b *ai.Builder) {
		i := b.ToolCallStart("c1", "glob")
		b.ToolCallDelta(i, `{"pattern":"*"}`)
		b.ToolCallEnd(i)
		b.Message().Usage = agent.Usage{Input: 1000, TotalTokens: 1000, Cost: agent.UsageCost{Total: cost}}
		b.Done(agent.StopToolUse)
	}
}

// runPriced runs scout on model, priced by the table only if it lists model.
func runPriced(t *testing.T, model string, prices map[string]config.Price, maxCost float64, scripts ...fake.Script) (Result, error, *fake.Provider) {
	t.Helper()
	a, err := registry.Get(config.Default(), "scout")
	if err != nil {
		t.Fatal(err)
	}
	a.MaxCost = maxCost
	cfg := config.Config{Prices: prices}
	dir := t.TempDir()
	p := fake.New(scripts...)
	res, err := Run(context.Background(), Spec{
		Agent: a, Model: model, Round: 1, Cwd: dir, Prompt: "go",
		LogPath:  filepath.Join(dir, "log.md"),
		Price:    func(u agent.Usage) (float64, bool) { return cfg.Cost(model, u) },
		Home:     t.TempDir(),
		Provider: p,
	})
	return res, err, p
}

func TestGatewayCostHoldsTheCap(t *testing.T) {
	// No table price, but the gateway prices each reply: the cap holds.
	res, err, p := runPriced(t, "opencode-go/unlisted", nil, 1, billed(0.6), billed(0.6), billed(0.6), fake.Text("done"))
	if !errors.Is(err, ErrOverBudget) || p.Calls() != 2 {
		t.Fatalf("err %v after %d calls", err, p.Calls())
	}
	if res.Run.Cost != 1.2 || !res.Run.CostKnown || res.Run.CostSource != CostGateway {
		t.Fatalf("run %+v", res.Run)
	}
}

func TestCostSources(t *testing.T) {
	prices := map[string]config.Price{"opencode-go/listed": {Input: 4, Output: 20}}
	// One reply priced by the gateway, one by the table ($4), the last
	// (no usage) by the table at $0.
	res, err, _ := runPriced(t, "opencode-go/listed", prices, 10, billed(0.25), costly, fake.Text("done"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Run.Cost != 4.25 || !res.Run.CostKnown || res.Run.CostSource != CostMixed {
		t.Fatalf("mixed run %+v", res.Run)
	}
	// A reply with neither price makes the cost a floor, still capped.
	res, err, p := runPriced(t, "opencode-go/unlisted", nil, 1, costly, billed(2), billed(2), fake.Text("done"))
	if !errors.Is(err, ErrOverBudget) || p.Calls() != 2 {
		t.Fatalf("err %v after %d calls", err, p.Calls())
	}
	if res.Run.Cost != 2 || res.Run.CostKnown || res.Run.CostSource != CostGateway {
		t.Fatalf("floor run %+v", res.Run)
	}
}
