package cmd

import (
	"context"
	"fmt"
	"strconv"

	ctr "github.com/bernd/vibepit/container"
	"github.com/bernd/vibepit/tui"
	"github.com/urfave/cli/v3"
)

func RunCommand() *cli.Command {
	return &cli.Command{
		Name:   "run",
		Usage:  "Start the sandbox",
		Flags:  append(sandboxFlags(), promptCLIFlag()),
		Action: RunAction,
	}
}

func RunAction(ctx context.Context, cmd *cli.Command) error {
	tui.PrintHeader()

	client, err := ctr.NewClient(ctr.WithDebug(cmd.Bool(debugFlag)))
	if err != nil {
		return err
	}
	defer client.Close()

	projectRoot, u, err := resolveProjectAndUser(ctx, cmd, client)
	if err != nil {
		return err
	}

	existing, err := client.FindRunningSession(ctx, projectRoot)
	if err != nil {
		return err
	}
	if existing != nil {
		warnIgnoredSandboxFlags(cmd)
		prompter, err := startBlockPrompter(ctx, cmd, func() (*SessionInfo, error) {
			return sessionInfoForRunning(ctx, client, existing.SessionID, existing.ProjectDir)
		})
		if err != nil {
			return err
		}
		defer prompter.stop()
		tui.Status("Attaching", "to running session in %s", existing.ProjectDir)
		err = client.ExecSession(ctx, existing.ContainerID, prompter.hooks)
		prompter.stop()
		prompter.report()
		return err
	}

	infra, cleanups, err := startSessionInfra(ctx, cmd, client, projectRoot, u, infraOptions{})
	defer runCleanups(cleanups)
	if err != nil {
		return err
	}

	tui.Status("Creating", "sandbox container in %s", projectRoot)
	sandboxContainer, err := client.CreateSandboxContainer(ctx, infra.baseSandboxConfig(projectRoot, u))
	if err != nil {
		return fmt.Errorf("sandbox container: %w", err)
	}
	defer func() {
		tui.Status("Stopping", "sandbox container")
		client.StopAndRemove(ctx, sandboxContainer)
	}()
	reportSandboxMemory(ctx, client, sandboxContainer, infra)

	prompter, err := startBlockPrompter(ctx, cmd, func() (*SessionInfo, error) {
		return &SessionInfo{
			ControlPort: strconv.Itoa(infra.Merged.ControlAPIPort),
			SessionID:   infra.SessionID,
			ProjectDir:  projectRoot,
		}, nil
	})
	if err != nil {
		return err
	}
	defer prompter.stop()

	tui.Status("Starting", "sandbox container")
	tui.Status("Attaching", "shell session")
	fmt.Println()
	err = client.AttachAndStartSession(ctx, sandboxContainer, prompter.hooks)
	prompter.stop()
	prompter.report()
	return err
}
