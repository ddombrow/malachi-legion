package web

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/starfederation/datastar-go/datastar"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/coding"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/registry"
)

// The classifier's part of the agents screen: its questions, edited as one
// set of flat signals per question (q0_name, q0_type, …, and qcount), and a
// way to try them on a sample work order before saving.

// newDecider builds a decider for a model reference; tests replace it.
var newDecider = func(ref string) (agent.Decider, string, error) { return coding.NewDecider("", ref) }

// questionsView is the questions editor; Base is the agents screen it is on.
type questionsView struct {
	Base  string
	Forms []questionForm
}

type questionForm struct {
	I            int
	Name, Type   string
	Instructions string
	Options      string // one "name: meaning" per line
	Levels       string // one per line, lowest first
	Yes, No      string
}

func questionForms(qs []config.Question) []questionForm {
	out := make([]questionForm, len(qs))
	for i, q := range qs {
		f := questionForm{I: i, Name: q.Name, Type: q.Type, Instructions: q.Instructions, Yes: q.Yes, No: q.No, Levels: strings.Join(q.Levels, "\n")}
		var opts []string
		for _, o := range q.Options {
			if o.Meaning != "" {
				opts = append(opts, o.Name+": "+o.Meaning)
			} else {
				opts = append(opts, o.Name)
			}
		}
		f.Options = strings.Join(opts, "\n")
		out[i] = f
	}
	return out
}

// questionSignals are the signals for forms; stale names past the end are
// set to nil, which removes them.
func questionSignals(forms []questionForm, stale int) map[string]any {
	sig := map[string]any{"qcount": len(forms)}
	for _, f := range forms {
		p := fmt.Sprintf("q%d_", f.I)
		sig[p+"name"], sig[p+"type"], sig[p+"instructions"] = f.Name, f.Type, f.Instructions
		sig[p+"options"], sig[p+"levels"], sig[p+"yes"], sig[p+"no"] = f.Options, f.Levels, f.Yes, f.No
	}
	for i := len(forms); i < stale; i++ {
		for _, k := range []string{"name", "type", "instructions", "options", "levels", "yes", "no"} {
			sig[fmt.Sprintf("q%d_%s", i, k)] = nil
		}
	}
	return sig
}

// questionsFromSignals reads the questions the form holds.
func questionsFromSignals(sig map[string]any) []config.Question {
	str := func(k string) string { v, _ := sig[k].(string); return v }
	n := 0
	switch v := sig["qcount"].(type) {
	case float64:
		n = int(v)
	case string:
		n, _ = strconv.Atoi(v)
	}
	var qs []config.Question
	for i := 0; i < n && i < 50; i++ {
		p := fmt.Sprintf("q%d_", i)
		q := config.Question{Name: str(p + "name"), Type: str(p + "type"), Instructions: str(p + "instructions"), Yes: str(p + "yes"), No: str(p + "no")}
		for _, line := range strings.Split(str(p+"options"), "\n") {
			name, meaning, _ := strings.Cut(line, ":")
			q.Options = append(q.Options, config.Option{Name: strings.TrimSpace(name), Meaning: strings.TrimSpace(meaning)})
		}
		q.Levels = strings.Split(str(p+"levels"), "\n")
		qs = append(qs, q)
	}
	return qs
}

// editQuestions adds a question, or removes question i, and re-renders the
// editor with the form's current values.
func (s *Server) editQuestions(w http.ResponseWriter, r *http.Request) {
	var sig map[string]any
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	forms := questionForms(questionsFromSignals(sig))
	// Keep the form's text as typed, not as parsed.
	for i := range forms {
		p := fmt.Sprintf("q%d_", i)
		forms[i].Options, _ = sig[p+"options"].(string)
		forms[i].Levels, _ = sig[p+"levels"].(string)
	}
	before := len(forms)
	switch r.URL.Query().Get("op") {
	case "add":
		forms = append(forms, questionForm{Type: registry.QuestionChoice})
	case "remove":
		if i, err := strconv.Atoi(r.URL.Query().Get("i")); err == nil && i >= 0 && i < len(forms) {
			forms = append(forms[:i], forms[i+1:]...)
		}
	}
	for i := range forms {
		forms[i].I = i
	}
	sse := datastar.NewSSE(w, r)
	sc, err := s.scope(r)
	if err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	var b bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&b, "questions", questionsView{Base: sc.Base, Forms: forms}); err != nil {
		_ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()})
		return
	}
	// Signals first, so the new inputs bind to values that exist.
	_ = sse.MarshalAndPatchSignals(questionSignals(forms, before))
	_ = sse.PatchElements(b.String())
}

