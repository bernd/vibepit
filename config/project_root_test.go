package config

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// gitIn runs git in dir without the GIT_* variables a hook would pass on,
// which would point the command at the repository under test instead, and
// without the developer's own git config: commit signing or a global hook
// there would fail the commit or wait for a passphrase.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return string(out)
}

// newRepo creates a repository with one commit at dir.
func newRepo(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init")
}

// testBase returns a temp dir with its symlinks resolved (macOS /var), and
// skips if it lies inside a repository, such as a dotfiles repo in $HOME.
func testBase(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	if root, err := FindProjectRoot(base); err != nil || root != base {
		t.Skipf("temp dir %s is inside a repository", base)
	}
	return base
}

func mkdir(t *testing.T, parts ...string) string {
	t.Helper()
	dir := filepath.Join(parts...)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	return dir
}

func TestFindProjectRoot(t *testing.T) {
	tests := []struct {
		name string
		// setup builds the layout below base and returns the start path
		// and the expected root.
		setup func(t *testing.T, base string) (start, want string)
	}{
		{
			name: "repository root from a subdirectory",
			setup: func(t *testing.T, base string) (string, string) {
				proj := filepath.Join(base, "proj")
				newRepo(t, proj)
				return mkdir(t, proj, "src", "pkg"), proj
			},
		},
		{
			name: "linked worktree is its own root",
			setup: func(t *testing.T, base string) (string, string) {
				newRepo(t, filepath.Join(base, "proj"))
				wt := filepath.Join(base, "wt")
				gitIn(t, filepath.Join(base, "proj"), "worktree", "add", "-q", wt)
				return mkdir(t, wt, "dir"), wt
			},
		},
		{
			name: "gitfile with a relative path, as in a submodule",
			setup: func(t *testing.T, base string) (string, string) {
				proj := filepath.Join(base, "proj")
				newRepo(t, proj)
				sub := filepath.Join(proj, "sub")
				gitIn(t, proj, "worktree", "add", "-q", sub)
				rel, err := filepath.Rel(sub, filepath.Join(proj, ".git", "worktrees", "sub"))
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: "+rel+"\n"), 0o644))
				return mkdir(t, sub, "dir"), sub
			},
		},
		{
			name: "a .git that is not a repository is skipped",
			setup: func(t *testing.T, base string) (string, string) {
				proj := filepath.Join(base, "proj")
				newRepo(t, proj)
				mkdir(t, proj, "testdata", "repo", ".git")
				return mkdir(t, proj, "testdata", "repo", "x"), proj
			},
		},
		{
			name: "repository reached through a symlink",
			setup: func(t *testing.T, base string) (string, string) {
				proj := filepath.Join(base, "proj")
				newRepo(t, proj)
				mkdir(t, proj, "src")
				require.NoError(t, os.Symlink(proj, filepath.Join(base, "link")))
				return filepath.Join(base, "link", "src"), proj
			},
		},
		{
			// None of the directories that the start path spells is
			// the repository; only its target lies inside it.
			name: "symlink to a subdirectory of the repository",
			setup: func(t *testing.T, base string) (string, string) {
				proj := filepath.Join(base, "proj")
				newRepo(t, proj)
				link := filepath.Join(base, "link")
				require.NoError(t, os.Symlink(mkdir(t, proj, "src"), link))
				return link, proj
			},
		},
		{
			name: "outside a repository the path comes back as given",
			setup: func(t *testing.T, base string) (string, string) {
				dir := mkdir(t, base, "plain", "dir")
				return dir, dir
			},
		},
		{
			// Sessions of the released version are labelled with this
			// path, so it must not start being resolved.
			name: "outside a repository symlinks stay unresolved",
			setup: func(t *testing.T, base string) (string, string) {
				mkdir(t, base, "plain")
				link := filepath.Join(base, "link")
				require.NoError(t, os.Symlink(filepath.Join(base, "plain"), link))
				return link, link
			},
		},
		{
			// The caller reports it as missing; an enclosing repository
			// must not stand in for it.
			name: "a missing path comes back as given",
			setup: func(t *testing.T, base string) (string, string) {
				newRepo(t, filepath.Join(base, "proj"))
				typo := filepath.Join(base, "proj", "typo")
				return typo, typo
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, want := tt.setup(t, testBase(t))
			got, err := FindProjectRoot(start)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

// The sandbox can write the project's .git/config. A core.worktree there
// must not move the project root, and so the read-write mount, elsewhere.
func TestFindProjectRootRejectsForgedWorkTree(t *testing.T) {
	tests := []struct {
		name string
		// outerRepo makes the forged work tree a repository of its own,
		// so that it does hold a .git, just not this one.
		outerRepo bool
	}{
		{name: "parent directory"},
		{name: "parent directory that is another repository", outerRepo: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := testBase(t)
			outer := filepath.Join(base, "outer")
			if tt.outerRepo {
				newRepo(t, outer)
			}
			proj := filepath.Join(outer, "proj")
			newRepo(t, proj)
			gitIn(t, proj, "config", "core.worktree", outer)
			// What git alone answers.
			require.Equal(t, outer+"\n", gitIn(t, proj, "rev-parse", "--show-toplevel"))

			_, err := FindProjectRoot(proj)
			mismatch, ok := errors.AsType[*UntrustedRootError](err)
			require.True(t, ok, "got %v", err)
			require.Equal(t, proj, mismatch.Start)
			require.Contains(t, mismatch.Reason, strconv.Quote(outer))
		})
	}
}

// Git prints the work tree and the git directory unquoted, a line each. A
// core.worktree with a newline in it must not shift part of itself into
// what is read as the git directory: that would be a relative path, which
// the sandbox can create below the project as a link to any .git entry.
func TestFindProjectRootRejectsWorkTreeWithNewline(t *testing.T) {
	base := testBase(t)
	outer := filepath.Join(base, "outer")
	// Not even a repository: any .git entry would do.
	mkdir(t, outer, ".git")
	proj := filepath.Join(outer, "proj")
	newRepo(t, proj)
	gitIn(t, proj, "config", "core.worktree", outer+"\nfoo")
	// What everything after the first line names, seen from the project.
	forged := filepath.Join(proj, "foo\n"+proj, ".git")
	require.NoError(t, os.MkdirAll(filepath.Dir(forged), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(outer, ".git"), forged))
	t.Chdir(proj)

	_, err := FindProjectRoot(proj)
	mismatch, ok := errors.AsType[*UntrustedRootError](err)
	require.True(t, ok, "got %v", err)
	require.Equal(t, proj, mismatch.Start)
}

// The sandbox can also point core.worktree at a directory inside the
// project and put a FIFO at its .git. Older git skips that entry and still
// names the directory, so checking the entry must not block on it. Newer
// git (2.56 does) refuses the entry itself, and the lookup fails either way.
func TestFindProjectRootDoesNotReadFIFO(t *testing.T) {
	base := testBase(t)
	proj := filepath.Join(base, "proj")
	newRepo(t, proj)
	sub := mkdir(t, proj, "sub")
	start := mkdir(t, sub, "dir")
	gitIn(t, proj, "config", "core.worktree", sub)
	require.NoError(t, syscall.Mkfifo(filepath.Join(sub, ".git"), 0o644))

	done := make(chan error, 1)
	go func() {
		_, err := FindProjectRoot(start)
		done <- err
	}()
	select {
	case err := <-done:
		mismatch, ok := errors.AsType[*UntrustedRootError](err)
		require.True(t, ok, "got %v", err)
		require.Contains(t, mismatch.Reason, sub)
	case <-time.After(10 * time.Second):
		t.Fatal("FindProjectRoot blocked on the FIFO")
	}
}

// A GIT_DIR or GIT_WORK_TREE left in the environment by another tool must
// not answer for a different repository.
func TestFindProjectRootIgnoresGitEnv(t *testing.T) {
	base := testBase(t)
	proj := filepath.Join(base, "proj")
	other := filepath.Join(base, "other")
	newRepo(t, proj)
	newRepo(t, other)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)

	got, err := FindProjectRoot(proj)
	require.NoError(t, err)
	require.Equal(t, proj, got)
}

func TestSameDirAndDirContains(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dir := mkdir(t, base, "dir")
	sub := mkdir(t, dir, "sub")
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(dir, link))
	subLink := filepath.Join(base, "sublink")
	require.NoError(t, os.Symlink(sub, subLink))
	gone := filepath.Join(base, "gone")
	// An empty path must not stand for the working directory.
	t.Chdir(sub)

	tests := []struct {
		name       string
		a, b       string
		same       bool
		aContainsB bool
	}{
		{"same path", dir, dir, true, true},
		{"through a symlink", link, dir, true, true},
		{"trailing slash", dir + "/", dir, true, true},
		{"subdirectory", dir, sub, false, true},
		{"subdirectory through a symlink", dir, filepath.Join(link, "sub"), false, true},
		{"parent", sub, dir, false, false},
		{"missing directory", gone, gone, false, false},
		{"symlink to a subdirectory", dir, subLink, false, true},
		{"empty", "", dir, false, false},
		{"empty path", dir, "", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.same, SameDir(tt.a, tt.b))
			require.Equal(t, tt.aContainsB, DirContains(tt.a, tt.b))
		})
	}
}

