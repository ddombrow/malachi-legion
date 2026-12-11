package web

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai/fake"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/pipeline"
	"github.com/ddombrow/malachi-legion/internal/project"
	"github.com/ddombrow/malachi-legion/internal/registry"
	"github.com/ddombrow/malachi-legion/internal/store"
)

// Templates parse, and the pages render with an item in every state the
// detail view branches on.
func TestPagesRender(t *testing.T) {
	home := t.TempDir()
	r := pipeline.New(config.Default(), openStore(t, home), nil)
	s := New(context.Background(), r, 1)
	h := s.Handler()

	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	// A fresh legion sends you to the wizard.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/projects/new" {
		t.Fatalf("GET / with nothing = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if !strings.Contains(get("/projects/new"), "New project") {
		t.Fatal("wizard not shown")
	}

	it, err := item.New(r.Store, "", "/repo", "add a thing\nwith detail")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(it.SpecDir(), "SPEC.md"), []byte("# Goal\n\n<script>x</script> do it\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	it.Runs = []item.Run{
		{Agent: "spec", Round: 1, Started: time.Now(), Ended: time.Now(), Cost: 0.5, CostKnown: true, Outcome: "ok", Log: it.Path("logs/spec-1.md")},
		{Agent: "builder", Round: 1, Started: time.Now(), Outcome: "ok", Log: it.Path("logs/builder-1.md")},
	}
	it.Checks = []item.Checks{{Label: "baseline", Output: "review/checks-baseline.txt"}, {Label: "round-1", Passed: true, Output: "review/checks-round-1.txt", Tampered: []string{"a_test.go"}}}
	it.Decisions = []item.Decision{{Checkpoint: "spec", Decision: "approve", At: time.Now()}}
	for _, st := range []item.State{item.StateNew, item.StateSpecReview, item.StateBuilding, item.StateReviewing, item.StateResultReview, item.StateBuilding + "!", item.StateAccepted} {
		it.State, it.Error, it.Round = st, "", 1
		if strings.HasSuffix(string(st), "!") { // a failed step
			it.State, it.Error = item.State(strings.TrimSuffix(string(st), "!")), "HTTP 429"
		}
		if err := it.Save(); err != nil {
			t.Fatal(err)
		}
		body := get("/items/" + it.ID)
		if !strings.Contains(body, "add a thing") {
			t.Fatalf("%s: title missing", st)
		}
		if strings.Contains(body, "<script>x</script>") {
			t.Fatalf("%s: raw HTML from the spec was rendered", st)
		}
		if it.Error != "" && (!strings.Contains(body, "Building failed in round 1") || !strings.Contains(body, "HTTP 429") || !strings.Contains(body, ">Retry<")) {
			t.Fatalf("failed step not offered for retry: %s", body)
		}
	}
	it.Error = ""
	// At spec review, the baseline's failure is read for the human.
	write(t, filepath.Join(it.ChecksDir(), "files", "x", "new_test.go"), "package x\n")
	write(t, it.Path("review/checks-baseline.txt"), "vet: x/new_test.go:4:2: undefined: Widget\n")
	it.State = item.StateSpecReview
	if err := it.Save(); err != nil {
		t.Fatal(err)
	}
	if body := get("/items/" + it.ID); !strings.Contains(body, "fail before the build, as they should") || !strings.Contains(body, "<code>Widget</code>") {
		t.Fatalf("baseline not explained: %s", body)
	}
	write(t, it.Path("review/checks-baseline.txt"), "x/new_test.go:1:9: expected 'package', found pakage\n")
	if body := get("/items/" + it.ID); !strings.Contains(body, "do not compile, and building will not fix that") || !strings.Contains(body, "found pakage") {
		t.Fatalf("broken checks not flagged: %s", body)
	}
	if body := get("/items/" + it.ID); !strings.Contains(body, "≥ $0.500") {
		t.Fatal("partial cost not shown")
	}

	// At result review, a round with no final review can be sent to one.
	it.State = item.StateResultReview
	if err := it.Save(); err != nil {
		t.Fatal(err)
	}
	if body := get("/items/" + it.ID); !strings.Contains(body, "/decide/review") || !strings.Contains(body, "Run final review") {
		t.Fatalf("no way to ask for the final review: %s", body)
	}
	write(t, it.Path("review/review-1.json"), `{"verdict":"pass","summary":"fine"}`)
	if body := get("/items/" + it.ID); strings.Contains(body, "Run final review") {
		t.Fatal("offered a second final review of the same round")
	}
}

