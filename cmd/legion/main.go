// Command legion is a software factory on the malachi agent harness.
//
//	legion serve [-addr 127.0.0.1:7070]                         orchestration UI
//	legion projects                                             list projects
//	legion project add [-name N] [-gate CMD] [-syntax CMD] [-link DIR]... REPO
//	legion new -project ID | -repo DIR "request"                start an item, run to its first checkpoint
//	legion ls | show ID | agents [PROJECT]
//	legion approve|revise|reject|review ID [reason]             decide at a checkpoint, then continue
//
// Records live in $LEGION_HOME/legion.db, which Turso locks to one process.
// While legion serve runs, the record commands go through its API (found in
// $LEGION_HOME/serve.json) and follow items it runs; otherwise they open the
// database and run items in the foreground.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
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
	"github.com/ddombrow/malachi-legion/internal/project"
	"github.com/ddombrow/malachi-legion/internal/registry"
	"github.com/ddombrow/malachi-legion/internal/store"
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
		return errors.New("usage: legion serve | projects | project add | new | ls | show | agents [PROJECT] | approve | revise | reject | review")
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
	case "agents", "projects", "project", "ls", "show", "new", "approve", "revise", "reject", "review":
		b, err := openBackend(cfg, home)
		if err != nil {
			return err
		}
		defer b.Close()
		return records(ctx, b, cfg, home, cmd, args)
	}
	return fmt.Errorf("unknown command %q", cmd)
}

// records runs the commands that read or change records, through b.
func records(ctx context.Context, b backend, cfg config.Config, home, cmd string, args []string) error {
	switch cmd {
	case "agents":
		pid := ""
		if len(args) > 0 {
			pid = args[0]
		}
		as, err := b.Agents(pid)
		if err != nil {
			return err
		}
		for _, a := range as {
			m := a.Serves
			switch a.Kind {
			case registry.KindEmbedding:
				fmt.Printf("%-10s %-9s %-34s embedding\n", a.Name, a.Tier, m)
			case registry.KindClassifier:
				var qs []string
				for _, q := range a.Questions {
					qs = append(qs, q.Name+" ("+q.Type+")")
				}
				fmt.Printf("%-10s %-9s %-34s classifier\n           asks: %s\n", a.Name, a.Tier, m, strings.Join(qs, ", "))
			default:
				fmt.Printf("%-10s %-9s %-34s ≤$%.2f  thinking %s\n           tools: %s\n", a.Name, a.Tier, m, a.MaxCost, a.Thinking, strings.Join(a.Tools, ", "))
			}
		}
		return nil
	case "projects":
		ps, err := b.Projects()
		if err != nil {
			return err
		}
		for _, p := range ps {
			fmt.Printf("%-16s %-16s %s\n", p.ID, p.Name, p.Repo)
			fmt.Printf("%16s syntax: %s  gate: %s  links: %s\n", "", orNone(p.Syntax), orNone(p.Gate), orNone(strings.Join(p.Links, ", ")))
		}
		if len(ps) == 0 {
			fmt.Println("no projects yet: legion project add REPO, or the wizard in legion serve")
		}
		return nil
	case "project":
		if len(args) == 0 || args[0] != "add" {
			return errors.New("usage: legion project add [-name N] [-gate CMD] [-syntax CMD] [-link DIR]... REPO")
		}
		return addProject(b, args[1:])
	case "ls":
		its, err := b.Items()
		if err != nil {
			return err
		}
		for _, it := range its {
			fmt.Printf("%-21s %-16s %s\n", stateLine(it), orNone(it.Project), it.ID)
		}
		return nil
	case "show":
		if len(args) != 1 {
			return errors.New("usage: legion show ID")
		}
		it, err := b.Item(args[0])
		if err != nil {
			return err
		}
		fmt.Printf("%s\n%s, round %d · %s\nproject %s  repo %s  branch %s\n%s\n", it.ID, stateLine(it), it.Round, it.Updated.Format(time.DateTime), orNone(it.Project), it.Repo, it.Branch, item.DirFor(home, it.ID))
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
		pid := fs.String("project", "", "project to work in (instead of -repo)")
		_ = fs.Parse(args)
		req := strings.Join(fs.Args(), " ")
		if strings.TrimSpace(req) == "" {
			return errors.New(`usage: legion new -project ID | -repo DIR "request"`)
		}
		it, err := b.Create(ctx, *pid, *repo, req)
		if err != nil {
			return err
		}
		fmt.Println(it.ID)
		return foreground(ctx, b, home, it)
	case "approve", "revise", "reject", "review":
		if len(args) < 1 {
			return fmt.Errorf("usage: legion %s ID [reason]", cmd)
		}
		it, err := b.Decide(args[0], cmd, strings.Join(args[1:], " "))
		if err != nil {
			return err
		}
		return foreground(ctx, b, home, it)
	}
	return fmt.Errorf("unknown command %q", cmd)
}

