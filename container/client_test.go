package container

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/network"
	dockerclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSummarizeContainer(t *testing.T) {
	started := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		info container.InspectResponse
		want ContainerSummary
	}{
		{
			name: "running with memory limit",
			info: container.InspectResponse{
				State:      &container.State{Status: "running", StartedAt: started.Format(time.RFC3339Nano)},
				HostConfig: &container.HostConfig{Resources: container.Resources{Memory: 8 << 30}},
			},
			want: ContainerSummary{Status: "running", StartedAt: started, MemoryLimit: 8 << 30, MemoryLimitKnown: true},
		},
		{
			name: "no limit is known and zero",
			info: container.InspectResponse{
				State:      &container.State{Status: "running"},
				HostConfig: &container.HostConfig{},
			},
			want: ContainerSummary{Status: "running", MemoryLimitKnown: true},
		},
		{
			name: "missing host config leaves limit unknown",
			info: container.InspectResponse{
				State: &container.State{Status: "exited", ExitCode: 1},
			},
			want: ContainerSummary{Status: "exited (exit 1)"},
		},
		{
			name: "missing state is unknown",
			info: container.InspectResponse{},
			want: ContainerSummary{Status: "unknown"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, summarizeContainer(tt.info))
		})
	}
}

func TestRandomSubnet(t *testing.T) {
	subnet, gateway, err := randomSubnet()
	require.NoError(t, err)
	assert.Equal(t, 24, subnet.Bits())
	assert.True(t, subnet.Contains(gateway), "gateway %s in %s", gateway, subnet)
	assert.Equal(t, byte(10), gateway.As4()[0])
	assert.Equal(t, byte(1), gateway.As4()[3])
	assert.Equal(t, subnet.Addr().Next(), gateway)
}

