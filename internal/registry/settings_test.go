package registry

import (
	"strings"
	"testing"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/store"
)

func open(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestSaveStoresOnlyDifferences(t *testing.T) {
	st, cfg := open(t), config.Default()
	def, err := Default("verifier")
	if err != nil {
		t.Fatal(err)
	}
	// Saving the defaults stores nothing.
	if err := Save(st, cfg, "verifier", SettingsOf(def)); err != nil {
		t.Fatal(err)
	}
	if o, _ := Overrides(st); len(o) != 0 {
		t.Fatalf("defaults stored as an override: %+v", o)
	}

	s := SettingsOf(def)
	s.Model = "opencode-go/gpt-6-luna"
	s.Tools = []string{"bash", "read"} // order differs from malachi's
	s.Role = def.Role + "\r\nBe brief.\r\n"
	if err := Save(st, cfg, "verifier", s); err != nil {
		t.Fatal(err)
	}
	o, _ := Overrides(st)
	v := o["verifier"]
	if v.Tier != "" || v.Thinking != "" || v.MaxCost != 0 {
		t.Fatalf("unchanged settings stored: %+v", v)
	}
	if v.Model != s.Model || strings.Join(v.Tools, ",") != "read,bash" || !strings.HasSuffix(v.Role, "\nBe brief.\n") || strings.Contains(v.Role, "\r") {
		t.Fatalf("override %+v", v)
	}
	cfg2, _ := WithOverrides(cfg, st)
	a, _ := Get(cfg2, "verifier")
	if m, _ := ResolveModel(cfg2, a); m != s.Model || len(a.Tools) != 2 {
		t.Fatalf("effective agent %+v on %s", a, m)
	}
	// A tool set that is the default in another order is not a change.
	s.Tools = append([]string{}, def.Tools...)
	s.Tools[0], s.Tools[len(s.Tools)-1] = s.Tools[len(s.Tools)-1], s.Tools[0]
	if err := Save(st, cfg, "verifier", s); err != nil {
		t.Fatal(err)
	}
	if o, _ := Overrides(st); o["verifier"].Tools != nil {
		t.Fatalf("reordered default tools stored: %v", o["verifier"].Tools)
	}
	// No tools at all is a real choice, apart from the default.
	s.Tools = []string{}
	_ = Save(st, cfg, "verifier", s)
	if o, _ := Overrides(st); o["verifier"].Tools == nil || len(o["verifier"].Tools) != 0 {
		t.Fatalf("empty tool set lost: %#v", o["verifier"].Tools)
	}

	if err := Reset(st, "verifier"); err != nil {
		t.Fatal(err)
	}
	if o, _ := Overrides(st); len(o) != 0 {
		t.Fatal("reset left an override")
	}
}

func TestSaveRefuses(t *testing.T) {
	st, cfg := open(t), config.Default()
	def, _ := Default("builder")
	for name, mut := range map[string]func(*Settings){
		"tier":     func(s *Settings) { s.Tier = "mega" },
		"model":    func(s *Settings) { s.Model = "justaname" },
		"thinking": func(s *Settings) { s.Thinking = "lots" },
		"tool":     func(s *Settings) { s.Tools = append(s.Tools, "rm") },
		"no cap":   func(s *Settings) { s.MaxCost = 0 },
		"huge cap": func(s *Settings) { s.MaxCost = 500 },
		"no role":  func(s *Settings) { s.Role = "  " },
	} {
		s := SettingsOf(def)
		mut(&s)
		if err := Save(st, cfg, "builder", s); err == nil {
			t.Errorf("%s: saved", name)
		}
	}
	if err := Save(st, cfg, "nobody", SettingsOf(def)); err == nil {
		t.Error("saved an unknown agent")
	}
}

func TestImportLegacyAgents(t *testing.T) {
	st, cfg := open(t), config.Default()
	cfg.Agents = map[string]config.AgentOverride{
		"verifier": {Model: "opencode-go/gpt-6-luna"},
		"retired":  {Tier: "cheap"},
	}
	if err := ImportLegacy(st, cfg); err != nil {
		t.Fatal(err)
	}
	o, _ := Overrides(st)
	if len(o) != 1 || o["verifier"].Model != "opencode-go/gpt-6-luna" {
		t.Fatalf("imported %+v", o)
	}
	_ = Reset(st, "verifier")
	if err := ImportLegacy(st, cfg); err != nil {
		t.Fatal(err)
	}
	if o, _ := Overrides(st); len(o) != 0 {
		t.Fatal("imported twice")
	}
}

func TestKinds(t *testing.T) {
	st, cfg := open(t), config.Default()
	emb, err := Default("embedder")
	if err != nil || emb.Kind != KindEmbedding || emb.Role != "" || emb.Tier != config.TierEmbedding {
		t.Fatalf("embedder %+v %v", emb, err)
	}
	// Only tier and model apply to an embedder; the rest is ignored.
	s := Settings{Tier: "embedding", Model: "opencode-go/other-embed", Thinking: "nonsense", Tools: []string{"bash"}, Role: "x"}
	if err := Save(st, cfg, "embedder", s); err != nil {
		t.Fatal(err)
	}
	o, _ := Overrides(st)
	if e := o["embedder"]; e.Model != "opencode-go/other-embed" || e.Thinking != "" || e.Tools != nil || e.Role != "" {
		t.Fatalf("embedder override %+v", e)
	}

	cls, err := Default("classifier")
	if err != nil || cls.Kind != KindClassifier || cls.Role != "" || cls.Tier != config.TierDecision || len(cls.Questions) != 3 {
		t.Fatalf("classifier %+v %v", cls, err)
	}
	// A classifier is its model and its questions: the rest is ignored.
	c := SettingsOf(cls)
	c.Thinking, c.Role, c.Tools = "high", "be clever", []string{"bash"}
	if err := Save(st, cfg, "classifier", c); err != nil {
		t.Fatal(err)
	}
	if o, _ := Overrides(st); o["classifier"].Role != "" || o["classifier"].Tools != nil || o["classifier"].Questions != nil {
		t.Fatalf("classifier stored what it does not have: %+v", o["classifier"])
	}
	// Questions are stored when they differ, trimmed to what each type uses.
	c = SettingsOf(cls)
	c.Questions = []config.Question{
		{Name: " risk ", Type: "score", Instructions: " How risky? ", Levels: []string{"low", " ", "high"}, Yes: "stray", Options: []config.Option{{Name: "stray"}}},
		{Name: "area", Type: "choice", Instructions: "Which part?", Options: []config.Option{{Name: "api", Meaning: "server"}, {}, {Name: "web"}}},
	}
	if err := Save(st, cfg, "classifier", c); err != nil {
		t.Fatal(err)
	}
	cfg2, _ := WithOverrides(cfg, st)
	got, _ := Get(cfg2, "classifier")
	if len(got.Questions) != 2 || got.Questions[0].Name != "risk" || len(got.Questions[0].Levels) != 2 || got.Questions[0].Yes != "" || got.Questions[0].Options != nil || len(got.Questions[1].Options) != 2 {
		t.Fatalf("stored questions %+v", got.Questions)
	}
	dq := DecideQuestions(got.Questions)
	if dq["area"].Options["api"] != "server" || dq["risk"].Levels[1] != "high" {
		t.Fatalf("decide form %+v", dq)
	}
	// Saving the defaults again drops the override.
	if err := Save(st, cfg, "classifier", SettingsOf(cls)); err != nil {
		t.Fatal(err)
	}
	if o, _ := Overrides(st); o["classifier"].Questions != nil {
		t.Fatalf("defaults kept as override: %+v", o["classifier"])
	}
	for name, qs := range map[string][]config.Question{
		"none":       {},
		"bad name":   {{Name: "Kind!", Type: "yesno", Instructions: "x"}},
		"twice":      {{Name: "a", Type: "yesno", Instructions: "x"}, {Name: "a", Type: "yesno", Instructions: "y"}},
		"no instr":   {{Name: "a", Type: "yesno"}},
		"one option": {{Name: "a", Type: "choice", Instructions: "x", Options: []config.Option{{Name: "only"}}}},
		"dup option": {{Name: "a", Type: "choice", Instructions: "x", Options: []config.Option{{Name: "o"}, {Name: "o"}}}},
		"one level":  {{Name: "a", Type: "score", Instructions: "x", Levels: []string{"l"}}},
		"bad type":   {{Name: "a", Type: "essay", Instructions: "x"}},
	} {
		c := SettingsOf(cls)
		c.Questions = qs
		if err := Save(st, cfg, "classifier", c); err == nil {
			t.Errorf("%s: saved", name)
		}
	}
	if b, _ := Default("builder"); b.Kind != KindCoding {
		t.Fatalf("builder kind %q", b.Kind)
	}
}
