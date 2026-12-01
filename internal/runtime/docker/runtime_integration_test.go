//go:build integration

package docker_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"

	"github.com/uptimenine/serve/internal/runtime"
	dockerruntime "github.com/uptimenine/serve/internal/runtime/docker"
)

const testImage = "busybox:1.36"

func TestDockerRuntimePullRunAndInspectContainer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	name := testContainerName(t, "inspect")

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    name,
		Image:   testImage,
		Command: []string{"sh", "-c", "sleep 60"},
		Labels: map[string]string{
			"serve.integration_test": t.Name(),
			"serve.managed":          "true",
		},
	})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	defer removeContainer(t, rt, id)

	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatalf("start container: %v", err)
	}

	state, err := rt.InspectContainer(ctx, id)
	if err != nil {
		t.Fatalf("inspect container: %v", err)
	}
	if !state.Running {
		t.Fatalf("expected container to be running, got %#v", state)
	}
	if state.Name != name || state.Image == "" {
		t.Fatalf("unexpected inspected state: %#v", state)
	}
	if state.Labels["serve.integration_test"] != t.Name() {
		t.Fatalf("expected labels round-tripped, got %#v", state.Labels)
	}
}

func TestDockerRuntimeAppliesRestartPolicy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	name := testContainerName(t, "restart-policy")

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    name,
		Image:   testImage,
		Command: []string{"sh", "-c", "sleep 60"},
		Restart: runtime.RestartPolicy{Policy: "unless-stopped"},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	defer removeContainer(t, rt, id)

	state, err := rt.InspectContainer(ctx, id)
	if err != nil {
		t.Fatalf("inspect container: %v", err)
	}
	restartField := reflect.ValueOf(state).FieldByName("Restart")
	if !restartField.IsValid() {
		t.Fatal("inspected container state does not report restart policy")
	}
	if policy := fmt.Sprint(restartField.FieldByName("Policy").Interface()); policy != "unless-stopped" {
		t.Fatalf("Docker restart policy = %q, want unless-stopped", policy)
	}
}

func TestDockerRuntimeCreatesNetworkBeforeContainerUsesIt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	networkName := testContainerName(t, "network")
	containerName := testContainerName(t, "networked")

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	if err := rt.CreateNetwork(ctx, runtime.NetworkSpec{Name: networkName}); err != nil {
		t.Fatalf("create network: %v", err)
	}
	defer removeNetwork(t, rt, networkName)

	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    containerName,
		Image:   testImage,
		Command: []string{"sh", "-c", "sleep 60"},
		Network: networkName,
		Aliases: []string{"web"},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create networked container: %v", err)
	}
	defer removeContainer(t, rt, id)

	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatalf("start networked container: %v", err)
	}
	state, err := rt.InspectContainer(ctx, id)
	if err != nil {
		t.Fatalf("inspect networked container: %v", err)
	}
	if !state.Running {
		t.Fatalf("expected networked container to be running, got %#v", state)
	}
}

func TestDockerRuntimeReplacesNetworkAliases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	networkName := testContainerName(t, "alias-network")
	containerName := testContainerName(t, "aliased")

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	if err := rt.CreateNetwork(ctx, runtime.NetworkSpec{Name: networkName}); err != nil {
		t.Fatalf("create network: %v", err)
	}
	defer removeNetwork(t, rt, networkName)

	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    containerName,
		Image:   testImage,
		Command: []string{"sh", "-c", "sleep 60"},
		Network: networkName,
		Aliases: []string{"old-api"},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	defer removeContainer(t, rt, id)
	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatalf("start container: %v", err)
	}

	aliases := []string{"api", "api.internal"}
	if err := rt.ReplaceNetworkAliases(ctx, id, networkName, aliases); err != nil {
		t.Fatalf("replace aliases: %v", err)
	}
	if err := rt.ReplaceNetworkAliases(ctx, id, networkName, aliases); err != nil {
		t.Fatalf("repeat alias replacement: %v", err)
	}

	state, err := rt.InspectContainer(ctx, id)
	if err != nil {
		t.Fatalf("inspect container: %v", err)
	}
	if state.Network != networkName || !reflect.DeepEqual(state.Aliases, aliases) {
		t.Fatalf("network attachment = %q/%#v, want %q/%#v", state.Network, state.Aliases, networkName, aliases)
	}
	listed, err := rt.ListContainers(ctx, runtime.ContainerFilters{Labels: map[string]string{"serve.integration_test": t.Name()}})
	if err != nil {
		t.Fatalf("list container: %v", err)
	}
	if len(listed) != 1 || listed[0].Network != networkName || !reflect.DeepEqual(listed[0].Aliases, aliases) {
		t.Fatalf("listed network attachment = %+v, want %q/%#v", listed, networkName, aliases)
	}
}