func TestPublishedPort(t *testing.T) {
	ssh := sshContainerPort
	assert.Equal(t, SSHContainerPort, ssh.String())
	info := container.InspectResponse{NetworkSettings: &container.NetworkSettings{
		Ports: network.PortMap{
			ssh: {{HostIP: loopback, HostPort: "49153"}},
		},
	}}
	tests := []struct {
		name    string
		info    container.InspectResponse
		port    string
		want    int
		wantErr bool
	}{
		{name: "published", info: info, port: "2222/tcp", want: 49153},
		{name: "not published", info: info, port: "8080/tcp", wantErr: true},
		{name: "invalid port", info: info, port: "nope", wantErr: true},
		{name: "no network settings", info: container.InspectResponse{}, port: "2222/tcp", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := publishedPort(tt.info, tt.port)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDisplayPullProgress(t *testing.T) {
	streamErr := errors.New("connection reset")
	tests := []struct {
		name    string
		msgs    []jsonstream.Message
		err     error
		wantErr string
	}{
		{
			name: "progress then done",
			msgs: []jsonstream.Message{
				{ID: "layer1", Progress: &jsonstream.Progress{Current: 1, Total: 2}},
				{ID: "layer1", Progress: &jsonstream.Progress{Current: 2, Total: 2}},
				{Status: "Status: Downloaded newer image"},
			},
		},
		{
			name: "error message in stream",
			msgs: []jsonstream.Message{
				{ID: "layer1", Progress: &jsonstream.Progress{Current: 1, Total: 2}},
				{Error: &jsonstream.Error{Message: "manifest unknown"}},
			},
			wantErr: "manifest unknown",
		},
		{
			name:    "stream error",
			msgs:    []jsonstream.Message{{Status: "Pulling fs layer"}},
			err:     streamErr,
			wantErr: "connection reset",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var seq iter.Seq2[jsonstream.Message, error] = func(yield func(jsonstream.Message, error) bool) {
				for _, m := range tt.msgs {
					if !yield(m, nil) {
						return
					}
				}
				if tt.err != nil {
					yield(jsonstream.Message{}, tt.err)
				}
			}
			err := displayPullProgress(seq)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestStartProxyContainerRejectsInvalidPort(t *testing.T) {
	// Validation runs before any API call, so no daemon is needed.
	tests := []struct {
		name string
		port int
	}{
		{name: "zero", port: 0},
		{name: "negative", port: -1},
		{name: "above range", port: 70000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := (&Client{}).StartProxyContainer(context.Background(), ProxyContainerConfig{
				ControlAPIPort: tt.port,
				ProxyIP:        "10.0.0.2",
			})
			assert.ErrorContains(t, err, "invalid control API port")
		})
	}
}

func TestCreateSandboxContainerRejectsBadIPWithoutSideEffects(t *testing.T) {
	tests := []struct {
		name      string
		proxyIP   string
		sandboxIP string
		wantErr   string
	}{
		{name: "bad proxy IP", proxyIP: "not-an-ip", wantErr: "parse proxy IP"},
		{name: "bad sandbox IP", proxyIP: "10.0.0.2", sandboxIP: "10.0.0.300", wantErr: "parse sandbox IP"},
		{name: "IPv6 proxy IP", proxyIP: "fd00::2", wantErr: "parse proxy IP"},
		{name: "IPv4-mapped sandbox IP", proxyIP: "10.0.0.2", sandboxIP: "::ffff:10.0.0.3", wantErr: "parse sandbox IP"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			projectDir, runtimeDir := t.TempDir(), t.TempDir()
			_, err := (&Client{}).CreateSandboxContainer(context.Background(), SandboxContainerConfig{
				Project:    ProjectRef{Dir: projectDir},
				RuntimeDir: runtimeDir,
				ProxyIP:    tt.proxyIP,
				SandboxIP:  tt.sandboxIP,
			})
			assert.ErrorContains(t, err, tt.wantErr)
			for _, dir := range []string{projectDir, runtimeDir} {
				entries, err := os.ReadDir(dir)
				require.NoError(t, err)
				assert.Empty(t, entries, "no files created in %s", dir)
			}
		})
	}
}

func TestParseIPv4(t *testing.T) {
	tests := []struct {
		in      string
		wantErr bool
	}{
		{in: "10.1.2.3"},
		{in: "fd00::1", wantErr: true},
		{in: "::ffff:10.1.2.3", wantErr: true},
		{in: "", wantErr: true},
		{in: "10.1.2", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := parseIPv4(tt.in)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.in, got.String())
		})
	}
}

// fakeDaemon serves the Docker API from handler and returns a client for it.
func fakeDaemon(t *testing.T, handler http.HandlerFunc) *dockerclient.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	cli, err := dockerclient.New(dockerclient.WithHost("tcp://" + strings.TrimPrefix(srv.URL, "http://")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func TestStartProxyContainerRemovesContainerOnFailure(t *testing.T) {
	tests := []struct {
		name     string
		failPath string
		wantErr  string
	}{
		{name: "network connect fails", failPath: "/networks/net1/connect", wantErr: "connect proxy to session network"},
		{name: "start fails", failPath: "/containers/proxy1/start", wantErr: "start proxy container"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var removed []string
			cli := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, tt.failPath):
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"message":"boom"}`))
				case strings.HasSuffix(r.URL.Path, "/containers/create"):
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"Id":"proxy1"}`))
				case r.Method == http.MethodDelete:
					mu.Lock()
					removed = append(removed, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			})
			_, _, err := (&Client{docker: cli}).StartProxyContainer(context.Background(), ProxyContainerConfig{
				ControlAPIPort: 54321,
				ProxyIP:        "10.0.0.2",
				NetworkID:      "net1",
			})
			assert.ErrorContains(t, err, tt.wantErr)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, []string{"proxy1"}, removed)
		})
	}
}

