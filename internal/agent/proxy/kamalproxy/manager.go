package kamalproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/uptimenine/serve/internal/agent/proxy"
	"github.com/uptimenine/serve/internal/runtime"
)

const (
	// DefaultImage pins kamal-proxy v0.10.3 by digest so a moved tag cannot
	// change the proxy that fronts every service.
	DefaultImage         = "basecamp/kamal-proxy:v0.10.3@sha256:0a66b4a1e719abd497c3bdcb15d9210882059688b67c4b7e76691201a785462e"
	DefaultContainerName = "serve-proxy"
	DefaultDeployTimeout = 30 * time.Second
	DefaultDrainTimeout  = 30 * time.Second

	// proxyStopTimeout bounds stopping a proxy that is being replaced.
	proxyStopTimeout = 10 * time.Second
	// stateMigrationTimeout bounds the one-off rewrite of the saved routes.
	stateMigrationTimeout = 30 * time.Second

	// restoreGrace bounds a legacy-route restore beyond its deploy timeout.
	restoreGrace = 10 * time.Second
)

// The proxy keeps its saved routes and certificates on this volume.
const (
	proxyDataVolume = "serve-proxy-data"
	proxyDataPath   = "/home/kamal-proxy/.config/kamal-proxy"
)

// StateMigrationCommand prepares the routes another proxy version saved on
// the data volume for the pinned one. It runs in a one-off container of the
// pinned image, with the volume mounted, before the pinned proxy starts.
//
// kamal-proxy v0.8.4 redirected HTTP to HTTPS whenever TLS was enabled and
// saved no redirect setting. The pinned proxy redirects only when the saved
// route says so, and reads a missing setting as off. Without this step a
// restored TLS route would answer over plaintext HTTP until it is reapplied.
// State that already carries the setting is left untouched, so the command
// is safe to repeat.
func StateMigrationCommand() []string {
	state := proxyDataPath + "/kamal-proxy.state"
	script := `[ ! -f "$1" ] || sed -i '/"tls_redirect"/!s/"tls_enabled":true/"tls_enabled":true,"tls_redirect":true/g' "$1"`
	return []string{"sh", "-c", script, "sh", state}
}

type Options struct {
	Image         string
	ContainerName string
	Network       string
	DeployTimeout time.Duration
	DrainTimeout  time.Duration
}

// Manager implements proxy.Manager by driving a kamal-proxy container
// through docker exec. It boots the proxy container on first use (or adopts
// a running one). kamal-proxy routes a set of targets per service, so the
// manager tracks the full set per service role and deploys it atomically,
// skipping exec calls when the set is unchanged.
type Manager struct {
	runtime runtime.Runtime
	opts    Options

	// mu guards the fields below and proxy discovery. It is never held
	// across a kamal-proxy call: a deploy waits at the proxy's health gate
	// for a workload-controlled time, and one workload must not hold up the
	// routes of the others. Calls for the same route are serialized by its
	// own lock instead.
	mu sync.Mutex
	// routed maps kamal-proxy service name to its target set. A present
	// key with an empty routedService means the service is known-removed.
	routed     map[string]routedService
	routeLocks map[string]*sync.Mutex
	proxyID    runtime.ContainerID
}

type routedService struct {
	addresses  []string // sorted
	healthPath string
	route      proxy.RouteOptions
}

// routeOwner identifies the workload role a route belongs to.
type routeOwner struct {
	service     string
	destination string
	role        string
}

// key names the kamal-proxy route for one role of one service destination.
// Serve identifiers cannot contain "/", so the name is unambiguous;
// kamal-proxy accepts it as a service name.
func (o routeOwner) key() string {
	return o.service + "/" + o.destination + "/" + o.role
}

// legacyName is the pre-destination route name ("service-role") this route
// may need to take over from on upgraded hosts.
func (o routeOwner) legacyName() string {
	return o.service + "-" + o.role
}

func New(rt runtime.Runtime, opts Options) *Manager {
	if opts.Image == "" {
		opts.Image = DefaultImage
	}
	if opts.ContainerName == "" {
		opts.ContainerName = DefaultContainerName
	}
	if opts.DeployTimeout == 0 {
		opts.DeployTimeout = DefaultDeployTimeout
	}
	if opts.DrainTimeout == 0 {
		opts.DrainTimeout = DefaultDrainTimeout
	}
	return &Manager{runtime: rt, opts: opts, routed: map[string]routedService{}, routeLocks: map[string]*sync.Mutex{}}
}

