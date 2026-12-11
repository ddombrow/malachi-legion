// Package web is legion's orchestration UI: server-rendered HTML kept live
// with Datastar. Each page holds one SSE stream; the server patches the item
// list and the open item as the pipeline reports changes, and appends
// activity lines as agents work. Buttons post decisions back.
//
// Every item belongs to a project; the page shows one project's items, or
// all of them, and /projects/new is the wizard that adds a project.
package web

import (
	"bufio"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/starfederation/datastar-go/datastar"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/pipeline"
	"github.com/ddombrow/malachi-legion/internal/project"
)

//go:embed static templates
var assets embed.FS

type Server struct {
	Runner      *pipeline.Runner
	MaxParallel int
	// Token authorizes the CLI's API calls; empty turns the API off.
	Token string

	tmpl *template.Template
	hub  hub
	sem  chan struct{}
	ctx  context.Context
}

// New wires the server into r's notifications.
func New(ctx context.Context, r *pipeline.Runner, maxParallel int) *Server {
	if maxParallel < 1 {
		maxParallel = 1
	}
	s := &Server{Runner: r, MaxParallel: maxParallel, sem: make(chan struct{}, maxParallel), ctx: ctx}
	s.hub.subs = map[chan pipeline.Event]bool{}
	s.tmpl = template.Must(template.New("").Funcs(funcs).ParseFS(assets, "templates/*.html"))
	prev := r.Notify
	r.Notify = func(e pipeline.Event) {
		if prev != nil {
			prev(e)
		}
		s.hub.publish(e)
	}
	return s
}

