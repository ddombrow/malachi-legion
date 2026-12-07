package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/sandbox"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/pipeline"
	"github.com/ddombrow/malachi-legion/internal/project"
)

func TestProjectPreflightButtonFlow(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	home := t.TempDir()
	r := pipeline.New(config.Default(), openStore(t, home), nil)
	h := New(context.Background(), r, 1).Handler()
	repo := preflightCheckRepo(t)

	out := post(t, h, "/projects", `{"repo":"`+repo+`","name":"Preflight Button","syntax":"gofmt -l -e","gate":"echo button-boom && exit 1","links":""}`)
	if !strings.Contains(out, "/?project=") {
		t.Fatalf("save: %s", out)
	}
	r.WaitPreflights() // the save's preflight runs in the background
	p := project.ForRepo(r.Store, repo)
	if p == nil {
		t.Fatal("saved project not found")
	}
	if p.Preflight == nil || p.Preflight.Passed || p.Preflight.Syntax == nil || !p.Preflight.Syntax.Passed || p.Preflight.Gate == nil || p.Preflight.Gate.Passed {
		t.Fatalf("preflight on save = %+v", p.Preflight)
	}
	if !strings.Contains(p.Preflight.Gate.Output, "button-boom") {
		t.Fatalf("gate output = %q", p.Preflight.Gate.Output)
	}

	if body := preflightGetPage(t, h, "/"); !strings.Contains(body, "preflight failed") {
		t.Fatalf("overview card does not show preflight failed:\n%s", body)
	}
	settings := preflightGetPage(t, h, "/projects/"+p.ID)
	for _, want := range []string{"Check this project", "/projects/" + p.ID + "/preflight", "button-boom", "pass", "fail"} {
		if !strings.Contains(settings, want) {
			t.Fatalf("settings page missing %q:\n%s", want, settings)
		}
	}
	projectPage := preflightGetPage(t, h, "/?project="+p.ID)
	if !strings.Contains(projectPage, `id="preflight"`) || !strings.Contains(projectPage, "button-boom") {
		t.Fatalf("project page does not show the stored preflight:\n%s", projectPage)
	}

	// The button posts the form's current values, so a fixed gate turns the
	// recorded result green.
	signals := `{"name":"Preflight Button","repo":"` + repo + `","syntax":"gofmt -l -e","gate":"echo button-green","links":""}`
	checkOut := post(t, h, "/projects/"+p.ID+"/preflight", signals)
	if !strings.Contains(checkOut, "button-green") || !strings.Contains(checkOut, "pass") {
		t.Fatalf("preflight button response:\n%s", checkOut)
	}

	p, err := project.Load(r.Store, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if p.Gate != "echo button-green" {
		t.Fatalf("button did not save the form's gate: %q", p.Gate)
	}
	if p.Preflight == nil || !p.Preflight.Passed || p.Preflight.Gate == nil || !p.Preflight.Gate.Passed || !strings.Contains(p.Preflight.Gate.Output, "button-green") {
		t.Fatalf("preflight after button = %+v", p.Preflight)
	}
	if body := preflightGetPage(t, h, "/"); strings.Contains(body, "preflight failed") {
		t.Fatalf("overview card still shows preflight failed:\n%s", body)
	}
}

func TestProjectPreflightSaveAPI(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	home := t.TempDir()
	r := pipeline.New(config.Default(), openStore(t, home), nil)
	s := New(context.Background(), r, 1)
	s.Token = "secret"
	h := s.Handler()
	repo := preflightCheckRepo(t)

	call := func(body string) (int, *project.Project) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/projects", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var p project.Project
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
				t.Fatalf("decode %s: %v", rec.Body, err)
			}
		}
		return rec.Code, &p
	}

	// The save answers at once; its preflight runs in the background, and
	// its result is stored when it finishes.
	code, p := call(`{"name":"Preflight API","repo":"` + repo + `","syntax":"gofmt -l -e","gate":"echo api-boom && exit 2"}`)
	if code != http.StatusOK || p.ID == "" {
		t.Fatalf("create = %d, %+v", code, p)
	}
	r.WaitPreflights()
	stored, err := project.Load(r.Store, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Preflight == nil || stored.Preflight.Passed || stored.Preflight.Gate == nil || stored.Preflight.Gate.ExitCode != 2 || !strings.Contains(stored.Preflight.Gate.Output, "api-boom") {
		t.Fatalf("stored API preflight = %+v", stored.Preflight)
	}

	// Updating without a preflight in the request body keeps the stored
	// result, and returns it, until the new run replaces it.
	code, p = call(`{"id":"` + p.ID + `","name":"Preflight API","repo":"` + repo + `","syntax":"gofmt -l -e","gate":"echo api-green"}`)
	if code != http.StatusOK {
		t.Fatalf("update = %d", code)
	}
	if p.Preflight == nil || p.Preflight.Gate == nil || !strings.Contains(p.Preflight.Gate.Output, "api-boom") {
		t.Fatalf("the update did not return the last result: %+v", p.Preflight)
	}
	r.WaitPreflights()
	if stored, err = project.Load(r.Store, p.ID); err != nil {
		t.Fatal(err)
	}
	if stored.Preflight == nil || !stored.Preflight.Passed || !strings.Contains(stored.Preflight.Gate.Output, "api-green") {
		t.Fatalf("stored updated preflight = %+v", stored.Preflight)
	}
}

func preflightCheckRepo(t *testing.T) string {
	t.Helper()
	repo := gitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/p\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "p.go"), []byte("package p\n\nfunc OK() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "."},
		{"-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "go files"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return repo
}

func preflightGetPage(t *testing.T, h http.Handler, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body)
	}
	return rec.Body.String()
}