func (m *Manager) AddTarget(ctx context.Context, target proxy.Target) error {
	owner := routeOwner{service: target.Service, destination: target.Destination, role: target.Role}
	return m.update(ctx, owner, func(current routedService, known bool) (routedService, bool) {
		return routedService{
			addresses:  addAddress(current.addresses, address(target)),
			healthPath: firstNonEmpty(target.HealthPath, current.healthPath),
			route:      current.route,
		}, true
	})
}

func (m *Manager) RemoveTarget(ctx context.Context, target proxy.Target) error {
	owner := routeOwner{service: target.Service, destination: target.Destination, role: target.Role}
	return m.update(ctx, owner, func(current routedService, known bool) (routedService, bool) {
		if !known {
			return routedService{}, false
		}
		next := routedService{
			addresses:  removeAddress(current.addresses, address(target)),
			healthPath: current.healthPath,
			route:      current.route,
		}
		// Never let a single-target removal empty the route. Deleting it would
		// free its hostnames, and kamal-proxy then sends them to any host-less
		// catch-all route of another service. Keeping the dead target returns
		// 502 until healing recreates it (Docker DNS resolves the new address).
		// Explicit removal goes through SetTargets with an empty set.
		return next, len(next.addresses) > 0
	})
}

func (m *Manager) SetTargets(ctx context.Context, service string, destination string, role string, targets []proxy.Target, opts proxy.RouteOptions) error {
	owner := routeOwner{service: service, destination: destination, role: role}
	opts.Hosts = append([]string(nil), opts.Hosts...)
	sort.Strings(opts.Hosts)
	return m.update(ctx, owner, func(routedService, bool) (routedService, bool) {
		next := routedService{route: opts}
		for _, target := range targets {
			next.addresses = addAddress(next.addresses, address(target))
			next.healthPath = firstNonEmpty(target.HealthPath, next.healthPath)
		}
		return next, true
	})
}

// update reconciles the routed set for one kamal-proxy service. change
// derives the wanted set from the cached one and reports whether anything is
// to be done. The proxy call is issued even when the set looks unchanged if
// the manager has no knowledge of the service yet (e.g. right after an agent
// restart) or the proxy container was replaced.
func (m *Manager) update(ctx context.Context, owner routeOwner, change func(current routedService, known bool) (routedService, bool)) error {
	key := owner.key()
	route := m.routeLock(key)
	route.Lock()
	defer route.Unlock()

	m.mu.Lock()
	current, known := m.routed[key]
	next, wanted := change(current, known)
	if !wanted {
		m.mu.Unlock()
		return nil
	}
	previousProxyID := m.proxyID
	proxyID, err := m.ensureProxy(ctx)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if known && sameRoutedService(current, next) && previousProxyID != "" && previousProxyID == proxyID {
		return nil
	}

	applied, settled, err := m.apply(ctx, proxyID, owner, next, !known)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if settled {
		m.routed[key] = applied
	} else {
		// Stay unknown so the next apply repeats the unfinished cleanup.
		delete(m.routed, key)
	}
	m.mu.Unlock()
	return nil
}

func (m *Manager) routeLock(key string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lock := m.routeLocks[key]
	if lock == nil {
		lock = &sync.Mutex{}
		m.routeLocks[key] = lock
	}
	return lock
}

