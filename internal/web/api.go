package web

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/pipeline"
	"github.com/ddombrow/malachi-legion/internal/project"
	"github.com/ddombrow/malachi-legion/internal/registry"
)

// The API is how the CLI reaches the records while legion serve holds the
// database (Turso locks it to one process). Every call carries the token
// that serve writes to serve.json, readable only by its owner: the API is
// not for browsers, and the UI may be shared on a tailnet.

func (s *Server) api(mux *http.ServeMux) {
	h := func(pattern string, f http.HandlerFunc) { mux.Handle(pattern, s.authorized(f)) }
	h("GET /api/projects", s.apiProjects)
	h("POST /api/projects", s.apiSaveProject)
	h("GET /api/agents", s.apiAgents)
	h("GET /api/items", s.apiItems)
	h("POST /api/items", s.apiCreate)
	h("GET /api/items/{id}", s.apiItem)
	h("POST /api/items/{id}/decide/{decision}", s.apiDecide)
	h("GET /api/items/{id}/follow", s.apiFollow)
}

func (s *Server) authorized(f http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if s.Token == "" || !ok || subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		f(w, r)
	})
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(v)
}

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		return fmt.Errorf("bad request body: %w", err)
	}
	return nil
}

func (s *Server) apiProjects(w http.ResponseWriter, r *http.Request) {
	ps, err := project.List(s.Runner.Store)
	reply(w, ps, err)
}

// apiSaveProject creates (no id) or updates a project. Detection happens in
// the CLI, which can read the repository itself.
func (s *Server) apiSaveProject(w http.ResponseWriter, r *http.Request) {
	var p project.Project
	err := decode(w, r, &p)
	if err == nil && p.ID != "" {
		var old *project.Project
		if old, err = project.Load(s.Runner.Store, p.ID); err == nil {
			p.Created = old.Created
			if p.Preflight == nil {
				// Keep the last result until this save's preflight replaces it.
				p.Preflight = old.Preflight
			}
		}
	}
	if err == nil {
		err = project.Save(s.Runner.Store, &p)
	}
	if err == nil {
		s.hub.publish(pipeline.Event{Changed: true})
		// The check runs in the background; the save returns the last result.
		s.Runner.StartPreflight(p.ID)
	}
	reply(w, &p, err)
}

func (s *Server) apiItems(w http.ResponseWriter, r *http.Request) {
	ids, err := item.List(s.Runner.Store)
	items := []*item.Item{}
	for _, id := range ids {
		if err != nil {
			break
		}
		var it *item.Item
		if it, err = item.Load(s.Runner.Store, id); err == nil {
			items = append(items, it)
		}
	}
	reply(w, items, err)
}

func (s *Server) apiItem(w http.ResponseWriter, r *http.Request) {
	it, err := item.Load(s.Runner.Store, r.PathValue("id"))
	reply(w, it, err)
}

// apiCreate starts an item in a project (or a repository, which picks its
// project if it has one) and sets it running here.
func (s *Server) apiCreate(w http.ResponseWriter, r *http.Request) {
	var req struct{ Project, Repo, Request string }
	err := decode(w, r, &req)
	if err == nil && req.Project != "" {
		var p *project.Project
		if p, err = project.Load(s.Runner.Store, req.Project); err == nil {
			req.Repo = p.Repo
		}
	}
	if err == nil && (strings.TrimSpace(req.Request) == "" || req.Repo == "") {
		err = errors.New("a project or repository, and a request, are needed")
	}
	var it *item.Item
	if err == nil {
		if it, err = s.Runner.Create(r.Context(), req.Repo, req.Request); err == nil {
			s.advance(it)
		}
	}
	reply(w, it, err)
}

func (s *Server) apiDecide(w http.ResponseWriter, r *http.Request) {
	var req struct{ Reason string }
	err := decode(w, r, &req)
	var it *item.Item
	if err == nil {
		it, err = item.Load(s.Runner.Store, r.PathValue("id"))
	}
	if err == nil {
		if err = s.Runner.Decide(it, r.PathValue("decision"), req.Reason); err == nil {
			s.advance(it)
		}
	}
	reply(w, it, err)
}

// apiFollow streams an item's activity as text lines until it waits on a
// human or is done and nothing is running it.
func (s *Server) apiFollow(w http.ResponseWriter, r *http.Request) {
	it, err := item.Load(s.Runner.Store, r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	id := it.ID
	ch := s.hub.subscribe() // before the first check, so nothing slips between
	defer s.hub.unsubscribe(ch)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	settled := func() bool {
		it, err := item.Load(s.Runner.Store, id)
		return err != nil || ((it.Waiting() || it.Done() || it.Failed()) && !s.Runner.Running(id))
	}
	flush()
	// A little grace: an item just decided on may not have started yet.
	grace := time.Now().Add(2 * time.Second)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e := <-ch:
			if e.ItemID == id && e.Line != "" {
				fmt.Fprintf(w, "%s  %s\n", time.Now().Format("15:04:05"), e.Line)
				flush()
			}
		case <-tick.C:
			if time.Now().After(grace) && settled() {
				return
			}
		case <-s.ctx.Done():
			return
		}
	}
}

// apiAgents lists the agents with their settings as runs now get them,
// globally or, with ?project=, in a project.
func (s *Server) apiAgents(w http.ResponseWriter, r *http.Request) {
	pid := r.URL.Query().Get("project")
	if pid != "" {
		if _, err := project.Load(s.Runner.Store, pid); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
	}
	setup, err := registry.Load(s.Runner.Cfg, s.Runner.Store, pid)
	reply(w, setup.Resolved(), err)
}
