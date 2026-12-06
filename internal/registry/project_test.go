package registry

import (
	"testing"

	"github.com/ddombrow/malachi-legion/internal/config"
)

func TestProjectLayers(t *testing.T) {
	st, cfg := open(t), config.Default()
	model := func(pid, name string) string {
		t.Helper()
		s, err := Load(cfg, st, pid)
		if err != nil {
			t.Fatal(err)
		}
		a, err := s.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		m, _ := s.Model(a)
		return m
	}
	get := func(pid, name string) Agent {
		t.Helper()
		s, _ := Load(cfg, st, pid)
		a, _ := s.Get(name)
		return a
	}

	// Global pin; a project without overrides inherits it.
	g := SettingsOf(get("", "verifier"))
	g.Model = "opencode-go/global-pin"
	if err := Save(st, cfg, "verifier", g); err != nil {
		t.Fatal(err)
	}
	if m := model("gusto", "verifier"); m != "opencode-go/global-pin" {
		t.Fatalf("inherited %s", m)
	}

	// Saving what the project inherits stores nothing.
	if err := SaveProject(st, cfg, "gusto", "verifier", SettingsOf(get("gusto", "verifier"))); err != nil {
		t.Fatal(err)
	}
	if s, _ := Load(cfg, st, "gusto"); s.Overridden("verifier") {
		t.Fatal("inherited settings stored as an override")
	}

	// The project unpins (explicitly no pin) and changes thinking only.
	p := SettingsOf(get("gusto", "verifier"))
	p.Model, p.Thinking = "", "high"
	if err := SaveProject(st, cfg, "gusto", "verifier", p); err != nil {
		t.Fatal(err)
	}
	if m := model("gusto", "verifier"); m != cfg.Models[config.TierWork] {
		t.Fatalf("unpinned project model %s", m)
	}
	if m := model("", "verifier"); m != "opencode-go/global-pin" {
		t.Fatalf("project leaked into global: %s", m)
	}
	if m := model("other", "verifier"); m != "opencode-go/global-pin" {
		t.Fatalf("project leaked into another project: %s", m)
	}

	// A later global change reaches what the project left alone.
	g = SettingsOf(get("", "verifier"))
	g.Tools, g.Thinking = []string{"read"}, "low"
	if err := Save(st, cfg, "verifier", g); err != nil {
		t.Fatal(err)
	}
	a := get("gusto", "verifier")
	if len(a.Tools) != 1 || a.Thinking != "high" {
		t.Fatalf("after a global change: tools %v thinking %s", a.Tools, a.Thinking)
	}

	// Project tiers: the work tier on a cheaper model, for this project only.
	if err := SaveProjectTiers(st, cfg, "gusto", map[string]string{config.TierWork: "opencode-go/cheap-work", config.TierStrong: cfg.Models[config.TierStrong]}); err != nil {
		t.Fatal(err)
	}
	if m := model("gusto", "builder"); m != "opencode-go/cheap-work" {
		t.Fatalf("project tier: %s", m)
	}
	if m := model("", "builder"); m != cfg.Models[config.TierWork] {
		t.Fatalf("global tier changed: %s", m)
	}
	if tiers, _ := ProjectTiers(st, "gusto"); len(tiers) != 1 {
		t.Fatalf("a tier set to config.json's model was stored: %v", tiers)
	}
	for _, bad := range []map[string]string{{"mega": "a/b"}, {config.TierWork: "nopath"}} {
		if err := SaveProjectTiers(st, cfg, "gusto", bad); err == nil {
			t.Errorf("saved tiers %v", bad)
		}
	}

	if o, _ := Overriders(st); len(o["verifier"]) != 1 || o["verifier"][0] != "gusto" {
		t.Fatalf("overriders %v", o)
	}
	if err := ResetProject(st, "gusto", "verifier"); err != nil {
		t.Fatal(err)
	}
	if m := model("gusto", "verifier"); m != "opencode-go/global-pin" {
		t.Fatalf("after reset %s", m)
	}

	// The project's classifier questions are its own.
	c := SettingsOf(get("gusto", "classifier"))
	c.Questions = []config.Question{{Name: "risky", Type: "yesno", Instructions: "Could this break production?"}}
	if err := SaveProject(st, cfg, "gusto", "classifier", c); err != nil {
		t.Fatal(err)
	}
	if q := get("gusto", "classifier").Questions; len(q) != 1 || q[0].Name != "risky" {
		t.Fatalf("project questions %v", q)
	}
	if q := get("", "classifier").Questions; len(q) != 3 {
		t.Fatalf("global questions %v", q)
	}
}