// The sandbox can make git fail in a repository. That must not read as
// "not a repository", which would make the start directory the root.
func TestFindProjectRootReportsGitFailure(t *testing.T) {
	tests := []struct {
		name string
		// damage breaks the repository at proj.
		damage     func(t *testing.T, proj string)
		wantReason string
	}{
		{
			name: "config that does not parse",
			damage: func(t *testing.T, proj string) {
				require.NoError(t, os.WriteFile(filepath.Join(proj, ".git", "config"), []byte("[core\n"), 0o644))
			},
			wantReason: "git failed: bad config",
		},
		{
			name: "config that never answers",
			damage: func(t *testing.T, proj string) {
				config := filepath.Join(proj, ".git", "config")
				require.NoError(t, os.Remove(config))
				require.NoError(t, syscall.Mkfifo(config, 0o644))
				old := gitTimeout
				gitTimeout = 300 * time.Millisecond
				t.Cleanup(func() { gitTimeout = old })
			},
			wantReason: "git did not answer",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proj := filepath.Join(testBase(t), "proj")
			newRepo(t, proj)
			src := mkdir(t, proj, "src")
			tt.damage(t, proj)

			_, err := FindProjectRoot(src)
			untrusted, ok := errors.AsType[*UntrustedRootError](err)
			require.True(t, ok, "got %v", err)
			require.Equal(t, src, untrusted.Start)
			require.Contains(t, untrusted.Reason, tt.wantReason)
		})
	}
}

