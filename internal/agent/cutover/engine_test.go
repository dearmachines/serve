package cutover_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/uptimenine/serve/internal/agent/cutover"
	"github.com/uptimenine/serve/internal/agent/healing"
	"github.com/uptimenine/serve/internal/agent/health"
	fakehealth "github.com/uptimenine/serve/internal/agent/health/fake"
	fakeproxy "github.com/uptimenine/serve/internal/agent/proxy/fake"
	"github.com/uptimenine/serve/internal/agent/reconciler"
	agentstate "github.com/uptimenine/serve/internal/agent/state"
	"github.com/uptimenine/serve/internal/planner"
	"github.com/uptimenine/serve/internal/runtime"
	fakeruntime "github.com/uptimenine/serve/internal/runtime/fake"
)

func desiredState(version string, webReplicas int, withWorker bool) planner.DesiredState {
	state := planner.DesiredState{
		Service:          "my-app",
		Destination:      "production",
		Host:             "app1.example.com",
		Version:          version,
		Network:          "serve",
		RetainContainers: 5,
	}
	for replica := 1; replica <= webReplicas; replica++ {
		state.Containers = append(state.Containers, appContainer("web", version, replica, true))
	}
	if withWorker {
		state.Containers = append(state.Containers, appContainer("worker", version, 1, false))
	}
	return state
}

func publishedDependency(role string, version string) planner.Container {
	return planner.Container{
		Name:          fmt.Sprintf("my-app-%s-production-%s-r1", role, version),
		Role:          role,
		ContainerType: "accessory",
		Image:         "redis:8-alpine",
		Ports: []planner.Port{{
			Name:          "tcp",
			ContainerPort: 6379,
			HostPort:      16379,
			HostIP:        "127.0.0.1",
		}},
		Replica: 1,
		Labels: map[string]string{
			"serve.managed":        "true",
			"serve.service":        "my-app",
			"serve.destination":    "production",
			"serve.role":           role,
			"serve.version":        version,
			"serve.replica":        "1",
			"serve.container_type": "accessory",
		},
	}
}

func appContainer(role string, version string, replica int, proxied bool) planner.Container {
	container := planner.Container{
		Name:          fmt.Sprintf("my-app-%s-production-%s-r%d", role, version, replica),
		Role:          role,
		ContainerType: "app",
		Image:         "ghcr.io/acme/my-app:" + version,
		Replica:       replica,
		Proxy:         proxied,
		Labels: map[string]string{
			"serve.managed":        "true",
			"serve.service":        "my-app",
			"serve.destination":    "production",
			"serve.role":           role,
			"serve.version":        version,
			"serve.replica":        strconv.Itoa(replica),
			"serve.container_type": "app",
		},
	}
	if proxied {
		container.Ports = []planner.Port{{Name: "http", ContainerPort: 3000}}
		container.Healthcheck = &planner.Healthcheck{Type: "http", Path: "/up", Port: 3000, Interval: "1ms", Retries: 3}
	}
	return container
}

type env struct {
	rt      *fakeruntime.Runtime
	checker *fakehealth.Checker
	proxy   *fakeproxy.Manager
	store   *agentstate.Store
	engine  *cutover.Engine
}

func newEnv(t *testing.T) *env {
	t.Helper()
	rt := fakeruntime.NewRuntime()
	checker := fakehealth.NewChecker()
	proxyManager := fakeproxy.NewManager()
	store := agentstate.NewStore(t.TempDir())
	engine := cutover.New(cutover.Deps{
		Runtime:  rt,
		Starter:  reconciler.New(rt),
		Health:   checker,
		Proxy:    proxyManager,
		LastGood: store,
		Sleeper:  noopSleeper{},
	})
	return &env{rt: rt, checker: checker, proxy: proxyManager, store: store, engine: engine}
}

// deploy runs a full healthy deploy of version so tests can start from a
// serving old version.
func (e *env) deploy(t *testing.T, desired planner.DesiredState) {
	t.Helper()
	for _, container := range desired.Containers {
		e.checker.SetStatus(container.Name, health.Healthy)
	}
	if err := e.engine.Apply(context.Background(), desired); err != nil {
		t.Fatalf("deploy %s: %v", desired.Version, err)
	}
}

// commit deploys and then records the desired state the way the agent does,
// so the next deploy sees it as the current version and makes it the rollback
// baseline.
func (e *env) commit(t *testing.T, desired planner.DesiredState) {
	t.Helper()
	e.deploy(t, desired)
	if err := e.store.SaveDesired(desired); err != nil {
		t.Fatalf("save desired %s: %v", desired.Version, err)
	}
}

func (e *env) containersByVersion(t *testing.T, version string) []runtime.ContainerState {
	t.Helper()
	states, err := e.rt.ListContainers(context.Background(), runtime.ContainerFilters{Labels: map[string]string{
		"serve.managed": "true",
		"serve.version": version,
	}})
	if err != nil {
		t.Fatalf("ListContainers: %v", err)
	}
	return states
}