// A retired container is stopped before it loses its aliases. Docker must
// still accept the change, and a later start must not bring the alias back.
func TestDockerRuntimeClearsNetworkAliasesOfStoppedContainer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	networkName := testContainerName(t, "alias-network")

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	if err := rt.CreateNetwork(ctx, runtime.NetworkSpec{Name: networkName}); err != nil {
		t.Fatalf("create network: %v", err)
	}
	defer removeNetwork(t, rt, networkName)

	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    testContainerName(t, "retired"),
		Image:   testImage,
		Command: []string{"sh", "-c", "sleep 60"},
		Network: networkName,
		Aliases: []string{"database"},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	defer removeContainer(t, rt, id)
	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatalf("start container: %v", err)
	}
	if err := rt.StopContainer(ctx, id, time.Second); err != nil {
		t.Fatalf("stop container: %v", err)
	}

	if err := rt.ReplaceNetworkAliases(ctx, id, networkName, nil); err != nil {
		t.Fatalf("clear aliases of stopped container: %v", err)
	}

	for _, phase := range []string{"stopped", "restarted"} {
		listed, err := rt.ListContainers(ctx, runtime.ContainerFilters{Labels: map[string]string{"serve.integration_test": t.Name()}})
		if err != nil {
			t.Fatalf("list container: %v", err)
		}
		if len(listed) != 1 || listed[0].Network != networkName || len(listed[0].Aliases) != 0 {
			t.Fatalf("%s container attachment = %+v, want network %q without aliases", phase, listed, networkName)
		}
		if phase == "stopped" {
			if err := rt.StartContainer(ctx, id); err != nil {
				t.Fatalf("restart container: %v", err)
			}
		}
	}
}

func TestDockerRuntimeListsContainersByLabel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	webID, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    testContainerName(t, "web"),
		Image:   testImage,
		Command: []string{"sh", "-c", "sleep 60"},
		Labels: map[string]string{
			"serve.integration_test": t.Name(),
			"serve.role":             "web",
		},
	})
	if err != nil {
		t.Fatalf("create web container: %v", err)
	}
	defer removeContainer(t, rt, webID)
	workerID, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    testContainerName(t, "worker"),
		Image:   testImage,
		Command: []string{"sh", "-c", "sleep 60"},
		Labels: map[string]string{
			"serve.integration_test": t.Name(),
			"serve.role":             "worker",
		},
	})
	if err != nil {
		t.Fatalf("create worker container: %v", err)
	}
	defer removeContainer(t, rt, workerID)
	if err := rt.StartContainer(ctx, webID); err != nil {
		t.Fatalf("start web container: %v", err)
	}
	if err := rt.StartContainer(ctx, workerID); err != nil {
		t.Fatalf("start worker container: %v", err)
	}

	containers, err := rt.ListContainers(ctx, runtime.ContainerFilters{Labels: map[string]string{
		"serve.integration_test": t.Name(),
		"serve.role":             "web",
	}})
	if err != nil {
		t.Fatalf("list containers: %v", err)
	}
	if len(containers) != 1 {
		t.Fatalf("expected one matching container, got %#v", containers)
	}
	if containers[0].ID != webID || !containers[0].Running {
		t.Fatalf("expected running web container %s, got %#v", webID, containers[0])
	}
}

