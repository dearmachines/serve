package docker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"
	dockertypes "github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/go-connections/nat"

	"github.com/uptimenine/serve/internal/runtime"
	"github.com/uptimenine/serve/internal/volume"
)

type Runtime struct {
	client       *client.Client
	registryAuth registryAuthProvider
}

func NewFromEnv() (*Runtime, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	return New(cli), nil
}

func New(cli *client.Client) *Runtime {
	return &Runtime{client: cli, registryAuth: newDockerConfigAuthProvider()}
}

func (r *Runtime) PullImage(ctx context.Context, imageRef string) error {
	registryAuth, err := r.registryAuth.RegistryAuth(ctx, imageRef)
	if err != nil {
		return err
	}
	reader, err := r.client.ImagePull(ctx, imageRef, image.PullOptions{RegistryAuth: registryAuth})
	if err != nil {
		return err
	}
	defer reader.Close()
	return jsonmessage.DisplayJSONMessagesStream(reader, io.Discard, 0, false, nil)
}

func (r *Runtime) CreateContainer(ctx context.Context, spec runtime.ContainerSpec) (runtime.ContainerID, error) {
	env, err := readEnvFiles(spec.EnvFiles)
	if err != nil {
		return "", err
	}
	env = append(envMapEntries(spec.Env), env...)
	mounts, err := containerMounts(spec.Volumes)
	if err != nil {
		return "", err
	}
	config := &container.Config{
		Image:        spec.Image,
		Cmd:          spec.Command,
		Labels:       copyStringMap(spec.Labels),
		Env:          env,
		ExposedPorts: exposedPorts(spec.Ports),
	}
	pidsLimit := spec.Resources.PidsLimit
	if pidsLimit <= 0 {
		pidsLimit = DefaultPidsLimit
	}
	hostConfig := &container.HostConfig{
		Mounts:       mounts,
		PortBindings: portBindings(spec.Ports),
		RestartPolicy: container.RestartPolicy{
			Name:              container.RestartPolicyMode(spec.Restart.Policy),
			MaximumRetryCount: spec.Restart.MaxAttempts,
		},
		Resources: container.Resources{
			Memory:    spec.Resources.MemoryBytes,
			NanoCPUs:  spec.Resources.NanoCPUs,
			PidsLimit: &pidsLimit,
		},
		// Rotated logs keep one chatty workload from filling the host disk.
		LogConfig: container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
		// Workloads share the serve bridge; deny setuid escalation and raw
		// sockets (ARP/packet spoofing against neighbours).
		SecurityOpt: []string{"no-new-privileges"},
		CapDrop:     []string{"NET_RAW"},
	}
	networkingConfig := &network.NetworkingConfig{}
	if spec.Network != "" {
		networkingConfig.EndpointsConfig = map[string]*network.EndpointSettings{
			spec.Network: {Aliases: append([]string(nil), spec.Aliases...)},
		}
	}

	response, err := r.client.ContainerCreate(ctx, config, hostConfig, networkingConfig, nil, spec.Name)
	if err != nil {
		return "", err
	}
	return runtime.ContainerID(response.ID), nil
}

func (r *Runtime) StartContainer(ctx context.Context, id runtime.ContainerID) error {
	return r.client.ContainerStart(ctx, string(id), container.StartOptions{})
}

func (r *Runtime) StopContainer(ctx context.Context, id runtime.ContainerID, timeout time.Duration) error {
	seconds := int(timeout.Seconds())
	if timeout > 0 && seconds == 0 {
		seconds = 1
	}
	err := r.client.ContainerStop(ctx, string(id), container.StopOptions{Timeout: &seconds})
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}

func (r *Runtime) SetRestartPolicy(ctx context.Context, id runtime.ContainerID, policy runtime.RestartPolicy) error {
	_, err := r.client.ContainerUpdate(ctx, string(id), container.UpdateConfig{
		RestartPolicy: container.RestartPolicy{
			Name:              container.RestartPolicyMode(policy.Policy),
			MaximumRetryCount: policy.MaxAttempts,
		},
	})
	return err
}