// apply issues the proxy calls for one route and returns the set to cache.
// settled is false when the route is in place but must be applied again.
// first marks the manager's first apply of this route since it started.
// Callers must hold the route's lock, and must not hold m.mu.
func (m *Manager) apply(ctx context.Context, proxyID runtime.ContainerID, owner routeOwner, next routedService, first bool) (applied routedService, settled bool, err error) {
	if len(next.addresses) == 0 {
		if err := m.ensureRouteAbsent(ctx, proxyID, owner.key()); err != nil {
			return routedService{}, false, err
		}
		if err := m.removeOwnLegacyRoute(ctx, proxyID, owner); err != nil {
			return routedService{}, false, err
		}
		return routedService{healthPath: next.healthPath}, true, nil
	}

	deployTimeout := m.opts.DeployTimeout
	if next.route.DeployTimeout > 0 {
		deployTimeout = next.route.DeployTimeout
	}
	drainTimeout := m.opts.DrainTimeout
	if next.route.DrainTimeout > 0 {
		drainTimeout = next.route.DrainTimeout
	}
	spec := deploySpec{
		addresses:     next.addresses,
		hosts:         next.route.Hosts,
		healthPath:    next.healthPath,
		tls:           next.route.TLS,
		deployTimeout: deployTimeout,
		drainTimeout:  drainTimeout,
	}
	migrated, err := m.deploy(ctx, proxyID, owner, spec)
	if err != nil {
		return routedService{}, false, err
	}
	// A legacy route with other hostnames does not conflict, so the deploy
	// alone never replaces it. Remove it once, or it keeps those hostnames
	// for good. The new route already serves traffic, so a failure here
	// must not fail the deploy; it only leaves the cleanup to be repeated.
	if first && !migrated {
		if err := m.removeOwnLegacyRoute(ctx, proxyID, owner); err != nil {
			return next, false, nil
		}
	}
	return next, true, nil
}

type deploySpec struct {
	addresses     []string
	hosts         []string
	healthPath    string
	tls           bool
	deployTimeout time.Duration
	drainTimeout  time.Duration
}

func (d deploySpec) command(name string) []string {
	cmd := []string{"kamal-proxy", "deploy", name}
	for _, addr := range d.addresses {
		cmd = append(cmd, "--target="+addr)
	}
	for _, host := range d.hosts {
		cmd = append(cmd, "--host="+host)
	}
	if d.healthPath != "" {
		cmd = append(cmd, "--health-check-path="+d.healthPath)
	}
	if d.tls {
		cmd = append(cmd, "--tls")
	}
	return append(cmd,
		"--deploy-timeout="+formatTimeout(d.deployTimeout),
		"--drain-timeout="+formatTimeout(d.drainTimeout),
	)
}

// deploy runs a kamal-proxy deploy. Routes deployed by older agents were
// named "service-role" and may still hold this route's hostnames (or the
// host-less catch-all). kamal-proxy rejects the new name with a host
// conflict in that case, so the legacy route is removed and the deploy
// retried once.
//
// The conflict error does not name the route in the way. The legacy route is
// therefore removed only when the proxy's own route list shows that it is
// the sole route holding the requested hostnames and that it belongs to this
// workload. Any other conflict is a genuine one and is reported untouched.
//
// kamal-proxy cannot rename a route, and two routes cannot hold one
// hostname, so the hostname is unclaimed between the removal and the retry.
// The retry health-checks the targets again before claiming it: for about
// one probe, once per migrated route, requests get 404 or reach a host-less
// catch-all route if another service has one.
//
// If the retry fails, the legacy route is put back as it was listed, which
// cannot conflict, and the failure is reported. That restore ignores
// cancellation of ctx. migrated reports that the legacy route was replaced.
func (m *Manager) deploy(ctx context.Context, proxyID runtime.ContainerID, owner routeOwner, spec deploySpec) (migrated bool, err error) {
	key := owner.key()
	cmd := spec.command(key)
	if _, err = m.runtime.ExecContainer(ctx, proxyID, cmd); err == nil {
		return false, nil
	}
	deployErr := fmt.Errorf("kamal-proxy deploy %s: %w", key, err)
	if !isHostConflict(err) {
		return false, deployErr
	}

	routes, listErr := m.listRoutes(ctx, proxyID)
	if listErr != nil {
		return false, errors.Join(deployErr, listErr)
	}
	legacyName := owner.legacyName()
	legacy, exists := routes[legacyName]
	if !exists || !onlyRouteHolding(routes, key, legacyName, spec.hosts) {
		return false, deployErr
	}
	owned, ownErr := m.ownsRouteTargets(ctx, owner, legacy.Targets)
	if ownErr != nil {
		return false, errors.Join(deployErr, ownErr)
	}
	if !owned {
		return false, deployErr
	}

	removed, removeErr := m.removeRoute(ctx, proxyID, legacyName)
	if removeErr != nil {
		return false, errors.Join(deployErr, removeErr)
	}
	if _, err := m.runtime.ExecContainer(ctx, proxyID, cmd); err != nil {
		replaceErr := fmt.Errorf("kamal-proxy deploy %s: %w", key, err)
		if !removed {
			return false, replaceErr
		}
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), spec.deployTimeout+restoreGrace)
		defer cancel()
		// The route list does not carry the health check path; this role's
		// current one is the best available.
		restore := deploySpec{
			addresses:     legacy.Targets,
			hosts:         legacy.Hosts,
			healthPath:    spec.healthPath,
			tls:           legacy.TLS,
			deployTimeout: spec.deployTimeout,
			drainTimeout:  spec.drainTimeout,
		}
		if _, restoreErr := m.runtime.ExecContainer(restoreCtx, proxyID, restore.command(legacyName)); restoreErr != nil {
			return false, errors.Join(replaceErr, fmt.Errorf("restore legacy route %s: %w", legacyName, restoreErr))
		}
		return false, replaceErr
	}
	return true, nil
}

