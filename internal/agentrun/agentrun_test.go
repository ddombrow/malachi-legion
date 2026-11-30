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
