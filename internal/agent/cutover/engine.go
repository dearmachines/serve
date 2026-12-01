package cutover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/uptimenine/serve/internal/agent/healing"
	"github.com/uptimenine/serve/internal/agent/health"
	"github.com/uptimenine/serve/internal/agent/proxy"
	"github.com/uptimenine/serve/internal/agent/reconciler"
	"github.com/uptimenine/serve/internal/planner"
	"github.com/uptimenine/serve/internal/runtime"
)

// ErrCandidateUnhealthy is returned when a candidate version never passes
// health checks. The old version keeps serving and the candidate containers
// are removed.
var ErrCandidateUnhealthy = errors.New("candidate version failed health checks")

const (
	defaultHealthInterval = 2 * time.Second
	defaultHealthRetries  = 10
	stopTimeout           = 10 * time.Second
	// failureCleanupTimeout bounds each cleanup step of a failed deploy,
	// which must run even when the deploy request itself was canceled.
	failureCleanupTimeout = time.Minute
)

type Starter interface {
	EnsureContainer(ctx context.Context, desired planner.DesiredState, container planner.Container) (reconciler.EnsureResult, error)
}

type LastGoodStore interface {
	LoadDesired(service string, destination string) (planner.DesiredState, error)
	LoadLastGood(service string, destination string) (planner.DesiredState, error)
	SaveLastGood(desired planner.DesiredState) error
}

type Sleeper interface {
	Sleep(ctx context.Context, duration time.Duration) error
}

type Deps struct {
	Runtime  runtime.Runtime
	Starter  Starter
	Health   health.Checker
	Proxy    proxy.Manager
	LastGood LastGoodStore
	// Events receives warnings that must not fail a committed deploy, such
	// as an old image that could not be removed. Optional.
	Events  healing.EventSink
	Sleeper Sleeper
}

// Engine performs a blue-green deploy: it boots the candidate version next
// to the running one, gates the traffic switch on candidate health, starts
// dependent roles only after the primary role is healthy, and then retires
// old versions per the retention policy.
type Engine struct {
	deps Deps
}

func New(deps Deps) *Engine {
	if deps.Sleeper == nil {
		deps.Sleeper = realSleeper{}
	}
	return &Engine{deps: deps}
}

func (e *Engine) Apply(ctx context.Context, desired planner.DesiredState) error {
	hadCurrent, retired, err := e.preserveRollbackState(desired)
	if err != nil {
		return err
	}
	// Runs on every exit: a failed deploy has still replaced the rollback
	// baseline, and a failed retirement has still removed some containers.
	// Neither leaves a container behind to rediscover the image from.
	defer func() { e.removeImages(ctx, desired, retired) }()

	if desired.Network != "" {
		if err := e.deps.Runtime.CreateNetwork(ctx, runtime.NetworkSpec{Name: desired.Network}); err != nil {
			return err
		}
	}

	existing, err := e.listManaged(ctx, desired)
	if err != nil {
		return err
	}

	primary, dependents := splitRoles(desired.Containers)

	created, err := e.startCandidates(ctx, desired, primary)
	if err != nil {
		return e.failApply(ctx, desired, created, nil, err)
	}
	if err := e.waitForHealth(ctx, desired, primary); err != nil {
		return e.failApply(ctx, desired, created, nil, err)
	}

	stoppedPredecessors, err := e.stopExclusivePredecessors(ctx, desired, dependents, existing)
	if err != nil {
		return e.failApply(ctx, desired, created, stoppedPredecessors, err)
	}
	markStopped(existing, stoppedPredecessors)

	createdDependents, err := e.startCandidates(ctx, desired, dependents)
	created = append(created, createdDependents...)
	if err != nil {
		return e.failApply(ctx, desired, created, stoppedPredecessors, err)
	}
	if err := e.waitForHealth(ctx, desired, aliasedContainers(dependents)); err != nil {
		return e.failApply(ctx, desired, created, stoppedPredecessors, err)
	}

	if err := e.activateAliases(ctx, desired); err != nil {
		return e.failApply(ctx, desired, created, stoppedPredecessors, err)
	}
	if err := e.waitForHealth(ctx, desired, aliasedContainers(desired.Containers)); err != nil {
		return e.failApply(ctx, desired, created, stoppedPredecessors, err)
	}

	if err := e.switchTraffic(ctx, desired, primary); err != nil {
		return e.failApply(ctx, desired, created, stoppedPredecessors, err)
	}
	// Traffic has switched: the deploy is committed, so cleanup failures on
	// the old version must not tear down the now-live candidate containers.
	if err := e.deactivateOldAliases(ctx, desired, existing); err != nil {
		return err
	}

	if err := e.retireOldVersions(ctx, desired, existing, &retired); err != nil {
		return err
	}

	if e.deps.LastGood != nil && !hadCurrent {
		if err := e.deps.LastGood.SaveLastGood(desired); err != nil {
			return fmt.Errorf("save initial rollback state: %w", err)
		}
	}
	return nil
}