// Resume advances every item that was mid-flight when legion last stopped.
func (s *Server) Resume() {
	ids, _ := item.List(s.Runner.Store)
	for _, id := range ids {
		if it, err := item.Load(s.Runner.Store, id); err == nil && !it.Waiting() && !it.Done() && !it.Failed() {
			s.advance(it)
		}
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /{$}", s.page)
	mux.HandleFunc("GET /items/{id}", s.page)
	mux.HandleFunc("GET /items/{id}/file", s.file)
	mux.HandleFunc("GET /events", s.events)
	mux.HandleFunc("POST /items", s.create)
	mux.HandleFunc("POST /items/{id}/decide/{decision}", s.decide)
	mux.HandleFunc("POST /items/{id}/run", s.run)
	mux.HandleFunc("GET /projects/new", s.projectPage)
	mux.HandleFunc("GET /projects/{pid}", s.projectPage)
	mux.HandleFunc("POST /projects/inspect", s.inspect)
	mux.HandleFunc("POST /projects", s.saveProject)
	mux.HandleFunc("POST /projects/{pid}/preflight", s.preflightProject)
	mux.HandleFunc("GET /agents", s.agentsPage)
	mux.HandleFunc("GET /agents/{name}", s.agentPage)
	mux.HandleFunc("POST /agents/{name}", s.saveAgent)
	mux.HandleFunc("POST /agents/{name}/reset", s.resetAgent)
	mux.HandleFunc("POST /agents/classifier/questions", s.editQuestions)
	mux.HandleFunc("POST /agents/classifier/try", s.tryClassifier)
	mux.HandleFunc("GET /projects/{pid}/agents", s.agentsPage)
	mux.HandleFunc("GET /projects/{pid}/agents/{name}", s.agentPage)
	mux.HandleFunc("POST /projects/{pid}/agents/{name}", s.saveAgent)
	mux.HandleFunc("POST /projects/{pid}/agents/{name}/reset", s.resetAgent)
	mux.HandleFunc("POST /projects/{pid}/agents/classifier/questions", s.editQuestions)
	mux.HandleFunc("POST /projects/{pid}/agents/classifier/try", s.tryClassifier)
	mux.HandleFunc("POST /projects/{pid}/tiers", s.saveTiers)
	s.api(mux)
	return sameOrigin(mux)
}

// sameOrigin refuses state-changing requests that Datastar did not send.
// Datastar sets a custom header, which a cross-site form cannot.
func sameOrigin(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The API authenticates its callers with a token instead.
		api := strings.HasPrefix(r.URL.Path, "/api/")
		if !api && r.Method != http.MethodGet && r.Header.Get("Datastar-Request") != "true" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// --- pages ----------------------------------------------------------------

type pageView struct {
	ItemID       string
	Project      *project.Project // the project in view; nil for all of them
	Projects     []project.Project
	List         listView
	Detail       *detailView
	Overview     *overview // the project cards, on the page for all projects
	Pre          preflightView
	WaitingCount int // items needing a human, for the tab title
}

// preflightView is the project's last preflight and whether one is running.
type preflightView struct {
	Pf       *project.Preflight
	Checking bool
}

// preflightOf is the view of a project's preflight as the pages show it.
func (s *Server) preflightOf(p *project.Project) preflightView {
	return preflightView{Pf: p.Preflight, Checking: s.Runner.Checking(p.ID)}
}

// header is what every page's sidebar shows: the project in view and the
// way to the others, and the active page ("agents"), if any.
type header struct {
	Project  *project.Project
	Projects []project.Project
	Page     string
}

// DefaultProject is the project the new-item form starts with.
func (v pageView) DefaultProject() string {
	if v.Project != nil {
		return v.Project.ID
	}
	if len(v.Projects) > 0 {
		return v.Projects[0].ID
	}
	return ""
}

func (v pageView) Header() header { return header{Project: v.Project, Projects: v.Projects} }

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	ps, err := project.List(s.Runner.Store)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	v := pageView{ItemID: r.PathValue("id"), Projects: ps}
	if len(ps) == 0 && v.ItemID == "" {
		if ids, _ := item.List(s.Runner.Store); len(ids) == 0 {
			http.Redirect(w, r, "/projects/new", http.StatusSeeOther)
			return
		}
	}
	pid := r.URL.Query().Get("project")
	if v.ItemID != "" {
		d, err := s.detail(v.ItemID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		v.ItemID, v.Detail = d.Item.ID, d
		if p := ownerOf(ps, d.Item); p != nil {
			pid = p.ID
		}
	}
	if pid != "" {
		for i := range ps {
			if ps[i].ID == pid {
				v.Project = &ps[i]
			}
		}
		if v.Project == nil {
			http.Error(w, "no project "+pid, http.StatusNotFound)
			return
		}
	}
	v.List = s.list(v.ItemID, pid)
	v.WaitingCount = s.waitingCount()
	if v.Detail == nil && v.Project == nil {
		v.Overview = s.overview()
	}
	if v.Project != nil {
		v.Pre = s.preflightOf(v.Project)
	}
	s.render(w, "page", v)
}

func ownerOf(ps []project.Project, it *item.Item) *project.Project {
	for i := range ps {
		if ps[i].Owns(it.Project, it.Repo) {
			return &ps[i]
		}
	}
	return nil
}

// events is the page's live stream: the list always, the open item if any.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	id, pid := r.URL.Query().Get("item"), r.URL.Query().Get("project")
	ch := s.hub.subscribe()
	defer s.hub.unsubscribe(ch)
	sse := datastar.NewSSE(w, r)

	patchAll := func() error {
		if err := sse.ExecuteScript(s.titleScript()); err != nil {
			return err
		}
		if err := s.patch(sse, "items", s.list(id, pid)); err != nil {
			return err
		}
		if id == "" {
			if pid == "" {
				return s.patch(sse, "overview", s.overview())
			}
			// A background preflight of this project has finished or started.
			if p, err := project.Load(s.Runner.Store, pid); err == nil {
				return s.patch(sse, "preflight", s.preflightOf(p))
			}
			return nil
		}
		d, err := s.detail(id)
		if err != nil {
			return err
		}
		return s.patch(sse, "detail", d)
	}
	if err := patchAll(); err != nil {
		return
	}
	// Coalesce bursts of changes into one re-render.
	var dirty bool
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e := <-ch:
			if e.Attention != nil {
				// Sent at once, not coalesced: each one is a notification.
				if sse.ExecuteScript(attentionScript(e.Attention)) != nil {
					return
				}
			}
			if e.Changed {
				dirty = true
			} else if e.Attention == nil && id != "" && strings.HasPrefix(e.ItemID, id) {
				line := fmt.Sprintf(`<li><time>%s</time> %s</li>`, time.Now().Format("15:04:05"), template.HTMLEscapeString(e.Line))
				if sse.PatchElements(line, datastar.WithSelectorID("activity"), datastar.WithModeAppend()) != nil {
					return
				}
			}
		case <-tick.C:
			if dirty {
				dirty = false
				if patchAll() != nil {
					return
				}
			}
		}
	}
}

// waitingCount counts the items that need a human: waiting on a review, or
// failed on a step.
func (s *Server) waitingCount() int {
	ids, _ := item.List(s.Runner.Store)
	n := 0
	for _, id := range ids {
		if it, err := item.Load(s.Runner.Store, id); err == nil && (it.Waiting() || it.Failed()) {
			n++
		}
	}
	return n
}

