// Package web is legion's orchestration UI: server-rendered HTML kept live
// with Datastar. Each page holds one SSE stream; the server patches the item
// list and the open item as the pipeline reports changes, and appends
// activity lines as agents work. Buttons post decisions back.
package web

import (
	"bufio"
	"bytes"
	"context"
	"embed"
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
	"github.com/ddombrow/malachi-legion/internal/registry"
)

//go:embed static templates
var assets embed.FS

type Server struct {
	Runner      *pipeline.Runner
	DefaultRepo string
	MaxParallel int

	tmpl *template.Template
	hub  hub
	sem  chan struct{}
	ctx  context.Context
}

// New wires the server into r's notifications.
func New(ctx context.Context, r *pipeline.Runner, defaultRepo string, maxParallel int) *Server {
	if maxParallel < 1 {
		maxParallel = 1
	}
	s := &Server{Runner: r, DefaultRepo: defaultRepo, MaxParallel: maxParallel, sem: make(chan struct{}, maxParallel), ctx: ctx}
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
	ids, _ := item.List(s.Runner.Home)
	for _, id := range ids {
		if it, err := item.Load(s.Runner.Home, id); err == nil && !it.Waiting() && !it.Done() {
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
	return sameOrigin(mux)
}

// sameOrigin refuses state-changing requests that Datastar did not send.
// Datastar sets a custom header, which a cross-site form cannot.
func sameOrigin(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Header.Get("Datastar-Request") != "true" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// --- pages ----------------------------------------------------------------

type pageView struct {
	ItemID      string
	DefaultRepo string
	List        listView
	Detail      *detailView
	Agents      []agentView
}

type agentView struct {
	registry.Agent
	Model string // resolved; shadows Agent.Model, which may be empty
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	v := pageView{ItemID: r.PathValue("id"), DefaultRepo: s.DefaultRepo, List: s.list(r.PathValue("id"))}
	if v.ItemID != "" {
		d, err := s.detail(v.ItemID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		v.ItemID, v.Detail = d.Item.ID, d
	}
	for _, a := range registry.All(s.Runner.Cfg) {
		m, _ := registry.ResolveModel(s.Runner.Cfg, a)
		v.Agents = append(v.Agents, agentView{a, m})
	}
	s.render(w, "page", v)
}

// events is the page's live stream: the list always, the open item if any.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("item")
	ch := s.hub.subscribe()
	defer s.hub.unsubscribe(ch)
	sse := datastar.NewSSE(w, r)

	patchAll := func() error {
		if err := s.patch(sse, "items", s.list(id)); err != nil {
			return err
		}
		if id == "" {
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
			if e.Changed {
				dirty = true
			} else if id != "" && strings.HasPrefix(e.ItemID, id) {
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
		Repo    string `json:"repo"`
		Request string `json:"request"`
	}
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sse := datastar.NewSSE(w, r)
	repo := expandHome(strings.TrimSpace(sig.Repo))
	if strings.TrimSpace(sig.Request) == "" || repo == "" {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": "a repository and a request are needed"})
		return
	}
	it, err := s.Runner.Create(repo, sig.Request)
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
	it, err := item.Load(s.Runner.Home, r.PathValue("id"))
	if err == nil {
		err = s.Runner.Decide(it, r.PathValue("decision"), sig.Reason)
	}
	if err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	_ = sse.MarshalAndPatchSignals(map[string]any{"error": "", "reason": ""})
	s.advance(it)
}

func (s *Server) run(w http.ResponseWriter, r *http.Request) {
	sse := datastar.NewSSE(w, r)
	it, err := item.Load(s.Runner.Home, r.PathValue("id"))
	if err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	s.advance(it)
}

// advance runs the item in the background, at most MaxParallel at once.
func (s *Server) advance(it *item.Item) {
	if it.Waiting() || it.Done() || s.Runner.Running(it.ID) {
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
	it, err := item.Load(s.Runner.Home, r.PathValue("id"))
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
	Items  []*item.Item
}

func (s *Server) list(active string) listView {
	ids, _ := item.List(s.Runner.Home)
	v := listView{Active: active}
	for i := len(ids) - 1; i >= 0; i-- {
		if it, err := item.Load(s.Runner.Home, ids[i]); err == nil {
			v.Items = append(v.Items, it)
		}
	}
	// Waiting on a human first: that is what the list is for.
	sort.SliceStable(v.Items, func(i, j int) bool { return v.Items[i].Waiting() && !v.Items[j].Waiting() })
	return v
}

type detailView struct {
	Item       *item.Item
	Running    bool
	Current    *item.Run // the run in progress, if any
	Ready      bool      // the latest round passed everything
	Problems   []string  // what it did not pass
	Gate       *checkView
	GateCmd    string
	Syntax     *checkView
	Review     *pipeline.Verdict
	Spec       template.HTML
	Summary    template.HTML
	CheckFiles []string
	Baseline   *checkView
	Latest     *checkView
	Verdict    *pipeline.Verdict
	Diff       []diffLine
	DiffCut    int
	Activity   []string
}

type checkView struct {
	item.Checks
	Tail string
}

type diffLine struct{ Class, Text string }

func (s *Server) detail(id string) (*detailView, error) {
	it, err := item.Load(s.Runner.Home, id)
	if err != nil {
		return nil, err
	}
	d := &detailView{Item: it, Running: s.Runner.Running(it.ID)}
	d.Spec = markdown(it.Path("spec/SPEC.md"))
	d.Summary = markdown(it.Path("spec/summary.md"))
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
	d.GateCmd = s.Runner.Cfg.Repo(it.Repo).Gate
	if run, ok := s.Runner.Current(it.ID); ok {
		d.Current = &run
	}
	d.Ready, d.Problems = s.Runner.Readiness(it)
	if round := it.Round(); round > 0 {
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

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		h, _ := os.UserHomeDir()
		return filepath.Join(h, strings.TrimPrefix(p, "~"))
	}
	return p
}

var funcs = template.FuncMap{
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
	"cost": func(c float64) string { return fmt.Sprintf("$%.3f", c) },
	"itemcost": func(it *item.Item) string {
		c, complete := it.Cost()
		if complete {
			return fmt.Sprintf("$%.3f", c)
		}
		return fmt.Sprintf("≥ $%.3f (some models have no price)", c)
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
