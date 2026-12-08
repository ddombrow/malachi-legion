package web

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/pipeline"
	"github.com/ddombrow/malachi-legion/internal/project"
)

func TestNotificationControlAndScript(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default()
	cfg.NotifyCommand = `notify-send "legion" "$LEGION_NEED"`
	r := pipeline.New(cfg, openStore(t, home), nil)
	s := New(context.Background(), r, 1)
	h := s.Handler()

	// Create a project and two items needing human attention (one spec_review, one failed).
	p := &project.Project{Name: "Proj One", Repo: gitRepo(t)}
	if err := project.Save(r.Store, p); err != nil {
		t.Fatal(err)
	}
	it1, err := item.New(r.Store, p.ID, p.Repo, "First item")
	if err != nil {
		t.Fatal(err)
	}
	it1.State = item.StateSpecReview
	if err := it1.Save(); err != nil {
		t.Fatal(err)
	}
	it2, err := item.New(r.Store, p.ID, p.Repo, "Second item")
	if err != nil {
		t.Fatal(err)
	}
	it2.State = item.StateBuilding
	it2.Error = "boom"
	if err := it2.Save(); err != nil {
		t.Fatal(err)
	}
	// A third item that is actively building (not waiting, not failed) must not be counted.
	it3, err := item.New(r.Store, p.ID, p.Repo, "Third item")
	if err != nil {
		t.Fatal(err)
	}
	it3.State = item.StateBuilding
	if err := it3.Save(); err != nil {
		t.Fatal(err)
	}

	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}

	// Main page has the waiting count in <title>, the notification control, and loads the script.
	body := get("/")
	if !strings.Contains(body, "<title>(2) legion</title>") {
		t.Errorf("page <title> missing waiting count (2) legion; got:\n%s", body[:min(len(body), 500)])
	}
	if !strings.Contains(body, "Turn on notifications") {
		t.Error("page missing 'Turn on notifications' control")
	}

	// Check the notification script is served (either /static/notify.js or inline in page).
	script := body
	if strings.Contains(body, "/static/notify.js") {
		script = get("/static/notify.js")
	}
	for _, want := range []string{"Notification", "requestPermission"} {
		if !strings.Contains(script, want) {
			t.Errorf("notification script missing %q", want)
		}
	}

	// Global /agents page shows the configured notifyCommand.
	agentsBody := get("/agents")
	if !strings.Contains(agentsBody, "notifyCommand") && !strings.Contains(agentsBody, "notify-send") {
		t.Errorf("/agents page does not show notifyCommand setting")
	}
	if !strings.Contains(agentsBody, "notify-send") {
		t.Errorf("/agents page does not display the configured notifyCommand value")
	}
}

func TestEventsStreamDeliversAttention(t *testing.T) {
	home := t.TempDir()
	r := pipeline.New(config.Default(), openStore(t, home), nil)
	s := New(context.Background(), r, 1)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /events = %d", resp.StatusCode)
	}

	lines := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()

	// Wait briefly for initial SSE patch to flush so the subscription is active.
	select {
	case <-lines:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial SSE output")
	}

	// Publish an attention event through the runner's Notify callback.
	r.Notify(pipeline.Event{
		ItemID: "20261207-1200-abcd-demo",
		Attention: &pipeline.Attention{
			ItemID:  "20261207-1200-abcd-demo",
			Title:   "Ship notifications",
			Project: "legion",
			Need:    "Spec ready for review",
			URL:     "/items/20261207-1200-abcd-demo",
		},
	})

	var sawNeed, sawURL bool
	deadline := time.After(3 * time.Second)
	for !(sawNeed && sawURL) {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("SSE stream closed before attention event arrived (sawNeed=%v, sawURL=%v)", sawNeed, sawURL)
			}
			if strings.Contains(line, "Spec ready for review") {
				sawNeed = true
			}
			if strings.Contains(line, "/items/20261207-1200-abcd-demo") {
				sawURL = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for attention event on /events (sawNeed=%v, sawURL=%v)", sawNeed, sawURL)
		}
	}
}