func (r *Runtime) RemoveContainer(ctx context.Context, id runtime.ContainerID) error {
	err := r.client.ContainerRemove(ctx, string(id), container.RemoveOptions{Force: true})
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}

// RemoveImage removes the image a removed container ran, without forcing.
//
// Docker refuses to delete an image a container uses, but it still untags a
// reference when the image has another one, which would leave a retained
// container's reference unresolvable offline. So a reference that any
// container, running or stopped, was created from is kept.
//
// A mutable tag may have moved since the container was created. The
// reference then names a newer image, which is left alone, and the image the
// container ran is removed instead if nothing else names it.
func (r *Runtime) RemoveImage(ctx context.Context, img runtime.Image) error {
	if img.ID != "" {
		current, err := r.client.ImageInspect(ctx, img.Ref)
		if err != nil && !errdefs.IsNotFound(err) {
			return err
		}
		if err != nil || current.ID != img.ID {
			return r.removeUntaggedImage(ctx, img.ID)
		}
	}
	containers, err := r.client.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return err
	}
	wanted := normalizeImageRef(img.Ref)
	for _, listed := range containers {
		if normalizeImageRef(listed.Image) == wanted {
			return nil
		}
	}
	_, err = r.client.ImageRemove(ctx, img.Ref, image.RemoveOptions{PruneChildren: true})
	return ignoreImageUnremovable(err)
}

func (r *Runtime) removeUntaggedImage(ctx context.Context, id string) error {
	inspect, err := r.client.ImageInspect(ctx, id)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(inspect.RepoTags) > 0 {
		return nil
	}
	_, err = r.client.ImageRemove(ctx, id, image.RemoveOptions{PruneChildren: true})
	return ignoreImageUnremovable(err)
}

// ignoreImageUnremovable accepts Docker's refusals to remove an image that is
// already absent or still in use.
func ignoreImageUnremovable(err error) error {
	if errdefs.IsNotFound(err) || errdefs.IsConflict(err) {
		return nil
	}
	return err
}

// normalizeImageRef spells a reference the way Docker stores it, so
// "redis:8" and "docker.io/library/redis:8" compare equal.
func normalizeImageRef(ref string) string {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ref
	}
	return reference.TagNameOnly(named).String()
}

func (r *Runtime) InspectContainer(ctx context.Context, id runtime.ContainerID) (runtime.ContainerState, error) {
	inspect, err := r.client.ContainerInspect(ctx, string(id))
	if err != nil {
		return runtime.ContainerState{}, err
	}
	return inspectState(inspect), nil
}

func (r *Runtime) ListContainers(ctx context.Context, containerFilters runtime.ContainerFilters) ([]runtime.ContainerState, error) {
	args := filters.NewArgs()
	for key, value := range containerFilters.Labels {
		if value == "" {
			args.Add("label", key)
			continue
		}
		args.Add("label", key+"="+value)
	}
	containers, err := r.client.ContainerList(ctx, container.ListOptions{All: true, Filters: args})
	if err != nil {
		return nil, err
	}

	states := make([]runtime.ContainerState, 0, len(containers))
	for _, listed := range containers {
		inspect, err := r.client.ContainerInspect(ctx, listed.ID)
		if errdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		states = append(states, inspectState(inspect))
	}
	return states, nil
}

func (r *Runtime) Logs(ctx context.Context, id runtime.ContainerID, opts runtime.LogOptions) (io.ReadCloser, error) {
	_ = opts
	logs, err := r.client.ContainerLogs(ctx, string(id), container.LogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return nil, err
	}

	reader, writer := io.Pipe()
	go func() {
		_, copyErr := stdcopy.StdCopy(writer, writer, logs)
		closeErr := logs.Close()
		if copyErr != nil {
			_ = writer.CloseWithError(copyErr)
			return
		}
		_ = writer.CloseWithError(closeErr)
	}()
	return reader, nil
}