func (e *env) containerByRole(t *testing.T, version string, role string) runtime.ContainerState {
	t.Helper()
	for _, state := range e.containersByVersion(t, version) {
		if state.Labels["serve.role"] == role {
			return state
		}
	}
	t.Fatalf("container for version %s and role %s not found", version, role)
	return runtime.ContainerState{}
}

func TestHealthyCandidateCutsOverAndStopsOldVersion(t *testing.T) {
	env := newEnv(t)
	env.deploy(t, desiredState("abc123", 2, true))

	desired := desiredState("def456", 2, true)
	for _, container := range desired.Containers {
		env.checker.SetStatus(container.Name, health.Healthy)
	}
	if err := env.engine.Apply(context.Background(), desired); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	targets := env.proxy.Targets()
	if len(targets) != 2 {
		t.Fatalf("expected 2 routed targets after cutover, got %+v", targets)
	}
	for _, target := range targets {
		if target.ContainerName != "my-app-web-production-def456-r1" && target.ContainerName != "my-app-web-production-def456-r2" {
			t.Fatalf("old version still routed: %+v", target)
		}
	}

	for _, state := range env.containersByVersion(t, "abc123") {
		if state.Running {
			t.Fatalf("old container %s still running after cutover", state.Name)
		}
	}
	for _, state := range env.containersByVersion(t, "def456") {
		if !state.Running {
			t.Fatalf("new container %s not running", state.Name)
		}
	}

	lastGood, err := env.store.LoadLastGood("my-app", "production")
	if err != nil {
		t.Fatalf("LoadLastGood: %v", err)
	}
	if lastGood.Version != "def456" {
		t.Fatalf("last-good version = %q, want def456", lastGood.Version)
	}
}

func TestAliasedCandidateActivatesOnlyAfterHealthAndReplacesOldAlias(t *testing.T) {
	env := newEnv(t)
	current := desiredState("abc123", 1, false)
	current.Containers[0].Aliases = []string{"api"}
	env.deploy(t, current)

	candidate := desiredState("def456", 1, false)
	candidate.Containers[0].Aliases = []string{"api"}
	env.checker.SetStatus(candidate.Containers[0].Name, health.Healthy)
	if err := env.engine.Apply(context.Background(), candidate); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	created, ok := env.rt.CreatedSpec(candidate.Containers[0].Name)
	if !ok {
		t.Fatalf("candidate create spec was not recorded")
	}
	if len(created.Aliases) != 0 {
		t.Fatalf("candidate aliases were exposed before health gate: %#v", created.Aliases)
	}
	active := env.containersByVersion(t, "def456")
	if len(active) != 1 || !reflect.DeepEqual(active[0].Aliases, []string{"api"}) {
		t.Fatalf("active candidate aliases = %+v", active)
	}
	old := env.containersByVersion(t, "abc123")
	if len(old) != 1 || len(old[0].Aliases) != 0 {
		t.Fatalf("old version retained service aliases after cutover: %+v", old)
	}
}

func TestUnhealthyAliasedCandidateNeverActivatesAlias(t *testing.T) {
	env := newEnv(t)
	current := desiredState("abc123", 1, false)
	current.Containers[0].Aliases = []string{"api"}
	env.deploy(t, current)

	candidate := desiredState("def456", 1, false)
	candidate.Containers[0].Aliases = []string{"api"}
	env.checker.SetStatus(candidate.Containers[0].Name, health.Unhealthy)

	err := env.engine.Apply(context.Background(), candidate)
	if !errors.Is(err, cutover.ErrCandidateUnhealthy) {
		t.Fatalf("Apply error = %v, want ErrCandidateUnhealthy", err)
	}
	created, ok := env.rt.CreatedSpec(candidate.Containers[0].Name)
	if !ok {
		t.Fatalf("candidate create spec was not recorded")
	}
	if len(created.Aliases) != 0 {
		t.Fatalf("unhealthy candidate received aliases: %#v", created.Aliases)
	}
	old := env.containersByVersion(t, "abc123")
	if len(old) != 1 || !reflect.DeepEqual(old[0].Aliases, []string{"api"}) {
		t.Fatalf("old version lost its aliases after failed deploy: %+v", old)
	}
}

func TestAliasedDeployCanMoveToDifferentPrivateNetwork(t *testing.T) {
	env := newEnv(t)
	current := desiredState("abc123", 1, false)
	current.Network = "serve-old"
	current.Containers[0].Aliases = []string{"api"}
	env.deploy(t, current)

	candidate := desiredState("def456", 1, false)
	candidate.Network = "serve-new"
	candidate.Containers[0].Aliases = []string{"api"}
	env.checker.SetStatus(candidate.Containers[0].Name, health.Healthy)

	if err := env.engine.Apply(context.Background(), candidate); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	active := env.containersByVersion(t, "def456")
	if len(active) != 1 || active[0].Network != "serve-new" || !reflect.DeepEqual(active[0].Aliases, []string{"api"}) {
		t.Fatalf("candidate network aliases = %+v", active)
	}
	old := env.containersByVersion(t, "abc123")
	if len(old) != 1 || old[0].Running || len(old[0].Aliases) != 0 {
		t.Fatalf("old network aliases were not retired: %+v", old)
	}
}

