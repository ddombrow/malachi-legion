package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/starfederation/datastar-go/datastar"

	"github.com/ddombrow/malachi-legion/internal/pipeline"
	"github.com/ddombrow/malachi-legion/internal/project"
)

// The project wizard: point it at a repository, legion inspects the
// repository's files and suggests how to check work there, you adjust and
// save. Editing a project is the wizard's second step on its own.

type projectView struct {
	Header  header
	Editing *project.Project // nil for a new project
	Pre     preflightView    // the project's preflight, when editing
	Signals string           // the form's initial Datastar signals
}

type projectSignals struct {
	PID    string `json:"pid"`
	Repo   string `json:"repo"`
	Name   string `json:"name"`
	Syntax string `json:"syntax"`
	Gate   string `json:"gate"`
	Links  string `json:"links"` // one per line
	Step   int    `json:"step"`
	Error  string `json:"error"`
}

func (s *Server) projectPage(w http.ResponseWriter, r *http.Request) {
	ps, err := project.List(s.Runner.Store)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	v := projectView{Header: header{Projects: ps}}
	sig := projectSignals{Step: 1}
	if pid := r.PathValue("pid"); pid != "" {
		p, err := project.Load(s.Runner.Store, pid)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		v.Editing, v.Header.Project = p, p
		v.Pre = s.preflightOf(p)
		sig = projectSignals{PID: p.ID, Repo: p.Repo, Name: p.Name, Syntax: p.Syntax, Gate: p.Gate, Links: strings.Join(p.Links, "\n"), Step: 2}
	}
	b, _ := json.Marshal(sig)
	v.Signals = string(b)
	s.render(w, "project", v)
}

// inspect is the wizard's first step: look at the repository and fill in
// the second step's form.
func (s *Server) inspect(w http.ResponseWriter, r *http.Request) {
	var sig projectSignals
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sse := datastar.NewSSE(w, r)
	sug, err := project.Detect(sig.Repo)
	if err == nil {
		if p := project.ForRepo(s.Runner.Store, sug.Repo); p != nil {
			err = errors.New("that repository is already the project " + p.Name)
		}
	}
	if err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	var b bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&b, "notes", sug.Notes); err == nil {
		_ = sse.PatchElements(b.String())
	}
	_ = sse.MarshalAndPatchSignals(projectSignals{
		Repo: sug.Repo, Name: sug.Name, Syntax: sug.Syntax, Gate: sug.Gate,
		Links: strings.Join(sug.Links, "\n"), Step: 2,
	})
}

// saveProject creates or updates a project and opens it.
func (s *Server) saveProject(w http.ResponseWriter, r *http.Request) {
	var sig projectSignals
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sse := datastar.NewSSE(w, r)
	p := &project.Project{}
	if sig.PID != "" {
		old, err := project.Load(s.Runner.Store, sig.PID)
		if err != nil {
			_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
			return
		}
		p = old
	}
	p.Repo, p.Name, p.Syntax, p.Gate, p.Links = sig.Repo, sig.Name, sig.Syntax, sig.Gate, strings.Split(sig.Links, "\n")
	if err := project.Save(s.Runner.Store, p); err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	s.hub.publish(pipeline.Event{Changed: true}) // other pages' lists show project names
	// The check runs in the background; the page shows "checking…" until it lands.
	s.Runner.StartPreflight(p.ID)
	_ = sse.Redirect("/?project=" + p.ID)
}

// preflightProject runs the project's preflight on demand. When the request
// carries the settings form, the form's values are saved first, so the
// check runs what the form shows.
func (s *Server) preflightProject(w http.ResponseWriter, r *http.Request) {
	var sig projectSignals
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p, err := project.Load(s.Runner.Store, r.PathValue("pid"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	sse := datastar.NewSSE(w, r)
	if sig.Repo != "" && sig.Name != "" {
		p.Name, p.Syntax, p.Gate, p.Links = sig.Name, sig.Syntax, sig.Gate, nonBlank(sig.Links)
		if err := project.Save(s.Runner.Store, p); err != nil {
			_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
			return
		}
		s.hub.publish(pipeline.Event{Changed: true})
	}
	pf, err := s.Runner.Preflight(r.Context(), p.ID)
	if err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	var b bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&b, "preflight", preflightView{Pf: pf, Checking: s.Runner.Checking(p.ID)}); err == nil {
		_ = sse.PatchElements(b.String())
	}
}

// nonBlank splits the links field into one entry per non-blank line.
func nonBlank(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}