func (r *Runtime) Events(ctx context.Context) (<-chan runtime.RuntimeEvent, error) {
	args := filters.NewArgs()
	args.Add("type", string(events.ContainerEventType))
	dockerEvents, dockerErrors := r.client.Events(ctx, events.ListOptions{Filters: args})
	out := make(chan runtime.RuntimeEvent, 32)

	go func() {
		defer close(out)
		for {
			select {
			case event, ok := <-dockerEvents:
				if !ok {
					return
				}
				mapped, ok := mapEvent(event)
				if !ok {
					continue
				}
				select {
				case out <- mapped:
				case <-ctx.Done():
					return
				}
			case err, ok := <-dockerErrors:
				if !ok || err == nil {
					continue
				}
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	return out, nil
}

// DefaultPidsLimit bounds processes per container when none is configured,
// so a fork bomb in one workload cannot exhaust the host's PID space.
const DefaultPidsLimit = 4096

// MaxExecOutputBytes caps how much exec output the agent buffers in memory.
const MaxExecOutputBytes = 10 << 20

func (r *Runtime) ExecContainer(ctx context.Context, id runtime.ContainerID, cmd []string) (string, error) {
	exec, err := r.client.ContainerExecCreate(ctx, string(id), container.ExecOptions{
		Cmd:          cmd,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return "", err
	}

	attach, err := r.client.ContainerExecAttach(ctx, exec.ID, container.ExecAttachOptions{})
	if err != nil {
		return "", err
	}
	defer attach.Close()

	// The attach stream is controlled by the workload and does not observe
	// ctx on its own; close it on cancellation so the read below returns.
	stop := context.AfterFunc(ctx, attach.Close)
	defer stop()

	output := &cappedBuffer{limit: MaxExecOutputBytes}
	if _, err := stdcopy.StdCopy(output, output, attach.Reader); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return output.String(), fmt.Errorf("exec: %w", ctxErr)
		}
		return output.String(), err
	}
	if output.truncated {
		return output.String(), fmt.Errorf("exec output truncated at %d bytes", MaxExecOutputBytes)
	}

	inspect, err := r.client.ContainerExecInspect(ctx, exec.ID)
	if err != nil {
		return output.String(), err
	}
	if inspect.ExitCode != 0 {
		return output.String(), &runtime.ExecExitError{Command: append([]string(nil), cmd...), Code: inspect.ExitCode, Output: output.String()}
	}
	return output.String(), nil
}

// cappedBuffer keeps at most limit bytes and silently discards the rest so
// the stream is still drained to completion.
type cappedBuffer struct {
	strings.Builder
	limit     int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.Len(); room < len(p) {
		b.truncated = true
		if room > 0 {
			b.Builder.Write(p[:room])
		}
		return len(p), nil
	}
	return b.Builder.Write(p)
}

func (r *Runtime) CreateNetwork(ctx context.Context, spec runtime.NetworkSpec) error {
	if strings.TrimSpace(spec.Name) == "" {
		return fmt.Errorf("network name is required")
	}
	_, err := r.client.NetworkCreate(ctx, spec.Name, network.CreateOptions{Driver: "bridge"})
	if errdefs.IsConflict(err) {
		return nil
	}
	return err
}

func (r *Runtime) RemoveNetwork(ctx context.Context, name string) error {
	err := r.client.NetworkRemove(ctx, name)
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}

func (r *Runtime) ReplaceNetworkAliases(ctx context.Context, id runtime.ContainerID, networkName string, aliases []string) error {
	inspect, err := r.client.ContainerInspect(ctx, string(id))
	if err != nil {
		return err
	}
	if inspect.NetworkSettings == nil {
		return fmt.Errorf("container %s has no network attachments", inspect.Name)
	}
	endpoint, attached := inspect.NetworkSettings.Networks[networkName]
	if !attached || endpoint == nil {
		return fmt.Errorf("container %s is not attached to network %s", strings.TrimPrefix(inspect.Name, "/"), networkName)
	}

	name := strings.TrimPrefix(inspect.Name, "/")
	current := customNetworkAliases(endpoint.Aliases, inspect.ID, name)
	if sameAliasSet(current, aliases) {
		return nil
	}
	if err := r.client.NetworkDisconnect(ctx, networkName, string(id), true); err != nil {
		return fmt.Errorf("disconnect container %s from network %s: %w", name, networkName, err)
	}
	if err := r.client.NetworkConnect(ctx, networkName, string(id), &network.EndpointSettings{Aliases: append([]string(nil), aliases...)}); err != nil {
		restoreErr := r.client.NetworkConnect(ctx, networkName, string(id), &network.EndpointSettings{Aliases: current})
		return errors.Join(
			fmt.Errorf("connect container %s to network %s with replacement aliases: %w", name, networkName, err),
			wrapRestoreAliasesError(name, networkName, restoreErr),
		)
	}
	return nil
}

func wrapRestoreAliasesError(name string, networkName string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("restore aliases for container %s on network %s: %w", name, networkName, err)
}

func envMapEntries(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env
}

func readEnvFiles(paths []string) ([]string, error) {
	var env []string
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("read env file %q: %w", path, err)
		}
		scanner := bufio.NewScanner(file)
		lineNumber := 0
		for scanner.Scan() {
			lineNumber++
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if !strings.Contains(line, "=") {
				file.Close()
				return nil, fmt.Errorf("invalid env file %q line %d: expected KEY=value", path, lineNumber)
			}
			env = append(env, line)
		}
		if err := scanner.Err(); err != nil {
			file.Close()
			return nil, fmt.Errorf("scan env file %q: %w", path, err)
		}
		if err := file.Close(); err != nil {
			return nil, fmt.Errorf("close env file %q: %w", path, err)
		}
	}
	return env, nil
}

