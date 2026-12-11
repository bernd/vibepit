package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	embeddedproxy "github.com/bernd/vibepit/embed/proxy"
	"github.com/rs/xid"

	"github.com/bernd/vibepit/config"
	ctr "github.com/bernd/vibepit/container"
	"github.com/bernd/vibepit/cosign"
	"github.com/bernd/vibepit/proxy"
	"github.com/bernd/vibepit/tui"
	"github.com/urfave/cli/v3"
)

const (
	// imageRevision is bumped on backwards-incompatible image changes (r1, r2, ...).
	// Also update IMAGE_REVISION in .github/workflows/docker-publish.yml.
	imageRevision       = "r2"
	defaultImagePrefix  = "ghcr.io/bernd/vibepit:" + imageRevision
	localImage          = "vibepit:latest"
	homeVolumeName      = "vibepit-home"
	linuxbrewVolumeName = "vibepit-linuxbrew"
	networkNamePrefix   = "vibepit-net-"
)

const (
	allowFlag       = "allow"
	localFlag       = "local"
	memoryFlag      = "memory"
	presetFlag      = "preset"
	reconfigureFlag = "reconfigure"
)

func imageName(u *user.User) string {
	return fmt.Sprintf("%s-uid-%s-gid-%s", defaultImagePrefix, u.Uid, u.Gid)
}

// sessionInfra holds the shared resources created during session startup.
type sessionInfra struct {
	SessionID        string
	SessionDir       string
	SelfBinary       string
	UID              int
	NetworkInfo      ctr.NetworkInfo
	Merged           config.MergedConfig
	ProxyContainerID string
	MemoryLimit      int64
	MemorySource     string
}

type infraOptions struct {
	Daemon bool // enables SSH forwarding and daemon-mode proxy settings
}

// projectStart returns the path the project root lookup starts at: the first
// CLI argument, or the current working directory.
func projectStart(cmd *cli.Command) (string, error) {
	if arg := cmd.Args().First(); arg != "" {
		return arg, nil
	}
	return os.Getwd()
}

// projectLookup is the result of lookupProjectRoot.
type projectLookup struct {
	// Root is the project root.
	Root string
	// SessionID identifies the matched session after an untrusted lookup.
	// Older sandboxes may have no ID even when Untrusted is set.
	SessionID string
	// Untrusted is the *config.UntrustedRootError that SessionID stands
	// in for.
	Untrusted error
}

// lookupProjectRoot finds the project root for a command that looks for an
// existing session. A sandbox can make git's answer untrustworthy while its
// session runs, and the session must stay reachable then, so in that case
// the root is that of the nearest session from start upwards. With
// runningOnly, only sessions with a running sandbox count: a command that
// needs one must not be pointed at what a crashed session left.
func lookupProjectRoot(ctx context.Context, client *ctr.Client, start string, runningOnly bool) (projectLookup, error) {
	root, err := config.FindProjectRoot(start)
	if _, ok := errors.AsType[*config.UntrustedRootError](err); !ok {
		return projectLookup{Root: root}, err
	}
	sessions, listErr := client.SessionProjects(ctx, runningOnly)
	if listErr != nil {
		return projectLookup{}, listErr
	}
	session, found := nearestSession(start, sessions)
	if !found {
		return projectLookup{}, err
	}
	dir := session.Project.Target()
	tui.Warn("%v; using the session for %s", err, dir)
	return projectLookup{Root: dir, SessionID: session.SessionID, Untrusted: err}, nil
}

// sessionFinder finds running sessions; *ctr.Client is one.
type sessionFinder interface {
	FindRunningSession(ctx context.Context, projectDir string) (*ctr.RunningSession, error)
	FindRunningSessionByID(ctx context.Context, sessionID string) (*ctr.RunningSession, error)
}

// runningSession returns the running session for l's root, or nil if there
// is none. After an untrusted lookup it is the session the lookup found,
// and if that has stopped since, the lookup's error is returned: the root
// must not be used to start another.
func (l projectLookup) runningSession(ctx context.Context, client sessionFinder) (*ctr.RunningSession, error) {
	if l.Untrusted == nil {
		return client.FindRunningSession(ctx, l.Root)
	}
	if l.SessionID == "" {
		return nil, fmt.Errorf("cannot verify a sandbox without a session ID: %w", l.Untrusted)
	}
	session, err := client.FindRunningSessionByID(ctx, l.SessionID)
	if err != nil {
		return nil, err
	}
	if session == nil {
		return nil, fmt.Errorf("%w; the session for %s has stopped", l.Untrusted, l.Root)
	}
	return session, nil
}