// removeOwnLegacyRoute removes a legacy route that was never migrated when
// its workload is removed. Left behind, it would keep the hostnames and
// point at containers that no longer exist.
func (m *Manager) removeOwnLegacyRoute(ctx context.Context, proxyID runtime.ContainerID, owner routeOwner) error {
	routes, err := m.listRoutes(ctx, proxyID)
	if err != nil {
		return err
	}
	legacyName := owner.legacyName()
	legacy, exists := routes[legacyName]
	if !exists {
		return nil
	}
	owned, err := m.ownsRouteTargets(ctx, owner, legacy.Targets)
	if err != nil || !owned {
		return err
	}
	_, err = m.removeRoute(ctx, proxyID, legacyName)
	return err
}

// listedRoute is one entry of "kamal-proxy list --json".
type listedRoute struct {
	Hosts   []string `json:"hosts"` // empty for the host-less catch-all
	Targets []string `json:"targets"`
	TLS     bool     `json:"tls"`
}

// listRoutes reads the proxy's routes from "kamal-proxy list --json".
func (m *Manager) listRoutes(ctx context.Context, proxyID runtime.ContainerID) (map[string]listedRoute, error) {
	output, err := m.runtime.ExecContainer(ctx, proxyID, []string{"kamal-proxy", "list", "--json"})
	if err != nil {
		return nil, fmt.Errorf("kamal-proxy list: %w", err)
	}
	routes := map[string]listedRoute{}
	if strings.TrimSpace(output) != "" {
		if err := json.Unmarshal([]byte(output), &routes); err != nil {
			return nil, fmt.Errorf("kamal-proxy list: %w", err)
		}
	}
	return routes, nil
}

// onlyRouteHolding reports whether candidate is the one route, other than
// self, that holds any of hosts. kamal-proxy compares hostnames exactly, and
// a route without hosts holds the catch-all.
func onlyRouteHolding(routes map[string]listedRoute, self string, candidate string, hosts []string) bool {
	holds := false
	for name, route := range routes {
		if name == self || !sharesHost(route.Hosts, hosts) {
			continue
		}
		if name != candidate {
			return false
		}
		holds = true
	}
	return holds
}

func sharesHost(a []string, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == 0 && len(b) == 0
	}
	for _, host := range a {
		if slices.Contains(b, host) {
			return true
		}
	}
	return false
}

// ownsRouteTargets reports whether a route's target containers belong to
// owner. A legacy route name does not carry the destination, and identifiers
// may contain "-", so names cannot settle this; the containers' labels do.
// When none of the containers exists the route serves nothing, and it is
// owner's unless another destination of the same service role exists on the
// host.
func (m *Manager) ownsRouteTargets(ctx context.Context, owner routeOwner, targets []string) (bool, error) {
	names := map[string]bool{}
	for _, target := range targets {
		name := target
		if port := strings.LastIndex(target, ":"); port >= 0 {
			name = target[:port]
		}
		names[name] = true
	}
	states, err := m.runtime.ListContainers(ctx, runtime.ContainerFilters{Labels: map[string]string{"serve.managed": "true"}})
	if err != nil {
		return false, err
	}
	found := false
	for _, state := range states {
		if !names[state.Name] {
			continue
		}
		if state.Labels["serve.service"] != owner.service ||
			state.Labels["serve.destination"] != owner.destination ||
			state.Labels["serve.role"] != owner.role {
			return false, nil
		}
		found = true
	}
	if found {
		return true, nil
	}
	for _, state := range states {
		if state.Labels["serve.service"] == owner.service &&
			state.Labels["serve.role"] == owner.role &&
			state.Labels["serve.destination"] != owner.destination {
			return false, nil
		}
	}
	return true, nil
}

