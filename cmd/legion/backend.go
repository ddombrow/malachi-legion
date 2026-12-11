package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/pipeline"
	"github.com/ddombrow/malachi-legion/internal/project"
	"github.com/ddombrow/malachi-legion/internal/registry"
	"github.com/ddombrow/malachi-legion/internal/store"
)

// backend is where the CLI's commands read and change records: the
// database itself, or the legion serve that holds it (Turso locks the file
// to one process).
type backend interface {
	// Agents are the agents with their settings as runs now get them.
	// project "" is the global setup.
	Agents(project string) ([]registry.Resolved, error)
	Projects() ([]project.Project, error)
	Project(id string) (*project.Project, error)
	SaveProject(p *project.Project) error
	Items() ([]*item.Item, error)
	Item(id string) (*item.Item, error)
	// Create waits for the project's preflight: see pipeline.Runner.Create.
	Create(ctx context.Context, projectID, repo, request string) (*item.Item, error)
	Decide(id, decision, reason string) (*item.Item, error)
	// Run advances the item until it waits on a human or is done,
	// printing its activity, and returns it as it then is.
	Run(ctx context.Context, it *item.Item) (*item.Item, error)
	Close() error
}

// openBackend opens the database, or reaches the server holding it.
func openBackend(cfg config.Config, home string) (backend, error) {
	st, err := openStore(cfg, home)
	if errors.Is(err, store.ErrLocked) {
		c, cerr := dial(home)
		if cerr != nil {
			return nil, fmt.Errorf("%s is in use by another legion process, and there is no legion serve to talk to: %w", store.Path(home), cerr)
		}
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	return &local{st: st, cfg: cfg, r: pipeline.New(cfg, st, printer)}, nil
}

// openStore opens the database and brings in records from before it.
func openStore(cfg config.Config, home string) (*store.Store, error) {
	st, err := store.Open(home)
	if err != nil {
		return nil, err
	}
	if err := project.ImportLegacy(st, cfg); err != nil {
		st.Close()
		return nil, fmt.Errorf("importing projects: %w", err)
	}
	if err := registry.ImportLegacy(st, cfg); err != nil {
		st.Close()
		return nil, fmt.Errorf("importing agent settings: %w", err)
	}
	if n, err := item.ImportLegacy(st); err != nil {
		st.Close()
		return nil, fmt.Errorf("importing items: %w", err)
	} else if n > 0 {
		fmt.Fprintf(os.Stderr, "legion: imported %d item(s) into %s\n", n, store.Path(home))
	}
	if _, err := pipeline.Migrate(st); err != nil {
		st.Close()
		return nil, fmt.Errorf("moving items onto the state machine: %w", err)
	}
	return st, nil
}

// --- local ----------------------------------------------------------------

type local struct {
	st  *store.Store
	cfg config.Config
	r   *pipeline.Runner
}

func (l *local) Agents(pid string) ([]registry.Resolved, error) {
	if pid != "" {
		if _, err := project.Load(l.st, pid); err != nil {
			return nil, err
		}
	}
	setup, err := registry.Load(l.cfg, l.st, pid)
	return setup.Resolved(), err
}

func (l *local) Projects() ([]project.Project, error)        { return project.List(l.st) }
func (l *local) Project(id string) (*project.Project, error) { return project.Load(l.st, id) }
func (l *local) SaveProject(p *project.Project) error {
	if err := project.Save(l.st, p); err != nil {
		return err
	}
	// The check runs in the background; Close waits for it.
	l.r.StartPreflight(p.ID)
	return nil
}

func (l *local) Item(id string) (*item.Item, error) { return item.Load(l.st, id) }

func (l *local) Close() error {
	l.r.WaitPreflights()
	return l.st.Close()
}

func (l *local) Items() ([]*item.Item, error) {
	ids, err := item.List(l.st)
	if err != nil {
		return nil, err
	}
	var out []*item.Item
	for _, id := range ids {
		it, err := item.Load(l.st, id)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, nil
}

func (l *local) Create(ctx context.Context, projectID, repo, request string) (*item.Item, error) {
	if projectID != "" {
		p, err := project.Load(l.st, projectID)
		if err != nil {
			return nil, err
		}
		repo = p.Repo
	}
	return l.r.Create(ctx, repo, request)
}

func (l *local) Decide(id, decision, reason string) (*item.Item, error) {
	it, err := item.Load(l.st, id)
	if err != nil {
		return nil, err
	}
	return it, l.r.Decide(it, decision, reason)
}

func (l *local) Run(ctx context.Context, it *item.Item) (*item.Item, error) {
	return it, l.r.Advance(ctx, it)
}

// --- remote ---------------------------------------------------------------

// serveInfo is how a running legion serve is found: written at start to
// <home>/serve.json, readable only by its owner, removed at exit.
type serveInfo struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

func serveInfoPath(home string) string { return filepath.Join(home, "serve.json") }

// announce writes serve.json for addr and returns the API token, and a
// func that removes the file.
func announce(home, addr string) (token string, done func(), err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", nil, err
	}
	token = hex.EncodeToString(b[:])
	j, _ := json.Marshal(serveInfo{Addr: addr, Token: token, PID: os.Getpid()})
	path := serveInfoPath(home)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, j, 0o600); err != nil {
		return "", nil, err
	}
	if err := os.Chmod(tmp, 0o600); err != nil { // in case tmp already existed
		return "", nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", nil, err
	}
	return token, func() { os.Remove(path) }, nil
}