func TestAliasActivationRejectsAnotherServiceOwner(t *testing.T) {
	env := newEnv(t)
	foreignID, err := env.rt.CreateContainer(context.Background(), runtime.ContainerSpec{
		Name:    "other-api-production-v1-r1",
		Image:   "other:v1",
		Network: "serve",
		Aliases: []string{"api"},
		Labels: map[string]string{
			"serve.managed":     "true",
			"serve.service":     "other",
			"serve.destination": "production",
			"serve.role":        "web",
			"serve.version":     "v1",
		},
	})
	if err != nil {
		t.Fatalf("create foreign container: %v", err)
	}
	if err := env.rt.StartContainer(context.Background(), foreignID); err != nil {
		t.Fatalf("start foreign container: %v", err)
	}

	desired := desiredState("abc123", 1, false)
	desired.Containers[0].Aliases = []string{"api"}
	env.checker.SetStatus(desired.Containers[0].Name, health.Healthy)

	err = env.engine.Apply(context.Background(), desired)
	if err == nil || !strings.Contains(err.Error(), `network alias "api" is already owned by other/web`) {
		t.Fatalf("Apply error = %v, want conflicting alias owner", err)
	}
	if candidates := env.containersByVersion(t, "abc123"); len(candidates) != 0 {
		t.Fatalf("candidate survived alias conflict: %+v", candidates)
	}
	foreign, err := env.rt.InspectContainer(context.Background(), foreignID)
	if err != nil || !foreign.Running || !reflect.DeepEqual(foreign.Aliases, []string{"api"}) {
		t.Fatalf("foreign alias owner changed: state=%+v error=%v", foreign, err)
	}
}

func TestAliasActivationRejectsStoppedOwnerOfAnotherService(t *testing.T) {
	env := newEnv(t)
	// A crashed container still holds its alias and will get it back when healed.
	if _, err := env.rt.CreateContainer(context.Background(), runtime.ContainerSpec{
		Name:    "other-api-production-v1-r1",
		Image:   "other:v1",
		Network: "serve",
		Aliases: []string{"api"},
		Labels: map[string]string{
			"serve.managed":     "true",
			"serve.service":     "other",
			"serve.destination": "production",
			"serve.role":        "web",
			"serve.version":     "v1",
		},
	}); err != nil {
		t.Fatalf("create stopped foreign container: %v", err)
	}

	desired := desiredState("abc123", 1, false)
	desired.Containers[0].Aliases = []string{"api"}
	env.checker.SetStatus(desired.Containers[0].Name, health.Healthy)

	err := env.engine.Apply(context.Background(), desired)
	if err == nil || !strings.Contains(err.Error(), `network alias "api" is already owned by other/web`) {
		t.Fatalf("Apply error = %v, want stopped owner to keep its alias", err)
	}
}

func TestUnhealthyAliasedDependentKeepsOldVersionServing(t *testing.T) {
	env := newEnv(t)
	current := desiredState("abc123", 1, true)
	current.Containers[1].Aliases = []string{"jobs"}
	current.Containers[1].Healthcheck = &planner.Healthcheck{Type: "http", Path: "/up", Port: 4000, Interval: "1ms", Retries: 1}
	env.deploy(t, current)

	candidate := desiredState("def456", 1, true)
	candidate.Containers[1].Aliases = []string{"jobs"}
	candidate.Containers[1].Healthcheck = &planner.Healthcheck{Type: "http", Path: "/up", Port: 4000, Interval: "1ms", Retries: 1}
	env.checker.SetStatus(candidate.Containers[0].Name, health.Healthy)
	env.checker.SetStatus(candidate.Containers[1].Name, health.Unhealthy)

	err := env.engine.Apply(context.Background(), candidate)
	if !errors.Is(err, cutover.ErrCandidateUnhealthy) {
		t.Fatalf("Apply error = %v, want aliased dependent health failure", err)
	}
	if candidates := env.containersByVersion(t, "def456"); len(candidates) != 0 {
		t.Fatalf("failed candidate containers were not cleaned up: %+v", candidates)
	}
	old := env.containersByVersion(t, "abc123")
	if len(old) != 2 || !old[0].Running || !old[1].Running {
		t.Fatalf("old version did not remain running: %+v", old)
	}
}

func TestEquivalentDesiredStateDoesNotOverwritePreviousRollbackVersion(t *testing.T) {
	env := newEnv(t)
	current := desiredState("v2", 1, false)
	if err := env.store.SaveDesired(current); err != nil {
		t.Fatalf("save current desired state: %v", err)
	}
	if err := env.store.SaveLastGood(desiredState("v1", 1, false)); err != nil {
		t.Fatalf("save previous rollback state: %v", err)
	}
	current.Proxy.Hosts = []string{}
	env.checker.SetStatus(current.Containers[0].Name, health.Healthy)

	if err := env.engine.Apply(context.Background(), current); err != nil {
		t.Fatalf("Apply equivalent state: %v", err)
	}

	lastGood, err := env.store.LoadLastGood("my-app", "production")
	if err != nil {
		t.Fatalf("load rollback state: %v", err)
	}
	if lastGood.Version != "v1" {
		t.Fatalf("equivalent reconcile replaced rollback version with %q", lastGood.Version)
	}
}

