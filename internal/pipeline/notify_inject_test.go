package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/project"
)

// A backtick command substitution in an item title must reach the notify
// command as literal text, not run.
func TestRunNotifyCommandBacktickNotExecuted(t *testing.T) {
	dir := t.TempDir()
	pwnFile := filepath.Join(dir, "pwned")
	outFile := filepath.Join(dir, "env.txt")
	script := fmt.Sprintf(`printf '%%s\n' "$LEGION_TITLE" > %q`, outFile)
	evilTitle := fmt.Sprintf("Fix `touch %s` now", pwnFile)

	cfg := config.Default()
	cfg.NotifyCommand = script
	st := openStore(t, dir)
	repo := gitRepo(t)
	p := &project.Project{Name: "Tick Proj", Repo: repo}
	if err := project.Save(st, p); err != nil {
		t.Fatal(err)
	}

	r := New(cfg, st, func(e Event) {
		if e.Attention != nil {
			RunNotifyCommand(cfg.NotifyCommand, *e.Attention, t.Logf)
		}
	})
	it, err := item.New(st, p.ID, repo, evilTitle)
	if err != nil {
		t.Fatal(err)
	}
	if err := fireAll(r, it, EvSpecReady, EvChecksReady); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var got string
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(outFile); err == nil && len(b) > 0 {
			got = string(b)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got == "" {
		t.Fatal("notify command did not write its environment")
	}
	if _, err := os.Stat(pwnFile); err == nil {
		t.Fatal("backticked text in item title was executed")
	}
	if !strings.Contains(got, "`touch "+pwnFile+"`") {
		t.Errorf("LEGION_TITLE lost the backticked text; got %q", got)
	}
}
