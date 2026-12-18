package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bernd/vibepit/config"
	ctr "github.com/bernd/vibepit/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

func TestSandboxFlags_Memory(t *testing.T) {
	for _, c := range []*cli.Command{RunCommand(), UpCommand()} {
		t.Run(c.Name, func(t *testing.T) {
			var found cli.Flag
			for _, f := range c.Flags {
				if f.Names()[0] == memoryFlag {
					found = f
				}
			}
			require.NotNil(t, found, "memory flag not registered")
			assert.Contains(t, found.Names(), "m")
		})
	}
}

func TestBaseSandboxConfig_PropagatesMemoryLimit(t *testing.T) {
	infra := &sessionInfra{
		SessionID:   "abc",
		NetworkInfo: ctr.NetworkInfo{ID: "net"},
		MemoryLimit: 8 << 30,
	}

	cfg := infra.baseSandboxConfig(ctr.ProjectRef{Dir: "/proj"}, &userInfo{Username: "code"})

	assert.Equal(t, int64(8<<30), cfg.Memory)
}

func TestIgnoredSandboxFlags(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{name: "no flags", args: nil, want: nil},
		{name: "memory only", args: []string{"-m", "8g"}, want: []string{"--memory"}},
		{
			name: "several flags in definition order",
			args: []string{"-p", "pkg-go", "-a", "example.com:443", "-L", "-r", "--memory", "8g"},
			want: []string{"--local", "--allow", "--preset", "--memory", "--reconfigure"},
		},
	}
	for _, tt := range tests {
		for _, c := range []*cli.Command{RunCommand(), UpCommand()} {
			t.Run(tt.name+"/"+c.Name, func(t *testing.T) {
				var got []string
				c.Action = func(_ context.Context, cmd *cli.Command) error {
					got = ignoredSandboxFlags(cmd)
					return nil
				}
				require.NoError(t, c.Run(context.Background(), append([]string{c.Name}, tt.args...)))
				assert.Equal(t, tt.want, got)
			})
		}
	}
}

// The project root would be mounted read-write, so it must be neither the
// home directory nor a directory above it, however either path is spelled.
func TestCheckNotHome(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(base, "users", "me")
	proj := filepath.Join(home, "proj")
	require.NoError(t, os.MkdirAll(proj, 0o755))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(home, link))
	// As where /home is a symlink to /var/home.
	usersLink := filepath.Join(base, "userslink")
	require.NoError(t, os.Symlink(filepath.Join(base, "users"), usersLink))
	// An unset home directory must not stand for the working directory.
	t.Chdir(proj)

	tests := []struct {
		name        string
		projectRoot string
		home        string
		wantErr     string
	}{
		{"home", home, home, "in your home directory"},
		{"home through a symlink", home, link, "in your home directory"},
		{"symlink to home as the root", link, home, "in your home directory"},
		{"parent of home", filepath.Join(base, "users"), home, "contains your home directory"},
		{"parent of home below a symlink", filepath.Join(base, "users"), filepath.Join(usersLink, "me"), "contains your home directory"},
		{"parent of a symlink to home", filepath.Join(base, "users"), link, "contains your home directory"},
		{"filesystem root", "/", home, "contains your home directory"},
		{"project below home", proj, home, ""},
		{"project elsewhere", t.TempDir(), home, ""},
		{"unset home", proj, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkNotHome(tt.projectRoot, tt.home)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// When git's answer for a directory can't be trusted, the session to act
// on is the one for the nearest directory above that has one.
func TestNearestSession(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	proj := filepath.Join(base, "proj")
	deep := filepath.Join(proj, "sub", "deep")
	require.NoError(t, os.MkdirAll(deep, 0o755))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(proj, link))
	sub := filepath.Join(proj, "sub")
	deepLink := filepath.Join(base, "deeplink")
	require.NoError(t, os.Symlink(deep, deepLink))
	// A symlink in one project that leads into another.
	other := filepath.Join(base, "other")
	require.NoError(t, os.Mkdir(other, 0o755))
	crossLink := filepath.Join(other, "link")
	require.NoError(t, os.Symlink(sub, crossLink))

	tests := []struct {
		name     string
		start    string
		sessions []string
		want     string
	}{
		{"session for the directory itself", proj, []string{proj}, proj},
		{"session for an ancestor", deep, []string{proj}, proj},
		{"nearest of two", deep, []string{proj, sub}, sub},
		{"label spelled through a symlink", deep, []string{link}, link},
		{"start is a symlink into the project", deepLink, []string{proj}, proj},
		{"session above a symlink's target, not above the symlink", deepLink, []string{base, sub}, sub},
		{"not the project holding a symlink into another", crossLink, []string{other}, ""},
		{"session below the start", proj, []string{sub}, ""},
		{"no sessions", deep, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sessions []ctr.SessionProject
			for _, dir := range tt.sessions {
				sessions = append(sessions, ctr.SessionProject{SessionID: "id-" + dir, Project: ctr.ProjectRef{Dir: dir}})
			}
			got, ok := nearestSession(tt.start, sessions)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, got.Project.Dir)
			if ok {
				assert.Equal(t, "id-"+tt.want, got.SessionID)
			}
		})
	}
}