func TestUnhealthyCandidateKeepsOldVersionServing(t *testing.T) {
	env := newEnv(t)
	env.deploy(t, desiredState("abc123", 1, false))

	desired := desiredState("def456", 1, false)
	env.checker.SetStatus("my-app-web-production-def456-r1", health.Unhealthy)

	err := env.engine.Apply(context.Background(), desired)
	if !errors.Is(err, cutover.ErrCandidateUnhealthy) {
		t.Fatalf("Apply error = %v, want ErrCandidateUnhealthy", err)
	}

	targets := env.proxy.Targets()
	if len(targets) != 1 || targets[0].ContainerName != "my-app-web-production-abc123-r1" {
		t.Fatalf("old version must keep serving, routed targets: %+v", targets)
	}

	old := env.containersByVersion(t, "abc123")
	if len(old) != 1 || !old[0].Running {
		t.Fatalf("old container must stay running, got %+v", old)
	}
	if candidates := env.containersByVersion(t, "def456"); len(candidates) != 0 {
		t.Fatalf("failed candidates must be cleaned up, got %+v", candidates)
	}

	if _, err := env.store.LoadLastGood("my-app", "production"); err == nil {
		lastGood, _ := env.store.LoadLastGood("my-app", "production")
		if lastGood.Version == "def456" {
			t.Fatalf("failed deploy must not be recorded as last-good")
		}
	}
}

func TestCandidateStartupFailureCleansUpContainersStartedEarlier(t *testing.T) {
	env := newEnv(t)
	starter := &failingStarter{delegate: reconciler.New(env.rt), failAt: 2}
	engine := cutover.New(cutover.Deps{
		Runtime: env.rt, Starter: starter, Health: env.checker,
		Proxy: env.proxy, LastGood: env.store, Sleeper: noopSleeper{},
	})
	desired := desiredState("abc123", 2, false)

	err := engine.Apply(context.Background(), desired)

	if err == nil || !strings.Contains(err.Error(), "start failed") {
		t.Fatalf("Apply error = %v, want startup failure", err)
	}
	if candidates := env.containersByVersion(t, "abc123"); len(candidates) != 0 {
		t.Fatalf("partially started candidates were not cleaned up: %+v", candidates)
	}
}

type failingStarter struct {
	delegate *reconciler.Reconciler
	calls    int
	failAt   int
}

func (s *failingStarter) EnsureContainer(ctx context.Context, desired planner.DesiredState, container planner.Container) (reconciler.EnsureResult, error) {
	s.calls++
	if s.calls == s.failAt {
		return reconciler.EnsureResult{}, errors.New("start failed")
	}
	return s.delegate.EnsureContainer(ctx, desired, container)
}

func TestDependentStartupFailureKeepsOldVersionServing(t *testing.T) {
	env := newEnv(t)
	env.deploy(t, desiredState("abc123", 1, true))

	starter := &failingStarter{delegate: reconciler.New(env.rt), failAt: 2}
	engine := cutover.New(cutover.Deps{
		Runtime: env.rt, Starter: starter, Health: env.checker,
		Proxy: env.proxy, LastGood: env.store, Sleeper: noopSleeper{},
	})
	candidate := desiredState("def456", 1, true)
	env.checker.SetStatus(candidate.Containers[0].Name, health.Healthy)

	err := engine.Apply(context.Background(), candidate)

	if err == nil || !strings.Contains(err.Error(), "start failed") {
		t.Fatalf("Apply error = %v, want dependent startup failure", err)
	}
	targets := env.proxy.Targets()
	if len(targets) != 1 || targets[0].ContainerName != "my-app-web-production-abc123-r1" {
		t.Fatalf("dependent failure changed serving version: %+v", targets)
	}
	if candidates := env.containersByVersion(t, "def456"); len(candidates) != 0 {
		t.Fatalf("failed candidate containers were not cleaned up: %+v", candidates)
	}
}

func TestPublishedDependencyStopsOldPortOwnerBeforeStartingCandidate(t *testing.T) {
	env := newEnv(t)
	current := desiredState("abc123", 1, false)
	current.Containers = append(current.Containers, publishedDependency("redis", current.Version))
	env.deploy(t, current)
	oldDependency := env.containerByRole(t, current.Version, "redis")

	candidate := desiredState("def456", 1, false)
	candidate.Containers = append(candidate.Containers, publishedDependency("redis", candidate.Version))
	env.checker.SetStatus(candidate.Containers[0].Name, health.Healthy)
	env.rt.ClearOperations()

	if err := env.engine.Apply(context.Background(), candidate); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	operations := env.rt.Operations()
	stopOld := operationIndex(operations, "stop_container:"+string(oldDependency.ID))
	createCandidate := operationIndex(operations, "create_container:"+candidate.Containers[1].Name)
	if stopOld < 0 || createCandidate < 0 || stopOld > createCandidate {
		t.Fatalf("published dependency was not handed off before candidate start: %v", operations)
	}
}