func isHostConflict(err error) bool {
	var exit *runtime.ExecExitError
	return errors.As(err, &exit) && strings.Contains(exit.Output, "host settings conflict with another service")
}

// ensureRouteAbsent consults the proxy itself, not the agent's volatile cache.
// The proxy may have restored routes from its persistent volume. Only the pinned
// CLI's specific not-found process exit is idempotent success; Docker failures
// and other proxy errors must remain failures (and must not be cached).
func (m *Manager) ensureRouteAbsent(ctx context.Context, id runtime.ContainerID, service string) error {
	_, err := m.removeRoute(ctx, id, service)
	return err
}

// removeRoute reports whether a route was actually removed.
func (m *Manager) removeRoute(ctx context.Context, id runtime.ContainerID, service string) (bool, error) {
	_, err := m.runtime.ExecContainer(ctx, id, []string{"kamal-proxy", "remove", service})
	if err == nil {
		return true, nil
	}
	var exit *runtime.ExecExitError
	if errors.As(err, &exit) && exit.Code == 1 && strings.TrimSpace(exit.Output) == "Error: service not found" {
		return false, nil
	}
	return false, fmt.Errorf("kamal-proxy remove %s: %w", service, err)
}

func sameRoutedService(a routedService, b routedService) bool {
	if !sameAddresses(a.addresses, b.addresses) || a.healthPath != b.healthPath {
		return false
	}
	if a.route.TLS != b.route.TLS || a.route.DeployTimeout != b.route.DeployTimeout || a.route.DrainTimeout != b.route.DrainTimeout {
		return false
	}
	return sameAddresses(a.route.Hosts, b.route.Hosts)
}

// ensureProxy adopts a running proxy container or boots a new one. Only the
// configured image is supported: a proxy running another one (left by an
// earlier Serve release) is replaced, and the new proxy restores its routes
// from the data volume. Every route is down between the two, so the image
// is pulled first and the old proxy keeps serving if that fails. Between
// stopping the old proxy and starting the new one, the saved routes are
// migrated (see StateMigrationCommand); if that fails the old proxy is
// started again.
// Callers must hold m.mu.
func (m *Manager) ensureProxy(ctx context.Context) (runtime.ContainerID, error) {
	if m.proxyID != "" {
		state, err := m.runtime.InspectContainer(ctx, m.proxyID)
		if err == nil && state.Running {
			return m.proxyID, nil
		}
		m.proxyID = ""
	}

	states, err := m.runtime.ListContainers(ctx, runtime.ContainerFilters{Labels: map[string]string{
		"serve.managed":        "true",
		"serve.container_type": "proxy",
	}})
	if err != nil {
		return "", err
	}
	pulled := false
	for _, state := range states {
		if state.Name != m.opts.ContainerName {
			continue
		}
		if state.Running && state.Image == m.opts.Image {
			m.proxyID = state.ID
			return state.ID, nil
		}
		if state.Image != m.opts.Image {
			if err := m.runtime.PullImage(ctx, m.opts.Image); err != nil {
				return "", fmt.Errorf("replace proxy running %s: pull %s: %w", state.Image, m.opts.Image, err)
			}
			pulled = true
		}
		if state.Running {
			if err := m.runtime.StopContainer(ctx, state.ID, proxyStopTimeout); err != nil {
				return "", fmt.Errorf("stop proxy running %s: %w", state.Image, err)
			}
		}
		if state.Image != m.opts.Image {
			// The old proxy no longer writes its state and the pinned one
			// has not read it yet.
			if err := m.migrateSavedState(ctx); err != nil {
				err = fmt.Errorf("migrate saved proxy routes: %w", err)
				if state.Running {
					if restartErr := m.runtime.StartContainer(context.WithoutCancel(ctx), state.ID); restartErr != nil {
						err = errors.Join(err, fmt.Errorf("restart proxy running %s: %w", state.Image, restartErr))
					}
				}
				return "", err
			}
		}
		if err := m.runtime.RemoveContainer(ctx, state.ID); err != nil {
			return "", err
		}
	}

	// A pull failure is tolerated when the image is already present: the
	// registry being down must not keep the proxy from restarting.
	var pullErr error
	if !pulled {
		pullErr = m.runtime.PullImage(ctx, m.opts.Image)
	}
	id, err := m.runtime.CreateContainer(ctx, runtime.ContainerSpec{
		Name:  m.opts.ContainerName,
		Image: m.opts.Image,
		Labels: map[string]string{
			"serve.managed":        "true",
			"serve.container_type": "proxy",
		},
		Ports: []runtime.Port{
			{Name: "http", ContainerPort: 80, HostPort: 80, HostIP: "0.0.0.0"},
			{Name: "https", ContainerPort: 443, HostPort: 443, HostIP: "0.0.0.0"},
		},
		Network: m.opts.Network,
		Restart: runtime.RestartPolicy{Policy: "unless-stopped"},
		Volumes: []string{proxyDataVolume + ":" + proxyDataPath},
	})
	if err != nil {
		if pullErr != nil {
			return "", errors.Join(fmt.Errorf("pull proxy image %s: %w", m.opts.Image, pullErr), fmt.Errorf("create proxy container: %w", err))
		}
		return "", fmt.Errorf("create proxy container: %w", err)
	}
	if err := m.runtime.StartContainer(ctx, id); err != nil {
		return "", fmt.Errorf("start proxy container: %w", err)
	}
	m.proxyID = id
	return id, nil
}