// titleScript sets the tab title's waiting count, in notify.js.
func (s *Server) titleScript() string {
	return fmt.Sprintf("window.legionSetWaiting && window.legionSetWaiting(%d)", s.waitingCount())
}

// attentionScript hands an item's attention to notify.js, which shows the
// browser notification. json.Marshal escapes <, > and &, so the payload
// cannot end the script element early.
func attentionScript(a *pipeline.Attention) string {
	b, _ := json.Marshal(a)
	return fmt.Sprintf("window.legionNotify && window.legionNotify(%s)", b)
}

func (s *Server) patch(sse *datastar.ServerSentEventGenerator, name string, data any) error {
	var b bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&b, name, data); err != nil {
		return err
	}
	return sse.PatchElements(b.String())
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	var b bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&b, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b.Bytes())
}

// --- actions --------------------------------------------------------------

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var sig struct {
		Project string `json:"project"`
		Request string `json:"request"`
	}
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sse := datastar.NewSSE(w, r)
	if strings.TrimSpace(sig.Request) == "" || sig.Project == "" {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": "a project and a request are needed"})
		return
	}
	p, err := project.Load(s.Runner.Store, sig.Project)
	if err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	it, err := s.Runner.Create(r.Context(), p.Repo, sig.Request)
	if err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	s.advance(it)
	_ = sse.Redirect("/items/" + it.ID)
}

func (s *Server) decide(w http.ResponseWriter, r *http.Request) {
	var sig struct {
		Reason string `json:"reason"`
	}
	_ = datastar.ReadSignals(r, &sig)
	sse := datastar.NewSSE(w, r)
	it, err := item.Load(s.Runner.Store, r.PathValue("id"))
	if err == nil {
		err = s.Runner.Decide(it, r.PathValue("decision"), sig.Reason)
	}
	if err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	if r.PathValue("decision") == pipeline.Review {
		// The reasoning the reviewer weighs is likely the one to accept
		// with, once it has answered: keep it in the box.
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": ""})
	} else {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": "", "reason": ""})
	}
	s.advance(it)
}

func (s *Server) run(w http.ResponseWriter, r *http.Request) {
	sse := datastar.NewSSE(w, r)
	it, err := item.Load(s.Runner.Store, r.PathValue("id"))
	if err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	s.advance(it)
}

// advance runs the item in the background, at most MaxParallel at once.
func (s *Server) advance(it *item.Item) {
	if it.Waiting() || it.Done() || it.Failed() || s.Runner.Running(it.ID) {
		return
	}
	go func() {
		select {
		case s.sem <- struct{}{}:
		case <-s.ctx.Done():
			return
		}
		defer func() { <-s.sem }()
		if err := s.Runner.Advance(s.ctx, it); err != nil && !errors.Is(err, pipeline.ErrBusy) && !errors.Is(err, context.Canceled) {
			log.Printf("%s: %v", it.ID, err)
		}
	}()
}

// file serves a text file from an item's spec, review or logs directory.
func (s *Server) file(w http.ResponseWriter, r *http.Request) {
	it, err := item.Load(s.Runner.Store, r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	rel := filepath.Clean(r.URL.Query().Get("path"))
	top, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "..") || (top != "spec" && top != "review" && top != "logs" && rel != "activity.log") {
		http.Error(w, "not allowed", http.StatusForbidden)
		return
	}
	b, err := os.ReadFile(it.Path(rel))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(b)
}

// --- views ----------------------------------------------------------------

type listView struct {
	Active string
	All    bool // items of every project, so each shows its project
	Items  []listEntry
}

type listEntry struct {
	*item.Item
	ProjectName string
}

// list is the item list: pid's items, or every item when pid is "".
func (s *Server) list(active, pid string) listView {
	ids, _ := item.List(s.Runner.Store)
	ps, _ := project.List(s.Runner.Store)
	v := listView{Active: active, All: pid == ""}
	for i := len(ids) - 1; i >= 0; i-- {
		it, err := item.Load(s.Runner.Store, ids[i])
		if err != nil {
			continue
		}
		e := listEntry{Item: it, ProjectName: filepath.Base(it.Repo)}
		p := ownerOf(ps, it)
		if p != nil {
			e.ProjectName = p.Name
		}
		if pid != "" && (p == nil || p.ID != pid) {
			continue
		}
		v.Items = append(v.Items, e)
	}
	// Waiting on a human first: that is what the list is for.
	sort.SliceStable(v.Items, func(i, j int) bool { return v.Items[i].Waiting() && !v.Items[j].Waiting() })
	return v
}

