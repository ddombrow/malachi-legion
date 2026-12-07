package pipeline

import (
	"reflect"
	"testing"
)

func TestReadBaseline(t *testing.T) {
	files := []string{"internal/pipeline/preflight_test.go", "internal/web/preflight_test.go"}
	for _, c := range []struct {
		name, out, verdict string
		missing            []string
		broken             int
	}{
		{"names the builder adds", `# github.com/ddombrow/malachi-legion/internal/pipeline
# [github.com/ddombrow/malachi-legion/internal/pipeline]
vet: internal/pipeline/preflight_test.go:46:15: r.Preflight undefined (type *Runner has no field or method Preflight)
# github.com/ddombrow/malachi-legion/internal/web
vet: internal/web/preflight_test.go:61:7: p.Preflight undefined (type *project.Project has no field or method Preflight)
internal/web/preflight_test.go:70:2: undefined: pipeline.PreflightResult
./internal/web/preflight_test.go:72:9: unknown field LastPreflight in struct literal of type project.Project
internal/web/preflight_test.go:80:2: undefined: pipeline.PreflightResult
`, BaselineExpected, []string{"Runner.Preflight", "project.Project.Preflight", "pipeline.PreflightResult", "project.Project.LastPreflight"}, 0},
		{"a real mistake in a check", `internal/pipeline/preflight_test.go:12:2: "strings" imported and not used
internal/pipeline/preflight_test.go:46:15: r.Preflight undefined (type *Runner has no field or method Preflight)
`, BaselineBroken, []string{"Runner.Preflight"}, 1},
		{"the repository itself does not build", `internal/item/item.go:3:1: undefined: Thing
`, BaselineBroken, nil, 1},
		{"tests that fail", "--- FAIL: TestX (0.00s)\n    x_test.go:9: want 2\nFAIL\n", BaselineFails, nil, 0},
	} {
		b := readBaseline(c.out, files)
		if b.Verdict != c.verdict || !reflect.DeepEqual(b.Missing, c.missing) || len(b.Broken) != c.broken {
			t.Errorf("%s: %+v", c.name, b)
		}
	}
}
