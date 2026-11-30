// Command legion is a software factory on the malachi agent harness.
//
//	legion serve [-addr 127.0.0.1:7070] [-repo ~/code/gusto]   orchestration UI
//	legion new -repo DIR "request"                              start an item, run to its first checkpoint
//	legion ls | show ID | agents
//	legion approve|revise|reject ID [reason]                    decide at a checkpoint, then continue
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ddombrow/malachi/coding"
	"github.com/ddombrow/malachi/sandbox"

	"github.com/ddombrow/malachi-legion/internal/checks"
	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/pipeline"
	"github.com/ddombrow/malachi-legion/internal/registry"
	"github.com/ddombrow/malachi-legion/internal/web"
)

func main() {
	// The sandbox re-executes this binary as its helper; that must happen
	// before anything else.
	sandbox.MaybeRunHelper()
	if err := sandbox.ProtectProcess(); err != nil {
		log.Fatal(err)
	}
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "legion:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: legion serve | new | ls | show | agents | approve | revise | reject")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	home := config.Home()
	// legion's own secrets, such as provider API keys. malachi records the
	// names it loads and withholds them from every command an agent runs.
	// Not named .env: worktrees live under home, and tools such as just
	// search parent directories for a .env to load.
	if err := coding.LoadDotEnv(filepath.Join(home, "secrets.env")); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd, args := args[0], args[1:]
	switch cmd {
	case "serve":
		return serve(ctx, cfg, home, args)
	case "sandbox":
		// Debugging a repo's gate or syntax command: run it as legion would.
		fs := flag.NewFlagSet("sandbox", flag.ExitOnError)
		dir := fs.String("dir", ".", "directory to run in (writable)")
		var readable stringList
		fs.Var(&readable, "read", "extra readable directory (repeatable)")
		_ = fs.Parse(args)
		if fs.NArg() == 0 {
			return errors.New("usage: legion sandbox [-dir DIR] [-read DIR]... -- command [args]")
		}
		abs, err := filepath.Abs(*dir)
		if err != nil {
			return err
		}
		code, out, err := checks.Exec(ctx, abs, readable, 20*time.Minute, fs.Arg(0), fs.Args()[1:]...)
		os.Stdout.Write(out)
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("exit %d", code)
		}
		return nil
	case "agents":
		for _, a := range registry.All(cfg) {
			m, _ := registry.ResolveModel(cfg, a)
			fmt.Printf("%-9s %-7s %-34s %s\n          tools: %s\n", a.Name, a.Tier, m, a.Purpose, strings.Join(a.Tools, ", "))
		}
		return nil
	case "ls":
		ids, err := item.List(home)
		if err != nil {
			return err
		}
		for _, id := range ids {
			it, err := item.Load(home, id)
			if err != nil {
				continue
			}
			fmt.Printf("%-14s %s\n", it.State, it.ID)
		}
		return nil
	case "show":
		if len(args) != 1 {
			return errors.New("usage: legion show ID")
		}
		it, err := item.Load(home, args[0])
		if err != nil {
			return err
		}
		fmt.Printf("%s\n%s · %s\nrepo %s  branch %s\n%s\n", it.ID, it.State, it.Updated.Format(time.DateTime), it.Repo, it.Branch, it.Dir())
		for _, r := range it.Runs {
			fmt.Printf("  %-8s r%d %-30s %3d turns %8d tok  %s\n", r.Agent, r.Round, r.Model, r.Turns, r.Usage.TotalTokens, r.Outcome)
		}
		if it.Error != "" {
			fmt.Println("error:", it.Error)
		}
		return nil
	case "new":
		fs := flag.NewFlagSet("new", flag.ExitOnError)
		repo := fs.String("repo", ".", "git repository to work on")
		_ = fs.Parse(args)
		req := strings.Join(fs.Args(), " ")
		if strings.TrimSpace(req) == "" {
			return errors.New(`usage: legion new -repo DIR "request"`)
		}
		r := pipeline.New(cfg, home, printer)
		it, err := r.Create(*repo, req)
		if err != nil {
			return err
		}
		fmt.Println(it.ID)
		return foreground(ctx, r, it)
	case "approve", "revise", "reject":
		if len(args) < 1 {
			return fmt.Errorf("usage: legion %s ID [reason]", cmd)
		}
		r := pipeline.New(cfg, home, printer)
		it, err := item.Load(home, args[0])
		if err != nil {
			return err
		}
		if err := r.Decide(it, cmd, strings.Join(args[1:], " ")); err != nil {
			return err
		}
		return foreground(ctx, r, it)
	}
	return fmt.Errorf("unknown command %q", cmd)
}

func foreground(ctx context.Context, r *pipeline.Runner, it *item.Item) error {
	err := r.Advance(ctx, it)
	fmt.Printf("\n%s is %s\n", it.ID, it.State)
	if it.Waiting() {
		fmt.Printf("review in %s, then: legion approve|revise|reject %s [reason]\n", it.Dir(), it.ID)
	}
	return err
}

func printer(e pipeline.Event) {
	if e.Line != "" {
		fmt.Printf("%s  %s\n", time.Now().Format("15:04:05"), e.Line)
	}
}

func serve(ctx context.Context, cfg config.Config, home string, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:7070", "listen address")
	repo := fs.String("repo", "", "repository the new-item form starts with")
	parallel := fs.Int("parallel", 2, "items that may run at once")
	_ = fs.Parse(args)

	if os.Getenv("OPENCODE_API_KEY") == "" {
		log.Printf("warning: OPENCODE_API_KEY is not set; add it to %s", filepath.Join(home, "secrets.env"))
	}
	r := pipeline.New(cfg, home, nil)
	s := web.New(ctx, r, *repo, *parallel)
	s.Resume()
	srv := &http.Server{Addr: *addr, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Printf("legion on http://%s (state in %s)", *addr, home)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }
