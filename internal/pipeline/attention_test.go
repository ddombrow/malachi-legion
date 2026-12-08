package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/project"
)

func TestAttentionTransitions(t *testing.T) {
	cfg := config.Default()
	cfg.MaxBuildRounds = 2
	cfg.FinalReview = true
	cfg.MaxSpecAttempts = 2

	st := openStore(t, t.TempDir())
	repo := gitRepo(t)
	p := &project.Project{Name: "Demo App", Repo: repo}
	if err := project.Save(st, p); err != nil {
		t.Fatal(err)
	}

	var got []Attention
	r := New(cfg, st, func(e Event) {
		if e.Attention != nil {
			got = append(got, *e.Attention)
		}
	})
	it, err := item.New(st, p.ID, repo, "Add notifications\nwith extra details")
	if err != nil {
		t.Fatal(err)
	}

	fireExpect := func(ev Trigger, note string, wantAtt bool, wantNeedSubstr string) {
		t.Helper()
		before := len(got)
		if err := r.fire(it, ev, note); err != nil {
			t.Fatalf("fire(%s): %v", ev, err)
		}
		if wantAtt {
			if len(got) != before+1 {
				t.Fatalf("fire(%s): got %d new attention events, want 1", ev, len(got)-before)
			}
			a := got[len(got)-1]
			if a.ItemID != it.ID {
				t.Errorf("fire(%s): ItemID = %q, want %q", ev, a.ItemID, it.ID)
			}
			if a.Title != "Add notifications" {
				t.Errorf("fire(%s): Title = %q, want %q", ev, a.Title, "Add notifications")
			}
			if a.Project != "Demo App" {
				t.Errorf("fire(%s): Project = %q, want %q", ev, a.Project, "Demo App")
			}
			if a.URL != "/items/"+it.ID {
				t.Errorf("fire(%s): URL = %q, want %q", ev, a.URL, "/items/"+it.ID)
			}
			if wantNeedSubstr != "" && !strings.Contains(a.Need, wantNeedSubstr) {
				t.Errorf("fire(%s): Need = %q, want substring %q", ev, a.Need, wantNeedSubstr)
			}
		} else if len(got) != before {
			t.Fatalf("fire(%s): unexpected attention event: %+v", ev, got[len(got)-1])
		}
	}

	// Non-attention: EvSpecInvalid stays in new.
	fireExpect(EvSpecInvalid, "", false, "")
	// Attention #1: entering spec_review.
	fireExpect(EvSpecReady, "", false, "") // to the check writer
	fireExpect(EvChecksReady, "", true, "Spec ready for review")
	// Non-attention: approve -> building (round 1).
	fireExpect(EvApprove, "", false, "")
	// Attention #2: failure during building.
	fireExpect(EvFail, "HTTP 429 rate limit\nsecond line ignored", true, "Building failed in round 1: HTTP 429 rate limit")
	if strings.Contains(got[len(got)-1].Need, "second line") {
		t.Errorf("failure Need included second line: %q", got[len(got)-1].Need)
	}
	// Non-attention: retry clears failure.
	fireExpect(EvRetry, "try again", false, "")
	// Non-attention: built -> verifying.
	fireExpect(EvBuilt, "", false, "")
	// Non-attention: verify failed with rounds left -> building (round 2).
	fireExpect(EvVerifyFailed, "", false, "")
	// Non-attention: built -> verifying (round 2).
	fireExpect(EvBuilt, "", false, "")
	// Attention #3: verify failed with no rounds left -> result_review (round 2).
	fireExpect(EvVerifyFailed, "", true, "Result ready for review (round 2)")
	// Non-attention: revise -> building (round 3).
	fireExpect(EvRevise, "", false, "")
	// Non-attention: built -> verifying (round 3).
	fireExpect(EvBuilt, "", false, "")
	// Non-attention: verify passed with finalReview -> reviewing.
	fireExpect(EvVerifyPassed, "", false, "")
	// Attention #4: review passed -> result_review (round 3).
	fireExpect(EvReviewPassed, "", true, "Result ready for review (round 3)")
	// Non-attention: approve -> accepted.
	fireExpect(EvApprove, "", false, "")

	// log and changed must never produce attention events.
	before := len(got)
	r.log(it, "just an activity line")
	r.changed(it)
	if len(got) != before {
		t.Fatalf("log/changed emitted attention: %+v", got[before:])
	}

	if len(got) != 4 {
		t.Fatalf("total attention events = %d, want 4: %+v", len(got), got)
	}
}

