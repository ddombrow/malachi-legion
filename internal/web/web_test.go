package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/pipeline"
)

// Templates parse, and the pages render with an item in every state the
// detail view branches on.
func TestPagesRender(t *testing.T) {
	home := t.TempDir()
	r := pipeline.New(config.Default(), home, nil)
	s := New(context.Background(), r, "~/code/x", 1)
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
	if !strings.Contains(get("/"), "No items yet") {
		t.Fatal("empty list not shown")
	}

	it, err := item.New(home, "/repo", "add a thing\nwith detail")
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
	for _, st := range []item.State{item.StateNew, item.StateSpecReview, item.StateBuilding, item.StateReviewing, item.StateResultReview, item.StateFailed, item.StateAccepted} {
		it.State = st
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
	}
	if body := get("/items/" + it.ID); !strings.Contains(body, "≥ $0.500") {
		t.Fatal("partial cost not shown")
	}
}

func TestFileStaysInItem(t *testing.T) {
	home := t.TempDir()
	r := pipeline.New(config.Default(), home, nil)
	h := New(context.Background(), r, "", 1).Handler()
	it, err := item.New(home, "/repo", "x")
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
	r := pipeline.New(config.Default(), t.TempDir(), nil)
	h := New(context.Background(), r, "", 1).Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/items", strings.NewReader(`{}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST without Datastar header = %d", rec.Code)
	}
}
