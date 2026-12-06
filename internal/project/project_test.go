package project

import (
	"os"
	"os/exec"
	"path/filepath"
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

func gitRepo(t *testing.T, commit bool) string {
	t.Helper()
	dir := t.TempDir()
	cmds := [][]string{{"init", "-q", "-b", "main"}}
	if commit {
		cmds = append(cmds, []string{"-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"})
	}
	for _, args := range cmds {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

func writeFile(t *testing.T, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDetect(t *testing.T) {
	repo := gitRepo(t, true)
	writeFile(t, filepath.Join(repo, "go.mod"), "module x\n")
	writeFile(t, filepath.Join(repo, "justfile"), "set dotenv-load\nversion := \"1\"\n\ntest:\n    go test ./...\n\nci: test\n    go vet ./...\n")
	writeFile(t, filepath.Join(repo, ".gitignore"), "node_modules/\n")
	writeFile(t, filepath.Join(repo, "web/node_modules/a/index.js"), "")
	writeFile(t, filepath.Join(repo, "web/src/node_modules/deep.js"), "") // too deep to consider
	writeFile(t, filepath.Join(repo, "vendor/x.go"), "")                  // not ignored: committed

	s, err := Detect(filepath.Join(repo, "web")) // from a subdirectory
	if err != nil {
		t.Fatal(err)
	}
	top, _ := filepath.EvalSymlinks(repo)
	if s.Repo != top || s.Name != filepath.Base(top) {
		t.Fatalf("repo %q name %q", s.Repo, s.Name)
	}
	if s.Gate != "just ci" || s.Syntax != "gofmt -l -e" {
		t.Fatalf("gate %q syntax %q", s.Gate, s.Syntax)
	}
	if strings.Join(s.Links, ",") != "web/node_modules" {
		t.Fatalf("links %v", s.Links)
	}

	bare := gitRepo(t, true)
	writeFile(t, filepath.Join(bare, "package.json"), `{"scripts":{"test":"echo \"Error: no test specified\" && exit 1"}}`)
	if s, _ := Detect(bare); s.Gate != "" || s.Syntax != "" {
		t.Fatalf("npm default test script taken as a gate: %+v", s)
	}
	if _, err := Detect(gitRepo(t, false)); err == nil || !strings.Contains(err.Error(), "no commits") {
		t.Fatalf("repo without commits: %v", err)
	}
}

func TestSave(t *testing.T) {
	home := open(t)
	a, b := gitRepo(t, true), gitRepo(t, true)
	p := &Project{Name: "My App", Repo: a, Links: []string{" web/node_modules ", "web/node_modules/", ""}}
	if err := Save(home, p); err != nil {
		t.Fatal(err)
	}
	if p.ID != "my-app" || strings.Join(p.Links, ",") != "web/node_modules" || p.Created.IsZero() {
		t.Fatalf("saved %+v", p)
	}
	if err := Save(home, &Project{Name: "again", Repo: filepath.Join(a, ".")}); err == nil {
		t.Fatal("a second project on the same repository was saved")
	}
	q := &Project{Name: "my app", Repo: b}
	if err := Save(home, q); err != nil || q.ID != "my-app-2" {
		t.Fatalf("second id %q: %v", q.ID, err)
	}
	for _, l := range []string{"../x", "/abs", ".git/hooks", "."} {
		if err := Save(home, &Project{ID: p.ID, Name: p.Name, Repo: a, Links: []string{l}}); err == nil {
			t.Fatalf("link %q saved", l)
		}
	}
	if err := Save(home, &Project{ID: "nope", Name: "x", Repo: t.TempDir()}); err == nil {
		t.Fatal("not a repository, saved")
	}
	if _, err := Load(home, "../my-app"); err == nil {
		t.Fatal("loaded by path")
	}

	ps, err := List(home)
	if err != nil || len(ps) != 2 {
		t.Fatalf("list %v %v", ps, err)
	}
	if got := ForRepo(home, p.Repo); got == nil || got.ID != "my-app" {
		t.Fatalf("ForRepo %v", got)
	}
	if !p.Owns("", p.Repo) || p.Owns("my-app-2", p.Repo) || !p.Owns("my-app", "/moved") {
		t.Fatal("Owns")
	}
}

func TestImportLegacy(t *testing.T) {
	st := open(t)
	a, b := gitRepo(t, true), gitRepo(t, true)
	// A projects/*.json file from before the database, and config.json's
	// repos: one already a project there, one new, one gone.
	if err := os.MkdirAll(filepath.Join(st.Home, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(st.Home, "projects", "alpha.json"), `{"id":"alpha","name":"Alpha","repo":"`+a+`","gate":"just ci","links":["web/node_modules"],"created":"2026-12-01T10:00:00Z","updated":"2026-12-01T10:00:00Z"}`)
	cfg := config.Default()
	cfg.Repos = map[string]config.Repo{
		a:             {Gate: "from config"},
		b:             {Gate: "make test"},
		"/gone/away/": {Gate: "x"},
	}
	if err := ImportLegacy(st, cfg); err != nil {
		t.Fatal(err)
	}
	ps, _ := List(st)
	if len(ps) != 2 {
		t.Fatalf("imported %+v", ps)
	}
	alpha, err := Load(st, "alpha")
	if err != nil || alpha.Gate != "just ci" || alpha.Links[0] != "web/node_modules" || alpha.Created.Year() != 2026 {
		t.Fatalf("alpha %+v %v", alpha, err)
	}
	if p := ForRepo(st, b); p == nil || p.Gate != "make test" {
		t.Fatalf("config repo %+v", p)
	}
	if _, err := os.Stat(filepath.Join(st.Home, "projects", "alpha.json.imported")); err != nil {
		t.Fatal("projects file not renamed")
	}
	// Once only: a deleted project stays deleted.
	if _, err := st.DB.Exec(`DELETE FROM projects WHERE id = 'alpha'`); err != nil {
		t.Fatal(err)
	}
	if err := ImportLegacy(st, cfg); err != nil {
		t.Fatal(err)
	}
	if ps, _ := List(st); len(ps) != 1 {
		t.Fatal("imported twice")
	}
}
