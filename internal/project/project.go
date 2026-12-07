// Package project stores the repositories legion works on, in legion's
// database: each project's repository and how legion checks work in it.
// Projects are read on every use, so a change made in the UI applies to the
// next check run, running items included.
package project

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/store"
)

type Project struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Repo is the absolute path of the repository's top level.
	Repo string `json:"repo"`
	// How legion checks work here; see config.Repo.
	Syntax string   `json:"syntax,omitempty"`
	Gate   string   `json:"gate,omitempty"`
	Links  []string `json:"links,omitempty"`
	// Preflight is the latest result of checking the project's HEAD; nil
	// when none has run. See pipeline.Runner.Preflight.
	Preflight *Preflight `json:"preflight,omitempty"`
	Created   time.Time  `json:"created"`
	Updated   time.Time  `json:"updated"`
}

// Preflight is a run of a project's syntax check and gate on its latest
// commit, in a throwaway worktree.
type Preflight struct {
	Commit string    `json:"commit,omitempty"`
	At     time.Time `json:"at"`
	Passed bool      `json:"passed"`
	Syntax *Check    `json:"syntax,omitempty"`
	Gate   *Check    `json:"gate,omitempty"`
}

// Check is one configured command's result in a preflight.
type Check struct {
	Command  string `json:"command,omitempty"`
	ExitCode int    `json:"exitCode"`
	Passed   bool   `json:"passed"`
	Output   string `json:"output,omitempty"`
}

// Settings are the project's check settings, as the pipeline uses them.
func (p Project) Settings() config.Repo {
	return config.Repo{Syntax: p.Syntax, Gate: p.Gate, Links: p.Links}
}

const columns = `id, name, repo, syntax, gate, links, preflight, created, updated`

func scan(row interface{ Scan(...any) error }) (*Project, error) {
	var p Project
	var links, preflight, created, updated string
	if err := row.Scan(&p.ID, &p.Name, &p.Repo, &p.Syntax, &p.Gate, &links, &preflight, &created, &updated); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(links), &p.Links); err != nil {
		return nil, fmt.Errorf("project %s links: %w", p.ID, err)
	}
	if len(p.Links) == 0 {
		p.Links = nil
	}
	if preflight != "" {
		p.Preflight = &Preflight{}
		if err := json.Unmarshal([]byte(preflight), p.Preflight); err != nil {
			return nil, fmt.Errorf("project %s preflight: %w", p.ID, err)
		}
	}
	var err error
	if p.Created, err = store.ParseTime(created); err != nil {
		return nil, err
	}
	p.Updated, err = store.ParseTime(updated)
	return &p, err
}

