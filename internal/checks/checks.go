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
	"path/filepath"
	"slices"
	"time"

	"github.com/ddombrow/malachi/coding"
)

// Script is where check.sh is installed in a worktree, and run from: the
// same path for the check writer, the builder and legion, so a script that
// finds the repository from its own location works for all of them. It is
// never committed.
const Script = ".checks/check.sh"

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

// Run restores the test files and check.sh, and runs check.sh as Script
// from the worktree root under the sandbox. readable are extra directories
// the checks may read, such as the main repository's .git.
func Run(ctx context.Context, checksDir, worktree string, readable []string, timeout time.Duration) (Result, error) {
	var res Result
	gone := Missing(checksDir, worktree)
	tampered, err := Install(checksDir, worktree)
	if err != nil {
		return res, err
	}
	res.Tampered = append(gone, tampered...)

	changed, err := InstallScript(checksDir, worktree)
	if err != nil {
		return res, err
	}
	if changed {
		res.Tampered = append(res.Tampered, Script)
	}
	res.ExitCode, res.Output, err = Exec(ctx, worktree, readable, timeout, "bash", Script)
	return res, err
}

// InstallScript copies checksDir/check.sh to Script in worktree, and
// reports whether a different one was there.
func InstallScript(checksDir, worktree string) (changed bool, err error) {
	want, err := os.ReadFile(filepath.Join(checksDir, "check.sh"))
	if err != nil {
		return false, errors.New("the spec has no check.sh")
	}
	dst := filepath.Join(worktree, Script)
	// A link there could point the write anywhere legion can write.
	if fi, err := os.Lstat(dst); err == nil {
		have, _ := os.ReadFile(dst)
		changed = !fi.Mode().IsRegular() || !bytes.Equal(have, want)
		if err := os.Remove(dst); err != nil {
			return changed, err
		}
	}
	if fi, err := os.Lstat(filepath.Dir(dst)); err == nil && !fi.IsDir() {
		// The directory itself replaced by a link or a file.
		if err := os.Remove(filepath.Dir(dst)); err != nil {
			return true, err
		}
		changed = true
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return changed, err
	}
	return changed, os.WriteFile(dst, want, 0o755)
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

// ToolReadable are directories outside a project that its own builds and
// tests read, which the sandbox would otherwise hide: the Turso driver's
// cache, where it unpacks the database library it loads (legion's own
// tests need it). They are readable only: a command that could replace
// that library would be running code in legion, which loads it too. Only
// those that exist are listed.
func ToolReadable() []string {
	var out []string
	if cache, err := os.UserCacheDir(); err == nil {
		dir := filepath.Join(cache, "turso-go")
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			out = append(out, dir)
		}
	}
	return out
}

// Exec runs a command in dir under malachi's sandbox, as a session there
// would have it (the user's sandbox settings included), with the sandbox on,
// no network but a private loopback (so tests can serve on localhost), reads
// also in readable and ToolReadable, and the small environment malachi gives
// its own commands plus Go's build settings, so no API keys. A non-zero exit
// is a result, not an error.
func Exec(ctx context.Context, dir string, readable []string, timeout time.Duration, name string, args ...string) (exitCode int, output []byte, err error) {
	res, err := coding.RunCommand(ctx, coding.CommandOptions{
		Cwd:      dir,
		Sandbox:  "on",
		Network:  "off",
		Loopback: "on",
		Readable: append(slices.Clone(readable), ToolReadable()...),
		Env:      []string{"GOCACHE", "GOMODCACHE", "GOPATH", "GOTOOLCHAIN", "GOFLAGS"},
		Timeout:  timeout,
	}, name, args...)
	if res.TimedOut {
		res.Output = append(res.Output, "\n[legion: timed out]\n"...)
	}
	return res.ExitCode, res.Output, err
}