func TestFileStaysInItem(t *testing.T) {
	home := t.TempDir()
	r := pipeline.New(config.Default(), openStore(t, home), nil)
	h := New(context.Background(), r, 1).Handler()
	it, err := item.New(r.Store, "", "/repo", "x")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"item.json", "../../config.json", "/etc/passwd", "wt/.git", "spec/../item.json"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/items/"+it.ID+"/file?path="+p, nil))
		if rec.Code == http.StatusOK {
			t.Fatalf("served %s", p)
		}
	}
}

func TestPostNeedsDatastarHeader(t *testing.T) {
	r := pipeline.New(config.Default(), openStore(t, t.TempDir()), nil)
	h := New(context.Background(), r, 1).Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/items", strings.NewReader(`{}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST without Datastar header = %d", rec.Code)
	}
}

func openStore(t *testing.T, home string) *store.Store {
	t.Helper()
	st, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

func post(t *testing.T, h http.Handler, path, signals string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(signals))
	req.Header.Set("Datastar-Request", "true")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Body.String()
}

// The wizard: inspect fills the form, saving creates the project, and the
// page then shows that project's items only.
func TestProjectWizard(t *testing.T) {
	home := t.TempDir()
	r := pipeline.New(config.Default(), openStore(t, home), nil)
	h := New(context.Background(), r, 1).Handler()
	repo := gitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "justfile"), []byte("ci:\n    go test ./...\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if out := post(t, h, "/projects/inspect", `{"repo":"`+t.TempDir()+`"}`); !strings.Contains(out, "not a git repository") {
		t.Fatalf("inspect of a non-repo: %s", out)
	}
	out := post(t, h, "/projects/inspect", `{"repo":"`+repo+`"}`)
	if !strings.Contains(out, `"gate":"just ci"`) || !strings.Contains(out, `"step":2`) || !strings.Contains(out, `id="notes"`) {
		t.Fatalf("inspect: %s", out)
	}
	out = post(t, h, "/projects", `{"repo":"`+repo+`","name":"Widget","gate":"true","links":""}`)
	if !strings.Contains(out, "/?project=widget") {
		t.Fatalf("save: %s", out)
	}
	if out := post(t, h, "/projects/inspect", `{"repo":"`+repo+`"}`); !strings.Contains(out, "already the project Widget") {
		t.Fatalf("second inspect: %s", out)
	}

	other, err := item.New(r.Store, "", "/elsewhere", "not this one")
	if err != nil {
		t.Fatal(err)
	}
	mine, err := r.Create(context.Background(), repo, "make a widget")
	if err != nil {
		t.Fatal(err)
	}
	if mine.Project != "widget" {
		t.Fatalf("item project = %q", mine.Project)
	}
	get := func(path string) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	body := get("/?project=widget")
	if !strings.Contains(body, "make a widget") || strings.Contains(body, "not this one") {
		t.Fatal("project page lists the wrong items")
	}
	if body := get("/"); !strings.Contains(body, "make a widget") || !strings.Contains(body, "not this one") {
		t.Fatal("all-projects page misses items")
	}
	// The overview: a card per project, counting its items.
	if body := get("/"); !strings.Contains(body, `id="overview"`) || !strings.Contains(body, "<b>1</b> running") || !strings.Contains(body, "on repositories with no project") {
		t.Fatalf("overview: %s", body)
	}
	mine.State = item.StateSpecReview
	if err := mine.Save(); err != nil {
		t.Fatal(err)
	}
	if body := get("/"); !strings.Contains(body, "needs-you") || !strings.Contains(body, "<b>1</b> waiting on you") {
		t.Fatal("waiting item not on the card")
	}
	if strings.Contains(get("/?project=widget"), `id="overview"`) {
		t.Fatal("overview on a project page")
	}
	if !strings.Contains(get("/items/"+other.ID), "not this one") || !strings.Contains(get("/projects/widget"), "Save") {
		t.Fatal("item or settings page")
	}

	out = post(t, h, "/projects", `{"pid":"widget","repo":"`+repo+`","name":"Widget","gate":"","links":"../out"}`)
	if !strings.Contains(out, "inside the repository") {
		t.Fatalf("escaping link saved: %s", out)
	}
	post(t, h, "/projects", `{"pid":"widget","repo":"`+repo+`","name":"Widget","gate":"","links":""}`)
	if g := r.Settings(mine).Gate; g != "" {
		t.Fatalf("gate after edit = %q; settings are read fresh", g)
	}
}