// fakePing serves /_ping with the given API version and status.
func fakePing(t *testing.T, apiVersion string, status int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if apiVersion != "" {
			w.Header().Set("Api-Version", apiVersion)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return "tcp://" + strings.TrimPrefix(srv.URL, "http://")
}

func TestPingedClient(t *testing.T) {
	tests := []struct {
		name       string
		apiVersion string
		status     int
		wantErr    string
	}{
		{name: "supported daemon", apiVersion: "1.44", status: http.StatusOK},
		{name: "too old daemon", apiVersion: "1.30", status: http.StatusOK, wantErr: "not supported"},
		{name: "daemon error", status: http.StatusInternalServerError, wantErr: "tcp://"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli, err := pingedClient(false, dockerclient.WithHost(fakePing(t, tt.apiVersion, tt.status)))
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				assert.Nil(t, cli)
				return
			}
			require.NoError(t, err)
			_ = cli.Close()
		})
	}
}

func TestFindSocketSkipsUnusableDaemons(t *testing.T) {
	old := fakePing(t, "1.30", http.StatusOK)
	broken := fakePing(t, "", http.StatusInternalServerError)
	good := fakePing(t, "1.44", http.StatusOK)

	cli, err := findSocket(false, old, broken, good)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	assert.Equal(t, good, cli.DaemonHost())

	_, err = findSocket(false, old, broken)
	assert.ErrorContains(t, err, old+": ", "reports why each socket failed")
	assert.ErrorContains(t, err, "not supported")
	assert.ErrorContains(t, err, broken+": ")
}

func TestNewClientDoesNotFallBackFromDockerHost(t *testing.T) {
	host := fakePing(t, "", http.StatusInternalServerError)
	t.Setenv("DOCKER_HOST", host)
	_, err := NewClient()
	assert.ErrorContains(t, err, "DOCKER_HOST="+host)
}

func TestControlPortOf(t *testing.T) {
	labels := map[string]string{LabelControlPort: "54321"}
	tests := []struct {
		name  string
		ports []container.PortSummary
		want  string
	}{
		{
			name: "published",
			ports: []container.PortSummary{
				{PrivatePort: 2222, PublicPort: 40000, Type: "tcp"},
				{PrivatePort: 54321, PublicPort: 49153, Type: "tcp"},
			},
			want: "49153",
		},
		{name: "not published", ports: []container.PortSummary{{PrivatePort: 54321, Type: "tcp"}}, want: "54321"},
		{name: "udp ignored", ports: []container.PortSummary{{PrivatePort: 54321, PublicPort: 49153, Type: "udp"}}, want: "54321"},
		{name: "no ports", want: "54321"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, controlPortOf(container.Summary{Labels: labels, Ports: tt.ports}))
		})
	}
}

// A session is found for its project directory however the path is spelled,
// but a label spelled exactly like it wins over an earlier one that only
// names the same directory.
func TestFindByProjectDir(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	proj := filepath.Join(base, "proj")
	require.NoError(t, os.Mkdir(proj, 0o755))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(proj, link))
	gone := filepath.Join(base, "gone")

	tests := []struct {
		name       string
		labels     []string
		projectDir string
		want       string
	}{
		{"same spelling", []string{gone, proj}, proj, proj},
		{"through a symlink", []string{gone, link}, proj, link},
		{"exact label wins over an earlier symlink", []string{link, proj}, proj, proj},
		{"directory that is gone", []string{proj, gone}, gone, gone},
		{"no match", []string{gone}, proj, ""},
		{"no containers", nil, proj, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var containers []container.Summary
			for _, label := range tt.labels {
				containers = append(containers, container.Summary{Labels: map[string]string{LabelProjectDir: label}})
			}
			got, ok := findByProjectDir(containers, tt.projectDir)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, got.Labels[LabelProjectDir])
		})
	}
}

