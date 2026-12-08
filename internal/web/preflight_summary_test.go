package web

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/pipeline"
	"github.com/ddombrow/malachi-legion/internal/project"
)

var (
	reDetailsOpen = regexp.MustCompile(`(?s)<details\b([^>]*)>(.*?)</details>`)
	reSummary     = regexp.MustCompile(`(?s)<summary\b[^>]*>(.*?)</summary>`)
)

// hasOpenAttr reports whether an HTML opening tag's attribute string contains
// a standalone "open" attribute (ignoring attribute values such as
// data-preserve-attr="open" or hyphenated names such as data-open).
func hasOpenAttr(attrs string) bool {
	i := 0
	n := len(attrs)
	for i < n {
		for i < n && (attrs[i] == ' ' || attrs[i] == '\t' || attrs[i] == '\n' || attrs[i] == '\r') {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && attrs[i] != ' ' && attrs[i] != '\t' && attrs[i] != '\n' && attrs[i] != '\r' && attrs[i] != '=' && attrs[i] != '/' {
			i++
		}
		if i == start {
			i++
			continue
		}
		name := attrs[start:i]
		for i < n && (attrs[i] == ' ' || attrs[i] == '\t' || attrs[i] == '\n' || attrs[i] == '\r') {
			i++
		}
		if i < n && attrs[i] == '=' {
			i++
			for i < n && (attrs[i] == ' ' || attrs[i] == '\t' || attrs[i] == '\n' || attrs[i] == '\r') {
				i++
			}
			if i < n && (attrs[i] == '"' || attrs[i] == '\'') {
				quote := attrs[i]
				i++
				for i < n && attrs[i] != quote {
					i++
				}
				if i < n {
					i++
				}
			} else {
				for i < n && attrs[i] != ' ' && attrs[i] != '\t' && attrs[i] != '\n' && attrs[i] != '\r' {
					i++
				}
			}
		}
		if strings.EqualFold(name, "open") {
			return true
		}
	}
	return false
}

func extractPreflightFragment(t *testing.T, htmlStr string) string {
	t.Helper()
	idx := strings.Index(htmlStr, `id="preflight"`)
	if idx < 0 {
		t.Fatalf("missing id=\"preflight\" in HTML:\n%s", htmlStr)
	}
	start := strings.LastIndex(htmlStr[:idx], "<")
	if start < 0 {
		t.Fatalf("could not locate opening tag for #preflight")
	}
	// Walk div depth from start to find matching </div>.
	rest := htmlStr[start:]
	depth := 0
	pos := 0
	for pos < len(rest) {
		nextOpen := strings.Index(rest[pos:], "<div")
		nextClose := strings.Index(rest[pos:], "</div>")
		if nextClose < 0 {
			break
		}
		if nextOpen >= 0 && nextOpen < nextClose {
			depth++
			pos += nextOpen + 4
		} else {
			depth--
			pos += nextClose + 6
			if depth == 0 {
				return rest[:pos]
			}
		}
	}
	return rest
}

func renderPreflightTemplate(t *testing.T, v preflightView) string {
	t.Helper()
	home := t.TempDir()
	r := pipeline.New(config.Default(), openStore(t, home), nil)
	s := New(context.Background(), r, 1)
	var b bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&b, "preflight", v); err != nil {
		t.Fatalf("ExecuteTemplate(preflight): %v", err)
	}
	return b.String()
}

func hasCheckmark(summary string) bool {
	return strings.Contains(summary, "✓") ||
		strings.Contains(summary, "✔") ||
		strings.Contains(summary, "&#10003;") ||
		strings.Contains(summary, "&#x2713;") ||
		strings.Contains(summary, "<svg")
}