// migrateSavedState runs StateMigrationCommand in a one-off container of
// the pinned image on the proxy's data volume and waits for it to finish.
func (m *Manager) migrateSavedState(ctx context.Context) error {
	labels := map[string]string{"serve.managed": "true", "serve.container_type": "proxy-state-migration"}
	leftovers, err := m.runtime.ListContainers(ctx, runtime.ContainerFilters{Labels: labels})
	if err != nil {
		return err
	}
	for _, leftover := range leftovers {
		if err := m.runtime.RemoveContainer(ctx, leftover.ID); err != nil {
			return err
		}
	}

	id, err := m.runtime.CreateContainer(ctx, runtime.ContainerSpec{
		Name:    m.opts.ContainerName + "-state-migration",
		Image:   m.opts.Image,
		Command: StateMigrationCommand(),
		Labels:  labels,
		Volumes: []string{proxyDataVolume + ":" + proxyDataPath},
	})
	if err != nil {
		return err
	}
	defer func() { _ = m.runtime.RemoveContainer(context.WithoutCancel(ctx), id) }()
	if err := m.runtime.StartContainer(ctx, id); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, stateMigrationTimeout)
	defer cancel()
	for {
		state, err := m.runtime.InspectContainer(ctx, id)
		if err != nil {
			return err
		}
		if !state.Running {
			if state.ExitCode != 0 {
				return fmt.Errorf("state migration exited with code %d", state.ExitCode)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("state migration did not finish: %w", ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func address(target proxy.Target) string {
	return fmt.Sprintf("%s:%d", target.ContainerName, target.Port)
}

func addAddress(addresses []string, addr string) []string {
	for _, existing := range addresses {
		if existing == addr {
			return append([]string(nil), addresses...)
		}
	}
	next := append(append([]string(nil), addresses...), addr)
	sort.Strings(next)
	return next
}

func removeAddress(addresses []string, addr string) []string {
	var next []string
	for _, existing := range addresses {
		if existing != addr {
			next = append(next, existing)
		}
	}
	return next
}

func sameAddresses(a []string, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// formatTimeout renders whole seconds for kamal-proxy, rounding up so a
// sub-second setting never becomes 0s.
func formatTimeout(d time.Duration) string {
	return fmt.Sprintf("%ds", int64(math.Ceil(d.Seconds())))
}