// preserveRollbackState makes the current desired state the rollback baseline
// when desired differs from it. It reports whether a current state existed
// and the images of the baseline it replaced, which rollback no longer needs.
func (e *Engine) preserveRollbackState(desired planner.DesiredState) (bool, []runtime.Image, error) {
	if e.deps.LastGood == nil {
		return false, nil, nil
	}
	current, err := e.deps.LastGood.LoadDesired(desired.Service, desired.Destination)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("load current desired state: %w", err)
	}
	same, err := sameDesiredState(current, desired)
	if err != nil {
		return false, nil, err
	}
	if same {
		return true, nil, nil
	}
	var replaced []runtime.Image
	if previous, err := e.deps.LastGood.LoadLastGood(desired.Service, desired.Destination); err == nil {
		replaced = baselineImages(previous)
	}
	if err := e.deps.LastGood.SaveLastGood(current); err != nil {
		return false, nil, fmt.Errorf("save previous rollback state: %w", err)
	}
	return true, replaced, nil
}

func sameDesiredState(a planner.DesiredState, b planner.DesiredState) (bool, error) {
	aJSON, err := json.Marshal(a)
	if err != nil {
		return false, fmt.Errorf("encode current desired state: %w", err)
	}
	bJSON, err := json.Marshal(b)
	if err != nil {
		return false, fmt.Errorf("encode candidate desired state: %w", err)
	}
	return bytes.Equal(aJSON, bJSON), nil
}

func (e *Engine) listManaged(ctx context.Context, desired planner.DesiredState) ([]runtime.ContainerState, error) {
	return e.deps.Runtime.ListContainers(ctx, runtime.ContainerFilters{Labels: map[string]string{
		"serve.managed":     "true",
		"serve.service":     desired.Service,
		"serve.destination": desired.Destination,
	}})
}

func splitRoles(containers []planner.Container) (primary []planner.Container, dependents []planner.Container) {
	for _, container := range containers {
		if container.Proxy {
			primary = append(primary, container)
		} else {
			dependents = append(dependents, container)
		}
	}
	return primary, dependents
}

func (e *Engine) startCandidates(ctx context.Context, desired planner.DesiredState, containers []planner.Container) ([]planner.Container, error) {
	var created []planner.Container
	for _, container := range containers {
		candidate := container
		candidate.Aliases = nil
		result, err := e.deps.Starter.EnsureContainer(ctx, desired, candidate)
		if err != nil {
			return created, err
		}
		if result.Created {
			created = append(created, container)
		}
	}
	return created, nil
}

// superseded reports whether an existing container has been replaced by the
// desired state. Application containers belong to a version. Dependencies have
// their own lifecycle and are identified by name, so a dependency that is
// still desired is never superseded, whichever deploy created it.
func superseded(state runtime.ContainerState, desired planner.DesiredState) bool {
	if isDependency(state) {
		return !desiredName(desired, state.Name)
	}
	return state.Labels["serve.version"] != desired.Version
}

func isDependency(state runtime.ContainerState) bool {
	return state.Labels["serve.container_type"] == "accessory"
}