func TestPreflightCollapsibleSummary(t *testing.T) {
	home := t.TempDir()
	r := pipeline.New(config.Default(), openStore(t, home), nil)
	s := New(context.Background(), r, 1)
	h := s.Handler()

	now := time.Now().Add(-2 * time.Minute)

	passProj := &project.Project{
		Name:   "Passing Project",
		Repo:   gitRepo(t),
		Syntax: "gofmt -l -e",
		Gate:   "go test ./...",
		Preflight: &project.Preflight{
			Commit: "abcdef1234567890",
			At:     now,
			Passed: true,
			Syntax: &project.Check{Command: "gofmt -l -e", ExitCode: 0, Passed: true},
			Gate:   &project.Check{Command: "go test ./...", ExitCode: 0, Passed: true, Output: "gate-ok-marker"},
		},
	}
	failProj := &project.Project{
		Name:   "Failing Project",
		Repo:   gitRepo(t),
		Syntax: "gofmt -l -e",
		Gate:   "go test ./...",
		Preflight: &project.Preflight{
			Commit: "1234567890abcdef",
			At:     now,
			Passed: false,
			Syntax: &project.Check{Command: "gofmt -l -e", ExitCode: 0, Passed: true},
			Gate:   &project.Check{Command: "go test ./...", ExitCode: 1, Passed: false, Output: "gate-fail-marker"},
		},
	}
	noneProj := &project.Project{
		Name: "Unchecked Project",
		Repo: gitRepo(t),
	}

	for _, p := range []*project.Project{passProj, failProj, noneProj} {
		if err := project.Save(r.Store, p); err != nil {
			t.Fatalf("save %s: %v", p.Name, err)
		}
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

	t.Run("passing preflight is collapsed with green checkmark summary and details inside", func(t *testing.T) {
		for _, path := range []string{"/?project=" + passProj.ID, "/projects/" + passProj.ID} {
			body := get(path)
			frag := extractPreflightFragment(t, body)

			m := reDetailsOpen.FindStringSubmatch(frag)
			if m == nil {
				t.Fatalf("%s: expected <details> inside #preflight, got:\n%s", path, frag)
			}
			attrs, inner := m[1], m[2]
			if hasOpenAttr(attrs) {
				t.Fatalf("%s: passing preflight <details> must be collapsed by default (no open attribute), got attrs=%q:\n%s", path, attrs, frag)
			}
			sm := reSummary.FindStringSubmatch(inner)
			if sm == nil {
				t.Fatalf("%s: expected <summary> inside <details>, got:\n%s", path, frag)
			}
			summary := sm[1]
			if !hasCheckmark(summary) {
				t.Fatalf("%s: passing <summary> should contain a checkmark (✓/✔/svg), got:\n%s", path, summary)
			}
			if !strings.Contains(strings.ToLower(summary), "pass") {
				t.Fatalf("%s: passing <summary> should indicate it passed, got:\n%s", path, summary)
			}
			if !strings.Contains(frag, `class="ok"`) && !strings.Contains(attrs, "pass") {
				t.Fatalf("%s: passing preflight should use ok/pass styling, got:\n%s", path, frag)
			}
			// Details must remain in the DOM inside <details> so expanding shows them.
			for _, want := range []string{"syntax", "gate", "gofmt -l -e", "go test ./...", "gate-ok-marker"} {
				if !strings.Contains(inner, want) {
					t.Fatalf("%s: passing <details> missing %q:\n%s", path, want, inner)
				}
			}
		}
	})

	t.Run("failing preflight is expanded without green checkmark", func(t *testing.T) {
		for _, path := range []string{"/?project=" + failProj.ID, "/projects/" + failProj.ID} {
			body := get(path)
			frag := extractPreflightFragment(t, body)

			m := reDetailsOpen.FindStringSubmatch(frag)
			if m == nil {
				t.Fatalf("%s: expected <details> inside #preflight, got:\n%s", path, frag)
			}
			attrs, inner := m[1], m[2]
			if !hasOpenAttr(attrs) {
				t.Fatalf("%s: failing preflight <details> should be open by default, got attrs=%q:\n%s", path, attrs, frag)
			}
			sm := reSummary.FindStringSubmatch(inner)
			if sm == nil {
				t.Fatalf("%s: expected <summary> inside <details>, got:\n%s", path, frag)
			}
			summary := sm[1]
			if hasCheckmark(summary) {
				t.Fatalf("%s: failing <summary> must not show a checkmark, got:\n%s", path, summary)
			}
			if !strings.Contains(strings.ToLower(summary), "fail") {
				t.Fatalf("%s: failing <summary> should indicate failure, got:\n%s", path, summary)
			}
			for _, want := range []string{"syntax", "gate", "gate-fail-marker", "exit 1"} {
				if !strings.Contains(inner, want) {
					t.Fatalf("%s: failing <details> missing %q:\n%s", path, want, inner)
				}
			}
		}
	})

	t.Run("unchecked project shows hint without empty details", func(t *testing.T) {
		body := get("/?project=" + noneProj.ID)
		frag := extractPreflightFragment(t, body)
		if !strings.Contains(frag, "Not checked yet.") {
			t.Fatalf("expected 'Not checked yet.', got:\n%s", frag)
		}
		if strings.Contains(frag, "<details") {
			t.Fatalf("unchecked project should not render <details>, got:\n%s", frag)
		}
	})

	t.Run("checking state still shows checking hint", func(t *testing.T) {
		frag := renderPreflightTemplate(t, preflightView{Checking: true})
		if !strings.Contains(frag, `id="preflight"`) {
			t.Fatalf("missing id=\"preflight\":\n%s", frag)
		}
		if !strings.Contains(frag, "checking…") {
			t.Fatalf("expected checking… hint, got:\n%s", frag)
		}
	})
}