func TestDockerRuntimeStreamsPlainLogs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	name := testContainerName(t, "logs")

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	events, err := rt.Events(ctx)
	if err != nil {
		t.Fatalf("subscribe to events: %v", err)
	}
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    name,
		Image:   testImage,
		Command: []string{"sh", "-c", "printf 'serve-log-line\\n'"},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create logging container: %v", err)
	}
	defer removeContainer(t, rt, id)
	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatalf("start logging container: %v", err)
	}
	waitForDie(t, ctx, events, id)

	logs, err := rt.Logs(ctx, id, runtime.LogOptions{})
	if err != nil {
		t.Fatalf("open logs: %v", err)
	}
	defer logs.Close()
	contents, err := io.ReadAll(logs)
	if err != nil {
		t.Fatalf("read logs: %v", err)
	}
	if string(contents) != "serve-log-line\n" {
		t.Fatalf("expected plain log output, got %q", string(contents))
	}
}

func TestDockerExecDistinguishesProcessExitFromTransportFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatal(err)
	}
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{Name: testContainerName(t, "exec-exit"), Image: testImage, Command: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	defer removeContainer(t, rt, id)
	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatal(err)
	}
	output, err := rt.ExecContainer(ctx, id, []string{"sh", "-c", "printf 'Error: service not found\\n' >&2; exit 1"})
	var exit interface{ ExitStatus() int }
	if !errors.As(err, &exit) || exit.ExitStatus() != 1 || output != "Error: service not found\n" {
		t.Fatalf("expected classified process exit: output=%q err=%v", output, err)
	}
	_, err = rt.ExecContainer(ctx, runtime.ContainerID("nonexistent-serve-exec-container"), []string{"true"})
	if err == nil || errors.As(err, &exit) {
		t.Fatalf("transport failure classified as process exit: %v", err)
	}
}

func startExecTestContainer(t *testing.T, ctx context.Context, rt *dockerruntime.Runtime, suffix string) runtime.ContainerID {
	t.Helper()
	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatal(err)
	}
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{Name: testContainerName(t, suffix), Image: testImage, Command: []string{"sleep", "120"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeContainer(t, rt, id) })
	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestDockerExecStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	id := startExecTestContainer(t, ctx, rt, "exec-cancel")

	execCtx, execCancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer execCancel()
	done := make(chan error, 1)
	go func() {
		_, err := rt.ExecContainer(execCtx, id, []string{"sh", "-c", "sleep 100 & wait"})
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled exec reported success")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("exec kept running after its context was cancelled")
	}
}

func TestDockerExecCapsOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	id := startExecTestContainer(t, ctx, rt, "exec-cap")

	output, err := rt.ExecContainer(ctx, id, []string{"sh", "-c", fmt.Sprintf("head -c %d /dev/zero", dockerruntime.MaxExecOutputBytes+1<<20)})

	if len(output) > dockerruntime.MaxExecOutputBytes {
		t.Fatalf("exec output = %d bytes, want at most %d", len(output), dockerruntime.MaxExecOutputBytes)
	}
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("expected truncation error, got %v", err)
	}
}

func TestDockerRuntimePublishesHostPorts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	name := testContainerName(t, "port")
	hostPort := freeTCPPort(t)

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    name,
		Image:   testImage,
		Command: []string{"sh", "-c", "mkdir -p /www && printf 'ok\\n' >/www/index.html && httpd -f -p 8080 -h /www"},
		Ports:   []runtime.Port{{Name: "http", ContainerPort: 8080, HostPort: hostPort}},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create port publishing container: %v", err)
	}
	defer removeContainer(t, rt, id)
	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatalf("start port publishing container: %v", err)
	}

	body := waitForHTTP(t, ctx, fmt.Sprintf("http://127.0.0.1:%d/", hostPort))
	if body != "ok\n" {
		t.Fatalf("expected response body %q, got %q", "ok\n", body)
	}
}

