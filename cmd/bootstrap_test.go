package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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

	cfg := infra.baseSandboxConfig("/proj", &userInfo{Username: "code"})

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
func TestNearestSessionDir(t *testing.T) {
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
		{"session below the start", proj, []string{sub}, ""},
		{"no sessions", deep, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var projects []ctr.ProjectRef
			for _, dir := range tt.sessions {
				projects = append(projects, ctr.ProjectRef{Dir: dir})
			}
			got, ok := nearestSessionDir(tt.start, projects)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, got)
		})
	}
}