type remote struct {
	base, token string
	http        *http.Client
}

func dial(home string) (*remote, error) {
	b, err := os.ReadFile(serveInfoPath(home))
	if err != nil {
		return nil, err
	}
	var si serveInfo
	if err := json.Unmarshal(b, &si); err != nil {
		return nil, fmt.Errorf("%s: %w", serveInfoPath(home), err)
	}
	c := &remote{base: "http://" + si.Addr, token: si.Token, http: &http.Client{}}
	var ps []project.Project
	if err := c.call(http.MethodGet, "/api/projects", nil, &ps); err != nil {
		return nil, fmt.Errorf("legion serve at %s (pid %d) does not answer: %w", si.Addr, si.PID, err)
	}
	fmt.Fprintf(os.Stderr, "legion: using legion serve at %s\n", si.Addr)
	return c, nil
}

func (c *remote) request(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	return c.http.Do(req)
}

func (c *remote) call(method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return c.callCtx(ctx, method, path, body, out)
}

// callCtx is call bounded by ctx alone, for requests that may take as long
// as a check does.
func (c *remote) callCtx(ctx context.Context, method, path string, body, out any) error {
	resp, err := c.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct{ Error string }
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return errors.New(e.Error)
		}
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	return json.Unmarshal(b, out)
}

func (c *remote) Agents(pid string) (as []registry.Resolved, err error) {
	return as, c.call(http.MethodGet, "/api/agents?project="+url.QueryEscape(pid), nil, &as)
}

func (c *remote) Projects() (ps []project.Project, err error) {
	return ps, c.call(http.MethodGet, "/api/projects", nil, &ps)
}

func (c *remote) Project(id string) (*project.Project, error) {
	ps, err := c.Projects()
	if err != nil {
		return nil, err
	}
	for i := range ps {
		if ps[i].ID == id {
			return &ps[i], nil
		}
	}
	return nil, fmt.Errorf("no project %q", id)
}

func (c *remote) SaveProject(p *project.Project) error {
	return c.call(http.MethodPost, "/api/projects", p, p)
}

func (c *remote) Items() (its []*item.Item, err error) {
	return its, c.call(http.MethodGet, "/api/items", nil, &its)
}

func (c *remote) Item(id string) (it *item.Item, err error) {
	return it, c.call(http.MethodGet, "/api/items/"+id, nil, &it)
}

func (c *remote) Create(ctx context.Context, projectID, repo, request string) (it *item.Item, err error) {
	if projectID == "" {
		// The server resolves relative paths against its own directory.
		if repo, err = filepath.Abs(repo); err != nil {
			return nil, err
		}
	}
	body := map[string]string{"project": projectID, "repo": repo, "request": request}
	// The server runs the project's preflight first, which takes as long as
	// its gate: no fixed timeout.
	return it, c.callCtx(ctx, http.MethodPost, "/api/items", body, &it)
}

func (c *remote) Decide(id, decision, reason string) (it *item.Item, err error) {
	return it, c.call(http.MethodPost, "/api/items/"+id+"/decide/"+decision, map[string]string{"reason": reason}, &it)
}

// Run follows the item as the server runs it; interrupting stops following,
// not the item.
func (c *remote) Run(ctx context.Context, it *item.Item) (*item.Item, error) {
	resp, err := c.request(ctx, http.MethodGet, "/api/items/"+it.ID+"/follow", nil)
	if err != nil {
		return it, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return it, fmt.Errorf("follow: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		fmt.Println(sc.Text())
	}
	if ctx.Err() != nil {
		fmt.Printf("\nstopped following; %s keeps running in legion serve\n", it.ID)
		return it, nil
	}
	return c.Item(it.ID)
}

func (c *remote) Close() error { return nil }