// A session mounts what its project directory was when it started. A
// symlink that was pointed elsewhere since must not hand the session to
// the directory it leads to now.
func TestProjectRefMatches(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	v1 := filepath.Join(base, "v1")
	v2 := filepath.Join(base, "v2")
	require.NoError(t, os.Mkdir(v1, 0o755))
	require.NoError(t, os.Mkdir(v2, 0o755))
	current := filepath.Join(base, "current")
	require.NoError(t, os.Symlink(v1, current))

	resolved, err := ResolveProject(current)
	require.NoError(t, err)
	started := projectRefOf(projectLabels(resolved))
	require.Equal(t, ProjectRef{Dir: current, Real: v1}, started)
	// The symlink moves on while the session keeps v1 mounted.
	require.NoError(t, os.Remove(current))
	require.NoError(t, os.Symlink(v2, current))
	gone := filepath.Join(base, "gone")

	tests := []struct {
		name string
		ref  ProjectRef
		dir  string
		want bool
	}{
		{"directory it mounted", started, v1, true},
		{"directory the symlink leads to now", started, v2, false},
		{"the symlink itself, now leading elsewhere", started, current, false},
		{"session without a recorded real path follows the symlink", ProjectRef{Dir: current}, v2, true},
		{"directory that is gone, spelled alike", ProjectRef{Dir: gone, Real: gone}, gone, true},
		{"empty directory", started, "", false},
		{"no labels", ProjectRef{}, v1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.ref.Matches(tt.dir))
		})
	}
}

// A project directory that timed out once is not asked again.
func TestSameDirBoundedSkipsUnresponsive(t *testing.T) {
	dir := t.TempDir()
	require.True(t, sameDirBounded(dir, dir))
	unresponsive.Store(dir, struct{}{})
	t.Cleanup(func() { unresponsive.Delete(dir) })
	require.False(t, sameDirBounded(dir, dir))
}

// stdFrame encodes p as one stdcopy frame for stream (1 stdout, 2 stderr).
func stdFrame(stream byte, p string) []byte {
	header := make([]byte, 8)
	header[0] = stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(p)))
	return append(header, p...)
}

func TestContainerLogs(t *testing.T) {
	framed := append(stdFrame(1, "out line\n"), stdFrame(2, "err line\n")...)
	tests := []struct {
		name string
		body []byte
		want string
	}{
		{name: "framed logs are demultiplexed", body: framed, want: "out line\nerr line\n"},
		{name: "TTY logs are raw", body: []byte("raw\r\n"), want: "raw\r\n"},
		{name: "truncated last frame keeps arrived payload", body: framed[:len(framed)-3], want: "out line\nerr li"},
		{name: "daemon error frame is kept", body: append(stdFrame(1, "out\n"), stdFrame(3, "boom")...), want: "out\nboom"},
		{name: "unrecognised header keeps rest raw", body: append(stdFrame(1, "out\n"), "junk"...), want: "out\njunk"},
		{name: "empty", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/containers/c1/logs") {
					http.NotFound(w, r)
					return
				}
				assert.Equal(t, "20", r.URL.Query().Get("tail"))
				_, _ = w.Write(tt.body)
			})
			got, err := (&Client{docker: cli}).ContainerLogs(context.Background(), "c1", 20)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestContainerLogsMarksIncompleteOutput(t *testing.T) {
	cli := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		// Promise more than is sent, so the read ends with an unexpected EOF.
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write(stdFrame(1, "out line\n"))
	})
	got, err := (&Client{docker: cli}).ContainerLogs(context.Background(), "c1", 20)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(got, "out line\n[logs incomplete: "), "got %q", got)
}

func TestNewClientDoesNotFallBackFromInvalidSettings(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_TLS_VERIFY", "1")
	t.Setenv("DOCKER_CERT_PATH", filepath.Join(t.TempDir(), "missing"))
	_, err := NewClient()
	assert.ErrorIs(t, err, errClientConfig)
}

func TestStopAndRemoveOutlivesCancelledContext(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	cli := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if i := strings.Index(r.URL.Path, "/containers/"); i >= 0 {
			mu.Lock()
			calls = append(calls, r.Method+" "+r.URL.Path[i:])
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, (&Client{docker: cli}).StopAndRemove(ctx, "c1"))
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"POST /containers/c1/stop", "DELETE /containers/c1"}, calls)
}

