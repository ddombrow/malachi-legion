package project

import (
	"testing"
	"time"
)

func TestPreflightRecordRoundTrip(t *testing.T) {
	st := open(t)
	repo := gitRepo(t, true)
	at := time.Date(2026, time.December, 7, 12, 0, 0, 0, time.UTC)
	want := &Preflight{
		Commit: "0123456789abcdef0123456789abcdef01234567",
		At:     at,
		Passed: false,
		Syntax: &Check{
			Command:  "gofmt -l -e",
			ExitCode: 2,
			Passed:   false,
			Output:   "broken.go:1:1: expected declaration, found 'func'\n",
		},
		Gate: &Check{
			Command:  "go vet ./...",
			ExitCode: 0,
			Passed:   true,
		},
	}
	p := &Project{Name: "Round Trip", Repo: repo, Syntax: "gofmt -l -e", Gate: "go vet ./...", Preflight: want}
	if err := Save(st, p); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(st, p.ID)
	if err != nil {
		t.Fatal(err)
	}

	assert := func(got *Preflight) {
		t.Helper()
		if got == nil {
			t.Fatal("no preflight stored")
		}
		if got.Commit != want.Commit || !got.At.Equal(want.At) || got.Passed != want.Passed {
			t.Fatalf("preflight = %+v, want %+v", got, want)
		}
		if got.Syntax == nil || got.Syntax.Command != want.Syntax.Command || got.Syntax.ExitCode != want.Syntax.ExitCode ||
			got.Syntax.Passed != want.Syntax.Passed || got.Syntax.Output != want.Syntax.Output {
			t.Fatalf("syntax = %+v, want %+v", got.Syntax, want.Syntax)
		}
		if got.Gate == nil || got.Gate.Command != want.Gate.Command || got.Gate.ExitCode != want.Gate.ExitCode ||
			got.Gate.Passed != want.Gate.Passed || got.Gate.Output != want.Gate.Output {
			t.Fatalf("gate = %+v, want %+v", got.Gate, want.Gate)
		}
	}

	assert(loaded.Preflight)
	list, err := List(st)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("listed %d projects", len(list))
	}
	assert(list[0].Preflight)
	byRepo := ForRepo(st, repo)
	if byRepo == nil {
		t.Fatal("ForRepo found nothing")
	}
	assert(byRepo.Preflight)

	// Saving the loaded record again must not drop the result.
	if err := Save(st, loaded); err != nil {
		t.Fatal(err)
	}
	again, err := Load(st, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	assert(again.Preflight)
}