type tryView struct {
	Model   string
	Answers []tryAnswer
	Tokens  int64
	Cost    float64
	Took    time.Duration
}

type tryAnswer struct {
	Name, Type string
	Top        string  // the likeliest answer, in words
	Confidence float64 // 0 when the model gave none
	Bars       []bar   // every answer's probability
}

type bar struct {
	Label string
	P     float64
}

// tryClassifier asks the questions on the form about a sample work order:
// a real call to the decision model, costing a fraction of a cent.
func (s *Server) tryClassifier(w http.ResponseWriter, r *http.Request) {
	var sig map[string]any
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sse := datastar.NewSSE(w, r)
	fail := func(err error) { _ = sse.MarshalAndPatchSignals(map[string]any{"error": err.Error()}) }
	sample, _ := sig["sample"].(string)
	if strings.TrimSpace(sample) == "" {
		fail(fmt.Errorf("write a sample work order to try the questions on"))
		return
	}
	qs := registry.CleanQuestions(questionsFromSignals(sig))
	if err := registry.ValidateQuestions(qs); err != nil {
		fail(err)
		return
	}
	ref, _ := sig["model"].(string)
	if ref = strings.TrimSpace(ref); ref == "" {
		tier, _ := sig["tier"].(string)
		ref = s.tierModels(r)[tier]
	}
	d, model, err := newDecider(ref)
	if err != nil {
		fail(err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	start := time.Now()
	res, err := d.Decide(ctx, agent.DecideRequest{Model: model, State: strings.TrimSpace(sample), Questions: registry.DecideQuestions(qs)})
	if err != nil {
		fail(err)
		return
	}
	v := tryView{Model: res.Model, Tokens: res.Usage.TotalTokens, Took: time.Since(start).Round(time.Millisecond)}
	if c, ok := s.Runner.Cfg.Cost(ref, res.Usage); ok {
		v.Cost = c
	}
	if res.Usage.Cost.Total > 0 {
		v.Cost = res.Usage.Cost.Total // the gateway's own figure
	}
	for _, q := range qs {
		a, ok := res.Answers[q.Name]
		if !ok {
			continue
		}
		v.Answers = append(v.Answers, answerView(q, a))
	}
	var b bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&b, "try-result", v); err != nil {
		fail(err)
		return
	}
	_ = sse.MarshalAndPatchSignals(map[string]any{"error": ""})
	_ = sse.PatchElements(b.String())
}

func answerView(q config.Question, a agent.Answer) tryAnswer {
	t := tryAnswer{Name: q.Name, Type: q.Type}
	if a.Confidence != nil {
		t.Confidence = *a.Confidence
	}
	switch q.Type {
	case registry.QuestionChoice:
		t.Top = a.Choice
		for name, p := range a.Probabilities {
			t.Bars = append(t.Bars, bar{name, p})
		}
		sort.Slice(t.Bars, func(i, j int) bool { return t.Bars[i].P > t.Bars[j].P })
	case registry.QuestionScore:
		t.Top = fmt.Sprintf("%.2f", a.Score)
		if i := int(a.Score + 0.5); i >= 0 && i < len(q.Levels) {
			t.Top += " · " + q.Levels[i]
		}
		for i, p := range a.LevelProbabilities {
			if i < len(q.Levels) {
				t.Bars = append(t.Bars, bar{q.Levels[i], p})
			}
		}
	case registry.QuestionYesNo:
		if a.Yes >= 0.5 {
			t.Top = "yes"
		} else {
			t.Top = "no"
		}
		t.Bars = []bar{{"yes", a.Yes}, {"no", 1 - a.Yes}}
	}
	return t
}