func TestDockerRuntimeBindMountPersistsContainerWritesOnHost(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	name := testContainerName(t, "bind-mount")
	hostDir := t.TempDir()

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	events, err := rt.Events(ctx)
	if err != nil {
		t.Fatalf("subscribe to events: %v", err)
	}
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    name,
		Image:   testImage,
		Command: []string{"sh", "-c", "printf 'persisted\\n' >/data/value.txt"},
		Volumes: []string{hostDir + ":/data"},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	defer removeContainer(t, rt, id)

	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatalf("start container: %v", err)
	}
	if event := waitForDie(t, ctx, events, id); event.ExitCode != 0 {
		t.Fatalf("mounted write exited with code %d", event.ExitCode)
	}
	contents, err := os.ReadFile(filepath.Join(hostDir, "value.txt"))
	if err != nil {
		t.Fatalf("read bind-mounted file: %v", err)
	}
	if string(contents) != "persisted\n" {
		t.Fatalf("bind-mounted file = %q, want persisted data", contents)
	}
}

func TestDockerRuntimePreservesEmptyCommandArgument(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	name := testContainerName(t, "command-argv")

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	events, err := rt.Events(ctx)
	if err != nil {
		t.Fatalf("subscribe to events: %v", err)
	}
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    name,
		Image:   testImage,
		Command: []string{"sh", "-c", `test "$1" = ""`, "serve-command", ""},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	defer removeContainer(t, rt, id)

	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatalf("start container: %v", err)
	}

	event := waitForDie(t, ctx, events, id)
	if event.ExitCode != 0 {
		t.Fatalf("expected exact argv command to exit 0, got %#v", event)
	}
}

func TestDockerRuntimeAppliesEnvFiles(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	name := testContainerName(t, "env-file")
	envFile := filepath.Join(t.TempDir(), "app.env")
	if err := os.WriteFile(envFile, []byte("SERVE_SECRET=available-from-env-file\n"), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	events, err := rt.Events(ctx)
	if err != nil {
		t.Fatalf("subscribe to events: %v", err)
	}
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:     name,
		Image:    testImage,
		Command:  []string{"sh", "-c", "test \"$SERVE_SECRET\" = available-from-env-file"},
		EnvFiles: []string{envFile},
		Labels:   map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	defer removeContainer(t, rt, id)

	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatalf("start container: %v", err)
	}

	event := waitForDie(t, ctx, events, id)
	if event.ExitCode != 0 {
		t.Fatalf("expected env-file backed command to exit 0, got %#v", event)
	}
}

func TestDockerRuntimeReceivesDieEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	name := testContainerName(t, "die")

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	events, err := rt.Events(ctx)
	if err != nil {
		t.Fatalf("subscribe to events: %v", err)
	}
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    name,
		Image:   testImage,
		Command: []string{"sh", "-c", "exit 42"},
		Labels: map[string]string{
			"serve.integration_test": t.Name(),
			"serve.managed":          "true",
		},
	})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	defer removeContainer(t, rt, id)

	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatalf("start container: %v", err)
	}

	event := waitForDie(t, ctx, events, id)
	if event.ExitCode != 42 {
		t.Fatalf("expected exit code 42, got %#v", event)
	}
	if event.Labels["serve.integration_test"] != t.Name() {
		t.Fatalf("expected event labels, got %#v", event.Labels)
	}
}

func newDockerRuntime(t *testing.T) *dockerruntime.Runtime {
	t.Helper()
	rt, err := dockerruntime.NewFromEnv()
	if err != nil {
		t.Fatalf("create Docker runtime: %v", err)
	}
	return rt
}

func testContainerName(t *testing.T, suffix string) string {
	t.Helper()
	return fmt.Sprintf("serve-integration-%s-%d", suffix, time.Now().UnixNano())
}