func desiredName(desired planner.DesiredState, name string) bool {
	for _, container := range desired.Containers {
		if container.Name == name {
			return true
		}
	}
	return false
}

// needsExclusiveStart reports whether a candidate cannot run next to the
// container it replaces: a published host port can only be bound once, and
// two instances of a stateful dependency must not share a data volume.
func needsExclusiveStart(container planner.Container) bool {
	for _, port := range container.Ports {
		if port.HostPort > 0 {
			return true
		}
	}
	return container.ContainerType == "accessory" && len(container.Volumes) > 0
}

// stopExclusivePredecessors stops the running containers that candidates
// needing an exclusive start replace. The stopped containers are returned so
// a failed deploy can start them again.
func (e *Engine) stopExclusivePredecessors(ctx context.Context, desired planner.DesiredState, candidates []planner.Container, existing []runtime.ContainerState) ([]runtime.ContainerState, error) {
	exclusiveRoles := map[string]bool{}
	for _, container := range candidates {
		if needsExclusiveStart(container) {
			exclusiveRoles[container.Role] = true
		}
	}
	if len(exclusiveRoles) == 0 {
		return nil, nil
	}

	var stopped []runtime.ContainerState
	for _, state := range existing {
		if !state.Running || !superseded(state, desired) || !exclusiveRoles[state.Labels["serve.role"]] {
			continue
		}
		if err := e.deps.Runtime.StopContainer(ctx, state.ID, stopTimeout); err != nil {
			return stopped, fmt.Errorf("stop previous container %s: %w", state.Name, err)
		}
		stopped = append(stopped, state)
	}
	return stopped, nil
}

func markStopped(existing []runtime.ContainerState, stopped []runtime.ContainerState) {
	stoppedIDs := make(map[runtime.ContainerID]bool, len(stopped))
	for _, state := range stopped {
		stoppedIDs[state.ID] = true
	}
	for index := range existing {
		if stoppedIDs[existing[index].ID] {
			existing[index].Running = false
		}
	}
}

// failApply removes the candidates a failed deploy created and restarts the
// predecessors it stopped. A client that disconnects cancels ctx, so the
// cleanup runs on its own bounded contexts: otherwise a stopped stateful
// dependency would stay down. The restart has a separate budget so slow
// candidate removal cannot use it up.
func (e *Engine) failApply(ctx context.Context, desired planner.DesiredState, created []planner.Container, stopped []runtime.ContainerState, cause error) error {
	removeCtx, cancelRemove := context.WithTimeout(context.WithoutCancel(ctx), failureCleanupTimeout)
	cleanupErr := e.removeContainers(removeCtx, desired, created)
	cancelRemove()

	restoreCtx, cancelRestore := context.WithTimeout(context.WithoutCancel(ctx), failureCleanupTimeout)
	defer cancelRestore()
	var restoreErrors []error
	for _, state := range stopped {
		if err := e.deps.Runtime.StartContainer(restoreCtx, state.ID); err != nil {
			restoreErrors = append(restoreErrors, fmt.Errorf("restart previous container %s: %w", state.Name, err))
		}
	}
	return errors.Join(cause, cleanupErr, errors.Join(restoreErrors...))
}

func aliasedContainers(containers []planner.Container) []planner.Container {
	aliased := make([]planner.Container, 0, len(containers))
	for _, container := range containers {
		if len(container.Aliases) > 0 {
			aliased = append(aliased, container)
		}
	}
	return aliased
}

func (e *Engine) activateAliases(ctx context.Context, desired planner.DesiredState) error {
	aliased := aliasedContainers(desired.Containers)
	if len(aliased) == 0 {
		return nil
	}
	if desired.Network == "" {
		return fmt.Errorf("network is required for server aliases")
	}
	// Held from the ownership check until every alias is attached, so a
	// concurrent deploy or heal of another service cannot claim one in between.
	defer reconciler.LockAliasClaims(desired.Network)()
	if err := e.validateAliasOwnership(ctx, desired, aliased); err != nil {
		return err
	}
	states, err := e.listManaged(ctx, desired)
	if err != nil {
		return err
	}
	byName := make(map[string]runtime.ContainerState, len(states))
	for _, state := range states {
		byName[state.Name] = state
	}
	for _, container := range aliased {
		state, ok := byName[container.Name]
		if !ok {
			return fmt.Errorf("activate aliases for %s: container not found", container.Name)
		}
		if err := e.deps.Runtime.ReplaceNetworkAliases(ctx, state.ID, desired.Network, container.Aliases); err != nil {
			return fmt.Errorf("activate aliases for %s: %w", container.Name, err)
		}
	}
	return nil
}

