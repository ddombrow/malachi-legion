package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/ai/openai"
	"github.com/ddombrow/malachi/coding"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/pipeline"
	"github.com/ddombrow/malachi-legion/internal/project"
)

// Tests never reach a real model list: the lookup knows a few models, says
// so for any model on "listless" (as when no key is set), and nothing else.
func TestMain(m *testing.M) {
	lookupModel = func(_ context.Context, ref string) (coding.ModelDetails, error) {
		provider, model, _ := strings.Cut(ref, "/")
		d := coding.ModelDetails{Provider: provider, Model: model, Type: openai.ModelChat}
		switch {
		case provider == "listless":
			d.ListError = errors.New("no key")
		case strings.Contains(model, "decision"):
			d.Type, d.Listed = openai.ModelDecision, true
		case strings.Contains(model, "embedding"):
			d.Type, d.Listed = openai.ModelEmbedding, true
		case model != "typo":
			d.Listed = true
		}
		return d, nil
	}
	providerModels = func(context.Context) []coding.ModelDetails {
		return []coding.ModelDetails{
			{Provider: "openrouter", Model: "vendor/chatty", Type: openai.ModelChat},
			{Provider: "openrouter", Model: "vendor/vectors", Type: openai.ModelEmbedding},
			{Provider: "opencode-go", Model: "gemini-decision-1", Type: openai.ModelDecision},
		}
	}
	os.Exit(m.Run())
}

// Saving an agent checks its model: a coding agent refuses a decision or
// embedding model, the classifier anything but a decision model, and both
// a model the provider does not serve, unless its list could not be read.
func TestSaveChecksModel(t *testing.T) {
	r := pipeline.New(config.Default(), openStore(t, t.TempDir()), nil)
	h := New(context.Background(), r, 1).Handler()
	role := registryRole(t, "verifier")
	save := func(model string) string {
		return post(t, h, "/agents/verifier", `{"tier":"work","model":"`+model+`","thinking":"high","maxCost":"0.5","role":`+quote(role)+`,"tool_read":true}`)
	}
	for model, want := range map[string]string{
		"opencode-go/gemini-decision-1":  "is a decision model; verifier needs a chat model",
		"opencode-go/gemini-embedding-2": "is an embedding model",
		"opencode-go/typo":               "opencode-go does not serve typo",
		"listless/anything":              "",
		"opencode-go/grok-4.7":           "",
	} {
		out := save(model)
		if want == "" && strings.Contains(out, "error") || want != "" && !strings.Contains(out, want) {
			t.Errorf("%s: %s", model, out)
		}
	}
	out := post(t, h, "/agents/classifier", `{"tier":"decision","model":"opencode-go/grok-4.7","qcount":0}`)
	if !strings.Contains(out, "classifier needs a decision model") {
		t.Errorf("classifier on a chat model: %s", out)
	}
}

func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// The embedder runs on an embedding model, and a project's tiers on models
// of their tier's type that the provider serves.
func TestEmbedderAndTierModels(t *testing.T) {
	r := pipeline.New(config.Default(), openStore(t, t.TempDir()), nil)
	p := &project.Project{Name: "Widget", Repo: gitRepo(t)}
	if err := project.Save(r.Store, p); err != nil {
		t.Fatal(err)
	}
	h := New(context.Background(), r, 1).Handler()
	if out := post(t, h, "/agents/embedder", `{"tier":"embedding","model":"opencode-go/other-embedding"}`); strings.Contains(out, `"error":"`) && !strings.Contains(out, `"error":""`) {
		t.Fatalf("embedding model refused: %s", out)
	}
	if out := post(t, h, "/agents/embedder", `{"tier":"embedding","model":"opencode-go/grok-4.7"}`); !strings.Contains(out, "embedder needs an embedding model") {
		t.Fatalf("chat model on the embedder: %s", out)
	}
	tiers := "/projects/" + p.ID + "/tiers"
	for body, want := range map[string]string{
		`{"tier_work":"opencode-go/typo"}`:               "opencode-go does not serve typo",
		`{"tier_work":"opencode-go/gemini-decision-1"}`:  "the work tier needs a chat model",
		`{"tier_decision":"opencode-go/grok-4.7"}`:       "the decision tier needs a decision model",
		`{"tier_work":"listless/anything"}`:              "",
		`{"tier_embedding":"opencode-go/x-embedding-3"}`: "",
	} {
		out := post(t, h, tiers, body)
		if want == "" && strings.Contains(out, "datastar-patch-signals") || want != "" && !strings.Contains(out, want) {
			t.Errorf("%s: %s", body, out)
		}
	}
}

// Model fields suggest what the providers serve, of the type the agent or
// tier runs on.
func TestModelSuggestions(t *testing.T) {
	r := pipeline.New(config.Default(), openStore(t, t.TempDir()), nil)
	p := &project.Project{Name: "Widget", Repo: gitRepo(t)}
	if err := project.Save(r.Store, p); err != nil {
		t.Fatal(err)
	}
	h := New(context.Background(), r, 1).Handler()
	get := func(path string) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Body.String()
	}
	has := func(page, ref string) bool { return strings.Contains(page, `<option value="`+ref+`">`) }
	if b := get("/agents/builder"); !has(b, "openrouter/vendor/chatty") || has(b, "openrouter/vendor/vectors") || has(b, "opencode-go/gemini-decision-1") {
		t.Fatal("builder suggestions")
	}
	if e := get("/agents/embedder"); !has(e, "openrouter/vendor/vectors") || has(e, "openrouter/vendor/chatty") {
		t.Fatal("embedder suggestions")
	}
	tiers := get("/projects/" + p.ID + "/agents")
	if !strings.Contains(tiers, `data-bind:tier_work class="mono" list="models-chat"`) || !strings.Contains(tiers, `<datalist id="models-embedding">`) || !has(tiers, "openrouter/vendor/chatty") {
		t.Fatal("tier suggestions")
	}
}
