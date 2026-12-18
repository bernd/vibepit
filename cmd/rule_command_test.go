package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bernd/vibepit/config"
	ctr "github.com/bernd/vibepit/container"
	"github.com/stretchr/testify/require"
)

// A rule is saved to the project the session mounted. Its project path may
// be a symlink that leads to another project by now, and the rule would
// otherwise apply to one session and be saved for a different project.
func TestApplyRuleSavesToMountedProject(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	require.NoError(t, os.Mkdir(a, 0o755))
	require.NoError(t, os.Mkdir(b, 0o755))
	current := filepath.Join(base, "current")
	require.NoError(t, os.Symlink(a, current))
	project, err := ctr.ResolveProject(current)
	require.NoError(t, err)
	// The session for a runs on while the symlink moves to b.
	require.NoError(t, os.Remove(current))
	require.NoError(t, os.Symlink(b, current))

	ps := ctr.ProxySession{SessionID: "s", ProjectDir: project.Dir, Project: project}
	session := sessionInfoFromProxy(ps)
	require.Equal(t, current, session.ProjectDir, "the path as spelled is still what is shown")

	var savedTo string
	live := func(entries []string) ([]string, error) { return entries, nil }
	persist := func(path string, _ []string) error { savedTo = path; return nil }
	applied, err := applyRule(live, persist, session, []string{"example.com:443"}, true)
	require.NoError(t, err)
	require.True(t, applied)
	require.Equal(t, config.DefaultProjectPath(a), savedTo)

	// Without a recorded mount path, the live update can still succeed.
	session = &SessionInfo{ProjectDir: current}
	for _, save := range []bool{false, true} {
		liveCalls := 0
		live := func(entries []string) ([]string, error) {
			liveCalls++
			return entries, nil
		}
		savedTo = ""
		applied, err := applyRule(live, persist, session, []string{"example.com:443"}, save)
		require.True(t, applied)
		require.Equal(t, 1, liveCalls)
		require.Empty(t, savedTo)
		if save {
			require.ErrorContains(t, err, "mounted project directory")
		} else {
			require.NoError(t, err)
		}
	}
}