// List returns every project, by name.
func List(st *store.Store) ([]Project, error) {
	rows, err := st.DB.Query(`SELECT ` + columns + ` FROM projects`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		p, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, rows.Err()
}

func Load(st *store.Store, id string) (*Project, error) {
	p, err := scan(st.DB.QueryRow(`SELECT `+columns+` FROM projects WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("no project %q", id)
	}
	return p, err
}

// ForRepo returns the project whose repository is repo, or nil.
func ForRepo(st *store.Store, repo string) *Project {
	p, err := scan(st.DB.QueryRow(`SELECT `+columns+` FROM projects WHERE repo = ?`, filepath.Clean(repo)))
	if err != nil {
		return nil
	}
	return p
}

// Owns reports whether an item on repo, recorded with project id, belongs
// to p. Items from before projects carry no id and go by their repository.
func (p Project) Owns(id, repo string) bool {
	if id != "" {
		return id == p.ID
	}
	return filepath.Clean(repo) == p.Repo
}

// Save validates p and writes it, giving a new project its id. The
// repository must be a git repository with a commit, and no other project's.
func Save(st *store.Store, p *Project) error {
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		return errors.New("a project needs a name")
	}
	top, err := Toplevel(p.Repo)
	if err != nil {
		return err
	}
	p.Repo = top
	p.Syntax, p.Gate = strings.TrimSpace(p.Syntax), strings.TrimSpace(p.Gate)
	if p.Links, err = cleanLinks(p.Links); err != nil {
		return err
	}
	if other := ForRepo(st, p.Repo); other != nil && other.ID != p.ID {
		return fmt.Errorf("%s is already the project %q", p.Repo, other.Name)
	}
	now := time.Now()
	if p.ID == "" {
		p.ID, p.Created = freeID(st, p.Name), now
	} else if _, err := Load(st, p.ID); err != nil {
		return err
	}
	p.Updated = now
	return write(st, p)
}

func write(st *store.Store, p *Project) error {
	links, err := json.Marshal(append([]string{}, p.Links...))
	if err != nil {
		return err
	}
	var preflight []byte
	if p.Preflight != nil {
		if preflight, err = json.Marshal(p.Preflight); err != nil {
			return err
		}
	}
	_, err = st.DB.Exec(`INSERT INTO projects (`+columns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, repo = excluded.repo, syntax = excluded.syntax,
			gate = excluded.gate, links = excluded.links, preflight = excluded.preflight, updated = excluded.updated`,
		p.ID, p.Name, p.Repo, p.Syntax, p.Gate, string(links), string(preflight), store.Time(p.Created), store.Time(p.Updated))
	return err
}

// ImportLegacy brings in projects from before the database, once: the
// projects/*.json files (each renamed .imported once its row is in), then
// config.json's per-repository settings for repositories with no project.
func ImportLegacy(st *store.Store, cfg config.Config) error {
	dir := filepath.Join(st.Home, "projects")
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var p Project
		if err := json.Unmarshal(b, &p); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if _, err := Load(st, p.ID); err != nil && ForRepo(st, p.Repo) == nil {
			if !validID.MatchString(p.ID) {
				return fmt.Errorf("%s: bad id %q", path, p.ID)
			}
			if err := write(st, &p); err != nil {
				return fmt.Errorf("import %s: %w", path, err)
			}
		}
		if err := os.Rename(path, path+".imported"); err != nil {
			return err
		}
	}

	const key = "config_repos_imported"
	if done, err := st.Meta(key); err != nil || done != "" {
		return err
	}
	keys := make([]string, 0, len(cfg.Repos))
	for k := range cfg.Repos {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := cfg.Repos[k]
		p := &Project{Name: filepath.Base(expandHome(k)), Repo: expandHome(k), Syntax: r.Syntax, Gate: r.Gate, Links: r.Links}
		if top, err := Toplevel(p.Repo); err == nil && ForRepo(st, top) != nil {
			continue
		}
		if err := Save(st, p); err != nil {
			// A repository that has gone away is no reason to stop legion.
			fmt.Fprintf(os.Stderr, "legion: not importing %s from config.json: %v\n", k, err)
		}
	}
	return st.SetMeta(key, store.Time(time.Now()))
}

// Toplevel resolves path to the top level of the git repository it is in,
// and requires a commit for worktrees to start from.
func Toplevel(path string) (string, error) {
	path = expandHome(strings.TrimSpace(path))
	if path == "" {
		return "", errors.New("a project needs a repository")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory", abs)
	}
	top, err := git(abs, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%s is not a git repository", abs)
	}
	top = strings.TrimSpace(top)
	if _, err := git(top, "rev-parse", "--verify", "-q", "HEAD"); err != nil {
		return "", fmt.Errorf("%s has no commits yet; legion's worktrees start from HEAD", top)
	}
	return top, nil
}

// --- detection ------------------------------------------------------------

// Suggestion is what Detect found in a repository: settings to start the
// wizard from, and notes on how it got them.
type Suggestion struct {
	Project
	Notes []string
}

// Detect looks at a repository's files, without running anything in it,
// and suggests a project for it.
func Detect(path string) (*Suggestion, error) {
	top, err := Toplevel(path)
	if err != nil {
		return nil, err
	}
	s := &Suggestion{Project: Project{Name: filepath.Base(top), Repo: top}}
	note := func(f string, a ...any) { s.Notes = append(s.Notes, fmt.Sprintf(f, a...)) }
	has := func(name string) bool { _, err := os.Stat(filepath.Join(top, name)); return err == nil }

	switch {
	case has("go.mod"):
		s.Syntax = "gofmt -l -e"
		note("go.mod: Go test files are syntax-checked with gofmt before you see a spec.")
	case has("pyproject.toml") || has("setup.py"):
		s.Syntax = "python3 -m py_compile"
		note("Python project: test files are syntax-checked with py_compile.")
	}

	for _, j := range []string{"justfile", "Justfile", ".justfile"} {
		if r := recipe(filepath.Join(top, j)); r != "" {
			s.Gate = "just " + r
			note("%s has a %q recipe: used as the quality gate.", j, r)
			break
		}
	}
	if s.Gate == "" {
		if r := recipe(filepath.Join(top, "Makefile")); r != "" {
			s.Gate = "make " + r
			note("Makefile has a %q target: used as the quality gate.", r)
		}
	}
	if s.Gate == "" {
		switch {
		case has("go.mod"):
			s.Gate = "go vet ./... && go test ./..."
			note("No just or make target found: the gate is Go's own vet and tests.")
		case has("Cargo.toml"):
			s.Gate = "cargo test --offline"
			note("No just or make target found: the gate is cargo test.")
		case npmTest(filepath.Join(top, "package.json")):
			s.Gate = "npm test"
			note("No just or make target found: the gate is package.json's test script.")
		default:
			note("No quality gate found: work is judged by the spec's checks alone. Add one if the repository has a CI command.")
		}
	}

	for _, l := range linkCandidates(top) {
		s.Links = append(s.Links, l)
		note("%s is gitignored: linked read-only into worktrees so the gate can run offline.", l)
	}
	if s.Gate != "" {
		note("The gate runs in the sandbox with no network: it must work from what is already on disk.")
	}
	return s, nil
}

// recipe returns the first of ci, check, test that the just or make file
// at path defines.
func recipe(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, name := range []string{"ci", "check", "test"} {
		// "name:" or "name arg:" at the start of a line, not "name:=".
		re := regexp.MustCompile(`(?m)^@?` + name + `(\s+[^:\n=]*)?:([^=]|$)`)
		if re.Match(b) {
			return name
		}
	}
	return ""
}

func npmTest(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal(b, &pkg) != nil {
		return false
	}
	t := pkg.Scripts["test"]
	return t != "" && !strings.Contains(t, "no test specified")
}

// linkDirs are dependency directories a gate typically needs and the
// sandbox cannot fetch.
var linkDirs = map[string]bool{"node_modules": true, ".venv": true, "venv": true, "vendor": true}

// linkCandidates finds gitignored dependency directories at the top level
// and one level down.
func linkCandidates(top string) []string {
	var found []string
	consider := func(rel string) {
		if fi, err := os.Stat(filepath.Join(top, rel)); err != nil || !fi.IsDir() {
			return
		}
		if _, err := git(top, "check-ignore", "-q", rel); err == nil {
			found = append(found, filepath.ToSlash(rel))
		}
	}
	ents, _ := os.ReadDir(top)
	for _, e := range ents {
		if !e.IsDir() || e.Name() == ".git" {
			continue
		}
		if linkDirs[e.Name()] {
			consider(e.Name())
			continue
		}
		sub, _ := os.ReadDir(filepath.Join(top, e.Name()))
		for _, s := range sub {
			if s.IsDir() && linkDirs[s.Name()] {
				consider(filepath.Join(e.Name(), s.Name()))
			}
		}
	}
	return found
}

// --- helpers --------------------------------------------------------------

var (
	validID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	nonID   = regexp.MustCompile(`[^a-z0-9]+`)
)

func freeID(st *store.Store, name string) string {
	base := strings.Trim(nonID.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if base == "" {
		base = "project"
	}
	id := base
	for n := 2; ; n++ {
		if _, err := Load(st, id); err != nil {
			return id
		}
		id = fmt.Sprintf("%s-%d", base, n)
	}
}

// cleanLinks keeps links relative and inside the repository: they are
// symlinked into worktrees and made readable to the sandbox.
func cleanLinks(in []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, l := range in {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		c := filepath.Clean(l)
		if filepath.IsAbs(c) || c == "." || c == ".." || strings.HasPrefix(c, ".."+string(filepath.Separator)) || c == ".git" || strings.HasPrefix(c, ".git"+string(filepath.Separator)) {
			return nil, fmt.Errorf("link %q must be a directory inside the repository", l)
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, filepath.ToSlash(c))
		}
	}
	return out, nil
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		h, _ := os.UserHomeDir()
		return filepath.Join(h, strings.TrimPrefix(p, "~"))
	}
	return p
}

// git runs read-only git commands with hooks and fsmonitor off, as all of
// legion's git commands do.
func git(dir string, args ...string) (string, error) {
	pre := []string{"-C", dir, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}
	cmd := exec.Command("git", append(pre, args...)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}