func (e *Engine) validateAliasOwnership(ctx context.Context, desired planner.DesiredState, aliased []planner.Container) error {
	requested := map[string]string{}
	for _, container := range aliased {
		for _, alias := range container.Aliases {
			if role, exists := requested[alias]; exists && role != container.Role {
				return fmt.Errorf("network alias %q is requested by both %s and %s", alias, role, container.Role)
			}
			requested[alias] = container.Role
		}
	}

	states, err := e.deps.Runtime.ListContainers(ctx, runtime.ContainerFilters{})
	if err != nil {
		return err
	}
	return reconciler.AliasOwnershipError(states, desired.Network, desired.Service, desired.Destination, requested)
}

// deactivateOldAliases also covers stopped containers. A retained container
// that kept its aliases would still own them, blocking any other workload
// from claiming the name until it is pruned.
func (e *Engine) deactivateOldAliases(ctx context.Context, desired planner.DesiredState, existing []runtime.ContainerState) error {
	for _, state := range existing {
		if !superseded(state, desired) || state.Network == "" || len(state.Aliases) == 0 {
			continue
		}
		if err := e.deps.Runtime.ReplaceNetworkAliases(ctx, state.ID, state.Network, nil); err != nil {
			return fmt.Errorf("deactivate aliases for %s: %w", state.Name, err)
		}
	}
	return nil
}

// waitForHealth polls each candidate with a configured healthcheck until it
// is healthy or its retries are exhausted. Candidates without a healthcheck
// are not gated here; kamal-proxy still health-gates its own cutover.
func (e *Engine) waitForHealth(ctx context.Context, desired planner.DesiredState, containers []planner.Container) error {
	checked := make([]planner.Container, 0, len(containers))
	for _, container := range containers {
		if container.Healthcheck != nil {
			checked = append(checked, container)
		}
	}
	if len(checked) == 0 {
		return nil
	}
	if e.deps.Health == nil {
		return fmt.Errorf("health checker is required to cut over proxied containers")
	}

	for _, container := range checked {
		interval, retries := healthPolicy(container.Healthcheck)
		timeout := healthTimeout(container.Healthcheck)

		healthy := false
		for attempt := 0; attempt < retries; attempt++ {
			addresses, err := e.containerAddresses(ctx, desired)
			if err != nil {
				return err
			}
			target := health.Target{
				ContainerName: container.Name,
				Address:       healthAddress(addresses[container.Name], healthPort(container)),
				Port:          healthPort(container),
				Path:          healthPath(container),
			}
			checkCtx := ctx
			cancel := func() {}
			if timeout > 0 {
				checkCtx, cancel = context.WithTimeout(ctx, timeout)
			}
			status, err := e.deps.Health.Check(checkCtx, target)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					return err
				}
			}
			if status == health.Healthy {
				healthy = true
				break
			}
			if attempt < retries-1 {
				if err := e.deps.Sleeper.Sleep(ctx, interval); err != nil {
					return err
				}
			}
		}
		if !healthy {
			return fmt.Errorf("container %s: %w", container.Name, ErrCandidateUnhealthy)
		}
	}
	return nil
}

func (e *Engine) containerAddresses(ctx context.Context, desired planner.DesiredState) (map[string]string, error) {
	states, err := e.listManaged(ctx, desired)
	if err != nil {
		return nil, err
	}
	addresses := make(map[string]string, len(states))
	for _, state := range states {
		addresses[state.Name] = state.IPAddress
	}
	return addresses, nil
}