func TestPublishedDependencyStartupFailureRestartsOldPortOwner(t *testing.T) {
	env := newEnv(t)
	current := desiredState("abc123", 1, false)
	current.Containers = append(current.Containers, publishedDependency("redis", current.Version))
	env.deploy(t, current)
	oldDependency := env.containerByRole(t, current.Version, "redis")

	starter := &failingStarter{delegate: reconciler.New(env.rt), failAt: 2}
	engine := cutover.New(cutover.Deps{
		Runtime: env.rt, Starter: starter, Health: env.checker,
		Proxy: env.proxy, LastGood: env.store, Sleeper: noopSleeper{},
	})
	candidate := desiredState("def456", 1, false)
	candidate.Containers = append(candidate.Containers, publishedDependency("redis", candidate.Version))
	env.checker.SetStatus(candidate.Containers[0].Name, health.Healthy)
	env.rt.ClearOperations()

	err := engine.Apply(context.Background(), candidate)

	if err == nil || !strings.Contains(err.Error(), "start failed") {
		t.Fatalf("Apply error = %v, want dependency startup failure", err)
	}
	old := env.containersByVersion(t, current.Version)
	if len(old) != 2 || !old[0].Running || !old[1].Running {
		t.Fatalf("old version was not restored after published dependency failure: %+v", old)
	}
	operations := env.rt.Operations()
	stopOld := operationIndex(operations, "stop_container:"+string(oldDependency.ID))
	restartOld := operationIndexAfter(operations, "start_container:"+string(oldDependency.ID), stopOld+1)
	if stopOld < 0 || restartOld < 0 {
		t.Fatalf("old published dependency was not stopped and restarted: %v", operations)
	}
}

func TestPostCutoverAliasCleanupFailureKeepsNewVersionServing(t *testing.T) {
	env := newEnv(t)
	current := desiredState("abc123", 1, false)
	current.Containers[0].Aliases = []string{"api"}
	current.Containers = append(current.Containers, publishedDependency("redis", current.Version))
	env.deploy(t, current)
	oldDependency := env.containerByRole(t, current.Version, "redis")

	engine := cutover.New(cutover.Deps{
		Runtime: &failingAliasCleanupRuntime{Runtime: env.rt}, Starter: reconciler.New(env.rt),
		Health: env.checker, Proxy: env.proxy, LastGood: env.store, Sleeper: noopSleeper{},
	})
	candidate := desiredState("def456", 1, false)
	candidate.Containers[0].Aliases = []string{"api"}
	candidate.Containers = append(candidate.Containers, publishedDependency("redis", candidate.Version))
	env.checker.SetStatus(candidate.Containers[0].Name, health.Healthy)
	env.rt.ClearOperations()

	err := engine.Apply(context.Background(), candidate)

	if err == nil || !strings.Contains(err.Error(), "alias cleanup failed") {
		t.Fatalf("Apply error = %v, want alias cleanup failure", err)
	}
	active := env.containersByVersion(t, candidate.Version)
	if len(active) != 2 || !active[0].Running || !active[1].Running {
		t.Fatalf("new version was torn down after post-cutover cleanup failure: %+v", active)
	}
	if restart := operationIndex(env.rt.Operations(), "start_container:"+string(oldDependency.ID)); restart >= 0 {
		t.Fatalf("old published dependency was restarted after traffic had switched: %v", env.rt.Operations())
	}
}

// failingAliasCleanupRuntime fails only the alias-clearing call the engine
// makes against old containers after traffic has switched.
type failingAliasCleanupRuntime struct {
	*fakeruntime.Runtime
}

func (r *failingAliasCleanupRuntime) ReplaceNetworkAliases(ctx context.Context, id runtime.ContainerID, network string, aliases []string) error {
	if len(aliases) == 0 {
		return errors.New("alias cleanup failed")
	}
	return r.Runtime.ReplaceNetworkAliases(ctx, id, network, aliases)
}

func operationIndex(operations []string, want string) int {
	return operationIndexAfter(operations, want, 0)
}

func operationIndexAfter(operations []string, want string, start int) int {
	for index := start; index < len(operations); index++ {
		if operations[index] == want {
			return index
		}
	}
	return -1
}

func TestDependentRolesBootOnlyAfterPrimaryRoleHealthy(t *testing.T) {
	env := newEnv(t)

	desired := desiredState("abc123", 1, true)
	env.checker.SetStatus("my-app-web-production-abc123-r1", health.Unhealthy)

	err := env.engine.Apply(context.Background(), desired)
	if !errors.Is(err, cutover.ErrCandidateUnhealthy) {
		t.Fatalf("Apply error = %v, want ErrCandidateUnhealthy", err)
	}

	for _, state := range env.containersByVersion(t, "abc123") {
		if state.Labels["serve.role"] == "worker" {
			t.Fatalf("worker booted before primary role became healthy")
		}
	}
}