type fakeSessionFinder struct {
	byDir, byID map[string]*ctr.RunningSession
}

func (f fakeSessionFinder) FindRunningSession(_ context.Context, dir string) (*ctr.RunningSession, error) {
	return f.byDir[dir], nil
}

func (f fakeSessionFinder) FindRunningSessionByID(_ context.Context, id string) (*ctr.RunningSession, error) {
	return f.byID[id], nil
}

// A root that stands in for an untrusted one is good for reaching the
// session it came from and nothing else. If that session stops, the
// original error comes back, and run and up refuse to start in the root.
func TestProjectLookupRunningSession(t *testing.T) {
	untrusted := &config.UntrustedRootError{Start: "/proj/src", Reason: "git failed"}
	matched := &ctr.RunningSession{SessionID: "matched", ProjectDir: "/proj"}
	other := &ctr.RunningSession{SessionID: "other", ProjectDir: "/proj"}

	tests := []struct {
		name          string
		lookup        projectLookup
		finder        fakeSessionFinder
		want          *ctr.RunningSession
		wantUntrusted bool
	}{
		{
			name:   "trusted root, running session",
			lookup: projectLookup{Root: "/proj"},
			finder: fakeSessionFinder{byDir: map[string]*ctr.RunningSession{"/proj": other}},
			want:   other,
		},
		{
			name:   "trusted root, no session",
			lookup: projectLookup{Root: "/proj"},
		},
		{
			name:   "untrusted root, its session still runs",
			lookup: projectLookup{Root: "/proj", SessionID: "matched", Untrusted: untrusted},
			finder: fakeSessionFinder{
				byDir: map[string]*ctr.RunningSession{"/proj": other},
				byID:  map[string]*ctr.RunningSession{"matched": matched},
			},
			want: matched,
		},
		{
			name:          "untrusted root, legacy session without an ID",
			lookup:        projectLookup{Root: "/proj", Untrusted: untrusted},
			finder:        fakeSessionFinder{byDir: map[string]*ctr.RunningSession{"/proj": other}},
			wantUntrusted: true,
		},
		{
			name:          "untrusted root, its session stopped",
			lookup:        projectLookup{Root: "/proj", SessionID: "matched", Untrusted: untrusted},
			finder:        fakeSessionFinder{byDir: map[string]*ctr.RunningSession{"/proj": other}},
			wantUntrusted: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.lookup.runningSession(context.Background(), tt.finder)
			assert.Equal(t, tt.want, got)
			if !tt.wantUntrusted {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, untrusted)
			require.ErrorContains(t, refuseUntrusted(err), "refusing to start")
		})
	}
}

// Move the project link at the first daemon lookup, after up has captured
// its mount source. Both the running and orphan checks must still use it.
func TestUpUsesMountedProjectForSessionChecks(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	first, second := filepath.Join(base, "a"), filepath.Join(base, "b")
	link, next := filepath.Join(base, "current"), filepath.Join(base, "next")
	require.NoError(t, os.Mkdir(first, 0700))
	require.NoError(t, os.Mkdir(second, 0700))
	require.NoError(t, os.Symlink(first, link))
	require.NoError(t, os.Symlink(second, next))
	t.Setenv("GIT_CEILING_DIRECTORIES", base)

	const item = `{"Labels":{"vibepit.session-id":%q,"vibepit.project.dir":%q,"vibepit.project.dir.real":%q}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.48")
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("all") == "1" {
				fmt.Fprintf(w, "["+item+","+item+"]", "second-session", second, second, "first-orphan", first, first)
				return
			}
			if err := os.Rename(next, link); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			fmt.Fprintf(w, "["+item+"]", "second-session", second, second)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")

	err = UpCommand().Run(t.Context(), []string{"up", link})
	require.ErrorContains(t, err, "previous session (first-orphan)")
}