func containerMounts(values []string) ([]mount.Mount, error) {
	if len(values) == 0 {
		return nil, nil
	}
	mounts := make([]mount.Mount, 0, len(values))
	for _, value := range values {
		spec, err := volume.Parse(value)
		if err != nil {
			return nil, fmt.Errorf("invalid volume mount %q: %w", value, err)
		}
		mountType := mount.TypeVolume
		if strings.HasPrefix(spec.Source, "/") {
			mountType = mount.TypeBind
		}
		mounts = append(mounts, mount.Mount{
			Type:     mountType,
			Source:   spec.Source,
			Target:   spec.Target,
			ReadOnly: spec.ReadOnly,
		})
	}
	return mounts, nil
}

func portBindings(ports []runtime.Port) nat.PortMap {
	bindings := nat.PortMap{}
	for _, port := range ports {
		if port.ContainerPort <= 0 || port.HostPort <= 0 {
			continue
		}
		hostIP := port.HostIP
		if hostIP == "" {
			hostIP = "127.0.0.1"
		}
		containerPort := nat.Port(fmt.Sprintf("%d/tcp", port.ContainerPort))
		bindings[containerPort] = append(bindings[containerPort], nat.PortBinding{
			HostIP:   hostIP,
			HostPort: strconv.Itoa(port.HostPort),
		})
	}
	if len(bindings) == 0 {
		return nil
	}
	return bindings
}

func exposedPorts(ports []runtime.Port) nat.PortSet {
	if len(ports) == 0 {
		return nil
	}
	set := nat.PortSet{}
	for _, port := range ports {
		if port.ContainerPort <= 0 {
			continue
		}
		set[nat.Port(fmt.Sprintf("%d/tcp", port.ContainerPort))] = struct{}{}
	}
	return set
}

