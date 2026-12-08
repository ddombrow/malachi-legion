package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ddombrow/malachi/ai/openai"
	"github.com/ddombrow/malachi/coding"
	"github.com/starfederation/datastar-go/datastar"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/pipeline"
	"github.com/ddombrow/malachi-legion/internal/project"
	"github.com/ddombrow/malachi-legion/internal/registry"
)

// The agents screens: each agent's tier or pinned model, thinking level,
// tools, cost cap and role prompt, or a classifier's questions. The global
// screen overrides legion's definitions; a project's screen overrides the
// global settings for that project's runs, and maps tiers to its own
// models. Edits apply from the next run.

// scope is which layer a request edits: the global one, or a project's.
type scope struct {
	Project *project.Project // nil for global
	Base    string           // the screen's URL: /agents or /projects/{pid}/agents
	Setup   registry.Setup
}

func (sc scope) pid() string {
	if sc.Project == nil {
		return ""
	}
	return sc.Project.ID
}

// Parent names the layer this one inherits from, for hints and buttons.
func (sc scope) Parent() string {
	if sc.Project == nil {
		return "legion's default"
	}
	return "the global setting"
}

func (s *Server) scope(r *http.Request) (scope, error) {
	sc := scope{Base: "/agents"}
	if pid := r.PathValue("pid"); pid != "" {
		p, err := project.Load(s.Runner.Store, pid)
		if err != nil {
			return sc, err
		}
		sc.Project, sc.Base = p, "/projects/"+p.ID+"/agents"
	}
	var err error
	sc.Setup, err = registry.Load(s.Runner.Cfg, s.Runner.Store, sc.pid())
	return sc, err
}

type agentCard struct {
	registry.Agent
	Inherited    registry.Agent // what this layer starts from
	Model        string         // resolved
	Priced       bool           // the gateway or config.json prices the model, so the cost cap holds
	Customized   []string       // settings that differ from Inherited
	OverriddenBy []string       // on the global screen: projects with their own settings
}

type agentsView struct {
	Header header
	Scope  scope
	Cards  []agentCard
	Tiers  []tierRow // a project's tier mapping
	// Signals hold a project's tier form.
	Signals string
	// ModelLists are the tier fields' suggestions, by datalist id.
	ModelLists map[string][]string
	// NotifyCommand is config.json's notifyCommand, shown read-only on the
	// global page.
	NotifyCommand string
}

type tierRow struct {
	Name, Global, Own string
	List              string // the datalist of models of the tier's type
}

type agentEditView struct {
	Header     header
	Scope      scope
	Card       agentCard
	Tiers      []tierOption
	Models     []string // for the model field's suggestions
	Thinking   []string
	Tools      []toolOption
	Signals    string
	Listed     []string          // models config.json prices
	Gateways   []string          // providers that price their own replies
	TierModels map[string]string // tier → model, for the price warning
	Questions  questionsView     // a classifier's
}

type tierOption struct{ Name, Model string }

type toolOption struct {
	Name    string
	Default bool // in the inherited set
}

func (s *Server) header(page string) header {
	ps, _ := project.List(s.Runner.Store)
	return header{Projects: ps, Page: page}
}

func (s *Server) headerFor(sc scope) header {
	if sc.Project == nil {
		return s.header("agents")
	}
	h := s.header("project-agents")
	h.Project = sc.Project
	return h
}

func (s *Server) cards(sc scope) ([]agentCard, error) {
	var by map[string][]string
	if sc.Project == nil {
		ids, err := registry.Overriders(s.Runner.Store)
		if err != nil {
			return nil, err
		}
		names := map[string]string{}
		ps, _ := project.List(s.Runner.Store)
		for _, p := range ps {
			names[p.ID] = p.Name
		}
		by = map[string][]string{}
		for a, pids := range ids {
			for _, pid := range pids {
				if n, ok := names[pid]; ok {
					by[a] = append(by[a], n)
				}
			}
		}
	}
	var out []agentCard
	for _, a := range sc.Setup.All() {
		c, err := s.card(sc, a)
		if err != nil {
			return nil, err
		}
		c.OverriddenBy = by[a.Name]
		out = append(out, c)
	}
	return out, nil
}

func (s *Server) card(sc scope, a registry.Agent) (agentCard, error) {
	c := agentCard{Agent: a}
	var err error
	if sc.Project == nil {
		c.Inherited, err = registry.Default(a.Name)
	} else {
		c.Inherited, err = sc.Setup.Inherited(a.Name)
	}
	if err != nil {
		return c, err
	}
	c.Model, _ = sc.Setup.Model(a)
	c.Priced = sc.Setup.Cfg.Priced(c.Model)
	d := c.Inherited
	if a.Tier != d.Tier {
		c.Customized = append(c.Customized, "tier")
	}
	if a.Model != d.Model {
		c.Customized = append(c.Customized, "model")
	}
	if a.Thinking != d.Thinking {
		c.Customized = append(c.Customized, "thinking")
	}
	if !sameSet(a.Tools, d.Tools) {
		c.Customized = append(c.Customized, "tools")
	}
	if a.MaxCost != d.MaxCost {
		c.Customized = append(c.Customized, "cost cap")
	}
	if a.Role != d.Role {
		c.Customized = append(c.Customized, "role")
	}
	if qa, qd := fmt.Sprint(a.Questions), fmt.Sprint(d.Questions); qa != qd {
		c.Customized = append(c.Customized, "questions")
	}
	return c, nil
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	sort.Strings(a)
	sort.Strings(b)
	return slices.Equal(a, b)
}