func TestRetentionKeepsOnlyConfiguredVersions(t *testing.T) {
	env := newEnv(t)

	versions := []string{"v1", "v2", "v3", "v4"}
	for _, version := range versions {
		desired := desiredState(version, 1, false)
		desired.RetainContainers = 2
		env.deploy(t, desired)
	}

	if running := env.containersByVersion(t, "v4"); len(running) != 1 || !running[0].Running {
		t.Fatalf("current version must run, got %+v", running)
	}
	if retained := env.containersByVersion(t, "v3"); len(retained) != 1 || retained[0].Running {
		t.Fatalf("previous version must be retained stopped, got %+v", retained)
	}
	for _, version := range []string{"v1", "v2"} {
		if stale := env.containersByVersion(t, version); len(stale) != 0 {
			t.Fatalf("version %s must be pruned per retain_containers, got %+v", version, stale)
		}
	}
}

func TestRetentionRemovesImagesOfPrunedVersions(t *testing.T) {
	env := newEnv(t)

	for _, version := range []string{"v1", "v2", "v3", "v4"} {
		desired := desiredState(version, 1, false)
		desired.RetainContainers = 2
		env.deploy(t, desired)
	}

	images := env.rt.Images()
	for _, kept := range []string{"ghcr.io/acme/my-app:v3", "ghcr.io/acme/my-app:v4"} {
		if !images[kept] {
			t.Fatalf("image %s of a retained version was removed: %v", kept, images)
		}
	}
	for _, pruned := range []string{"ghcr.io/acme/my-app:v1", "ghcr.io/acme/my-app:v2"} {
		if images[pruned] {
			t.Fatalf("image %s of a pruned version was kept: %v", pruned, images)
		}
	}
}

func TestRetentionKeepsImagesStillUsedByOtherContainers(t *testing.T) {
	env := newEnv(t)

	for _, version := range []string{"v1", "v2", "v3"} {
		desired := desiredState(version, 1, false)
		desired.RetainContainers = 1
		desired.Containers = append(desired.Containers, publishedDependency("redis", version))
		env.deploy(t, desired)
	}

	if !env.rt.Images()["redis:8-alpine"] {
		t.Fatalf("image shared with the current version was removed: %v", env.rt.Images())
	}
}

func TestImageRemovalFailureDoesNotFailDeploy(t *testing.T) {
	env := newEnv(t)
	sink := &recordingSink{}
	engine := cutover.New(cutover.Deps{
		Runtime:  env.rt,
		Starter:  reconciler.New(env.rt),
		Health:   env.checker,
		Proxy:    env.proxy,
		LastGood: env.store,
		Events:   sink,
		Sleeper:  noopSleeper{},
	})
	env.engine = engine

	for _, version := range []string{"v1", "v2"} {
		desired := desiredState(version, 1, false)
		desired.RetainContainers = 1
		env.commit(t, desired)
	}
	env.rt.SetRemoveImageError(errors.New("disk busy"))
	third := desiredState("v3", 1, false)
	third.RetainContainers = 1
	env.commit(t, third)

	if stale := env.containersByVersion(t, "v2"); len(stale) != 0 {
		t.Fatalf("retired containers must still be removed, got %+v", stale)
	}
	if len(sink.events) != 1 || sink.events[0].Name != "image_removal_failed" || sink.events[0].Image != "ghcr.io/acme/my-app:v1" {
		t.Fatalf("expected one image_removal_failed event, got %+v", sink.events)
	}
}

func TestRetentionKeepsRollbackImageUntilBaselineAdvances(t *testing.T) {
	env := newEnv(t)

	for _, version := range []string{"v1", "v2"} {
		desired := desiredState(version, 1, false)
		desired.RetainContainers = 1
		env.commit(t, desired)
	}
	if images := env.rt.Images(); !images["ghcr.io/acme/my-app:v1"] || !images["ghcr.io/acme/my-app:v2"] {
		t.Fatalf("rollback to v1 needs its image after its container is retired: %v", images)
	}

	third := desiredState("v3", 1, false)
	third.RetainContainers = 1
	env.commit(t, third)
	images := env.rt.Images()
	if images["ghcr.io/acme/my-app:v1"] {
		t.Fatalf("image of a superseded rollback baseline was kept: %v", images)
	}
	if !images["ghcr.io/acme/my-app:v2"] || !images["ghcr.io/acme/my-app:v3"] {
		t.Fatalf("images of the current version and rollback baseline must stay: %v", images)
	}
}