func waitForDie(t *testing.T, ctx context.Context, events <-chan runtime.RuntimeEvent, id runtime.ContainerID) runtime.RuntimeEvent {
	t.Helper()
	for {
		select {
		case event := <-events:
			if event.ContainerID == id && event.Type == runtime.EventDie {
				return event
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for die event: %v", ctx.Err())
		}
	}
}

func waitForHTTP(t *testing.T, ctx context.Context, url string) string {
	t.Helper()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		select {
		case <-ticker.C:
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				t.Fatalf("create request: %v", err)
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				lastErr = err
				continue
			}
			body, readErr := io.ReadAll(response.Body)
			closeErr := response.Body.Close()
			if readErr != nil {
				t.Fatalf("read response body: %v", readErr)
			}
			if closeErr != nil {
				t.Fatalf("close response body: %v", closeErr)
			}
			if response.StatusCode == http.StatusOK {
				return string(body)
			}
			lastErr = fmt.Errorf("unexpected status %d with body %q", response.StatusCode, string(body))
		case <-ctx.Done():
			t.Fatalf("timed out waiting for HTTP response from %s: %v", url, lastErr)
		}
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve TCP port: %v", err)
	}
	defer listener.Close()
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("expected TCP addr, got %T", listener.Addr())
	}
	return addr.Port
}

func removeContainer(t *testing.T, rt *dockerruntime.Runtime, id runtime.ContainerID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = rt.StopContainer(ctx, id, time.Second)
	if err := rt.RemoveContainer(ctx, id); err != nil {
		t.Logf("remove container %s: %v", id, err)
	}
}

func removeNetwork(t *testing.T, rt *dockerruntime.Runtime, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := rt.RemoveNetwork(ctx, name); err != nil && !strings.Contains(err.Error(), "not found") {
		t.Logf("remove network %s: %v", name, err)
	}
}

func TestDockerRuntimeSetsRestartPolicyOnStoppedContainer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	name := testContainerName(t, "set-restart-policy")

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    name,
		Image:   testImage,
		Command: []string{"sh", "-c", "sleep 60"},
		Restart: runtime.RestartPolicy{Policy: "always"},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	defer removeContainer(t, rt, id)
	if err := rt.StartContainer(ctx, id); err != nil {
		t.Fatalf("start container: %v", err)
	}
	if err := rt.StopContainer(ctx, id, time.Second); err != nil {
		t.Fatalf("stop container: %v", err)
	}

	if err := rt.SetRestartPolicy(ctx, id, runtime.RestartPolicy{Policy: "no"}); err != nil {
		t.Fatalf("set restart policy: %v", err)
	}

	state, err := rt.InspectContainer(ctx, id)
	if err != nil {
		t.Fatalf("inspect container: %v", err)
	}
	if state.Running || state.Restart.Policy != "no" {
		t.Fatalf("container running=%v restart=%+v, want stopped with policy no", state.Running, state.Restart)
	}
}

func TestDockerRuntimeRemoveImageKeepsImagesInUse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}
	defer cli.Close()

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	ref := "serve-integration-remove-image:" + strings.ToLower(fmt.Sprintf("%d", time.Now().UnixNano()))
	if err := cli.ImageTag(ctx, testImage, ref); err != nil {
		t.Fatalf("tag image: %v", err)
	}
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    testContainerName(t, "remove-image"),
		Image:   ref,
		Command: []string{"true"},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}

	if err := rt.RemoveImage(ctx, runtime.Image{Ref: ref}); err != nil {
		t.Fatalf("removing an image a stopped container uses must not fail: %v", err)
	}
	if _, err := cli.ImageInspect(ctx, ref); err != nil {
		t.Fatalf("image used by a stopped container was removed: %v", err)
	}

	removeContainer(t, rt, id)
	if err := rt.RemoveImage(ctx, runtime.Image{Ref: ref}); err != nil {
		t.Fatalf("remove unused image: %v", err)
	}
	if _, err := cli.ImageInspect(ctx, ref); !errdefs.IsNotFound(err) {
		t.Fatalf("unused image must be removed, inspect returned %v", err)
	}
	if _, err := cli.ImageInspect(ctx, testImage); err != nil {
		t.Fatalf("removing one reference must keep the image's other tags: %v", err)
	}
	if err := rt.RemoveImage(ctx, runtime.Image{Ref: ref}); err != nil {
		t.Fatalf("removing an absent image must not fail: %v", err)
	}
}