// The CLI's API: only with the token, and it reaches the same records.
func TestAPI(t *testing.T) {
	// The item below must fail for want of a key, never spend real money.
	t.Setenv("OPENCODE_API_KEY", "")
	home := t.TempDir()
	r := pipeline.New(config.Default(), openStore(t, home), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := New(ctx, r, 1)
	s.Token = "secret"
	h := s.Handler()
	call := func(method, path, token, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	for _, tok := range []string{"", "wrong"} {
		if code, _ := call(http.MethodGet, "/api/items", tok, ""); code != http.StatusUnauthorized {
			t.Fatalf("token %q: %d", tok, code)
		}
	}
	if code, _ := call(http.MethodPost, "/api/projects", "", `{}`); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST: %d", code)
	}

	repo := gitRepo(t)
	code, body := call(http.MethodPost, "/api/projects", "secret", `{"name":"Gadget","repo":"`+repo+`","gate":"true"}`)
	if code != http.StatusOK || !strings.Contains(body, `"id":"gadget"`) {
		t.Fatalf("save project: %d %s", code, body)
	}
	if code, body := call(http.MethodPost, "/api/projects", "secret", `{"name":"Dup","repo":"`+repo+`"}`); code != http.StatusUnprocessableEntity || !strings.Contains(body, "already the project") {
		t.Fatalf("duplicate project: %d %s", code, body)
	}

	// An item the pipeline cannot advance here (no models): created, then
	// it fails, and a follow ends once it has settled.
	code, body = call(http.MethodPost, "/api/items", "secret", `{"project":"gadget","request":"make a gadget"}`)
	if code != http.StatusOK || !strings.Contains(body, `"project":"gadget"`) {
		t.Fatalf("create: %d %s", code, body)
	}
	var it item.Item
	if err := json.Unmarshal([]byte(body), &it); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		call(http.MethodGet, "/api/items/"+it.ID+"/follow", "secret", "")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("follow did not end")
	}
	if code, body := call(http.MethodGet, "/api/items/"+it.ID[:12], "secret", ""); code != http.StatusOK || !strings.Contains(body, it.ID) {
		t.Fatalf("item by prefix: %d %s", code, body)
	}
	if code, body := call(http.MethodPost, "/api/items/"+it.ID+"/decide/frobnicate", "secret", `{}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("bad decision: %d %s", code, body)
	}
}

// The agents screen renders, saves through the form's signals, and resets.
func TestAgentsScreen(t *testing.T) {
	r := pipeline.New(config.Default(), openStore(t, t.TempDir()), nil)
	h := New(context.Background(), r, 1).Handler()
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	if body := get("/agents"); !strings.Contains(body, `href="/agents/verifier"`) || strings.Contains(body, "customised</span>") {
		t.Fatalf("agents page: %s", body)
	}
	body := get("/agents/verifier")
	if !strings.Contains(body, "data-bind:tool_bash") || !strings.Contains(body, "data-bind:max-cost") || !strings.Contains(body, "&#34;tool_bash&#34;:true") {
		t.Fatalf("form: %s", body)
	}
	role := registryRole(t, "verifier")
	sig := func(model, cost string) string {
		b, _ := json.Marshal(map[string]any{"tier": "work", "model": model, "thinking": "high", "maxCost": cost, "role": role,
			"tool_read": true, "tool_grep": true, "tool_bash": false})
		return string(b)
	}
	if out := post(t, h, "/agents/verifier", sig("", "abc")); !strings.Contains(out, "not a number") {
		t.Fatalf("bad cost: %s", out)
	}
	if out := post(t, h, "/agents/verifier", sig("opencode-go/claude-haiku-5-5", "0.75")); !strings.Contains(out, "/agents") || strings.Contains(out, "error") {
		t.Fatalf("save: %s", out)
	}
	// The gateway prices OpenCode Go's replies itself: the cap holds without
	// a config.json price.
	if body := get("/agents"); !strings.Contains(body, "customised") || !strings.Contains(body, "claude-haiku-5-5") || strings.Contains(body, "not enforced") {
		t.Fatalf("after save: %s", body)
	}
	// A provider that reports no cost, with no price in config.json, does not.
	post(t, h, "/agents/verifier", sig("ollama/llama4", "0.75"))
	if body := get("/agents"); !strings.Contains(body, "not enforced") {
		t.Fatalf("unpriced model not flagged: %s", body)
	}
	post(t, h, "/agents/verifier/reset", `{}`)
	if strings.Contains(get("/agents"), "customised</span>") {
		t.Fatal("reset kept the override")
	}
}

func registryRole(t *testing.T, name string) string {
	t.Helper()
	a, err := registry.Default(name)
	if err != nil {
		t.Fatal(err)
	}
	return a.Role
}

// The sidebar replaces the top bar; a project page has the work order pane;
// each kind of agent shows only its settings.
func TestLayoutAndAgentKinds(t *testing.T) {
	home := t.TempDir()
	r := pipeline.New(config.Default(), openStore(t, home), nil)
	h := New(context.Background(), r, 1).Handler()
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	p := &project.Project{Name: "Widget", Repo: gitRepo(t)}
	if err := project.Save(r.Store, p); err != nil {
		t.Fatal(err)
	}
	body := get("/?project=" + p.ID)
	for _, want := range []string{`class="brand"`, "Global agent settings", "Project agents", `class="workorder"`, "Project settings", `href="/static/legion.svg"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("project page lacks %s", want)
		}
	}
	if strings.Contains(body, `class="top"`) || strings.Contains(body, "≤$") {
		t.Fatal("the top bar or the agent strip is still there")
	}
	if strings.Contains(get("/"), `class="workorder"`) {
		t.Fatal("work order pane on the all-projects page")
	}
	if !strings.Contains(get("/agents"), `class="active">Global agent settings`) {
		t.Fatal("agents page not marked in the sidebar")
	}
	emb := get("/agents/embedder")
	if strings.Contains(emb, "data-bind:role") || strings.Contains(emb, "data-bind:thinking") || strings.Contains(emb, "data-bind:tool_") || !strings.Contains(emb, "data-bind:model") {
		t.Fatal("embedder form shows settings it does not have")
	}
	cls := get("/agents/classifier")
	if strings.Contains(cls, "data-bind:tool_") || strings.Contains(cls, "data-bind:role") || strings.Contains(cls, "data-bind:thinking") ||
		!strings.Contains(cls, "data-bind:q2_type") || !strings.Contains(cls, "data-bind:sample") {
		t.Fatal("classifier form")
	}
	if !strings.Contains(get("/agents/builder"), "data-bind:tool_bash") {
		t.Fatal("builder form lost its tools")
	}
}

