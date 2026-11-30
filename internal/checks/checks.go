// Package checks runs an item's acceptance checks. legion runs them itself,
// with the spec's original test files restored, so an agent's claim that the
// checks pass is never the word that counts. The checks are model-written
// code, so they run in malachi's sandbox with no network.
package checks

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/ddombrow/malachi/coding"
	"github.com/ddombrow/malachi/sandbox"
)

type Result struct {
	ExitCode int
	Output   []byte
	Tampered []string // repo-relative test files that differed from the spec's
}

func (r Result) Passed() bool { return r.ExitCode == 0 }

// Install copies checksDir/files/* into worktree at their relative paths and
// returns which of them were present but different, or missing, beforehand.
func Install(checksDir, worktree string) (tampered []string, err error) {
	src := filepath.Join(checksDir, "files")
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == src {
			return fs.SkipDir
		}
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		want, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		dst := filepath.Join(worktree, rel)
		if have, err := os.ReadFile(dst); err == nil && !bytes.Equal(have, want) {
			tampered = append(tampered, rel)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, want, 0o644)
	})
	return tampered, err
}

// Missing reports installed test files that are gone from worktree.
func Missing(checksDir, worktree string) []string {
	var gone []string
	src := filepath.Join(checksDir, "files")
	_ = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(src, path)
		if _, err := os.Stat(filepath.Join(worktree, rel)); errors.Is(err, fs.ErrNotExist) {
			gone = append(gone, rel)
		}
		return nil
	})
	return gone
}

// Run restores the test files and runs check.sh from the worktree root under
// the sandbox. readable are extra directories the checks may read, such as
// the main repository's .git.
func Run(ctx context.Context, checksDir, worktree string, readable []string, timeout time.Duration) (Result, error) {
	var res Result
	gone := Missing(checksDir, worktree)
	tampered, err := Install(checksDir, worktree)
	if err != nil {
		return res, err
	}
	res.Tampered = append(gone, tampered...)

	script := filepath.Join(checksDir, "check.sh")
	if _, err := os.Stat(script); err != nil {
		return res, errors.New("the spec has no checks/check.sh")
	}
	res.ExitCode, res.Output, err = Exec(ctx, worktree, append([]string{checksDir}, readable...), timeout, "bash", script)
	return res, err
}

// Files lists the spec's test files, relative to the repository root.
func Files(checksDir string) []string {
	var out []string
	src := filepath.Join(checksDir, "files")
	_ = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(src, path)
			out = append(out, rel)
		}
		return nil
	})
	return out
}

// Exec runs a command in dir under malachi's sandbox: writes only in dir
// (and temp and build caches), reads also in readable, no network but a
// private loopback, and the
// small environment malachi gives its own commands, so no API keys. A
// non-zero exit is a result, not an error.
func Exec(ctx context.Context, dir string, readable []string, timeout time.Duration, name string, args ...string) (exitCode int, output []byte, err error) {
	pol := sandbox.Build(sandbox.Config{
		Cwd:   dir,
		Home:  coding.Home(),
		NoNet: true,
		// A private loopback, so tests can serve on localhost; it reaches
		// neither the host's services nor the network.
		Loopback:      true,
		LoopbackAsked: true,
		Readable:      readable,
	})
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd, err := sandbox.Command(ctx, pol, name, args...)
	if err != nil {
		return 0, nil, err
	}
	cmd.Dir = dir
	cmd.Env = coding.ToolOptions{}.EnvironmentFor([]string{"GOCACHE", "GOMODCACHE", "GOPATH", "GOTOOLCHAIN", "GOFLAGS"})
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Start()
	sandbox.Started(cmd)
	if err == nil {
		err = cmd.Wait()
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, out.Bytes(), nil
	case errors.As(err, &exit):
		if ctx.Err() != nil {
			out.WriteString("\n[legion: timed out]\n")
		}
		return exit.ExitCode(), out.Bytes(), nil
	}
	return 0, out.Bytes(), err
}