func healthAddress(ip string, port int) string {
	if ip == "" || port <= 0 {
		return ""
	}
	return fmt.Sprintf("http://%s:%d", ip, port)
}

func (e *Engine) switchTraffic(ctx context.Context, desired planner.DesiredState, primary []planner.Container) error {
	if len(primary) == 0 || e.deps.Proxy == nil {
		return nil
	}

	byRole := map[string][]proxy.Target{}
	for _, container := range primary {
		byRole[container.Role] = append(byRole[container.Role], proxy.Target{
			Service:       desired.Service,
			Destination:   desired.Destination,
			Role:          container.Role,
			ContainerName: container.Name,
			Port:          healthPort(container),
			HealthPath:    healthPath(container),
		})
	}

	roles := make([]string, 0, len(byRole))
	for role := range byRole {
		roles = append(roles, role)
	}
	sort.Strings(roles)

	opts := routeOptions(desired.Proxy)
	for _, role := range roles {
		if err := e.deps.Proxy.SetTargets(ctx, desired.Service, desired.Destination, role, byRole[role], opts); err != nil {
			return err
		}
	}
	return nil
}

func routeOptions(route planner.ProxyRoute) proxy.RouteOptions {
	opts := proxy.RouteOptions{
		Hosts: append([]string(nil), route.Hosts...),
		TLS:   route.SSL,
	}
	if parsed, err := time.ParseDuration(route.DeployTimeout); err == nil && parsed > 0 {
		opts.DeployTimeout = parsed
	}
	if parsed, err := time.ParseDuration(route.DrainTimeout); err == nil && parsed > 0 {
		opts.DrainTimeout = parsed
	}
	return opts
}