// The classifier's questions: edited as flat signals, saved, and tried on a
// sample with a scripted decider.
func TestClassifierQuestions(t *testing.T) {
	r := pipeline.New(config.Default(), openStore(t, t.TempDir()), nil)
	h := New(context.Background(), r, 1).Handler()
	form := map[string]any{"tier": "decision", "model": "", "qcount": 2,
		"q0_name": "kind", "q0_type": "choice", "q0_instructions": "What kind?", "q0_options": "feature: new\nbugfix: broken\n",
		"q1_name": "big", "q1_type": "yesno", "q1_instructions": "Is it big?", "q1_yes": "many files"}
	enc := func(m map[string]any) string { b, _ := json.Marshal(m); return string(b) }

	out := post(t, h, "/agents/classifier/questions?op=add", enc(form))
	if !strings.Contains(out, `"qcount":3`) || !strings.Contains(out, "data-bind:q2_name") || !strings.Contains(out, `"q1_yes":"many files"`) {
		t.Fatalf("add: %s", out)
	}
	out = post(t, h, "/agents/classifier/questions?op=remove&i=0", enc(form))
	if !strings.Contains(out, `"qcount":1`) || !strings.Contains(out, `"q0_name":"big"`) || !strings.Contains(out, `"q1_name":null`) {
		t.Fatalf("remove: %s", out)
	}

	// Try it: the decider is asked the form's questions about the sample.
	conf := 0.9
	fd := fake.NewDecider(fake.Answers(map[string]agent.Answer{
		"kind": {Type: agent.QuestionChoice, Choice: "bugfix", Probabilities: map[string]float64{"feature": 0.1, "bugfix": 0.9}, Confidence: &conf},
		"big":  {Type: agent.QuestionYesNo, Yes: 0.2},
	}))
	var asked string
	old := newDecider
	newDecider = func(ref string) (agent.Decider, string, error) { asked = ref; return fd, "gemini-decision-1", nil }
	defer func() { newDecider = old }()
	form["sample"] = "the login page crashes"
	out = post(t, h, "/agents/classifier/try", enc(form))
	if asked != "opencode-go/gemini-decision-1" || len(fd.Requests) != 1 {
		t.Fatalf("decider for %q, %d requests", asked, len(fd.Requests))
	}
	req := fd.Requests[0]
	if req.State != "the login page crashes" || req.Questions["kind"].Options["bugfix"] != "broken" || req.Questions["big"].Type != agent.QuestionYesNo {
		t.Fatalf("request %+v", req)
	}
	if !strings.Contains(out, "bugfix") || !strings.Contains(out, "confidence 90%") || !strings.Contains(out, "→ <b>no</b>") {
		t.Fatalf("try result: %s", out)
	}

	// Save the questions; the card lists them.
	form["role"], form["thinking"], form["maxCost"] = "", "", 0
	if out := post(t, h, "/agents/classifier", enc(form)); strings.Contains(out, `"error"`) {
		t.Fatalf("save: %s", out)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agents", nil))
	if !strings.Contains(rec.Body.String(), "kind, big") {
		t.Fatalf("card does not list the saved questions")
	}
}

// A project's agents screen: tiers and agent settings for that project only,
// shown as inherited until set, and listed on the global screen.
func TestProjectAgents(t *testing.T) {
	r := pipeline.New(config.Default(), openStore(t, t.TempDir()), nil)
	p := &project.Project{Name: "Widget", Repo: gitRepo(t)}
	if err := project.Save(r.Store, p); err != nil {
		t.Fatal(err)
	}
	h := New(context.Background(), r, 1).Handler()
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	base := "/projects/" + p.ID + "/agents"
	page := get(base)
	if !strings.Contains(page, "Agents for Widget") || !strings.Contains(page, "data-bind:tier_work") || strings.Contains(page, ">set here<") {
		t.Fatal("project agents page")
	}

	// The work tier on a cheaper model, for this project.
	if out := post(t, h, "/projects/"+p.ID+"/tiers", `{"tier_work":"opencode-go/cheap","tier_strong":""}`); !strings.Contains(out, "redirect") && !strings.Contains(out, base) {
		t.Fatalf("tiers: %s", out)
	}
	if !strings.Contains(get(base), "opencode-go/cheap") {
		t.Fatal("builder does not show the project's work model")
	}
	if strings.Contains(get("/agents"), "opencode-go/cheap") {
		t.Fatal("the project's tier leaked onto the global screen")
	}

	// The verifier thinks harder here only.
	edit := get(base + "/verifier")
	if !strings.Contains(edit, "Global: work") || !strings.Contains(edit, `@post('\/projects\/`+p.ID+`\/agents/verifier')`) {
		t.Fatal("project edit page does not say what it inherits")
	}
	sig := extractSignals(t, edit)
	sig["thinking"] = "high"
	b, _ := json.Marshal(sig)
	if out := post(t, h, base+"/verifier", string(b)); strings.Contains(out, `"error":"`) && !strings.Contains(out, `"error":""`) {
		t.Fatalf("save: %s", out)
	}
	if s, _ := registry.Load(r.Cfg, r.Store, p.ID); !s.Overridden("verifier") {
		t.Fatal("not stored for the project")
	}
	if a, _ := registry.Load(r.Cfg, r.Store, ""); func() bool { v, _ := a.Get("verifier"); return v.Thinking == "high" }() {
		t.Fatal("stored globally")
	}
	if !strings.Contains(get(base), ">set here<") || !strings.Contains(get("/agents"), "own settings in Widget") {
		t.Fatal("override not shown")
	}
	post(t, h, base+"/verifier/reset", "{}")
	if s, _ := registry.Load(r.Cfg, r.Store, p.ID); s.Overridden("verifier") {
		t.Fatal("reset kept the override")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/projects/nope/agents/verifier", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project: %d", rec.Code)
	}
	// The API resolves models per project.
	srv := New(context.Background(), r, 1)
	srv.Token = "tok"
	call := func(path string) (int, []registry.Resolved) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		var as []registry.Resolved
		_ = json.Unmarshal(rec.Body.Bytes(), &as)
		return rec.Code, as
	}
	serves := func(as []registry.Resolved, name string) string {
		for _, a := range as {
			if a.Name == name {
				return a.Serves
			}
		}
		return ""
	}
	if code, as := call("/api/agents?project=" + p.ID); code != 200 || serves(as, "builder") != "opencode-go/cheap" {
		t.Fatalf("project API: %d %s", code, serves(as, "builder"))
	}
	if _, as := call("/api/agents"); serves(as, "builder") != r.Cfg.Models[config.TierWork] {
		t.Fatalf("global API builder on %s", serves(as, "builder"))
	}
	if code, _ := call("/api/agents?project=nope"); code != http.StatusNotFound {
		t.Fatalf("unknown project API: %d", code)
	}
}

// extractSignals reads a page's data-signals attribute.
func extractSignals(t *testing.T, page string) map[string]any {
	t.Helper()
	_, rest, ok := strings.Cut(page, `data-signals="`)
	if !ok {
		t.Fatal("no signals")
	}
	raw, _, _ := strings.Cut(rest, `"`)
	var m map[string]any
	if err := json.Unmarshal([]byte(html.UnescapeString(raw)), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