// Inside a git directory there is no work tree, which is not a failure.
func TestFindProjectRootInsideGitDir(t *testing.T) {
	proj := filepath.Join(testBase(t), "proj")
	newRepo(t, proj)
	gitDir := filepath.Join(proj, ".git")

	got, err := FindProjectRoot(gitDir)
	require.NoError(t, err)
	require.Equal(t, gitDir, got)
}

// Ancestors walks up from where a path really lies. The directories above
// a symlink are not the ones above its target, and may belong to another
// project.
func TestAncestors(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	a := mkdir(t, base, "a")
	sub := mkdir(t, base, "b", "sub")
	link := filepath.Join(a, "link")
	require.NoError(t, os.Symlink(sub, link))
	gone := filepath.Join(a, "gone", "deeper")

	collect := func(path string) []string {
		var got []string
		for dir := range Ancestors(path) {
			got = append(got, dir)
		}
		return got
	}
	above := func(dir string) []string {
		var want []string
		for {
			want = append(want, dir)
			if parent := filepath.Dir(dir); parent != dir {
				dir = parent
				continue
			}
			return want
		}
	}

	require.Equal(t, above(sub), collect(link), "a symlink is walked from its target only")
	require.NotContains(t, collect(link), a)
	require.Equal(t, above(gone), collect(gone), "a missing path is walked as spelled")
}

// Only git's own diagnosis that there is no work tree counts as one.
// Warnings and trace lines may come before it, and text around or inside
// it, such as a path the sandbox chose, must not pass for it.
func TestNotInWorkTree(t *testing.T) {
	const (
		noRepo   = "fatal: not a git repository (or any of the parent directories): .git"
		mount    = "fatal: not a git repository (or any parent up to mount point /mnt)\nStopping at filesystem boundary (GIT_DISCOVERY_ACROSS_FILESYSTEM not set)."
		bare     = "fatal: this operation must be run in a work tree"
		badConfg = "fatal: bad config line 1 in file .git/config"
	)
	tests := []struct {
		name   string
		stderr string
		want   bool
	}{
		{"no repository", noRepo + "\n", true},
		{"mount point", mount + "\n", true},
		{"bare repository", bare + "\n", true},
		{"after a trace line", "20:10:31.940654 git.c:502 trace: built-in: git rev-parse\n" + noRepo + "\n", true},
		{"after a warning", "warning: unable to access '/x': Permission denied\n" + mount + "\n", true},
		{"broken config", badConfg + "\n", false},
		{"diagnosis named inside another", "fatal: bad config line 1 in file x\n" + noRepo + "\n", false},
		{"diagnosis quoted in another", "fatal: cannot read 'not a git repository (or any'\n", false},
		{"trace after the diagnosis", noRepo + "\n20:10:31.942224 usage.c:87 exit elapsed:0.000167 code:128\n", false},
		{"mount point without its second line", "fatal: not a git repository (or any parent up to mount point /mnt)\n", false},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, notInWorkTree(fatalDiagnosis(tt.stderr)))
		})
	}
}

// Tracing that the developer turned on adds lines to git's stderr, before
// and after the diagnosis. A directory outside any repository is still its
// own root.
func TestFindProjectRootWithGitTracing(t *testing.T) {
	base := testBase(t)
	dir := mkdir(t, base, "plain")
	for _, env := range []string{"GIT_TRACE", "GIT_TRACE2"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, "1")
			got, err := FindProjectRoot(dir)
			require.NoError(t, err)
			require.Equal(t, dir, got)
		})
	}
}