func foreground(ctx context.Context, b backend, home string, it *item.Item) error {
	it, err := b.Run(ctx, it)
	fmt.Printf("\n%s is %s (round %d)\n", it.ID, it.State, it.Round)
	if it.Failed() {
		fmt.Printf("it failed there: %s\nthen: legion revise %s [note] to retry that step, or legion reject %s\n", it.Error, it.ID, it.ID)
	}
	if it.Waiting() {
		fmt.Printf("review in %s, then: legion approve|revise|reject %s [reason] (or review, at result review)\n", item.DirFor(home, it.ID), it.ID)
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
	parallel := fs.Int("parallel", 2, "items that may run at once")
	_ = fs.Parse(args)

	if os.Getenv("OPENCODE_API_KEY") == "" {
		log.Printf("warning: OPENCODE_API_KEY is not set; add it to %s", filepath.Join(home, "secrets.env"))
	}
	st, err := openStore(cfg, home)
	if errors.Is(err, store.ErrLocked) {
		if b, rerr := os.ReadFile(serveInfoPath(home)); rerr == nil {
			var si serveInfo
			if json.Unmarshal(b, &si) == nil {
				return fmt.Errorf("legion serve is already running at http://%s (pid %d)", si.Addr, si.PID)
			}
		}
		return err
	}
	if err != nil {
		return err
	}
	defer st.Close()
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	// The CLI reaches the API on loopback even when serve listens wider.
	local := ln.Addr().(*net.TCPAddr)
	dialAddr := ln.Addr().String()
	if local.IP.IsUnspecified() {
		dialAddr = net.JoinHostPort("127.0.0.1", fmt.Sprint(local.Port))
	}
	token, unannounce, err := announce(home, dialAddr)
	if err != nil {
		ln.Close()
		return err
	}
	defer unannounce()

	// notifyCommand runs here only: the CLI has no server to ask.
	notify := func(e pipeline.Event) {
		if e.Attention != nil && cfg.NotifyCommand != "" {
			pipeline.RunNotifyCommand(cfg.NotifyCommand, *e.Attention, log.Printf)
		}
	}
	r := pipeline.New(cfg, st, notify)
	s := web.New(ctx, r, *parallel)
	s.Token = token
	s.Resume()
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Printf("legion on http://%s (records in %s)", ln.Addr(), store.Path(home))
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// addProject detects a repository's settings, lets flags override them,
// and saves the project.
func addProject(b backend, args []string) error {
	fs := flag.NewFlagSet("project add", flag.ExitOnError)
	name := fs.String("name", "", "project name (default: the repository's directory)")
	gate := fs.String("gate", "", `quality gate command (default: detected; "none" for none)`)
	syntax := fs.String("syntax", "", `syntax check for test files (default: detected; "none" for none)`)
	var links stringList
	fs.Var(&links, "link", "gitignored directory to link into worktrees (repeatable; replaces detected ones)")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("usage: legion project add [-name N] [-gate CMD] [-syntax CMD] [-link DIR]... REPO")
	}
	sug, err := project.Detect(fs.Arg(0))
	if err != nil {
		return err
	}
	p := sug.Project
	override := func(dst *string, v string) {
		switch v {
		case "":
		case "none":
			*dst = ""
		default:
			*dst = v
		}
	}
	override(&p.Name, *name)
	override(&p.Gate, *gate)
	override(&p.Syntax, *syntax)
	if len(links) > 0 {
		p.Links = links
	}
	for _, n := range sug.Notes {
		fmt.Println("  " + n)
	}
	if err := b.SaveProject(&p); err != nil {
		return err
	}
	fmt.Printf("project %s: %s\nsyntax: %s\ngate:   %s\nlinks:  %s\n", p.ID, p.Repo, orNone(p.Syntax), orNone(p.Gate), orNone(strings.Join(p.Links, ", ")))
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

// stateLine is the item's state, marked when its step failed.
func stateLine(it *item.Item) string {
	if it.Failed() {
		return string(it.State) + " (failed)"
	}
	return string(it.State)
}
