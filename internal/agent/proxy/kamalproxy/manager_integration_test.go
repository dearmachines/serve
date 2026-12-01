//go:build integration

package kamalproxy_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/client"

	"github.com/uptimenine/serve/internal/agent/proxy"
	"github.com/uptimenine/serve/internal/agent/proxy/kamalproxy"
	"github.com/uptimenine/serve/internal/runtime"
	dockerruntime "github.com/uptimenine/serve/internal/runtime/docker"
)

func TestPinnedProxyRemovalAfterRestartAndWhenAlreadyAbsent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := dockerruntime.NewFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	network := fmt.Sprintf("serve-proxy-removal-%d", time.Now().UnixNano())
	if err := rt.CreateNetwork(ctx, runtime.NetworkSpec{Name: network}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := rt.RemoveNetwork(context.Background(), network); err != nil {
			t.Error(err)
		}
	})
	for _, image := range []string{kamalproxy.DefaultImage, "busybox:1.36"} {
		if err := rt.PullImage(ctx, image); err != nil {
			t.Fatal(err)
		}
	}
	start := func(spec runtime.ContainerSpec) runtime.ContainerID {
		t.Helper()
		id, err := rt.CreateContainer(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := rt.RemoveContainer(context.Background(), id); err != nil {
				t.Error(err)
			}
		})
		if err := rt.StartContainer(ctx, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// Cleanup containers before the network, without touching the host's shared
	// proxy, ports, or persistent volumes.
	proxyName := network + "-proxy"
	id := start(runtime.ContainerSpec{Name: proxyName, Image: kamalproxy.DefaultImage, Network: network, Labels: map[string]string{"serve.managed": "true", "serve.container_type": "proxy"}})
	appName := network + "-app"
	start(runtime.ContainerSpec{Name: appName, Image: "busybox:1.36", Network: network, Command: []string{"sh", "-c", "mkdir -p /tmp/www; echo ok >/tmp/www/index.html; httpd -f -p 8080 -h /tmp/www"}})
	waitReady := func() {
		t.Helper()
		for {
			if _, err := rt.ExecContainer(ctx, id, []string{"kamal-proxy", "list"}); err == nil {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	assertAbsent := func() {
		t.Helper()
		output, err := rt.ExecContainer(ctx, id, []string{"kamal-proxy", "remove", "app/production/web"})
		var exit *runtime.ExecExitError
		if !errors.As(err, &exit) || exit.Code != 1 || strings.TrimSpace(output) != "Error: service not found" {
			t.Fatalf("pinned not-found contract: %q %v", output, err)
		}
	}
	waitReady()
	assertAbsent()
	options := kamalproxy.Options{ContainerName: proxyName, Network: network}
	fresh := kamalproxy.New(rt, options)
	if err := fresh.SetTargets(ctx, "app", "production", "web", nil, proxy.RouteOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, restartProxy := range []bool{false, true} {
		manager := kamalproxy.New(rt, options)
		target := proxy.Target{Service: "app", Destination: "production", Role: "web", ContainerName: appName, Port: 8080, HealthPath: "/"}
		if err := manager.SetTargets(ctx, "app", "production", "web", []proxy.Target{target}, proxy.RouteOptions{}); err != nil {
			t.Fatal(err)
		}
		if restartProxy {
			if err := rt.StopContainer(ctx, id, time.Second); err != nil {
				t.Fatal(err)
			}
			if err := rt.StartContainer(ctx, id); err != nil {
				t.Fatal(err)
			}
			waitReady()
		}
		output, err := rt.ExecContainer(ctx, id, []string{"kamal-proxy", "list"})
		if err != nil || !strings.Contains(output, "app/production/web") {
			t.Fatalf("route absent before removal: %q %v", output, err)
		}
		fresh = kamalproxy.New(rt, options)
		for i := 0; i < 2; i++ {
			if err := fresh.SetTargets(ctx, "app", "production", "web", nil, proxy.RouteOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		assertAbsent()
	}
}

// proxyFixture starts a private kamal-proxy and returns helpers bound to it,
// without touching the host's shared proxy, ports, or volumes.
type proxyFixture struct {
	t       *testing.T
	ctx     context.Context
	rt      *dockerruntime.Runtime
	network string
	proxyID runtime.ContainerID
	options kamalproxy.Options
}

// previousImage is the proxy Serve pinned before v0.10.3. The agent replaces
// it with the pinned one on the same data volume.
const previousImage = "basecamp/kamal-proxy:v0.8.4@sha256:b46ad3ec565dea7f2a36ebc7837a6cbc0996fa1735db5429f9d2301d292c60fb"

func newProxyFixture(t *testing.T, ctx context.Context) *proxyFixture {
	t.Helper()
	return newProxyFixtureRunning(t, ctx, kamalproxy.DefaultImage)
}

func (f *proxyFixture) waitForProxy() {
	f.t.Helper()
	for {
		if _, err := f.rt.ExecContainer(f.ctx, f.proxyID, []string{"kamal-proxy", "list"}); err == nil {
			return
		}
		select {
		case <-f.ctx.Done():
			f.t.Fatal(f.ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func newProxyFixtureRunning(t *testing.T, ctx context.Context, proxyImage string, proxyVolumes ...string) *proxyFixture {
	t.Helper()
	rt, err := dockerruntime.NewFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	f := &proxyFixture{t: t, ctx: ctx, rt: rt, network: fmt.Sprintf("serve-proxy-it-%d", time.Now().UnixNano())}
	if err := rt.CreateNetwork(ctx, runtime.NetworkSpec{Name: f.network}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := rt.RemoveNetwork(context.Background(), f.network); err != nil {
			t.Error(err)
		}
	})
	for _, image := range []string{proxyImage, "busybox:1.36"} {
		if err := rt.PullImage(ctx, image); err != nil {
			t.Fatal(err)
		}
	}
	proxyName := f.network + "-proxy"
	f.proxyID = f.start(runtime.ContainerSpec{Name: proxyName, Image: proxyImage, Network: f.network, Volumes: proxyVolumes, Labels: map[string]string{"serve.managed": "true", "serve.container_type": "proxy"}})
	f.options = kamalproxy.Options{ContainerName: proxyName, Network: f.network}
	for {
		if _, err := rt.ExecContainer(ctx, f.proxyID, []string{"kamal-proxy", "list"}); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	return f
}

func (f *proxyFixture) start(spec runtime.ContainerSpec) runtime.ContainerID {
	f.t.Helper()
	id, err := f.rt.CreateContainer(f.ctx, spec)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = f.rt.RemoveContainer(context.Background(), id) })
	if err := f.rt.StartContainer(f.ctx, id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *proxyFixture) backend(suffix string, body string) (string, runtime.ContainerID) {
	name := f.network + "-" + suffix
	id := f.start(runtime.ContainerSpec{Name: name, Image: "busybox:1.36", Network: f.network, Command: []string{"sh", "-c", "mkdir -p /w; echo " + body + " >/w/index.html; httpd -f -p 8080 -h /w"}})
	return name, id
}

func (f *proxyFixture) kamal(args ...string) (string, error) {
	return f.rt.ExecContainer(f.ctx, f.proxyID, append([]string{"kamal-proxy"}, args...))
}

// get fetches / through the proxy with a Host header, from inside the network.
func (f *proxyFixture) get(host string) string {
	f.t.Helper()
	client := f.start(runtime.ContainerSpec{Name: fmt.Sprintf("%s-curl-%d", f.network, time.Now().UnixNano()), Image: "busybox:1.36", Network: f.network, Command: []string{"sleep", "60"}})
	output, _ := f.rt.ExecContainer(f.ctx, client, []string{"wget", "-qO-", "-T", "3", "--header", "Host: " + host, "http://" + f.options.ContainerName + "/"})
	return strings.TrimSpace(output)
}

func TestHealingLastTargetDoesNotLetHostFallThroughToCatchAll(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newProxyFixture(t, ctx)
	appName, _ := f.backend("app", "app")
	otherName, _ := f.backend("other", "other")
	manager := kamalproxy.New(f.rt, f.options)

	other := proxy.Target{Service: "other", Destination: "production", Role: "web", ContainerName: otherName, Port: 8080, HealthPath: "/"}
	if err := manager.SetTargets(ctx, "other", "production", "web", []proxy.Target{other}, proxy.RouteOptions{}); err != nil {
		t.Fatal(err)
	}
	app := proxy.Target{Service: "app", Destination: "production", Role: "web", ContainerName: appName, Port: 8080, HealthPath: "/"}
	if err := manager.SetTargets(ctx, "app", "production", "web", []proxy.Target{app}, proxy.RouteOptions{Hosts: []string{"app.test"}}); err != nil {
		t.Fatal(err)
	}
	if got := f.get("app.test"); got != "app" {
		t.Fatalf("app.test before heal = %q", got)
	}

	if err := manager.RemoveTarget(ctx, app); err != nil {
		t.Fatal(err)
	}

	if got := f.get("app.test"); got == "other" {
		t.Fatal("app.test fell through to another service's catch-all route after healing removed its last target")
	}
}

func TestLegacyRouteIsMigratedToDestinationScopedName(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newProxyFixture(t, ctx)
	appName, _ := f.backend("app", "app")
	// An agent from before destination-scoped names left this route behind.
	if _, err := f.kamal("deploy", "app-web", "--target="+appName+":8080", "--host=app.test", "--health-check-path=/"); err != nil {
		t.Fatal(err)
	}
	manager := kamalproxy.New(f.rt, f.options)
	target := proxy.Target{Service: "app", Destination: "production", Role: "web", ContainerName: appName, Port: 8080, HealthPath: "/"}

	if err := manager.SetTargets(ctx, "app", "production", "web", []proxy.Target{target}, proxy.RouteOptions{Hosts: []string{"app.test"}}); err != nil {
		t.Fatalf("migrate legacy route: %v", err)
	}

	list, err := f.kamal("list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(list, "app/production/web") || strings.Contains(list, "app-web ") {
		t.Fatalf("routes after migration:\n%s", list)
	}
	if got := f.get("app.test"); got != "app" {
		t.Fatalf("app.test after migration = %q", got)
	}
	if err := manager.SetTargets(ctx, "app", "production", "web", nil, proxy.RouteOptions{}); err != nil {
		t.Fatalf("remove destination-scoped route: %v", err)
	}
	if list, _ := f.kamal("list"); strings.Contains(list, "app/production/web") {
		t.Fatalf("route still listed after removal:\n%s", list)
	}
}

// kamal-proxy health-checks targets before it reports a host conflict, so an
// unhealthy candidate fails without the legacy route ever being removed. The
// migration's restore path relies on this ordering.
func TestUnhealthyCandidateNeverRemovesTheLegacyRoute(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newProxyFixture(t, ctx)
	oldName, _ := f.backend("old", "old")
	// An agent from before destination-scoped names left this route behind.
	if _, err := f.kamal("deploy", "app-web", "--target="+oldName+":8080", "--host=app.test", "--health-check-path=/"); err != nil {
		t.Fatal(err)
	}
	// The candidate never becomes healthy: nothing listens on its port.
	candidateName := f.network + "-candidate"
	f.start(runtime.ContainerSpec{Name: candidateName, Image: "busybox:1.36", Network: f.network, Command: []string{"sleep", "120"}})
	manager := kamalproxy.New(f.rt, f.options)
	candidate := proxy.Target{Service: "app", Destination: "production", Role: "web", ContainerName: candidateName, Port: 8080, HealthPath: "/"}

	err := manager.SetTargets(ctx, "app", "production", "web", []proxy.Target{candidate}, proxy.RouteOptions{Hosts: []string{"app.test"}, DeployTimeout: 3 * time.Second})

	if err == nil {
		t.Fatal("an unhealthy candidate was routed")
	}
	if got := f.get("app.test"); got != "old" {
		list, _ := f.kamal("list")
		t.Fatalf("app.test after failed migration = %q, want the old app still routed; routes:\n%s", got, list)
	}
}

// managedBackend is a backend carrying the labels of a Serve workload role.
func (f *proxyFixture) managedBackend(suffix string, service string, destination string) string {
	name := f.network + "-" + suffix
	f.start(runtime.ContainerSpec{Name: name, Image: "busybox:1.36", Network: f.network,
		Command: []string{"sh", "-c", "mkdir -p /w; echo " + suffix + " >/w/index.html; httpd -f -p 8080 -h /w"},
		Labels:  map[string]string{"serve.managed": "true", "serve.service": service, "serve.destination": destination, "serve.role": "web"}})
	return name
}

// A host conflict with a third service must leave the legacy route, which
// still serves production, exactly as it was.
func TestHostConflictWithAnotherServiceLeavesLegacyRouteServing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newProxyFixture(t, ctx)
	service := f.network + "-app" // unique, so parallel hosts' workloads cannot match
	appName := f.managedBackend("app", service, "production")
	otherName, _ := f.backend("other", "other")
	if _, err := f.kamal("deploy", service+"-web", "--target="+appName+":8080", "--host=app.test", "--health-check-path=/"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.kamal("deploy", "other/production/web", "--target="+otherName+":8080", "--host=other.test", "--health-check-path=/"); err != nil {
		t.Fatal(err)
	}
	manager := kamalproxy.New(f.rt, f.options)
	target := proxy.Target{Service: service, Destination: "production", Role: "web", ContainerName: appName, Port: 8080, HealthPath: "/"}

	err := manager.SetTargets(ctx, service, "production", "web", []proxy.Target{target}, proxy.RouteOptions{Hosts: []string{"app.test", "other.test"}})

	if err == nil || !strings.Contains(err.Error(), "host settings conflict") {
		t.Fatalf("conflict with another service = %v, want a reported host conflict", err)
	}
	if got := f.get("app.test"); got != "app" {
		list, _ := f.kamal("list")
		t.Fatalf("app.test after rejected deploy = %q, want the legacy route still serving; routes:\n%s", got, list)
	}
	if got := f.get("other.test"); got != "other" {
		t.Fatalf("other.test after rejected deploy = %q", got)
	}
}

// Another destination's deploy must not take the hostname of a legacy route
// whose target belongs to production.
func TestLegacyRouteOfAnotherDestinationKeepsServing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newProxyFixture(t, ctx)
	service := f.network + "-app"
	productionName := f.managedBackend("production", service, "production")
	stagingName := f.managedBackend("staging", service, "staging")
	if _, err := f.kamal("deploy", service+"-web", "--target="+productionName+":8080", "--host=app.test", "--health-check-path=/"); err != nil {
		t.Fatal(err)
	}
	manager := kamalproxy.New(f.rt, f.options)
	staging := proxy.Target{Service: service, Destination: "staging", Role: "web", ContainerName: stagingName, Port: 8080, HealthPath: "/"}

	err := manager.SetTargets(ctx, service, "staging", "web", []proxy.Target{staging}, proxy.RouteOptions{Hosts: []string{"app.test"}})

	if err == nil || !strings.Contains(err.Error(), "host settings conflict") {
		t.Fatalf("staging deploy on production's hostname = %v, want a reported host conflict", err)
	}
	if got := f.get("app.test"); got != "production" {
		t.Fatalf("app.test = %q, want production still serving", got)
	}
}

func TestRemovingWorkloadRemovesItsUnmigratedLegacyRoute(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newProxyFixture(t, ctx)
	service := f.network + "-app"
	appName := f.managedBackend("app", service, "production")
	if _, err := f.kamal("deploy", service+"-web", "--target="+appName+":8080", "--host=app.test", "--health-check-path=/"); err != nil {
		t.Fatal(err)
	}
	manager := kamalproxy.New(f.rt, f.options)

	if err := manager.SetTargets(ctx, service, "production", "web", nil, proxy.RouteOptions{}); err != nil {
		t.Fatalf("remove routes: %v", err)
	}

	if list, _ := f.kamal("list"); strings.Contains(list, service+"-web") {
		t.Fatalf("legacy route still claims its hostname after removal:\n%s", list)
	}
}

// Identifiers may contain "-", so two services can share a legacy route
// name. The listed target's labels must decide, which needs the target read
// correctly from the pinned proxy's route list.
func TestLegacyRouteWithSameNameOfAnotherServiceKeepsServing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newProxyFixture(t, ctx)
	base := f.network
	// Service base with role "app-web", and service base+"-app" with role
	// "web", both map to the legacy name base+"-app-web".
	ownerName := base + "-owner"
	f.start(runtime.ContainerSpec{Name: ownerName, Image: "busybox:1.36", Network: f.network,
		Command: []string{"sh", "-c", "mkdir -p /w; echo owner >/w/index.html; httpd -f -p 8080 -h /w"},
		Labels:  map[string]string{"serve.managed": "true", "serve.service": base, "serve.destination": "production", "serve.role": "app-web"}})
	intruderName := f.managedBackend("intruder", base+"-app", "production")
	if _, err := f.kamal("deploy", base+"-app-web", "--target="+ownerName+":8080", "--host=app.test", "--health-check-path=/"); err != nil {
		t.Fatal(err)
	}
	manager := kamalproxy.New(f.rt, f.options)
	intruder := proxy.Target{Service: base + "-app", Destination: "production", Role: "web", ContainerName: intruderName, Port: 8080, HealthPath: "/"}

	err := manager.SetTargets(ctx, base+"-app", "production", "web", []proxy.Target{intruder}, proxy.RouteOptions{Hosts: []string{"app.test"}})

	if err == nil || !strings.Contains(err.Error(), "host settings conflict") {
		t.Fatalf("deploy on another service's hostname = %v, want a reported host conflict", err)
	}
	if got := f.get("app.test"); got != "owner" {
		t.Fatalf("app.test = %q, want the owning service still serving", got)
	}
}

// Every replica of a role must receive traffic, not only one of them.
func TestEveryReplicaOfARouteReceivesTraffic(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newProxyFixture(t, ctx)
	firstName, _ := f.backend("r1", "r1")
	secondName, _ := f.backend("r2", "r2")
	manager := kamalproxy.New(f.rt, f.options)
	targets := []proxy.Target{
		{Service: "app", Destination: "production", Role: "web", ContainerName: firstName, Port: 8080, HealthPath: "/"},
		{Service: "app", Destination: "production", Role: "web", ContainerName: secondName, Port: 8080, HealthPath: "/"},
	}

	if err := manager.SetTargets(ctx, "app", "production", "web", targets, proxy.RouteOptions{Hosts: []string{"app.test"}}); err != nil {
		t.Fatal(err)
	}

	served := map[string]int{}
	for range 20 {
		served[f.get("app.test")]++
	}
	if served["r1"] == 0 || served["r2"] == 0 {
		list, _ := f.kamal("list")
		t.Fatalf("requests per replica = %v, want both replicas serving; routes:\n%s", served, list)
	}
}

// The agent replaces a proxy of another version with the pinned image on the
// same data volume. The routes the previous proxy saved there must be
// restored and keep serving.
func TestPinnedProxyRestoresRoutesSavedByPreviousProxy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	volume := fmt.Sprintf("serve-proxy-it-data-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		docker, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
		if err != nil {
			t.Error(err)
			return
		}
		defer docker.Close()
		if err := docker.VolumeRemove(context.Background(), volume, true); err != nil {
			t.Error(err)
		}
	})
	mount := volume + ":/home/kamal-proxy/.config/kamal-proxy"
	f := newProxyFixtureRunning(t, ctx, previousImage, mount)
	appName, _ := f.backend("app", "app")
	otherName, _ := f.backend("other", "other")
	if _, err := f.kamal("deploy", "app/production/web", "--target="+appName+":8080", "--host=app.test", "--health-check-path=/"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.kamal("deploy", "other-web", "--target="+otherName+":8080", "--health-check-path=/"); err != nil {
		t.Fatal(err)
	}

	if err := f.rt.StopContainer(ctx, f.proxyID, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.RemoveContainer(ctx, f.proxyID); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.PullImage(ctx, kamalproxy.DefaultImage); err != nil {
		t.Fatal(err)
	}
	f.proxyID = f.start(runtime.ContainerSpec{Name: f.options.ContainerName, Image: kamalproxy.DefaultImage, Network: f.network, Volumes: []string{mount}, Labels: map[string]string{"serve.managed": "true", "serve.container_type": "proxy"}})
	f.waitForProxy()

	list, err := f.kamal("list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]string{"app.test": "app", "anything.test": "other"} {
		deadline := time.Now().Add(20 * time.Second)
		for f.get(host) != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s after proxy upgrade = %q, want %q; restored routes:\n%s", host, f.get(host), want, list)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}

	// The agent keeps managing the restored routes.
	manager := kamalproxy.New(f.rt, f.options)
	if err := manager.SetTargets(ctx, "app", "production", "web", nil, proxy.RouteOptions{}); err != nil {
		t.Fatalf("remove restored route: %v", err)
	}
	if list, _ := f.kamal("list", "--json"); strings.Contains(list, "app/production/web") {
		t.Fatalf("restored route still listed after removal:\n%s", list)
	}
}

// The agent replaces a proxy whose image differs from the pinned one. Docker
// must report a pinned proxy's image exactly as it was requested, or every
// agent restart would take the proxy down.
func TestRunningPinnedProxyIsAdoptedNotReplaced(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newProxyFixture(t, ctx)
	manager := kamalproxy.New(f.rt, f.options)

	if err := manager.SetTargets(ctx, "app", "production", "web", nil, proxy.RouteOptions{}); err != nil {
		t.Fatal(err)
	}

	states, err := f.rt.ListContainers(ctx, runtime.ContainerFilters{Labels: map[string]string{"serve.managed": "true", "serve.container_type": "proxy"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range states {
		if state.Name != f.options.ContainerName {
			continue
		}
		if state.ID != f.proxyID || state.Image != kamalproxy.DefaultImage {
			t.Fatalf("pinned proxy was replaced: container %s image %q, want %s image %q", state.ID, state.Image, f.proxyID, kamalproxy.DefaultImage)
		}
		return
	}
	t.Fatal("proxy container is gone")
}

// statusLine returns the first response line for a plain-HTTP request with
// the given Host header, without following redirects.
func (f *proxyFixture) statusLine(host string) string {
	f.t.Helper()
	client := f.start(runtime.ContainerSpec{Name: fmt.Sprintf("%s-nc-%d", f.network, time.Now().UnixNano()), Image: "busybox:1.36", Network: f.network, Command: []string{"sleep", "60"}})
	request := `printf 'GET / HTTP/1.0\r\nHost: ` + host + `\r\n\r\n' | nc -w 3 ` + f.options.ContainerName + ` 80 | head -n1`
	output, _ := f.rt.ExecContainer(f.ctx, client, []string{"sh", "-c", request})
	return strings.TrimSpace(output)
}

// kamal-proxy v0.8.4 redirected HTTP to HTTPS whenever TLS was on and saved
// no redirect setting. The pinned proxy redirects only when the saved route
// says so. A replaced proxy must keep redirecting from the moment it starts,
// before the agent has reapplied any route: otherwise TLS routes answer over
// plaintext HTTP in between.
func TestPinnedProxyKeepsHTTPSRedirectOfRoutesSavedByPreviousProxy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	volume := fmt.Sprintf("serve-proxy-it-data-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		docker, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
		if err != nil {
			t.Error(err)
			return
		}
		defer docker.Close()
		if err := docker.VolumeRemove(context.Background(), volume, true); err != nil {
			t.Error(err)
		}
	})
	mount := volume + ":/home/kamal-proxy/.config/kamal-proxy"
	f := newProxyFixtureRunning(t, ctx, previousImage, mount)
	secureName, _ := f.backend("secure", "secure")
	plainName, _ := f.backend("plain", "plain")
	if _, err := f.kamal("deploy", "secure/production/web", "--target="+secureName+":8080", "--host=secure.test", "--tls", "--health-check-path=/"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.kamal("deploy", "plain/production/web", "--target="+plainName+":8080", "--host=plain.test", "--health-check-path=/"); err != nil {
		t.Fatal(err)
	}
	if got := f.statusLine("secure.test"); !strings.Contains(got, " 301 ") {
		t.Fatalf("previous proxy answered HTTP for a TLS route with %q, want a 301 redirect", got)
	}

	if err := f.rt.StopContainer(ctx, f.proxyID, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.RemoveContainer(ctx, f.proxyID); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.PullImage(ctx, kamalproxy.DefaultImage); err != nil {
		t.Fatal(err)
	}
	migration := f.start(runtime.ContainerSpec{Name: f.network + "-migration", Image: kamalproxy.DefaultImage, Command: kamalproxy.StateMigrationCommand(), Volumes: []string{mount}})
	for {
		state, err := f.rt.InspectContainer(ctx, migration)
		if err != nil {
			t.Fatal(err)
		}
		if !state.Running {
			if state.ExitCode != 0 {
				t.Fatalf("state migration exited with %d", state.ExitCode)
			}
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	f.proxyID = f.start(runtime.ContainerSpec{Name: f.options.ContainerName, Image: kamalproxy.DefaultImage, Network: f.network, Volumes: []string{mount}, Labels: map[string]string{"serve.managed": "true", "serve.container_type": "proxy"}})
	f.waitForProxy()

	deadline := time.Now().Add(20 * time.Second)
	for f.get("plain.test") != "plain" {
		if time.Now().After(deadline) {
			t.Fatalf("plain.test after proxy upgrade = %q", f.get("plain.test"))
		}
		time.Sleep(200 * time.Millisecond)
	}
	if got := f.statusLine("secure.test"); !strings.Contains(got, " 301 ") {
		list, _ := f.kamal("list", "--json")
		t.Fatalf("replaced proxy answered HTTP for a TLS route with %q, want a 301 redirect; routes:\n%s", got, list)
	}
	// A route without TLS must not start redirecting.
	if got := f.get("plain.test"); got != "plain" {
		t.Fatalf("plain.test after the redirect check = %q", got)
	}
}