// matches reports whether session is the one l found: by its ID after an
// untrusted lookup, by its project directory otherwise.
func (l projectLookup) matches(session ctr.ProxySession) bool {
	if l.SessionID != "" {
		return session.SessionID == l.SessionID
	}
	return session.Project.Matches(l.Root)
}

// refuseUntrusted marks an untrusted project root as the reason a command
// that would start a session does not.
func refuseUntrusted(err error) error {
	if _, ok := errors.AsType[*config.UntrustedRootError](err); ok {
		return fmt.Errorf("refusing to start: %w", err)
	}
	return err
}

// nearestSession returns the session in sessions that belongs to start or
// to its nearest ancestor.
func nearestSession(start string, sessions []ctr.SessionProject) (ctr.SessionProject, bool) {
	for dir := range config.Ancestors(start) {
		for _, session := range sessions {
			if session.Project.Matches(dir) {
				return session, true
			}
		}
	}
	return ctr.SessionProject{}, false
}

// containerTerm returns a TERM value suitable for the sandbox container.
func containerTerm() string {
	t := os.Getenv("TERM")
	switch t {
	case "":
		return "linux"
	case "xterm-ghostty":
		return "xterm-256color"
	default:
		return t
	}
}

// sandboxFlags returns the shared flag definitions used by both run and up commands.
func sandboxFlags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{
			Name:    localFlag,
			Aliases: []string{"L"},
			Usage:   fmt.Sprintf("Use local %q image instead of the published one", localImage),
		},
		&cli.StringSliceFlag{
			Name:    allowFlag,
			Aliases: []string{"a"},
			Usage:   "Additional domain:port to allow (e.g. api.example.com:443)",
		},
		&cli.StringSliceFlag{
			Name:    presetFlag,
			Aliases: []string{"p"},
			Usage:   "Additional presets to activate",
		},
		&cli.StringFlag{
			Name:    memoryFlag,
			Aliases: []string{"m"},
			Usage:   "Memory limit for the sandbox container (e.g. 8g, 512m)",
		},
		&cli.BoolFlag{
			Name:    reconfigureFlag,
			Aliases: []string{"r"},
			Usage:   "Re-run the network preset selector",
		},
	}
}

// warnIgnoredSandboxFlags tells the user that sandbox flags have no effect on
// a session that is already running: they only apply when the session's
// containers are created.
func warnIgnoredSandboxFlags(cmd *cli.Command) {
	if ignored := ignoredSandboxFlags(cmd); len(ignored) > 0 {
		tui.Warn("ignoring %s for the already running session; run 'vibepit down' first to apply",
			strings.Join(ignored, ", "))
	}
}

func ignoredSandboxFlags(cmd *cli.Command) []string {
	var ignored []string
	for _, f := range sandboxFlags() {
		if name := f.Names()[0]; cmd.IsSet(name) {
			ignored = append(ignored, "--"+name)
		}
	}
	return ignored
}

// reportSandboxMemory shows the memory limit the runtime actually applied to
// the sandbox container. It can differ from the requested one: some setups
// (e.g. rootless Docker on cgroup v1) discard the limit with only a warning.
func reportSandboxMemory(ctx context.Context, client *ctr.Client, containerID string, infra *sessionInfra) {
	if infra.MemoryLimit <= 0 {
		return
	}
	requested := formatMemoryLimit(infra.MemoryLimit)
	summary := client.ContainerSummary(ctx, containerID)
	switch {
	case !summary.MemoryLimitKnown:
		tui.Warn("cannot verify the sandbox memory limit of %s (%s)", requested, infra.MemorySource)
	case summary.MemoryLimit != infra.MemoryLimit:
		tui.Warn("requested a sandbox memory limit of %s (%s), but the container runtime applied %s",
			requested, infra.MemorySource, formatMemoryLimit(summary.MemoryLimit))
	default:
		tui.Status("Limiting", "sandbox memory to %s (%s)", requested, infra.MemorySource)
	}
}

// resolvedProject is the project of a run or up command.
type resolvedProject struct {
	projectLookup
	// Project retains both the original spelling and the resolved mount source.
	Project ctr.ProjectRef
}