func TestAttentionRejectAndNoFinalReview(t *testing.T) {
	cfg := config.Default()
	cfg.MaxBuildRounds = 2
	cfg.FinalReview = false
	cfg.MaxSpecAttempts = 1

	var got []Attention
	r := New(cfg, openStore(t, t.TempDir()), func(e Event) {
		if e.Attention != nil {
			got = append(got, *e.Attention)
		}
	})
	it, err := item.New(r.Store, "", filepath.Join(t.TempDir(), "myrepo"), "Check reject")
	if err != nil {
		t.Fatal(err)
	}

	if err := fireAll(r, it, EvSpecReady, EvChecksReady); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Project != "myrepo" {
		t.Fatalf("spec_review attention = %+v, want project myrepo", got)
	}
	if err := r.fire(it, EvRevise, ""); err != nil {
		t.Fatal(err)
	}
	if err := fireAll(r, it, EvSpecReady, EvChecksReady); err != nil {
		t.Fatal(err)
	}
	if err := r.fire(it, EvApprove, ""); err != nil {
		t.Fatal(err)
	}
	if err := r.fire(it, EvBuilt, ""); err != nil {
		t.Fatal(err)
	}
	// With FinalReview=false, EvVerifyPassed goes straight to result_review.
	if err := r.fire(it, EvVerifyPassed, ""); err != nil {
		t.Fatal(err)
	}
	if err := r.fire(it, EvReject, ""); err != nil {
		t.Fatal(err)
	}
	// Expect exactly 3: two spec_review entries + one result_review entry; none for revise/approve/built/reject.
	if len(got) != 3 {
		t.Fatalf("got %d attention events, want 3: %+v", len(got), got)
	}
}

func TestRunNotifyCommandEnvAndInjectionSafety(t *testing.T) {
	dir := t.TempDir()
	outFile := filepath.Join(dir, "env.txt")
	pwnFile := filepath.Join(dir, "pwned")

	// Script writes all five LEGION_* variables to outFile.
	script := fmt.Sprintf(
		`printf 'ITEM=%%s\nTITLE=%%s\nPROJECT=%%s\nNEED=%%s\nURL=%%s\n' "$LEGION_ITEM" "$LEGION_TITLE" "$LEGION_PROJECT" "$LEGION_NEED" "$LEGION_URL" > %q`,
		outFile,
	)

	evilTitle := fmt.Sprintf(`Fix $(touch %s) "quotes" 'single'`, pwnFile)

	cfg := config.Default()
	cfg.NotifyCommand = script
	st := openStore(t, dir)
	repo := gitRepo(t) // a real repository: project.Save needs one
	p := &project.Project{Name: "Sample Proj", Repo: repo}
	if err := project.Save(st, p); err != nil {
		t.Fatal(err)
	}

	var logMu sync.Mutex
	var logs []string
	logf := func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}

	// The title is capped at 80 runes, so compare with what was sent; it
	// must still carry the shell metacharacters.
	var sentTitle string
	r := New(cfg, st, func(e Event) {
		if e.Attention != nil && cfg.NotifyCommand != "" {
			sentTitle = e.Attention.Title
			RunNotifyCommand(cfg.NotifyCommand, *e.Attention, logf)
		}
	})
	it, err := item.New(st, p.ID, repo, evilTitle+"\nbody line")
	if err != nil {
		t.Fatal(err)
	}

	if err := fireAll(r, it, EvSpecReady, EvChecksReady); err != nil {
		t.Fatal(err)
	}

	// Wait for the background command to finish writing outFile.
	deadline := time.Now().Add(5 * time.Second)
	var raw []byte
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(outFile)
		if err == nil && len(b) > 0 {
			raw = b
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(raw) == 0 {
		logMu.Lock()
		defer logMu.Unlock()
		t.Fatalf("notify command did not write %s; logs: %v", outFile, logs)
	}

	if _, err := os.Stat(pwnFile); err == nil {
		t.Fatal("shell metacharacters in item title were executed!")
	}

	got := string(raw)
	if !strings.HasPrefix(sentTitle, "Fix $(touch ") {
		t.Fatalf("attention title lost the metacharacters: %q", sentTitle)
	}
	for _, want := range []string{
		"ITEM=" + it.ID + "\n",
		"TITLE=" + sentTitle + "\n",
		"PROJECT=Sample Proj\n",
		"NEED=Spec ready for review\n",
		"URL=/items/" + it.ID + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("env output missing %q;\ngot:\n%s", want, got)
		}
	}
}

func TestRunNotifyCommandFailureAndTimeoutDoNotBlock(t *testing.T) {
	origTimeout := NotifyCommandTimeout
	NotifyCommandTimeout = 200 * time.Millisecond
	defer func() { NotifyCommandTimeout = origTimeout }()

	att := Attention{
		ItemID:  "20261207-0000-abcd-test",
		Title:   "Test item",
		Project: "Test",
		Need:    "Spec ready for review",
		URL:     "/items/20261207-0000-abcd-test",
	}

	// 1. Failing command does not block and logs an error.
	loggedFail := make(chan string, 1)
	start := time.Now()
	RunNotifyCommand("exit 42", att, func(format string, args ...any) {
		select {
		case loggedFail <- fmt.Sprintf(format, args...):
		default:
		}
	})
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("RunNotifyCommand blocked on failing command")
	}
	select {
	case msg := <-loggedFail:
		if msg == "" {
			t.Fatal("expected non-empty log message for failing command")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("failing command error was not logged")
	}

	// 2. Hanging command does not block caller and times out promptly.
	loggedHang := make(chan string, 1)
	start = time.Now()
	RunNotifyCommand("sleep 30", att, func(format string, args ...any) {
		select {
		case loggedHang <- fmt.Sprintf(format, args...):
		default:
		}
	})
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("RunNotifyCommand blocked on hanging command")
	}
	select {
	case msg := <-loggedHang:
		if msg == "" {
			t.Fatal("expected non-empty log message for timed-out command")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("hanging command did not time out and log an error")
	}
}