// overview is a card per project: what is waiting on you there, what is
// running, and how it has gone.
type overview struct {
	Cards   []projectCard
	Orphans int // items whose repository has no project
}

type projectCard struct {
	project.Project
	Waiting  []*item.Item // on a human, newest first
	Running  int
	Accepted int
	Stopped  int // rejected or failed
	Total    int
	Cost     float64
	Last     time.Time // latest item change
}

func (s *Server) overview() *overview {
	ps, _ := project.List(s.Runner.Store)
	ids, _ := item.List(s.Runner.Store)
	v := &overview{Cards: make([]projectCard, len(ps))}
	for i := range ps {
		v.Cards[i].Project = ps[i]
	}
	for i := len(ids) - 1; i >= 0; i-- {
		it, err := item.Load(s.Runner.Store, ids[i])
		if err != nil {
			continue
		}
		var c *projectCard
		for j := range v.Cards {
			if v.Cards[j].Owns(it.Project, it.Repo) {
				c = &v.Cards[j]
				break
			}
		}
		if c == nil {
			v.Orphans++
			continue
		}
		c.Total++
		cost, _ := it.Cost()
		c.Cost += cost
		if it.Updated.After(c.Last) {
			c.Last = it.Updated
		}
		switch {
		case it.Waiting():
			c.Waiting = append(c.Waiting, it)
		case it.Failed():
			c.Stopped++
		case it.State == item.StateAccepted:
			c.Accepted++
		case it.Done():
			c.Stopped++
		default:
			c.Running++
		}
	}
	// Projects that need you first, then the most recently busy.
	sort.SliceStable(v.Cards, func(i, j int) bool {
		a, b := v.Cards[i], v.Cards[j]
		if (len(a.Waiting) > 0) != (len(b.Waiting) > 0) {
			return len(a.Waiting) > 0
		}
		return a.Last.After(b.Last)
	})
	return v
}

type detailView struct {
	Item     *item.Item
	Running  bool
	Current  *item.Run // the run in progress, if any
	Ready    bool      // the latest round passed everything
	Problems []string  // what it did not pass
	Gate     *checkView
	GateCmd  string
	Syntax   *checkView
	Review   *pipeline.Verdict
	Spec     template.HTML
	Summary  template.HTML
	// ChecksReport is the check writer's account: which test covers which
	// criterion, and why it fails today.
	ChecksReport template.HTML
	CheckFiles   []string
	Baseline     *checkView
	// BaselineSays is what the baseline's failure means: expected or not.
	BaselineSays *pipeline.Baseline
	Latest       *checkView
	Verdict      *pipeline.Verdict
	Diff         []diffLine
	DiffCut      int
	Activity     []string
}

type checkView struct {
	item.Checks
	Tail string
}

type diffLine struct{ Class, Text string }

func (s *Server) detail(id string) (*detailView, error) {
	it, err := item.Load(s.Runner.Store, id)
	if err != nil {
		return nil, err
	}
	d := &detailView{Item: it, Running: s.Runner.Running(it.ID)}
	d.Spec = markdown(it.Path("spec/SPEC.md"))
	d.Summary = markdown(it.Path("spec/summary.md"))
	d.ChecksReport = markdown(it.Path("spec/checks.md"))
	files := filepath.Join(it.ChecksDir(), "files")
	_ = filepath.WalkDir(files, func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			rel, _ := filepath.Rel(files, p)
			d.CheckFiles = append(d.CheckFiles, rel)
		}
		return nil
	})
	for i := range it.Checks {
		c := &checkView{Checks: it.Checks[i], Tail: tail(it.Path(it.Checks[i].Output), 40)}
		switch c.Kind {
		case "gate":
			d.Gate = c
		case "syntax":
			d.Syntax = c
		default:
			if c.Label == "baseline" {
				d.Baseline = c
			}
			d.Latest = c
		}
	}
	d.BaselineSays = pipeline.ReadBaseline(it)
	d.GateCmd = s.Runner.Settings(it).Gate
	if run, ok := s.Runner.Current(it.ID); ok {
		d.Current = &run
	}
	d.Ready, d.Problems = s.Runner.Readiness(it)
	if round := it.Round; round > 0 {
		d.Verdict = pipeline.ReadVerdict(it, round)
		d.Review = pipeline.ReadReview(it, round)
		d.Diff, d.DiffCut = readDiff(filepath.Join(it.ReviewDir(), fmt.Sprintf("diff-%d.patch", round)), 1500)
	}
	d.Activity = lastLines(it.Path("activity.log"), 200)
	return d, nil
}