func (s *Server) agentsPage(w http.ResponseWriter, r *http.Request) {
	sc, err := s.scope(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	cards, err := s.cards(sc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	v := agentsView{Header: s.headerFor(sc), Scope: sc, Cards: cards}
	if sc.Project == nil {
		v.NotifyCommand = s.Runner.Cfg.NotifyCommand
	}
	if sc.Project != nil {
		sig := map[string]any{"error": ""}
		for t, m := range s.Runner.Cfg.Models {
			own, _ := sc.Setup.OwnTier(t)
			v.Tiers = append(v.Tiers, tierRow{Name: t, Global: m, Own: own})
			sig["tier_"+t] = own
		}
		sort.Slice(v.Tiers, func(i, j int) bool { return v.Tiers[i].Name < v.Tiers[j].Name })
		b, _ := json.Marshal(sig)
		v.Signals = string(b)
		// Each tier's field suggests models of its type.
		ds := providerModels(r.Context())
		v.ModelLists = map[string][]string{}
		for i, t := range v.Tiers {
			typ := tierModel(t.Name)
			v.Tiers[i].List = "models-" + typ
			if _, ok := v.ModelLists[v.Tiers[i].List]; !ok {
				var named []string
				for n, m := range s.Runner.Cfg.Models {
					if tierModel(n) == typ {
						named = append(named, m)
					}
				}
				v.ModelLists[v.Tiers[i].List] = modelRefs(ds, typ, named...)
			}
		}
	}
	s.render(w, "agents", v)
}

func (s *Server) agentPage(w http.ResponseWriter, r *http.Request) {
	sc, err := s.scope(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	a, err := sc.Setup.Get(r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	c, err := s.card(sc, a)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	cfg := sc.Setup.Cfg
	v := agentEditView{Header: s.headerFor(sc), Scope: sc, Card: c, Thinking: registry.ThinkingLevels}
	for t, m := range cfg.Models {
		v.Tiers = append(v.Tiers, tierOption{t, m})
	}
	sort.Slice(v.Tiers, func(i, j int) bool { return v.Tiers[i].Name < v.Tiers[j].Name })
	v.TierModels = cfg.Models
	// Suggest what the agent can run on: models of its kind's type that the
	// providers serve, and the ones legion's configuration names for it.
	want := kindModel[c.Kind]
	var named []string
	for t, m := range s.Runner.Cfg.Models {
		if tierModel(t) == want {
			named = append(named, m)
		}
	}
	for t, m := range cfg.Models {
		if tierModel(t) == want {
			named = append(named, m)
		}
	}
	v.Models = modelRefs(providerModels(r.Context()), want, named...)
	for m := range cfg.Prices {
		v.Listed = append(v.Listed, m)
	}
	v.Gateways = config.CostReporting()
	sort.Strings(v.Listed)

	sig := map[string]any{
		"tier": c.Tier, "model": c.Agent.Model, "thinking": c.Thinking,
		"maxCost": c.MaxCost, "role": c.Role, "error": "",
	}
	for _, t := range registry.ToolNames() {
		v.Tools = append(v.Tools, toolOption{t, slices.Contains(c.Inherited.Tools, t)})
		sig["tool_"+t] = slices.Contains(c.Tools, t)
	}
	if c.Kind == registry.KindClassifier {
		v.Questions = questionsView{Base: sc.Base, Forms: questionForms(c.Questions)}
		for k, val := range questionSignals(v.Questions.Forms, 0) {
			sig[k] = val
		}
		sig["sample"] = ""
	}
	b, _ := json.Marshal(sig)
	v.Signals = string(b)
	s.render(w, "agent", v)
}

// saveAgent stores the form; Datastar sends every signal, tools as one
// boolean each.
func (s *Server) saveAgent(w http.ResponseWriter, r *http.Request) {
	var sig map[string]any
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sse := datastar.NewSSE(w, r)
	fail := func(err error) { _ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()}) }
	sc, err := s.scope(r)
	if err != nil {
		fail(err)
		return
	}
	str := func(k string) string { v, _ := sig[k].(string); return v }
	set := registry.Settings{Tier: str("tier"), Model: str("model"), Thinking: str("thinking"), Role: str("role"), Tools: []string{}}
	switch v := sig["maxCost"].(type) {
	case float64:
		set.MaxCost = v
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			fail(fmt.Errorf("cost cap %q is not a number", v))
			return
		}
		set.MaxCost = f
	}
	for _, t := range registry.ToolNames() {
		if on, _ := sig["tool_"+t].(bool); on {
			set.Tools = append(set.Tools, t)
		}
	}
	if _, ok := sig["qcount"]; ok {
		set.Questions = questionsFromSignals(sig)
	}
	if err := s.checkModel(r.Context(), sc, r.PathValue("name"), set); err != nil {
		fail(err)
		return
	}
	if err := registry.SaveProject(s.Runner.Store, s.Runner.Cfg, sc.pid(), r.PathValue("name"), set); err != nil {
		fail(err)
		return
	}
	s.hub.publish(pipeline.Event{Changed: true})
	_ = sse.Redirect(sc.Base)
}

func (s *Server) resetAgent(w http.ResponseWriter, r *http.Request) {
	sse := datastar.NewSSE(w, r)
	sc, err := s.scope(r)
	if err == nil {
		err = registry.ResetProject(s.Runner.Store, sc.pid(), r.PathValue("name"))
	}
	if err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	s.hub.publish(pipeline.Event{Changed: true})
	_ = sse.Redirect(sc.Base + "/" + r.PathValue("name"))
}

// saveTiers stores a project's models for tiers, one tier_<name> signal
// each; empty follows config.json.
func (s *Server) saveTiers(w http.ResponseWriter, r *http.Request) {
	var sig map[string]any
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sse := datastar.NewSSE(w, r)
	sc, err := s.scope(r)
	if err == nil && sc.Project == nil {
		err = fmt.Errorf("tiers are set per project; config.json holds the global ones")
	}
	if err == nil {
		tiers := map[string]string{}
		for t := range s.Runner.Cfg.Models {
			tiers[t], _ = sig["tier_"+t].(string)
		}
		err = s.checkTiers(r.Context(), tiers)
		if err == nil {
			err = registry.SaveProjectTiers(s.Runner.Store, s.Runner.Cfg, sc.pid(), tiers)
		}
	}
	if err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	s.hub.publish(pipeline.Event{Changed: true})
	_ = sse.Redirect(sc.Base)
}

// tierModels are the models for tiers in the request's scope.
func (s *Server) tierModels(r *http.Request) map[string]string {
	if sc, err := s.scope(r); err == nil {
		return sc.Setup.Cfg.Models
	}
	return s.Runner.Cfg.Models
}

// lookupModel is malachi's model lookup; tests replace it.
var lookupModel = func(ctx context.Context, ref string) (coding.ModelDetails, error) {
	settings, err := coding.LoadSettings(coding.Home())
	if err != nil {
		return coding.ModelDetails{}, err
	}
	return coding.LookupModel(ctx, settings, ref)
}

// checkModel refuses a model the agent cannot run on: one of the wrong
// type (a coding agent needs a chat model, the classifier a decision
// model), or one the provider's model list does not have. When the list
// cannot be read the model gets the benefit of the doubt.
func (s *Server) checkModel(ctx context.Context, sc scope, name string, set registry.Settings) error {
	a, err := sc.Setup.Get(name)
	if err != nil {
		return err
	}
	if set.Tier != "" {
		a.Tier = set.Tier
	}
	a.Model = set.Model
	ref, err := sc.Setup.Model(a)
	if err != nil || ref == "" {
		return nil // no model yet: the run says so
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	d, err := lookupModel(ctx, ref)
	if err != nil {
		return err
	}
	return modelFits(d, ref, name, kindModel[a.Kind])
}

// kindModel is the model type each kind of agent runs on.
var kindModel = map[string]string{
	registry.KindCoding:     openai.ModelChat,
	registry.KindClassifier: openai.ModelDecision,
	registry.KindEmbedding:  openai.ModelEmbedding,
}

// tierModel is the model type a tier must serve: the decision and
// embedding tiers' own, the rest chat.
func tierModel(tier string) string {
	switch tier {
	case config.TierDecision:
		return openai.ModelDecision
	case config.TierEmbedding:
		return openai.ModelEmbedding
	}
	return openai.ModelChat
}

// modelFits refuses a model of the wrong type for who, or one its
// provider's list does not have, unless the list could not be read.
func modelFits(d coding.ModelDetails, ref, who, want string) error {
	switch {
	case d.Type != want:
		return fmt.Errorf("%s is %s model; %s needs %s model", ref, article(d.Type), who, article(want))
	case !d.Listed && d.ListError == nil:
		return fmt.Errorf("%s does not serve %s; check the model id", d.Provider, d.Model)
	}
	return nil
}

// checkTiers checks each model a project maps a tier to, as checkModel does
// an agent's.
func (s *Server) checkTiers(ctx context.Context, tiers map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	names := make([]string, 0, len(tiers))
	for t := range tiers {
		names = append(names, t)
	}
	sort.Strings(names)
	for _, t := range names {
		ref := strings.TrimSpace(tiers[t])
		if ref == "" || ref == s.Runner.Cfg.Models[t] {
			continue
		}
		d, err := lookupModel(ctx, ref)
		if err != nil {
			return fmt.Errorf("%s tier: %w", t, err)
		}
		if err := modelFits(d, ref, "the "+t+" tier", tierModel(t)); err != nil {
			return err
		}
	}
	return nil
}

// article puts "a" or "an" before word.
func article(word string) string {
	if word != "" && strings.ContainsRune("aeiou", rune(word[0])) {
		return "an " + word
	}
	return "a " + word
}