func TestDockerRuntimeRemoveImageKeepsReferenceUsedUnderAnotherSpelling(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}
	defer cli.Close()

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	ref := "serve-integration-remove-spelling:" + strings.ToLower(fmt.Sprintf("%d", time.Now().UnixNano()))
	if err := cli.ImageTag(ctx, testImage, ref); err != nil {
		t.Fatalf("tag image: %v", err)
	}
	defer func() { _, _ = cli.ImageRemove(context.Background(), ref, image.RemoveOptions{}) }()
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    testContainerName(t, "remove-spelling"),
		Image:   "docker.io/library/" + ref,
		Command: []string{"true"},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	defer removeContainer(t, rt, id)

	if err := rt.RemoveImage(ctx, runtime.Image{Ref: ref}); err != nil {
		t.Fatalf("remove image: %v", err)
	}
	if _, err := cli.ImageInspect(ctx, ref); err != nil {
		t.Fatalf("reference a container uses under another spelling was removed: %v", err)
	}
}

func TestDockerRuntimeRemoveImageFollowsTheImageWhenItsTagMoved(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt := newDockerRuntime(t)
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}
	defer cli.Close()

	if err := rt.PullImage(ctx, testImage); err != nil {
		t.Fatalf("pull image: %v", err)
	}
	seed, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    testContainerName(t, "remove-moved-seed"),
		Image:   testImage,
		Command: []string{"true"},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create seed container: %v", err)
	}
	defer removeContainer(t, rt, seed)

	// Two distinct releases pushed under one mutable tag.
	ref := "serve-integration-remove-moved:" + strings.ToLower(fmt.Sprintf("%d", time.Now().UnixNano()))
	release := func(label string) string {
		t.Helper()
		committed, err := cli.ContainerCommit(ctx, string(seed), container.CommitOptions{Reference: ref, Changes: []string{"LABEL serve.release=" + label}})
		if err != nil {
			t.Fatalf("commit release %s: %v", label, err)
		}
		return committed.ID
	}
	defer func() { _, _ = cli.ImageRemove(context.Background(), ref, image.RemoveOptions{}) }()

	release("old")
	id, err := rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    testContainerName(t, "remove-moved"),
		Image:   ref,
		Command: []string{"true"},
		Labels:  map[string]string{"serve.integration_test": t.Name()},
	})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	state, err := rt.InspectContainer(ctx, id)
	if err != nil {
		t.Fatalf("inspect container: %v", err)
	}
	if state.ImageID == "" {
		t.Fatal("container state must report the image ID it runs")
	}
	current := release("new")
	retired := runtime.Image{Ref: state.Image, ID: state.ImageID}

	if err := rt.RemoveImage(ctx, retired); err != nil {
		t.Fatalf("remove image a stopped container uses: %v", err)
	}
	if _, err := cli.ImageInspect(ctx, state.ImageID); err != nil {
		t.Fatalf("untagged image a stopped container uses was removed: %v", err)
	}

	removeContainer(t, rt, id)
	if err := rt.RemoveImage(ctx, retired); err != nil {
		t.Fatalf("remove retired image: %v", err)
	}
	inspect, err := cli.ImageInspect(ctx, ref)
	if err != nil {
		t.Fatalf("reference that moved to a newer image was removed: %v", err)
	}
	if inspect.ID != current {
		t.Fatalf("reference resolves to %s, want the newer image %s", inspect.ID, current)
	}
	if _, err := cli.ImageInspect(ctx, state.ImageID); !errdefs.IsNotFound(err) {
		t.Fatalf("retired image left untagged by the moved tag must be removed, inspect returned %v", err)
	}
}