var md = goldmark.New(goldmark.WithExtensions(extension.GFM))

// markdown renders a file; goldmark leaves raw HTML out by default, so
// model-written text cannot inject markup.
func markdown(path string) template.HTML {
	src, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var b bytes.Buffer
	if md.Convert(src, &b) != nil {
		return template.HTML("<pre>" + template.HTMLEscapeString(string(src)) + "</pre>")
	}
	return template.HTML(b.String())
}

func readDiff(path string, max int) ([]diffLine, int) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0
	}
	defer f.Close()
	var out []diffLine
	cut := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if len(out) >= max {
			cut++
			continue
		}
		l := sc.Text()
		c := ""
		switch {
		case strings.HasPrefix(l, "diff --git"):
			c = "file"
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"), strings.HasPrefix(l, "index "):
			c = "meta"
		case strings.HasPrefix(l, "@@"):
			c = "hunk"
		case strings.HasPrefix(l, "+"):
			c = "add"
		case strings.HasPrefix(l, "-"):
			c = "del"
		}
		out = append(out, diffLine{c, l})
	}
	return out, cut
}

func lastLines(path string, n int) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

func tail(path string, n int) string { return strings.Join(lastLines(path, n), "\n") }

var funcs = template.FuncMap{
	"dict": func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[fmt.Sprint(kv[i])] = kv[i+1]
		}
		return m
	},
	"title": func(s string) string {
		s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
		if r := []rune(s); len(r) > 80 {
			s = string(r[:79]) + "…"
		}
		return s
	},
	"ago": func(t time.Time) string {
		d := time.Since(t)
		switch {
		case d < time.Minute:
			return "just now"
		case d < time.Hour:
			return fmt.Sprintf("%dm ago", int(d.Minutes()))
		case d < 24*time.Hour:
			return fmt.Sprintf("%dh ago", int(d.Hours()))
		}
		return t.Format("Jan 2")
	},
	"rfc3339": func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	},
	"dur": func(a, b time.Time) string {
		if b.IsZero() {
			b = time.Now() // still running
		}
		return b.Sub(a).Round(time.Second).String()
	},
	"tokens": func(n int64) string {
		switch {
		case n >= 1_000_000:
			return fmt.Sprintf("%.1fM", float64(n)/1e6)
		case n >= 1000:
			return fmt.Sprintf("%.1fk", float64(n)/1e3)
		}
		return fmt.Sprint(n)
	},
	"sub": func(a, b int) int { return a - b },
	"pct": func(p float64) float64 { return p * 100 },
	"costSource": func(r item.Run) string {
		var s string
		switch r.CostSource {
		case "gateway":
			s = "priced by the gateway"
		case "prices":
			s = "priced from config.json"
		case "mixed":
			s = "priced by the gateway and config.json"
		}
		if !r.CostKnown && r.Model != "" {
			if s != "" {
				s += "; "
			}
			s += "some replies had no price: at least this much"
		}
		return s
	},
	"cost": func(c float64) string { return fmt.Sprintf("$%.3f", c) },
	"itemcost": func(it *item.Item) string {
		c, complete := it.Cost()
		if complete {
			return fmt.Sprintf("$%.3f", c)
		}
		return fmt.Sprintf("≥ $%.3f (some replies had no price)", c)
	},
	"short": func(s string) string {
		if len(s) > 10 {
			return s[:10]
		}
		return s
	},
	"base": filepath.Base,
	"rel": func(it *item.Item, p string) string {
		r, err := filepath.Rel(it.Dir(), p)
		if err != nil {
			return p
		}
		return filepath.ToSlash(r)
	},
	"js": func(s string) template.JS { return template.JS(fmt.Sprintf("%q", s)) },
	"json": func(v any) template.JS {
		b, _ := json.Marshal(v)
		return template.JS(b)
	},
}

// --- hub ------------------------------------------------------------------

type hub struct {
	mu   sync.Mutex
	subs map[chan pipeline.Event]bool
}

func (h *hub) subscribe() chan pipeline.Event {
	ch := make(chan pipeline.Event, 256)
	h.mu.Lock()
	h.subs[ch] = true
	h.mu.Unlock()
	return ch
}

func (h *hub) unsubscribe(ch chan pipeline.Event) {
	h.mu.Lock()
	delete(h.subs, ch)
	h.mu.Unlock()
}

// publish never blocks the pipeline: a subscriber that falls behind loses
// activity lines, and its next re-render catches it up.
func (h *hub) publish(e pipeline.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- e:
		default:
		}
	}
}