// resolveProjectAndUser resolves the project root from the CLI arguments,
// validates it, and returns the current user and container image name.
//
// The root becomes the sandbox's read-write mount, so when git's answer
// can't be trusted no new session is started. A session that already runs
// here is still found, so that run can attach to it: that mounts nothing.
// The caller must look for it with runningSession, which returns the error
// if it has stopped in the meantime.
func resolveProjectAndUser(ctx context.Context, cmd *cli.Command, client *ctr.Client) (*resolvedProject, *userInfo, error) {
	start, err := projectStart(cmd)
	if err != nil {
		return nil, nil, err
	}
	lookup, err := lookupProjectRoot(ctx, client, start, true)
	if err != nil {
		return nil, nil, refuseUntrusted(err)
	}

	project, err := ctr.ResolveProject(lookup.Root)
	if os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("project folder %q does not exist", lookup.Root)
	} else if os.IsPermission(err) {
		return nil, nil, fmt.Errorf("can't access project folder %q: %w", lookup.Root, err)
	} else if err != nil {
		return nil, nil, fmt.Errorf("couldn't resolve project folder %q: %w", lookup.Root, err)
	}
	if fi, err := os.Stat(project.Real); err != nil {
		return nil, nil, fmt.Errorf("couldn't stat project folder %q: %w", lookup.Root, err)
	} else if !fi.IsDir() {
		// Git has no answer for a file, so its path came back as the root.
		return nil, nil, fmt.Errorf("project folder %q is not a directory", lookup.Root)
	}

	u, err := currentUserInfo()
	if err != nil {
		return nil, nil, err
	}

	if err := checkNotHome(project.Real, u.HomeDir); err != nil {
		return nil, nil, err
	}

	if cmd.Bool(localFlag) {
		u.Image = localImage
	}

	// Session discovery must use the same host directory as the bind mount.
	lookup.Root = project.Real
	return &resolvedProject{projectLookup: lookup, Project: project}, u, nil
}

// checkNotHome refuses a project root that would mount the home directory
// into the sandbox: the home directory itself, or a directory above it
// such as /home or /.
func checkNotHome(projectRoot, home string) error {
	switch {
	case config.SameDir(projectRoot, home):
		return fmt.Errorf("refusing to run in your home directory — point me to a project folder")
	case config.DirContains(projectRoot, home):
		return fmt.Errorf("refusing to run in %q: it contains your home directory — point me to a project folder", projectRoot)
	}
	return nil
}

// userInfo holds resolved user details needed for session startup.
type userInfo struct {
	Username string
	HomeDir  string
	UID      int
	Image    string
}

func currentUserInfo() (*userInfo, error) {
	u, err := user.Current()
	if err != nil {
		return nil, fmt.Errorf("cannot determine current user: %w", err)
	}
	uid, _ := strconv.Atoi(u.Uid)
	return &userInfo{
		Username: u.Username,
		HomeDir:  u.HomeDir,
		UID:      uid,
		Image:    imageName(u),
	}, nil
}

