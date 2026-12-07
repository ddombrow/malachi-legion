package pipeline

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/ddombrow/malachi-legion/internal/checks"
	"github.com/ddombrow/malachi-legion/internal/item"
)

// What the baseline run (the checks against the untouched repository, before
// any build) says about the spec's checks.
const (
	BaselineExpected = "expected" // fails only on names the builder is to add
	BaselineFails    = "fails"    // fails, with no compile errors legion recognises
	BaselinePasses   = "passes"   // already passes: the checks may test nothing new
	BaselineBroken   = "broken"   // compile errors that building the spec will not fix
)

// Baseline reads the baseline run. New tests that call what does not exist
// yet cannot compile, and that is how they fail before the build; any other
// compile error means the checks themselves are wrong.
type Baseline struct {
	Verdict string
	// Missing are the names the checks use that the builder must add.
	Missing []string
	// Broken are the other compile errors, as the compiler gave them.
	Broken []string
}

var (
	compileError = regexp.MustCompile(`^(?:vet: )?(\S+\.go):\d+:\d+: (.+)$`)
	missingName  = []*regexp.Regexp{
		regexp.MustCompile(`^undefined: (\S+)$`),
		regexp.MustCompile(`^\S+ undefined \(type (\S+) has no field or method (\w+)`),
		regexp.MustCompile(`^unknown field (\w+) in struct literal of type (\S+)$`),
	}
)

// ReadBaseline reads its baseline run, or returns nil if there is none.
func ReadBaseline(it *item.Item) *Baseline {
	var run *item.Checks
	for i := range it.Checks {
		if it.Checks[i].Kind == "" && it.Checks[i].Label == "baseline" {
			run = &it.Checks[i]
		}
	}
	if run == nil {
		return nil
	}
	if run.Passed {
		return &Baseline{Verdict: BaselinePasses}
	}
	out, _ := os.ReadFile(it.Path(run.Output))
	return readBaseline(string(out), checks.Files(it.ChecksDir()))
}

// readBaseline sorts the compile errors in out: those in the check files
// (files) that name something missing, and the rest.
func readBaseline(out string, files []string) *Baseline {
	b := &Baseline{}
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		// Compiler errors start the line and carry a column; a failing
		// test's log lines are indented and have none.
		m := compileError.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		file, msg := filepath.ToSlash(strings.TrimPrefix(m[1], "./")), m[2]
		if name := missing(msg); name != "" && isCheckFile(file, files) {
			if !seen[name] {
				seen[name] = true
				b.Missing = append(b.Missing, name)
			}
			continue
		}
		b.Broken = append(b.Broken, strings.TrimPrefix(m[0], "vet: "))
	}
	switch {
	case len(b.Broken) > 0:
		b.Verdict = BaselineBroken
	case len(b.Missing) > 0:
		b.Verdict = BaselineExpected
	default:
		b.Verdict = BaselineFails
	}
	return b
}

// missing is the name a "not defined" compile error is about, or "".
func missing(msg string) string {
	for i, re := range missingName {
		m := re.FindStringSubmatch(msg)
		switch {
		case m == nil:
		case i == 0:
			return m[1]
		case i == 1:
			return strings.TrimPrefix(m[1], "*") + "." + m[2]
		default:
			return strings.TrimPrefix(m[2], "*") + "." + m[1]
		}
	}
	return ""
}

func isCheckFile(file string, files []string) bool {
	for _, f := range files {
		f = filepath.ToSlash(f)
		if file == f || strings.HasSuffix(file, "/"+f) {
			return true
		}
	}
	return false
}