// shorten sets *v to d for the duration of the test.
func shorten(t *testing.T, v *time.Duration, d time.Duration) {
	t.Helper()
	old := *v
	*v = d
	t.Cleanup(func() { *v = old })
}

func TestWaitExecExit(t *testing.T) {
	shorten(t, &execExitTimeout, 200*time.Millisecond)
	shorten(t, &execExitPoll, 10*time.Millisecond)
	tests := []struct {
		name         string
		runningPolls int // -1: never stops
		exitCode     int
		failPolls    int // 500s before answering; -1: always
		notFound     bool
		cancelled    bool
		want         int
		wantErr      error
		wantErrText  string
	}{
		{name: "already stopped", exitCode: 3, want: 3},
		{name: "stops after a few polls", runningPolls: 3, exitCode: 3, want: 3},
		{name: "zero exit", runningPolls: 1},
		{name: "never stops", runningPolls: -1, wantErr: errShellStillRunning},
		{name: "exec gone with its container", notFound: true, wantErr: errExitStatusUnavailable},
		{name: "transient error is retried", failPolls: 2, exitCode: 3, want: 3},
		{name: "persistent error", failPolls: -1, wantErrText: "exec inspect"},
		{name: "parent context cancelled", runningPolls: -1, cancelled: true, wantErr: context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			polls := 0
			cli := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/exec/e1/json") || tt.notFound {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"No such exec instance"}`))
					return
				}
				mu.Lock()
				polls++
				failing := tt.failPolls < 0 || polls <= tt.failPolls
				running := tt.runningPolls < 0 || polls-max(tt.failPolls, 0) <= tt.runningPolls
				mu.Unlock()
				if failing {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"message":"boom"}`))
					return
				}
				code := 0
				if !running {
					code = tt.exitCode
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"ID": "e1", "Running": running, "ExitCode": code})
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancelled {
				time.AfterFunc(30*time.Millisecond, cancel)
			}
			code, err := (&Client{docker: cli}).waitExecExit(ctx, "e1")
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				return
			}
			if tt.wantErrText != "" {
				assert.ErrorContains(t, err, tt.wantErrText)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, code)
		})
	}
}

func TestRemoveAfterFailedCreate(t *testing.T) {
	shorten(t, &createSettleTimeout, 300*time.Millisecond)
	shorten(t, &createSettlePoll, 10*time.Millisecond)
	const ours = `{"Id":"c1","Config":{"Labels":{"vibepit.session-id":"s1"}}}`
	interrupted := fmt.Errorf("create proxy container: %w", context.Canceled)
	tests := []struct {
		name          string
		createErr     error
		createStatus  int
		sessionID     string
		notFoundPolls int    // 404s before the container appears; -1: never
		inspect       string // JSON body once found
		inspectStatus int    // non-zero: inspect fails with this status
		failPolls     int    // inspect failures before answering; -1: always
		removeFails   bool
		wantInspect   bool
		wantRemoved   bool
		wantErr       string
	}{
		{name: "created anyway", createErr: interrupted, sessionID: "s1", inspect: ours, wantInspect: true, wantRemoved: true},
		{name: "appears after a moment", createErr: interrupted, sessionID: "s1", notFoundPolls: 3, inspect: ours, wantInspect: true, wantRemoved: true},
		{name: "never created", createErr: interrupted, sessionID: "s1", notFoundPolls: -1, wantInspect: true},
		{name: "name taken by another session", createErr: interrupted, sessionID: "s1", inspect: `{"Id":"c1","Config":{"Labels":{"vibepit.session-id":"s2"}}}`, wantInspect: true},
		{name: "no labels", createErr: interrupted, sessionID: "s1", inspect: `{"Id":"c1"}`, wantInspect: true},
		{name: "no session ID", createErr: interrupted, inspect: ours},
		{name: "connection dropped", createErr: errors.New("error during connect: EOF"), sessionID: "s1", inspect: ours, wantInspect: true, wantRemoved: true},
		{name: "daemon refused the create", createErr: cerrdefs.ErrConflict.WithMessage("name in use"), sessionID: "s1", inspect: ours},
		{name: "internal error leaves creation uncertain", createErr: cerrdefs.ErrInternal.WithMessage("boom"), sessionID: "s1", inspect: ours, wantInspect: true, wantRemoved: true},
		{name: "bad gateway after creation", createStatus: http.StatusBadGateway, sessionID: "s1", inspect: ours, wantInspect: true, wantRemoved: true},
		{name: "gateway timeout after creation", createStatus: http.StatusGatewayTimeout, sessionID: "s1", inspect: ours, wantInspect: true, wantRemoved: true},
		{name: "transient lookup error is retried", createErr: interrupted, sessionID: "s1", inspectStatus: http.StatusInternalServerError, failPolls: 2, inspect: ours, wantInspect: true, wantRemoved: true},
		{name: "lookup keeps failing", createErr: interrupted, sessionID: "s1", inspectStatus: http.StatusInternalServerError, failPolls: -1, wantInspect: true, wantErr: "could not check whether container vibepit-proxy-s1 was left behind"},
		{name: "remove fails", createErr: interrupted, sessionID: "s1", inspect: ours, removeFails: true, wantInspect: true, wantRemoved: true, wantErr: "remove container vibepit-proxy-s1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			inspected, removed := false, false
			polls := 0
			cli := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tt.createStatus)
					_, _ = w.Write([]byte(`{"message":"boom"}`))
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/vibepit-proxy-s1/json"):
					inspected = true
					polls++
					if tt.inspectStatus != 0 && (tt.failPolls < 0 || polls <= tt.failPolls) {
						w.WriteHeader(tt.inspectStatus)
						_, _ = w.Write([]byte(`{"message":"boom"}`))
						return
					}
					if tt.notFoundPolls < 0 || polls <= tt.notFoundPolls {
						w.WriteHeader(http.StatusNotFound)
						_, _ = w.Write([]byte(`{"message":"no such container"}`))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(tt.inspect))
				case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/containers/c1"):
					removed = true
					if tt.removeFails {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = w.Write([]byte(`{"message":"boom"}`))
						return
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			})
			if tt.createStatus != 0 {
				_, err := cli.ContainerCreate(context.Background(), dockerclient.ContainerCreateOptions{Config: &container.Config{Image: "img"}, Name: "vibepit-proxy-s1"})
				require.Error(t, err)
				tt.createErr = fmt.Errorf("create proxy container: %w", err)
			}
			// A cancelled context is the typical cause, so cleanup must not use it.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := (&Client{docker: cli}).removeAfterFailedCreate(ctx, "vibepit-proxy-s1", tt.sessionID, tt.createErr)
			assert.ErrorIs(t, err, tt.createErr)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				assert.NotContains(t, err.Error(), "left behind")
			}
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tt.wantInspect, inspected, "inspected")
			assert.Equal(t, tt.wantRemoved, removed, "removed")
		})
	}
}

func TestDaemonAnswered(t *testing.T) {
	tests := []struct {
		name   string
		status int // 0: hang until the request is cancelled
		want   bool
	}{
		{name: "conflict", status: http.StatusConflict, want: true},
		{name: "bad request", status: http.StatusBadRequest, want: true},
		{name: "image not found", status: http.StatusNotFound, want: true},
		{name: "internal error, indistinguishable from a gateway error", status: http.StatusInternalServerError},
		{name: "not implemented", status: http.StatusNotImplemented, want: true},
		{name: "unavailable, maybe from a proxy", status: http.StatusServiceUnavailable},
		{name: "bad gateway, maybe from a proxy", status: http.StatusBadGateway},
		{name: "gateway timeout, maybe from a proxy", status: http.StatusGatewayTimeout},
		{name: "cancelled in flight", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				if tt.status == 0 {
					<-r.Context().Done()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"message":"boom"}`))
			})
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			_, err := cli.ContainerCreate(ctx, dockerclient.ContainerCreateOptions{Config: &container.Config{Image: "img"}, Name: "c"})
			require.Error(t, err)
			assert.Equal(t, tt.want, daemonAnswered(err), "%v", err)
		})
	}
}