func TestRetentionKeepsImageWhoseTagMoved(t *testing.T) {
	env := newEnv(t)

	for _, version := range []string{"v1", "v2"} {
		desired := desiredState(version, 1, false)
		desired.RetainContainers = 2
		env.commit(t, desired)
	}
	// Something re-pulled v1's tag, which now names an image no container
	// has run yet. Retiring v1 must not delete that newer image.
	env.rt.MoveImage("ghcr.io/acme/my-app:v1", "sha256:repushed")
	for _, version := range []string{"v3", "v4"} {
		desired := desiredState(version, 1, false)
		desired.RetainContainers = 2
		env.commit(t, desired)
	}

	images := env.rt.Images()
	if !images["ghcr.io/acme/my-app:v1"] {
		t.Fatalf("reference that moved to another image was removed: %v", images)
	}
	if images["ghcr.io/acme/my-app:v2"] {
		t.Fatalf("image of a pruned version was kept: %v", images)
	}
}

func TestRetirementFailureStillRemovesImagesOfRemovedContainers(t *testing.T) {
	env := newEnv(t)

	for _, version := range []string{"v1", "v2", "v3"} {
		env.commit(t, desiredState(version, 1, false))
	}
	// Lowering retention prunes v2 and then v1. v2's container is removed
	// before v1's removal fails, and no later deploy can rediscover v2's image.
	env.rt.SetRemoveContainerError(appContainer("web", "v1", 1, true).Name, errors.New("device busy"))
	desired := desiredState("v4", 1, false)
	desired.RetainContainers = 1
	for _, container := range desired.Containers {
		env.checker.SetStatus(container.Name, health.Healthy)
	}
	if err := env.engine.Apply(context.Background(), desired); err == nil {
		t.Fatal("a failed container removal must fail the deploy")
	}

	if removed := env.containersByVersion(t, "v2"); len(removed) != 0 {
		t.Fatalf("v2 must be removed before the failure, got %+v", removed)
	}
	if images := env.rt.Images(); images["ghcr.io/acme/my-app:v2"] {
		t.Fatalf("image of a container removed before the failure was orphaned: %v", images)
	}
}

type recordingSink struct {
	events []healing.LifecycleEvent
}

func (s *recordingSink) Emit(_ context.Context, event healing.LifecycleEvent) error {
	s.events = append(s.events, event)
	return nil
}

func TestCandidateBecomesHealthyAfterPolling(t *testing.T) {
	env := newEnv(t)

	checker := &flakyChecker{healthyAfter: 3}
	engine := cutover.New(cutover.Deps{
		Runtime:  env.rt,
		Starter:  reconciler.New(env.rt),
		Health:   checker,
		Proxy:    env.proxy,
		LastGood: env.store,
		Sleeper:  noopSleeper{},
	})

	if err := engine.Apply(context.Background(), desiredState("abc123", 1, false)); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if checker.checks < 3 {
		t.Fatalf("expected health to be polled until healthy, checks = %d", checker.checks)
	}
	if targets := env.proxy.Targets(); len(targets) != 1 {
		t.Fatalf("expected candidate to be routed once healthy, targets: %+v", targets)
	}
}

type anyDeadlineChecker struct {
	sawNoDeadline bool
}

func (c *anyDeadlineChecker) Check(ctx context.Context, target health.Target) (health.Status, error) {
	if _, ok := ctx.Deadline(); !ok {
		c.sawNoDeadline = true
	}
	return health.Healthy, nil
}

func TestHealthProbeWithoutConfiguredTimeoutStillHasDeadline(t *testing.T) {
	env := newEnv(t)
	checker := &anyDeadlineChecker{}
	engine := cutover.New(cutover.Deps{
		Runtime:  env.rt,
		Starter:  reconciler.New(env.rt),
		Health:   checker,
		Proxy:    env.proxy,
		LastGood: env.store,
		Sleeper:  noopSleeper{},
	})

	if err := engine.Apply(context.Background(), desiredState("abc123", 1, false)); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if checker.sawNoDeadline {
		t.Fatal("health probe ran without a deadline; a hanging workload could hold the agent locks forever")
	}
}

func TestSwitchTrafficPassesProxyRouteOptions(t *testing.T) {
	env := newEnv(t)

	desired := desiredState("abc123", 1, false)
	desired.Proxy = planner.ProxyRoute{
		Hosts:         []string{"app.example.com"},
		SSL:           true,
		DeployTimeout: "45s",
		DrainTimeout:  "60s",
	}
	env.checker.SetStatus("my-app-web-production-abc123-r1", health.Healthy)

	if err := env.engine.Apply(context.Background(), desired); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	opts := env.proxy.LastRouteOptions()
	if len(opts.Hosts) != 1 || opts.Hosts[0] != "app.example.com" {
		t.Fatalf("route hosts = %#v", opts.Hosts)
	}
	if !opts.TLS {
		t.Fatalf("expected TLS route option, got %#v", opts)
	}
	if opts.DeployTimeout != 45*time.Second || opts.DrainTimeout != 60*time.Second {
		t.Fatalf("route timeouts = %v/%v", opts.DeployTimeout, opts.DrainTimeout)
	}
}