// startSessionInfra creates all session infrastructure: loads configuration,
// creates volumes, pulls images, creates the network, starts the proxy
// container, and writes session credentials.
//
// The returned cleanup functions must be called in reverse order when tearing
// down the session. The caller is responsible for deciding when to run them
// (always on exit for interactive mode, only on failure for daemon mode).
func startSessionInfra(ctx context.Context, cmd *cli.Command, client *ctr.Client, project ctr.ProjectRef, u *userInfo, opts infraOptions) (*sessionInfra, []func(), error) {
	var cleanups []func()

	// The config is read from the directory the sandbox will mount.
	projectRoot := project.Target()
	globalPath := config.DefaultGlobalPath()
	projectPath := config.DefaultProjectPath(projectRoot)

	cfg, err := config.Load(globalPath, projectPath)
	if err != nil {
		return nil, cleanups, fmt.Errorf("config: %w", err)
	}

	// Resolve the memory limit before the interactive setup runs, so a bad
	// value is rejected before the user clicks through the preset selector.
	// Setup and reconfigure only touch presets, so the result stays valid.
	memoryLimit, memorySource, err := cfg.MemoryLimit(cmd.String(memoryFlag))
	if err != nil {
		return nil, cleanups, err
	}

	if cmd.Bool(reconfigureFlag) {
		if _, err := config.RunReconfigure(projectPath, projectRoot); err != nil {
			return nil, cleanups, fmt.Errorf("reconfigure: %w", err)
		}
		cfg, err = config.Load(globalPath, projectPath)
		if err != nil {
			return nil, cleanups, fmt.Errorf("config: %w", err)
		}
	} else if _, err := os.Stat(projectPath); os.IsNotExist(err) {
		if _, err := config.RunFirstTimeSetup(projectRoot, projectPath); err != nil {
			return nil, cleanups, fmt.Errorf("setup: %w", err)
		}
		cfg, err = config.Load(globalPath, projectPath)
		if err != nil {
			return nil, cleanups, fmt.Errorf("config: %w", err)
		}
	}

	merged, err := cfg.Merge(cmd.StringSlice(allowFlag), cmd.StringSlice(presetFlag))
	if err != nil {
		return nil, cleanups, fmt.Errorf("config: %w", err)
	}

	if err := client.EnsureVolume(ctx, homeVolumeName, u.UID, u.Username); err != nil {
		return nil, cleanups, fmt.Errorf("home volume: %w", err)
	}
	if err := client.EnsureVolume(ctx, linuxbrewVolumeName, u.UID, u.Username); err != nil {
		return nil, cleanups, fmt.Errorf("linuxbrew volume: %w", err)
	}

	selfBinary, err := os.Executable()
	if err != nil {
		return nil, cleanups, fmt.Errorf("cannot find own binary: %w", err)
	}
	selfBinary, _ = filepath.EvalSymlinks(selfBinary)

	if runtime.GOOS == "darwin" {
		proxyBinary, err := embeddedproxy.CachedProxyBinary()
		if err != nil {
			return nil, cleanups, fmt.Errorf("macOS support: %w", err)
		}
		selfBinary = proxyBinary
	}

	if _, err := client.EnsureImage(ctx, u.Image); err != nil {
		return nil, cleanups, fmt.Errorf("image: %w", err)
	}
	if !cmd.Bool(localFlag) {
		digestRef, err := client.ImageRepoDigest(ctx, u.Image)
		if err != nil {
			return nil, cleanups, fmt.Errorf("resolve image digest: %w", err)
		}
		tui.Status("Verifying", "image signature: %s", u.Image)
		if err := cosign.VerifyImage(ctx, digestRef); err != nil {
			return nil, cleanups, fmt.Errorf("sandbox image verification: %w", err)
		}
	}
	if _, err := client.EnsureImage(ctx, ctr.ProxyImage); err != nil {
		return nil, cleanups, fmt.Errorf("proxy image: %w", err)
	}
	proxyDigestRef, err := client.ImageRepoDigest(ctx, ctr.ProxyImage)
	if err != nil {
		return nil, cleanups, fmt.Errorf("resolve proxy image digest: %w", err)
	}
	tui.Status("Verifying", "image signature: %s", ctr.ProxyImage)
	if err := cosign.VerifyProxyImage(ctx, proxyDigestRef); err != nil {
		return nil, cleanups, fmt.Errorf("proxy image verification: %w", err)
	}

	sessionID := xid.New().String()
	networkName := networkNamePrefix + sessionID

	tui.Status("Creating", "network %s", networkName)
	netInfo, err := client.CreateNetwork(ctx, networkName)
	if err != nil {
		return nil, cleanups, fmt.Errorf("network: %w", err)
	}
	cleanups = append(cleanups, func() {
		tui.Status("Removing", "network %s", networkName)
		if err := client.RemoveNetwork(ctx, netInfo.ID); err != nil {
			tui.Error("%v", err)
		}
	})

	merged.ProxyIP = netInfo.ProxyIP
	merged.HostGateway = "host-gateway"

	proxyPort, err := config.RandomProxyPort(merged.AllowHostPorts)
	if err != nil {
		return nil, cleanups, fmt.Errorf("proxy port: %w", err)
	}
	controlAPIPort, err := config.RandomProxyPort(append(merged.AllowHostPorts, proxyPort))
	if err != nil {
		return nil, cleanups, fmt.Errorf("control API port: %w", err)
	}
	merged.ProxyPort = proxyPort
	merged.ControlAPIPort = controlAPIPort

	if opts.Daemon {
		merged.SSHForwardAddr = fmt.Sprintf("%s:2222", netInfo.SandboxIP)
	}

	proxyConfig, err := json.Marshal(merged)
	if err != nil {
		return nil, cleanups, fmt.Errorf("marshal proxy config: %w", err)
	}
	tmpFile, err := os.CreateTemp("", "vibepit-proxy-*.json")
	if err != nil {
		return nil, cleanups, err
	}
	if _, err := tmpFile.Write(proxyConfig); err != nil {
		tmpFile.Close()           //nolint:errcheck
		os.Remove(tmpFile.Name()) //nolint:errcheck
		return nil, cleanups, fmt.Errorf("write proxy config: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpFile.Name()) //nolint:errcheck
		return nil, cleanups, fmt.Errorf("close proxy config: %w", err)
	}
	cleanups = append(cleanups, func() {
		os.Remove(tmpFile.Name()) //nolint:errcheck
	})

	creds, err := proxy.GenerateMTLSCredentials(30 * 24 * time.Hour)
	if err != nil {
		return nil, cleanups, fmt.Errorf("generating mTLS credentials: %w", err)
	}

	sessDir, err := WriteSessionCredentials(sessionID, creds)
	if err != nil {
		return nil, cleanups, fmt.Errorf("session credentials: %w", err)
	}
	cleanups = append(cleanups, func() {
		CleanupSessionCredentials(sessionID) //nolint:errcheck
	})

	proxyCfg := ctr.ProxyContainerConfig{
		BinaryPath:     selfBinary,
		ConfigPath:     tmpFile.Name(),
		NetworkID:      netInfo.ID,
		ProxyIP:        netInfo.ProxyIP,
		ControlAPIPort: controlAPIPort,
		Name:           "vibepit-proxy-" + sessionID,
		SessionID:      sessionID,
		TLSKeyPEM:      string(creds.ServerKeyPEM()),
		TLSCertPEM:     string(creds.ServerCertPEM()),
		CACertPEM:      string(creds.CACertPEM()),
		Project:        project,
		ExtraHosts:     merged.ExtraHosts,
	}
	if opts.Daemon {
		proxyCfg.NoRestart = true
		proxyCfg.SSHPort = 2222
	}

	tui.Status("Starting", "proxy container")
	proxyContainerID, _, err := client.StartProxyContainer(ctx, proxyCfg)
	if err != nil {
		return nil, cleanups, fmt.Errorf("proxy container: %w", err)
	}
	cleanups = append(cleanups, func() {
		tui.Status("Stopping", "proxy container")
		client.StopAndRemove(ctx, proxyContainerID) //nolint:errcheck
	})

	return &sessionInfra{
		SessionID:        sessionID,
		SessionDir:       sessDir,
		SelfBinary:       selfBinary,
		UID:              u.UID,
		NetworkInfo:      netInfo,
		Merged:           merged,
		ProxyContainerID: proxyContainerID,
		MemoryLimit:      memoryLimit,
		MemorySource:     memorySource,
	}, cleanups, nil
}

// baseSandboxConfig returns a SandboxContainerConfig with the fields common
// to both interactive and daemon modes. Callers set daemon-specific fields
// on the returned value before passing it to CreateSandboxContainer.
func (infra *sessionInfra) baseSandboxConfig(project ctr.ProjectRef, u *userInfo) ctr.SandboxContainerConfig {
	return ctr.SandboxContainerConfig{
		Image:               u.Image,
		Project:             project,
		WorkDir:             project.Dir,
		RuntimeDir:          infra.SessionDir,
		HomeVolumeName:      homeVolumeName,
		LinuxbrewVolumeName: linuxbrewVolumeName,
		NetworkID:           infra.NetworkInfo.ID,
		ProxyIP:             infra.NetworkInfo.ProxyIP,
		ProxyPort:           infra.Merged.ProxyPort,
		Name:                "vibepit-sandbox-" + infra.SessionID,
		Term:                containerTerm(),
		ColorTerm:           os.Getenv("COLORTERM"),
		UID:                 infra.UID,
		User:                u.Username,
		SessionID:           infra.SessionID,
		Memory:              infra.MemoryLimit,
	}
}

// runCleanups executes cleanup functions in reverse order.
func runCleanups(cleanups []func()) {
	for _, cleanup := range slices.Backward(cleanups) {
		cleanup()
	}
}