func (e *Engine) removeContainers(ctx context.Context, desired planner.DesiredState, containers []planner.Container) error {
	if len(containers) == 0 {
		return nil
	}
	states, err := e.listManaged(ctx, desired)
	if err != nil {
		return err
	}
	byName := map[string]runtime.ContainerState{}
	for _, state := range states {
		byName[state.Name] = state
	}

	var errs []error
	for _, container := range containers {
		state, ok := byName[container.Name]
		if !ok {
			continue
		}
		if state.Running {
			if err := e.deps.Runtime.StopContainer(ctx, state.ID, stopTimeout); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if err := e.deps.Runtime.RemoveContainer(ctx, state.ID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// retireOldVersions stops the containers the desired state supersedes and
// prunes them beyond retain_containers (which counts the current one).
// Application containers are retained per version. Dependencies are retained
// per dependency, counting its earlier specs.
func (e *Engine) retireOldVersions(ctx context.Context, desired planner.DesiredState, existing []runtime.ContainerState, removedImages *[]runtime.Image) error {
	groups := map[string][]runtime.ContainerState{}
	for _, state := range existing {
		if isDependency(state) {
			if superseded(state, desired) {
				groups["dependency:"+state.Labels["serve.role"]] = append(groups["dependency:"+state.Labels["serve.role"]], state)
			}
			continue
		}
		version := state.Labels["serve.version"]
		if version == "" || version == desired.Version {
			continue
		}
		groups["version"] = append(groups["version"], state)
	}

	scopes := make([]string, 0, len(groups))
	for scope := range groups {
		scopes = append(scopes, scope)
	}
	sort.Strings(scopes)
	for _, scope := range scopes {
		generation := func(state runtime.ContainerState) string { return state.Name }
		if scope == "version" {
			generation = func(state runtime.ContainerState) string { return state.Labels["serve.version"] }
		}
		if err := e.retire(ctx, desired, groups[scope], generation, removedImages); err != nil {
			return err
		}
	}
	return nil
}

// retire stops every given container and removes those whose generation is
// not among the newest retained ones. A retained dependency also loses its
// Docker restart policy: Docker restarts a stopped "always" container when
// the daemon restarts, which would run it next to its replacement on the same
// volume or host port. Reactivating a retained spec recreates its container,
// which restores the configured policy.
func (e *Engine) retire(ctx context.Context, desired planner.DesiredState, states []runtime.ContainerState, generation func(runtime.ContainerState) string, removedImages *[]runtime.Image) error {
	byGeneration := map[string][]runtime.ContainerState{}
	for _, state := range states {
		byGeneration[generation(state)] = append(byGeneration[generation(state)], state)
	}

	generations := make([]string, 0, len(byGeneration))
	for name := range byGeneration {
		generations = append(generations, name)
	}
	sort.Slice(generations, func(i, j int) bool {
		newestI := newestCreation(byGeneration[generations[i]])
		newestJ := newestCreation(byGeneration[generations[j]])
		if newestI.Equal(newestJ) {
			return generations[i] > generations[j]
		}
		return newestI.After(newestJ)
	})

	keepOld := desired.RetainContainers - 1
	if keepOld < 0 {
		keepOld = 0
	}

	for index, name := range generations {
		for _, state := range byGeneration[name] {
			if state.Running {
				if err := e.deps.Runtime.StopContainer(ctx, state.ID, stopTimeout); err != nil {
					return err
				}
			}
			if index >= keepOld {
				if err := e.deps.Runtime.RemoveContainer(ctx, state.ID); err != nil {
					return err
				}
				*removedImages = append(*removedImages, runtime.Image{Ref: state.Image, ID: state.ImageID})
				continue
			}
			if isDependency(state) && state.Restart.Policy != "" && state.Restart.Policy != "no" {
				if err := e.deps.Runtime.SetRestartPolicy(ctx, state.ID, runtime.RestartPolicy{Policy: "no"}); err != nil {
					return fmt.Errorf("disable restart policy of retained container %s: %w", state.Name, err)
				}
			}
		}
	}
	return nil
}

// removeImages deletes the images this deploy retired, keeping those of the
// rollback baseline. The deploy's outcome is already decided, so a failure is
// reported, not returned.
func (e *Engine) removeImages(ctx context.Context, desired planner.DesiredState, images []runtime.Image) {
	event := healing.LifecycleEvent{Service: desired.Service, Destination: desired.Destination, Version: desired.Version}
	RemoveImages(ctx, e.deps.Runtime, e.deps.Events, event, images, func() ([]planner.DesiredState, error) {
		if e.deps.LastGood == nil {
			return nil, nil
		}
		baseline, err := e.deps.LastGood.LoadLastGood(desired.Service, desired.Destination)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return []planner.DesiredState{baseline}, err
	})
}

func newestCreation(states []runtime.ContainerState) time.Time {
	var newest time.Time
	for _, state := range states {
		if state.CreatedAt.After(newest) {
			newest = state.CreatedAt
		}
	}
	return newest
}

func healthPolicy(check *planner.Healthcheck) (time.Duration, int) {
	interval := defaultHealthInterval
	retries := defaultHealthRetries
	if check == nil {
		return interval, retries
	}
	if check.Interval != "" {
		if parsed, err := time.ParseDuration(check.Interval); err == nil && parsed > 0 {
			interval = parsed
		}
	}
	if check.Retries > 0 {
		retries = check.Retries
	}
	return interval, retries
}

// healthTimeout always returns a positive bound: probes run under the
// reconcile and service locks, so an unconfigured timeout must not let a
// hanging workload stall the agent.
func healthTimeout(check *planner.Healthcheck) time.Duration {
	if check == nil || check.Timeout == "" {
		return health.DefaultProbeTimeout
	}
	timeout, err := time.ParseDuration(check.Timeout)
	if err != nil || timeout <= 0 {
		return health.DefaultProbeTimeout
	}
	return timeout
}

func healthPort(container planner.Container) int {
	if container.Healthcheck != nil && container.Healthcheck.Port > 0 {
		return container.Healthcheck.Port
	}
	if len(container.Ports) > 0 {
		return container.Ports[0].ContainerPort
	}
	return 0
}

func healthPath(container planner.Container) string {
	if container.Healthcheck != nil {
		return container.Healthcheck.Path
	}
	return ""
}

type realSleeper struct{}

func (realSleeper) Sleep(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
