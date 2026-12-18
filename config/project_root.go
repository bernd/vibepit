package config

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// UntrustedRootError reports that the project root for Start can't be
// taken from git: its answer fails the check against the filesystem, or
// there was none.
type UntrustedRootError struct {
	// Start is the absolute path the lookup began at.
	Start string
	// Reason says what went wrong.
	Reason string
}

func (e *UntrustedRootError) Error() string {
	return fmt.Sprintf("cannot determine the project root of %q: %s", e.Start, e.Reason)
}

// gitTimeout bounds the git call. The sandbox can put a FIFO where git
// reads its config, and git then waits for a writer for good.
var gitTimeout = 10 * time.Second

// FindProjectRoot returns the Git work tree that contains path, or the
// absolute path itself if it is not inside one.
//
// The sandbox can write the project's .git/config, and git takes the work
// tree from core.worktree there, so git's answer is only accepted when the
// filesystem confirms it. The sandbox can also make git fail, and falling
// back to path then would move the root below the session's. In both cases
// the error is an *UntrustedRootError.
func FindProjectRoot(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	// Git has nothing to say about a missing path or a file. The caller
	// reports those.
	if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
		return abs, nil
	}
	top, gitDir, reason := gitWorkTree(abs)
	switch {
	case reason != "":
		return "", &UntrustedRootError{Start: abs, Reason: reason}
	case top == "":
		return abs, nil
	// Git prints its two answers unquoted, a line each, and core.worktree
	// can hold a newline. More than two lines can't be told apart: the
	// setting would choose what is compared as the git directory, down to
	// a relative path that the sandbox can create.
	case strings.Contains(gitDir, "\n") || !DirContains(top, abs) || !holdsGitDir(top, gitDir):
		return "", &UntrustedRootError{Start: abs, Reason: fmt.Sprintf(
			"git reports %q as the work tree, but that is not the directory holding its .git "+
				"(check core.worktree in the repository's git config)", top)}
	}
	return top, nil
}

// gitWorkTree asks git for the work tree and the git directory of the
// repository that dir is in. Both are empty if dir is not in a work tree
// or git is not installed. reason is set if git failed in any other way.
func gitWorkTree(dir string) (top, gitDir, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel", "--absolute-git-dir")
	cmd.WaitDelay = time.Second
	// The question is which repository dir is in. GIT_DIR and
	// GIT_WORK_TREE would answer for a different one if another tool left
	// them in the environment. Tracing adds lines to stderr, some after
	// the diagnosis that is read below.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_DIR=") && !strings.HasPrefix(kv, "GIT_WORK_TREE=") &&
			!strings.HasPrefix(kv, "GIT_TRACE") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	// The failures below are told apart by git's message.
	cmd.Env = append(cmd.Env, "LC_ALL=C")
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", "", fmt.Sprintf("git did not answer within %s", gitTimeout)
	}
	if errors.Is(err, exec.ErrNotFound) {
		return "", "", ""
	}
	if err != nil {
		var diag string
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			diag = fatalDiagnosis(string(exit.Stderr))
		}
		// Only these mean that dir is in no work tree. Anything else, such
		// as a config that doesn't parse, is a repository git can't read,
		// and the sandbox can cause that.
		if notInWorkTree(diag) {
			return "", "", ""
		}
		msg, _, _ := strings.Cut(diag, "\n")
		return "", "", "git failed: " + cmp.Or(strings.TrimPrefix(msg, "fatal: "), err.Error())
	}
	top, gitDir, found := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\n")
	if !found || top == "" || gitDir == "" {
		return "", "", "git gave an answer that can't be read"
	}
	return top, gitDir, ""
}

// fatalDiagnosis returns what git died with: stderr from the first line
// that starts with "fatal: " to the end. Warnings and trace lines come
// before it, and die is the last thing git prints.
func fatalDiagnosis(stderr string) string {
	stderr = strings.TrimRight(stderr, "\n")
	if strings.HasPrefix(stderr, "fatal: ") {
		return stderr
	}
	if _, diag, ok := strings.Cut(stderr, "\nfatal: "); ok {
		return "fatal: " + diag
	}
	return ""
}

// notInWorkTree reports whether diag, from fatalDiagnosis, is git saying
// that there is no work tree to report. Text the sandbox controls, such as
// a path in a message about a broken config, can hold these words, so the
// whole diagnosis must have the expected form.
func notInWorkTree(diag string) bool {
	const (
		noRepo        = "fatal: not a git repository (or any of the parent directories): .git"
		bare          = "fatal: this operation must be run in a work tree"
		mountPrefix   = "fatal: not a git repository (or any parent up to mount point "
		mountBoundary = "Stopping at filesystem boundary (GIT_DISCOVERY_ACROSS_FILESYSTEM not set)."
	)
	if diag == noRepo || diag == bare {
		return true
	}
	first, second, ok := strings.Cut(diag, "\n")
	return ok && second == mountBoundary &&
		strings.HasPrefix(first, mountPrefix) && strings.HasSuffix(first, ")")
}

// maxGitfileSize is the largest gitfile that git itself accepts.
const maxGitfileSize = 1 << 20

// holdsGitDir reports whether the ".git" entry of top is gitDir: the
// directory itself, or a gitfile that points at it, as in a linked worktree
// or a submodule. The sandbox cannot create entries above the project, so a
// forged core.worktree fails this.
func holdsGitDir(top, gitDir string) bool {
	entry := filepath.Join(top, ".git")
	fi, err := os.Stat(entry)
	if err != nil {
		return false
	}
	if fi.IsDir() {
		return SameDir(entry, gitDir)
	}
	// The sandbox can put anything at a ".git" inside the project, and
	// core.worktree can point there. Older git skips an entry that is not
	// a small regular file and still names that directory, so reading one
	// here must not block on a FIFO or load whatever a writer sends.
	if !fi.Mode().IsRegular() || fi.Size() > maxGitfileSize {
		return false
	}
	// The entry can be swapped after that check, so it is repeated on the
	// open file, which O_NONBLOCK keeps from waiting for a FIFO's writer.
	f, err := os.OpenFile(entry, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close() //nolint:errcheck
	if fi, err = f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGitfileSize+1))
	if err != nil || len(data) > maxGitfileSize {
		return false
	}
	target, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
	if !ok {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(top, target)
	}
	return SameDir(target, gitDir)
}

// SameDir reports whether a and b name the same existing directory. It
// compares file identity, so a symlink in either path or a different
// spelling on a case-insensitive filesystem makes no difference.
func SameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(fa, fb)
}

// DirContains reports whether path is dir or lies below it, by file
// identity as in SameDir.
func DirContains(dir, path string) bool {
	// An empty path would stand for the working directory below.
	if dir == "" || path == "" {
		return false
	}
	for p := range Ancestors(path) {
		if SameDir(p, dir) {
			return true
		}
	}
	return false
}

// Ancestors yields path and then each directory above it, nearest first.
// It walks up from where path really lies, with its symlinks resolved: the
// directories above a symlink are not the ones above its target, and they
// may belong to another project. Only a path that can't be resolved, such
// as one that does not exist, is walked as spelled.
func Ancestors(path string) iter.Seq[string] {
	return func(yield func(string) bool) {
		dir, err := filepath.Abs(path)
		if err != nil {
			return
		}
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			dir = resolved
		}
		for {
			if !yield(dir) {
				return
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				return
			}
			dir = parent
		}
	}
}