// The mount source hiding .vibepit is created here, not left to the
// runtime, and the sandbox gets it read-only over the project's .vibepit.
func TestCreateSandboxContainerCreatesFakeConfigDir(t *testing.T) {
	var body struct {
		HostConfig struct{ Binds []string }
	}
	cli := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/create") {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"c1"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	projectDir, runtimeDir := t.TempDir(), t.TempDir()
	id, err := (&Client{docker: cli}).CreateSandboxContainer(context.Background(), SandboxContainerConfig{
		Image:      "vibepit:test",
		Project:    ProjectRef{Dir: projectDir},
		RuntimeDir: runtimeDir,
		ProxyIP:    "10.0.0.2",
	})
	require.NoError(t, err)
	assert.Equal(t, "c1", id)

	fake := filepath.Join(runtimeDir, ".vibepit")
	real := filepath.Join(projectDir, ".vibepit")
	for _, dir := range []string{fake, real} {
		info, err := os.Stat(dir)
		require.NoError(t, err, dir)
		assert.True(t, info.IsDir(), dir)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), dir)
	}
	entries, err := os.ReadDir(fake)
	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.Contains(t, body.HostConfig.Binds, fake+":"+real+":ro")
}

// The sandbox mounts the directory its project resolved to when the session
// started, under the path as spelled, and its labels name the same one. A
// symlink pointed elsewhere after the resolution changes none of that.
func TestCreateSandboxContainerMountsResolvedProject(t *testing.T) {
	var body struct {
		Labels     map[string]string
		HostConfig struct{ Binds []string }
	}
	cli := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/create") {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"c1"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	v1, v2 := filepath.Join(base, "v1"), filepath.Join(base, "v2")
	require.NoError(t, os.Mkdir(v1, 0o755))
	require.NoError(t, os.Mkdir(v2, 0o755))
	link := filepath.Join(base, "current")
	require.NoError(t, os.Symlink(v1, link))
	project, err := ResolveProject(link)
	require.NoError(t, err)
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(v2, link))

	_, err = (&Client{docker: cli}).CreateSandboxContainer(context.Background(), SandboxContainerConfig{
		Image:      "vibepit:test",
		Project:    project,
		RuntimeDir: t.TempDir(),
		ProxyIP:    "10.0.0.2",
	})
	require.NoError(t, err)

	assert.Contains(t, body.HostConfig.Binds, v1+":"+link)
	assert.Equal(t, link, body.Labels[LabelProjectDir])
	assert.Equal(t, v1, body.Labels[LabelProjectDirReal])
	assert.DirExists(t, filepath.Join(v1, ".vibepit"))
	assert.NoDirExists(t, filepath.Join(v2, ".vibepit"))
}

// A session is found by its ID only while its sandbox runs.
func TestFindRunningSessionByID(t *testing.T) {
	cli := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/containers/json") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		require.Contains(t, r.URL.Query().Get("filters"), LabelRole+"="+RoleSandbox)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"Id":"s1","Labels":{"` + LabelSessionID + `":"one","` + LabelProjectDir + `":"/link","` + LabelProjectDirReal + `":"/real"}},
			{"Id":"s2","Labels":{"` + LabelSessionID + `":"two","` + LabelProjectDir + `":"/other"}}
		]`))
	})
	c := &Client{docker: cli}

	got, err := c.FindRunningSessionByID(context.Background(), "one")
	require.NoError(t, err)
	assert.Equal(t, &RunningSession{
		ContainerID: "s1",
		SessionID:   "one",
		ProjectDir:  "/link",
		Project:     ProjectRef{Dir: "/link", Real: "/real"},
	}, got)

	for _, id := range []string{"gone", ""} {
		got, err = c.FindRunningSessionByID(context.Background(), id)
		require.NoError(t, err)
		assert.Nil(t, got, id)
	}
}
