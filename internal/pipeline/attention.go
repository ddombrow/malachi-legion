package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/project"
)

// Attention describes a transition that stops an item for a human.
type Attention struct {
	ItemID  string `json:"itemID"`
	Title   string `json:"title"`
	Project string `json:"project"`
	Need    string `json:"need"`
	URL     string `json:"url"`
}

// attend tells the frontends when a move stops the item for a human: a
// spec or a result ready for review, or a step that failed. It runs after
// the move is saved.
func (r *Runner) attend(it *item.Item, to item.State, ev Trigger, note string) {
	if r.Notify == nil {
		return
	}
	var need string
	switch {
	case to == item.StateSpecReview:
		need = "Spec ready for review"
	case to == item.StateResultReview:
		need = "Result ready for review"
		if it.Round > 0 {
			need = fmt.Sprintf("%s (round %d)", need, it.Round)
		}
	case ev == EvFail:
		need = stepName(it.State) + " failed"
		if it.Round > 0 {
			need += fmt.Sprintf(" in round %d", it.Round)
		}
		if line := firstLine(note); line != "" {
			need += ": " + line
		}
	default:
		return
	}
	r.Notify(Event{ItemID: it.ID, Attention: &Attention{
		ItemID:  it.ID,
		Title:   attentionTitle(it.Request),
		Project: r.projectName(it),
		Need:    need,
		URL:     "/items/" + it.ID,
	}})
}

// stepName is the name the web UI gives a working step (page.html's step-name).
func stepName(s item.State) string {
	switch s {
	case item.StateNew:
		return "Writing the spec"
	case item.StateChecking:
		return "Writing the checks"
	case item.StateBuilding:
		return "Building"
	case item.StateVerifying:
		return "Verifying"
	case item.StateReviewing:
		return "The final review"
	}
	return string(s)
}

// attentionTitle is the first line of the request, capped as the web UI
// caps titles (the title helper in web.go).
func attentionTitle(request string) string {
	s, _, _ := strings.Cut(strings.TrimSpace(request), "\n")
	if r := []rune(s); len(r) > 80 {
		s = string(r[:79]) + "…"
	}
	return s
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

// projectName is the owning project's name, or the repository's directory
// name when no project owns the item.
func (r *Runner) projectName(it *item.Item) string {
	if it.Project != "" {
		if p, err := project.Load(r.Store, it.Project); err == nil {
			return p.Name
		}
	} else if p := project.ForRepo(r.Store, it.Repo); p != nil {
		return p.Name
	}
	return filepath.Base(it.Repo)
}

// NotifyCommandTimeout bounds a single run of Config.NotifyCommand.
var NotifyCommandTimeout = 10 * time.Second

// RunNotifyCommand runs cmd via "sh -c" in a background goroutine with
// NotifyCommandTimeout, passing a's fields in LEGION_* environment variables.
// It returns immediately; errors are logged with logf (or log.Printf if nil).
func RunNotifyCommand(cmd string, a Attention, logf func(string, ...any)) {
	if strings.TrimSpace(cmd) == "" {
		return
	}
	if logf == nil {
		logf = log.Printf
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), NotifyCommandTimeout)
		defer cancel()
		c := exec.CommandContext(ctx, "sh", "-c", cmd)
		c.Env = append(os.Environ(),
			"LEGION_ITEM="+a.ItemID,
			"LEGION_TITLE="+a.Title,
			"LEGION_PROJECT="+a.Project,
			"LEGION_NEED="+a.Need,
			"LEGION_URL="+a.URL,
		)
		setProcessGroup(c)
		var out bytes.Buffer
		c.Stdout, c.Stderr = &out, &out
		if err := c.Run(); err != nil {
			logf("notifyCommand for item %s failed: %v: %s", a.ItemID, err, strings.TrimSpace(out.String()))
		}
	}()
}
