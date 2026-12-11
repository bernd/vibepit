package cmd

import (
	"cmp"
	"context"
	"fmt"
	"os"

	ctr "github.com/bernd/vibepit/container"
	"github.com/bernd/vibepit/tui"
	"github.com/urfave/cli/v3"
)

func DownCommand() *cli.Command {
	return &cli.Command{
		Name:   "down",
		Usage:  "Stop and remove sandbox and proxy containers",
		Action: DownAction,
	}
}

func DownAction(ctx context.Context, cmd *cli.Command) error {
	client, err := ctr.NewClient(ctr.WithDebug(cmd.Root().Bool(debugFlag)))
	if err != nil {
		return err
	}
	defer client.Close() //nolint:errcheck

	sessionID, containers, err := downSession(ctx, client, cmd)
	if err != nil {
		return err
	}

	var containersFailed bool
	for _, c := range containers {
		role := cmp.Or(c.Role, c.ID[:12])
		name := cmp.Or(c.Name, "unknown-name")
		tui.Status("Stopping", "%s container %s", role, name)
		if err := client.StopAndRemove(ctx, c.ID); err != nil {
			tui.Error("stop %s %s: %v", role, name, err)
			containersFailed = true
		}
	}

	networkName := networkNamePrefix + sessionID
	if err := client.RemoveNetwork(ctx, networkName); err != nil {
		tui.Error("remove network %s: %v", networkName, err)
	}

	if containersFailed {
		// Preserve credentials so the user can retry vibepit down or
		// manually clean up the remaining containers.
		return fmt.Errorf("some containers could not be removed — credentials preserved for retry")
	}

	if err := CleanupSessionCredentials(sessionID); err != nil {
		tui.Error("cleanup credentials: %v", err)
	}

	tui.Status("Stopped", "session %s", sessionID)
	return nil
}

// downSession finds the session that the argument, or without one the
// current directory, names, and its containers. The argument is a project
// path or a session ID: a session whose project directory was removed can't
// be found by path.
func downSession(ctx context.Context, client *ctr.Client, cmd *cli.Command) (string, []ctr.SessionContainer, error) {
	if arg := cmd.Args().First(); arg != "" {
		if containers, err := client.SessionContainers(ctx, arg); err == nil && len(containers) > 0 {
			return arg, containers, nil
		}
	}
	start, err := projectStart(cmd)
	if err != nil {
		return "", nil, err
	}
	lookup, err := lookupProjectRoot(ctx, client, start, false)
	if err != nil {
		return "", nil, err
	}
	projectRoot := lookup.Root

	// After an untrusted lookup, the session it found is the one to stop.
	// Otherwise a running sandbox comes first: leftovers of an earlier
	// session for the same directory must not be picked over the live one.
	// Failing that any container counts: after a crash the proxy may be
	// all that is left.
	sessionID := lookup.SessionID
	if sessionID == "" {
		running, err := client.FindRunningSession(ctx, projectRoot)
		if err != nil {
			return "", nil, err
		}
		if running != nil {
			sessionID = running.SessionID
		} else if sessionID, err = client.FindAnySessionContainer(ctx, projectRoot); err != nil {
			return "", nil, err
		}
	}
	if sessionID == "" {
		// Only an argument can name a missing directory, and it may
		// have been meant as a session ID.
		if _, statErr := os.Stat(projectRoot); os.IsNotExist(statErr) {
			return "", nil, fmt.Errorf("no session with ID %q, and no running session for %s, which does not exist — "+
				"'vibepit status' shows the session IDs", cmd.Args().First(), projectRoot)
		}
		return "", nil, fmt.Errorf("no running session found for %s", projectRoot)
	}
	containers, err := client.SessionContainers(ctx, sessionID)
	if err != nil {
		return "", nil, fmt.Errorf("find session containers: %w", err)
	}
	return sessionID, containers, nil
}