func TestNoConfiguredHealthcheckSkipsHealthWait(t *testing.T) {
	env := newEnv(t)

	desired := desiredState("abc123", 1, false)
	desired.Containers[0].Healthcheck = nil
	// The fake checker reports Unhealthy for unknown containers, so a
	// health wait would fail the deploy.
	if err := env.engine.Apply(context.Background(), desired); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if targets := env.proxy.Targets(); len(targets) != 1 {
		t.Fatalf("expected target routed without a configured healthcheck, got %+v", targets)
	}
}

func TestHealthCheckReceivesContainerAddress(t *testing.T) {
	env := newEnv(t)
	env.rt.SetDefaultIPAddress("172.28.0.5")

	checker := &addressRecordingChecker{}
	engine := cutover.New(cutover.Deps{
		Runtime:  env.rt,
		Starter:  reconciler.New(env.rt),
		Health:   checker,
		Proxy:    env.proxy,
		LastGood: env.store,
		Sleeper:  noopSleeper{},
	})

	if err := engine.Apply(context.Background(), desiredState("abc123", 1, false)); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if checker.lastAddress != "http://172.28.0.5:3000" {
		t.Fatalf("health check address = %q, want http://172.28.0.5:3000", checker.lastAddress)
	}
}

func TestHealthCheckRefreshesContainerAddressBetweenAttempts(t *testing.T) {
	baseRuntime := fakeruntime.NewRuntime()
	baseRuntime.SetDefaultIPAddress("172.28.0.9")
	rt := &addressBecomesAvailableRuntime{Runtime: baseRuntime}
	checker := &addressAvailabilityChecker{}
	proxyManager := fakeproxy.NewManager()
	engine := cutover.New(cutover.Deps{
		Runtime: rt, Starter: reconciler.New(rt), Health: checker,
		Proxy: proxyManager, Sleeper: noopSleeper{},
	})

	if err := engine.Apply(context.Background(), desiredState("abc123", 1, false)); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if checker.checks != 2 {
		t.Fatalf("health checks = %d, want 2", checker.checks)
	}
}

type addressBecomesAvailableRuntime struct {
	runtime.Runtime
	suppressed bool
}

func (r *addressBecomesAvailableRuntime) ListContainers(ctx context.Context, filters runtime.ContainerFilters) ([]runtime.ContainerState, error) {
	states, err := r.Runtime.ListContainers(ctx, filters)
	if err != nil {
		return nil, err
	}
	if len(states) > 0 && !r.suppressed {
		r.suppressed = true
		for i := range states {
			states[i].IPAddress = ""
		}
	}
	return states, nil
}

type addressAvailabilityChecker struct {
	checks int
}

func (c *addressAvailabilityChecker) Check(ctx context.Context, target health.Target) (health.Status, error) {
	_ = ctx
	c.checks++
	if target.Address == "" {
		return health.Unhealthy, nil
	}
	return health.Healthy, nil
}

func TestHealthCheckTimeoutAppliesToEachAttempt(t *testing.T) {
	env := newEnv(t)
	checker := &deadlineChecker{}
	engine := cutover.New(cutover.Deps{
		Runtime: env.rt, Starter: reconciler.New(env.rt), Health: checker,
		Proxy: env.proxy, LastGood: env.store, Sleeper: noopSleeper{},
	})
	desired := desiredState("abc123", 1, false)
	desired.Containers[0].Healthcheck.Timeout = "5ms"
	desired.Containers[0].Healthcheck.Retries = 2

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	err := engine.Apply(ctx, desired)

	if !errors.Is(err, cutover.ErrCandidateUnhealthy) {
		t.Fatalf("Apply error = %v, want ErrCandidateUnhealthy", err)
	}
	if checker.checks != 2 {
		t.Fatalf("health checks = %d, want 2", checker.checks)
	}
	if !checker.sawDeadline {
		t.Fatalf("configured timeout was not applied to health-check context")
	}
}

type deadlineChecker struct {
	checks      int
	sawDeadline bool
}

func (c *deadlineChecker) Check(ctx context.Context, target health.Target) (health.Status, error) {
	_ = target
	c.checks++
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 20*time.Millisecond {
		c.sawDeadline = true
	}
	<-ctx.Done()
	return health.Unhealthy, ctx.Err()
}

type addressRecordingChecker struct {
	lastAddress string
}

func (c *addressRecordingChecker) Check(ctx context.Context, target health.Target) (health.Status, error) {
	_ = ctx
	c.lastAddress = target.Address
	return health.Healthy, nil
}

type flakyChecker struct {
	checks       int
	healthyAfter int
}

func (c *flakyChecker) Check(ctx context.Context, target health.Target) (health.Status, error) {
	_ = ctx
	_ = target
	c.checks++
	if c.checks >= c.healthyAfter {
		return health.Healthy, nil
	}
	return health.Unhealthy, nil
}

type noopSleeper struct{}

func (noopSleeper) Sleep(ctx context.Context, duration time.Duration) error {
	_ = ctx
	_ = duration
	return nil
}