func inspectState(inspect dockertypes.ContainerJSON) runtime.ContainerState {
	state := runtime.ContainerState{
		ID:     runtime.ContainerID(inspect.ID),
		Name:   strings.TrimPrefix(inspect.Name, "/"),
		Labels: mapFromConfig(inspect.Config),
		Health: runtime.HealthUnknown,
	}
	if inspect.ContainerJSONBase != nil {
		state.ImageID = inspect.Image
	}
	if inspect.Config != nil {
		state.Image = inspect.Config.Image
		state.Command = append([]string(nil), inspect.Config.Cmd...)
	}
	if inspect.HostConfig != nil {
		state.Restart = runtime.RestartPolicy{
			Policy:      string(inspect.HostConfig.RestartPolicy.Name),
			MaxAttempts: inspect.HostConfig.RestartPolicy.MaximumRetryCount,
		}
	}
	if created, err := time.Parse(time.RFC3339Nano, inspect.Created); err == nil {
		state.CreatedAt = created
	}
	if inspect.NetworkSettings != nil {
		state.IPAddress = firstNetworkIP(inspect.NetworkSettings.Networks)
		state.Network, state.Aliases = firstNetworkAttachment(inspect.NetworkSettings.Networks, inspect.ID, state.Name)
	}
	if inspect.State != nil {
		state.Running = inspect.State.Running
		state.ExitCode = inspect.State.ExitCode
		state.OOMKilled = inspect.State.OOMKilled
		if inspect.State.Health != nil {
			state.Health = runtime.HealthStatus(inspect.State.Health.Status)
		}
	}
	return state
}

func firstNetworkAttachment(networks map[string]*network.EndpointSettings, id string, containerName string) (string, []string) {
	names := make([]string, 0, len(networks))
	for name := range networks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if endpoint := networks[name]; endpoint != nil {
			return name, customNetworkAliases(endpoint.Aliases, id, containerName)
		}
	}
	return "", nil
}

func customNetworkAliases(aliases []string, id string, containerName string) []string {
	shortID := id
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}
	custom := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		if alias == id || alias == shortID || alias == containerName {
			continue
		}
		custom = append(custom, alias)
	}
	return custom
}

func sameAliasSet(a []string, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	a = append([]string(nil), a...)
	b = append([]string(nil), b...)
	sort.Strings(a)
	sort.Strings(b)
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func firstNetworkIP(networks map[string]*network.EndpointSettings) string {
	names := make([]string, 0, len(networks))
	for name := range networks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if endpoint := networks[name]; endpoint != nil && endpoint.IPAddress != "" {
			return endpoint.IPAddress
		}
	}
	return ""
}

func mapEvent(event events.Message) (runtime.RuntimeEvent, bool) {
	if event.Type != events.ContainerEventType {
		return runtime.RuntimeEvent{}, false
	}

	mappedType, ok := mapEventType(event.Action)
	if !ok {
		return runtime.RuntimeEvent{}, false
	}
	labels := eventLabels(event.Actor.Attributes)
	exitCode, _ := strconv.Atoi(event.Actor.Attributes["exitCode"])
	return runtime.RuntimeEvent{
		Type:        mappedType,
		ContainerID: runtime.ContainerID(event.Actor.ID),
		Name:        event.Actor.Attributes["name"],
		Labels:      labels,
		ExitCode:    exitCode,
		OOMKilled:   mappedType == runtime.EventOOM,
	}, true
}

func mapEventType(action events.Action) (runtime.RuntimeEventType, bool) {
	switch action {
	case events.ActionDie:
		return runtime.EventDie, true
	case events.ActionStop:
		return runtime.EventStop, true
	case events.ActionOOM:
		return runtime.EventOOM, true
	case events.ActionStart:
		return runtime.EventStart, true
	case events.ActionDestroy, events.ActionRemove:
		return runtime.EventDestroy, true
	default:
		return "", false
	}
}

func eventLabels(attributes map[string]string) map[string]string {
	labels := map[string]string{}
	for key, value := range attributes {
		if key == "name" || key == "image" || key == "exitCode" {
			continue
		}
		labels[key] = value
	}
	if len(labels) == 0 {
		return nil
	}
	return labels
}

func mapFromConfig(config *container.Config) map[string]string {
	if config == nil {
		return nil
	}
	return copyStringMap(config.Labels)
}

func copyStringMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return nil
	}
	copy := make(map[string]string, len(source))
	for key, value := range source {
		copy[key] = value
	}
	return copy
}
