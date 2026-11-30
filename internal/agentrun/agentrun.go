// Package agentrun runs one registry agent as an embedded malachi session
// and records what it did.
package agentrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/coding"

	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/registry"
)

type Spec struct {
	Agent    registry.Agent
	Model    string
	Round    int
	Cwd      string   // the project: writable
	Readable []string // extra directories the agent may read
	Prompt   string
	LogPath  string    // human-readable transcript
	Progress io.Writer // one line per tool call; nil for none
	// Price prices usage on Model; ok false means unknown. With a known
	// price, the run is aborted once it costs more than Agent.MaxCost.
	Price func(agent.Usage) (cost float64, ok bool)
	// OnUpdate receives the run so far: when the session opens and after
	// every model reply. It runs on the agent loop; keep it quick.
	OnUpdate func(item.Run)

	// Home and Provider replace malachi's home and provider (tests).
	Home     string
	Provider agent.Provider
}

// ErrOverBudget means the run was stopped at its cost cap.
var ErrOverBudget = errors.New("over budget")

type Result struct {
	Run  item.Run
	Text string // the last assistant message's text
}

// Run opens a session for s, sends the prompt and waits for all its work.
// The sandbox is on and the network off; the readable roots are the only
// widening.
func Run(ctx context.Context, s Spec) (Result, error) {
	run := item.Run{Agent: s.Agent.Name, Round: s.Round, Model: s.Model, Thinking: s.Agent.Thinking, Started: time.Now(), Log: s.LogPath}
	res := Result{}
	fail := func(err error) (Result, error) {
		run.Ended, run.Outcome, run.Error = time.Now(), "error", err.Error()
		res.Run = run
		return res, err
	}

	logf, err := os.Create(s.LogPath)
	if err != nil {
		return fail(err)
	}
	defer logf.Close()
	fmt.Fprintf(logf, "# %s (round %d) · %s · thinking %s\n\n## prompt\n\n%s\n\n", s.Agent.Name, s.Round, s.Model, s.Agent.Thinking, s.Prompt)

	sess, err := coding.Open(coding.Options{
		Cwd:           s.Cwd,
		Model:         s.Model,
		ThinkingLevel: s.Agent.Thinking,
		Tools:         s.Agent.Tools,
		Role:          s.Agent.Role,
		Trust:         "yes",
		Sandbox:       "on",
		Network:       "off",
		Home:          s.Home,
		Provider:      s.Provider,
	})
	if err != nil {
		if strings.Contains(err.Error(), "is not set") {
			// malachi's message points at its own .env; legion has its own.
			err = fmt.Errorf("%w (legion reads API keys from $LEGION_HOME/secrets.env, by default ~/.legion/secrets.env)", err)
		}
		return fail(fmt.Errorf("open %s session: %w", s.Agent.Name, err))
	}
	defer sess.Close()
	run.Session = sess.Path()
	for _, dir := range s.Readable {
		// "readable already" is success: the sandbox let the agent read it
		// without being asked. (malachi has no sentinel error for it yet.)
		if _, err := sess.AddReadableRoot(dir); err != nil && !strings.HasSuffix(err.Error(), "readable already") {
			return fail(fmt.Errorf("allow reading %s: %w", dir, err))
		}
	}

	// The budget is checked on the harness, whose listeners run inline on
	// the agent loop: aborting there stops the run before its next provider
	// call. (Session subscribers are delivered later, on another goroutine.)
	update := func() {
		if s.OnUpdate != nil {
			s.OnUpdate(run)
		}
	}
	update()
	var over bool
	unsubBudget := sess.Harness.Subscribe(func(e agent.Event) {
		if _, ok := e.(*agent.TurnEndEvent); ok {
			run.Turns++
			update()
			return
		}
		end, ok := e.(*agent.MessageEndEvent)
		if !ok {
			return
		}
		m, ok := end.Message.(*agent.AssistantMessage)
		if !ok {
			return
		}
		run.Usage = run.Usage.Add(m.Usage)
		if s.Price != nil {
			run.Cost, run.CostKnown = s.Price(run.Usage)
		}
		update()
		if run.CostKnown && s.Agent.MaxCost > 0 && run.Cost > s.Agent.MaxCost && !over {
			over = true
			sess.Abort()
		}
	})
	defer unsubBudget()

	var last *agent.AssistantMessage
	unsub := sess.Subscribe(func(e any) {
		switch e := e.(type) {
		case *agent.ToolExecutionStartEvent:
			line := e.ToolName + " " + argSummary(e.Args)
			fmt.Fprintf(logf, "→ %s\n", line)
			if s.Progress != nil {
				fmt.Fprintf(s.Progress, "  %s · %s\n", s.Agent.Name, truncate(line, 100))
			}
		case *agent.ToolExecutionEndEvent:
			if e.IsError {
				fmt.Fprintf(logf, "  ✗ %s failed\n", e.ToolName)
			}
		case *agent.MessageEndEvent:
			if m, ok := e.Message.(*agent.AssistantMessage); ok {
				last = m
				if t := strings.TrimSpace(m.Text()); t != "" {
					fmt.Fprintf(logf, "\n## assistant\n\n%s\n\n", t)
				}
			}
		}
	})
	err = sess.Prompt(ctx, s.Prompt)
	sess.Flush()
	unsub()
	if err != nil {
		return fail(err)
	}

	run.Ended, run.Outcome = time.Now(), "ok"
	if last != nil {
		res.Text = last.Text()
		switch last.StopReason {
		case agent.StopError:
			run.Outcome, run.Error = "error", last.ErrorMessage
		case agent.StopAborted:
			run.Outcome = "aborted"
		}
	}
	if ctx.Err() != nil {
		run.Outcome = "aborted"
	}
	if over {
		fmt.Fprintf(logf, "\n[legion: stopped at $%.2f, over the $%.2f cap]\n", run.Cost, s.Agent.MaxCost)
		if s.Progress != nil {
			fmt.Fprintf(s.Progress, "  %s · stopped: $%.2f is over its $%.2f cap\n", s.Agent.Name, run.Cost, s.Agent.MaxCost)
		}
		run.Outcome = "over_budget"
		run.Error = fmt.Sprintf("cost $%.2f passed the $%.2f cap (raise agents.%s.maxCost in config.json to allow more)", run.Cost, s.Agent.MaxCost, s.Agent.Name)
		res.Run = run
		return res, fmt.Errorf("%s run: %w: %s", s.Agent.Name, ErrOverBudget, run.Error)
	}
	res.Run = run
	if run.Outcome != "ok" {
		return res, fmt.Errorf("%s run %s: %s", s.Agent.Name, run.Outcome, run.Error)
	}
	return res, nil
}

func argSummary(args map[string]any) string {
	for _, k := range []string{"command", "path", "file_path", "pattern", "action"} {
		if v, ok := args[k].(string); ok {
			return strings.ReplaceAll(v, "\n", " ⏎ ")
		}
	}
	b, _ := json.Marshal(args)
	return string(b)
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
