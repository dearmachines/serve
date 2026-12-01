package kamalproxy_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/uptimenine/serve/internal/agent/proxy"
	"github.com/uptimenine/serve/internal/agent/proxy/kamalproxy"
	"github.com/uptimenine/serve/internal/runtime"
	fakeruntime "github.com/uptimenine/serve/internal/runtime/fake"
)

const hostConflict = "Error: host settings conflict with another service\n"

// listingRuntime answers "kamal-proxy list --json" with a fixed set of
// routes, in the pinned proxy's format, without consuming the scripted exec
// results.
type listingRuntime struct {
	*fakeruntime.Runtime
	routes [][3]string // name, hosts ("*" for the catch-all), targets
}

func (r *listingRuntime) ExecContainer(ctx context.Context, id runtime.ContainerID, cmd []string) (string, error) {
	if len(cmd) == 3 && cmd[1] == "list" && cmd[2] == "--json" {
		return routeJSON(r.routes), nil
	}
	return r.Runtime.ExecContainer(ctx, id, cmd)
}

func routeJSON(routes [][3]string) string {
	quoted := func(list string) string {
		if list == "*" || list == "" {
			return "[]"
		}
		return `["` + strings.Join(strings.Split(list, ","), `", "`) + `"]`
	}
	var entries []string
	for _, route := range routes {
		entries = append(entries, `"`+route[0]+`": {"hosts": `+quoted(route[1])+`, "path_prefixes": ["/"], "tls": false, "targets": `+quoted(route[2])+`, "read_targets": [], "state": "running", "rollout": {"enabled": false}}`)
	}
	return "{\n  " + strings.Join(entries, ",\n  ") + "\n}\n"
}

// legacyRoute is the route an agent from before destination-scoped names
// left behind for webTarget's service role.
func legacyRoute(hosts string) [3]string {
	return [3]string{"my-app-web", hosts, "my-app-web-production-old111-r1:3000"}
}

func createManaged(t *testing.T, rt *fakeruntime.Runtime, name string, service string, destination string, role string) {
	t.Helper()
	if _, err := rt.CreateContainer(context.Background(), runtime.ContainerSpec{Name: name, Image: "app:v1", Labels: map[string]string{
		"serve.managed": "true", "serve.service": service, "serve.destination": destination, "serve.role": role,
	}}); err != nil {
		t.Fatal(err)
	}
}

func proxyVerbs(rt *fakeruntime.Runtime) []string {
	var verbs []string
	for _, op := range rt.Operations() {
		if fields := strings.Fields(strings.TrimPrefix(op, "exec_container:serve-proxy:")); len(fields) >= 3 && fields[0] == "kamal-proxy" {
			verbs = append(verbs, fields[1]+" "+fields[2])
		}
	}
	return verbs
}

// kamal-proxy reports a host conflict only after the candidate targets pass
// their health check, and the legacy route is removed only then. If the
// replacement still fails, the legacy route must come back exactly as it was
// (its own hosts and target, which cannot conflict) and the deploy must fail.
func TestFailedRouteMigrationRestoresTheLegacyRouteAsItWas(t *testing.T) {
	fake := fakeruntime.NewRuntime()
	startProxyContainer(t, fake)
	fake.QueueExecResult("serve-proxy", hostConflict, &runtime.ExecExitError{Code: 1, Output: hostConflict})
	fake.QueueExecResult("serve-proxy", "", nil) // remove legacy
	fake.QueueExecResult("serve-proxy", "", errors.New("docker exec: connection reset"))
	rt := &listingRuntime{Runtime: fake, routes: [][3]string{legacyRoute("a.test,b.test")}}
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	fake.ClearOperations()

	err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{Hosts: []string{"a.test", "new.test"}})

	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("a deploy that did not replace the route must fail, got %v", err)
	}
	want := "deploy my-app/production/web, remove my-app-web, deploy my-app/production/web, deploy my-app-web"
	if got := strings.Join(proxyVerbs(fake), ", "); got != want {
		t.Fatalf("proxy calls = %s, want %s", got, want)
	}
	restore := lastExec(t, fake, "kamal-proxy deploy my-app-web")
	for _, arg := range []string{"--target=my-app-web-production-old111-r1:3000", "--host=a.test", "--host=b.test", "--health-check-path=/up"} {
		if !strings.Contains(restore, arg) {
			t.Fatalf("restored legacy route %q is missing %s", restore, arg)
		}
	}
	for _, arg := range []string{"--host=new.test", "abc123"} {
		if strings.Contains(restore, arg) {
			t.Fatalf("restored legacy route %q carries the failed deploy's %s", restore, arg)
		}
	}

	// The migration is retried on the next apply instead of being cached.
	fake.ClearOperations()
	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{Hosts: []string{"a.test", "new.test"}}); err != nil {
		t.Fatal(err)
	}
	if got := proxyVerbs(fake); len(got) == 0 || got[0] != "deploy my-app/production/web" {
		t.Fatalf("migration was not retried after restoring the legacy route: %v", got)
	}
}

// A conflict caused by a third service says nothing about the legacy route,
// which may still be serving production. It must not be touched.
func TestHostConflictWithAnotherServiceKeepsTheLegacyRoute(t *testing.T) {
	for name, hosts := range map[string][]string{
		"only the other service's host": {"other.test"},
		"legacy host and another host":  {"a.test", "other.test"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := fakeruntime.NewRuntime()
			startProxyContainer(t, fake)
			fake.QueueExecResult("serve-proxy", hostConflict, &runtime.ExecExitError{Code: 1, Output: hostConflict})
			rt := &listingRuntime{Runtime: fake, routes: [][3]string{
				legacyRoute("a.test"),
				{"other/production/web", "other.test", "other-web-production-v1-r1:3000"},
			}}
			manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
			fake.ClearOperations()

			err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{Hosts: hosts})

			if err == nil || !strings.Contains(err.Error(), "host settings conflict") {
				t.Fatalf("a genuine host conflict must be reported, got %v", err)
			}
			if got := strings.Join(proxyVerbs(fake), ", "); got != "deploy my-app/production/web" {
				t.Fatalf("a conflict with another service touched other routes: %s", got)
			}
		})
	}
}

// The legacy name does not say which destination it serves. Its target
// container does: another destination's live route must not be taken over.
func TestLegacyRouteOfAnotherDestinationIsNotTakenOver(t *testing.T) {
	fake := fakeruntime.NewRuntime()
	startProxyContainer(t, fake)
	createManaged(t, fake, "my-app-web-production-old111-r1", "my-app", "production", "web")
	fake.QueueExecResult("serve-proxy", hostConflict, &runtime.ExecExitError{Code: 1, Output: hostConflict})
	rt := &listingRuntime{Runtime: fake, routes: [][3]string{legacyRoute("a.test")}}
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	fake.ClearOperations()
	staging := webTarget()
	staging.Destination = "staging"
	staging.ContainerName = "my-app-web-staging-abc123-r1"

	err := manager.SetTargets(context.Background(), "my-app", "staging", "web", []proxy.Target{staging}, proxy.RouteOptions{Hosts: []string{"a.test"}})

	if err == nil || !strings.Contains(err.Error(), "host settings conflict") {
		t.Fatalf("staging must not take over production's hostname, got %v", err)
	}
	if got := strings.Join(proxyVerbs(fake), ", "); got != "deploy my-app/staging/web" {
		t.Fatalf("staging touched production's legacy route: %s", got)
	}
}

// Removing a workload must also remove a legacy route that was never
// migrated. Left behind, it keeps the hostnames and points at nothing.
func TestRemovingRouteAlsoRemovesItsUnmigratedLegacyRoute(t *testing.T) {
	fake := fakeruntime.NewRuntime()
	startProxyContainer(t, fake)
	createManaged(t, fake, "my-app-web-production-old111-r1", "my-app", "production", "web")
	notFound := "Error: service not found\n"
	fake.QueueExecResult("serve-proxy", notFound, &runtime.ExecExitError{Code: 1, Output: notFound})
	rt := &listingRuntime{Runtime: fake, routes: [][3]string{legacyRoute("a.test")}}
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	fake.ClearOperations()

	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", nil, proxy.RouteOptions{}); err != nil {
		t.Fatal(err)
	}

	want := "remove my-app/production/web, remove my-app-web"
	if got := strings.Join(proxyVerbs(fake), ", "); got != want {
		t.Fatalf("proxy calls = %s, want %s", got, want)
	}
}

func TestRemovingRouteKeepsAnotherDestinationsLegacyRoute(t *testing.T) {
	fake := fakeruntime.NewRuntime()
	startProxyContainer(t, fake)
	createManaged(t, fake, "my-app-web-production-old111-r1", "my-app", "production", "web")
	rt := &listingRuntime{Runtime: fake, routes: [][3]string{legacyRoute("a.test")}}
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	fake.ClearOperations()

	if err := manager.SetTargets(context.Background(), "my-app", "staging", "web", nil, proxy.RouteOptions{}); err != nil {
		t.Fatal(err)
	}

	if got := strings.Join(proxyVerbs(fake), ", "); got != "remove my-app/staging/web" {
		t.Fatalf("removing staging touched production's legacy route: %s", got)
	}
}

// A removal that cannot tell whether a legacy route remains must fail, so the
// agent does not forget a workload whose hostname is still claimed.
func TestRemovingRouteFailsWhenRoutesCannotBeListed(t *testing.T) {
	fake := fakeruntime.NewRuntime()
	startProxyContainer(t, fake)
	fake.QueueExecResult("serve-proxy", "", nil) // remove scoped route
	fake.QueueExecResult("serve-proxy", "", errors.New("docker exec: connection reset"))
	manager := kamalproxy.New(fake, kamalproxy.Options{Network: "serve"})

	err := manager.SetTargets(context.Background(), "my-app", "production", "web", nil, proxy.RouteOptions{})

	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("an unverified removal was reported as complete: %v", err)
	}
}

// blockingRuntime holds one route's deploy at the proxy's health gate.
type blockingRuntime struct {
	*fakeruntime.Runtime
	route   string
	entered chan struct{}
	release chan struct{}
}

func (r *blockingRuntime) ExecContainer(ctx context.Context, id runtime.ContainerID, cmd []string) (string, error) {
	if len(cmd) >= 3 && cmd[1] == "deploy" && cmd[2] == r.route {
		r.entered <- struct{}{}
		<-r.release
	}
	return r.Runtime.ExecContainer(ctx, id, cmd)
}

// kamal-proxy holds a deploy until the target is healthy or its deploy
// timeout passes. One workload waiting there must not delay another's route.
func TestSlowDeployOfOneRouteDoesNotBlockAnotherRoute(t *testing.T) {
	fake := fakeruntime.NewRuntime()
	startProxyContainer(t, fake)
	rt := &blockingRuntime{Runtime: fake, route: "slow/production/web", entered: make(chan struct{}, 1), release: make(chan struct{})}
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	slow := proxy.Target{Service: "slow", Destination: "production", Role: "web", ContainerName: "slow-web-production-v1-r1", Port: 3000}
	slowDone := make(chan error, 1)
	go func() {
		slowDone <- manager.SetTargets(context.Background(), "slow", "production", "web", []proxy.Target{slow}, proxy.RouteOptions{Hosts: []string{"slow.test"}})
	}()
	<-rt.entered

	done := make(chan error, 1)
	go func() {
		done <- manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{Hosts: []string{"a.test"}})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a route change waited behind another workload's health gate")
	}

	close(rt.release)
	if err := <-slowDone; err != nil {
		t.Fatal(err)
	}
}

func TestFailedRouteMigrationWithUnrestorableLegacyRouteIsReported(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	startProxyContainer(t, rt)
	rt.QueueExecResult("serve-proxy", hostConflict, &runtime.ExecExitError{Code: 1, Output: hostConflict})
	rt.QueueExecResult("serve-proxy", "", nil)
	rt.QueueExecResult("serve-proxy", "", errors.New("replacement failed"))
	rt.QueueExecResult("serve-proxy", "", errors.New("restore failed"))
	manager := kamalproxy.New(&listingRuntime{Runtime: rt, routes: [][3]string{legacyRoute("a.test")}}, kamalproxy.Options{Network: "serve"})

	err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{Hosts: []string{"a.test"}})

	if err == nil || !strings.Contains(err.Error(), "replacement failed") || !strings.Contains(err.Error(), "restore failed") {
		t.Fatalf("an unrouted hostname must be reported with both failures, got %v", err)
	}
}

// cancellingRuntime cancels the request once the legacy route is removed and
// fails execs on a done context, as the Docker runtime does.
type cancellingRuntime struct {
	*listingRuntime
	cancel context.CancelFunc
}

func (r *cancellingRuntime) ExecContainer(ctx context.Context, id runtime.ContainerID, cmd []string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	output, err := r.listingRuntime.ExecContainer(ctx, id, cmd)
	if len(cmd) >= 2 && cmd[1] == "remove" {
		r.cancel()
	}
	return output, err
}

func TestRouteMigrationCancelledAfterRemovalStillRestoresTheLegacyRoute(t *testing.T) {
	fake := fakeruntime.NewRuntime()
	startProxyContainer(t, fake)
	fake.QueueExecResult("serve-proxy", hostConflict, &runtime.ExecExitError{Code: 1, Output: hostConflict})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listing := &listingRuntime{Runtime: fake, routes: [][3]string{legacyRoute("a.test")}}
	manager := kamalproxy.New(&cancellingRuntime{listingRuntime: listing, cancel: cancel}, kamalproxy.Options{Network: "serve"})
	fake.ClearOperations()

	err := manager.SetTargets(ctx, "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{Hosts: []string{"a.test"}})

	if err == nil {
		t.Fatal("a cancelled migration that left the legacy route in place was reported as a completed switch")
	}
	if got := proxyVerbs(fake); len(got) == 0 || got[len(got)-1] != "deploy my-app-web" {
		t.Fatalf("a cancelled request left the hostname unrouted; proxy calls: %v", got)
	}
}

// A deploy that changes the hostnames does not conflict with the legacy
// route, so nothing forces a migration. The legacy route must still go:
// otherwise it keeps the old hostnames for good.
func TestFirstDeployRemovesOwnLegacyRouteThatDoesNotConflict(t *testing.T) {
	fake := fakeruntime.NewRuntime()
	startProxyContainer(t, fake)
	createManaged(t, fake, "my-app-web-production-old111-r1", "my-app", "production", "web")
	rt := &listingRuntime{Runtime: fake, routes: [][3]string{legacyRoute("old.test")}}
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	fake.ClearOperations()

	for range 2 {
		if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{Hosts: []string{"a.test"}}); err != nil {
			t.Fatal(err)
		}
	}

	want := "deploy my-app/production/web, remove my-app-web"
	if got := strings.Join(proxyVerbs(fake), ", "); got != want {
		t.Fatalf("proxy calls = %s, want %s", got, want)
	}
}

// The new route already serves traffic when the cleanup runs, so a cleanup
// failure must not fail the deploy. It is retried on the next apply.
func TestLegacyCleanupFailureDoesNotFailTheDeployAndIsRetried(t *testing.T) {
	fake := fakeruntime.NewRuntime()
	startProxyContainer(t, fake)
	fake.QueueExecResult("serve-proxy", "", nil)                                         // deploy
	fake.QueueExecResult("serve-proxy", "", errors.New("docker exec: connection reset")) // list
	manager := kamalproxy.New(fake, kamalproxy.Options{Network: "serve"})
	fake.ClearOperations()

	for range 2 {
		if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{Hosts: []string{"a.test"}}); err != nil {
			t.Fatalf("a deploy that switched traffic was reported as failed: %v", err)
		}
	}

	if got := countExecs(fake, "kamal-proxy list"); got != 2 {
		t.Fatalf("legacy cleanup ran %d times, want a retry after the failure", got)
	}
}

// Identifiers may contain "-", so service "my" with role "app-web" and
// service "my-app" with role "web" share the legacy name "my-app-web". Only
// the listed target's labels tell them apart.
func TestLegacyRouteWithSameNameOfAnotherServiceIsNotTakenOver(t *testing.T) {
	fake := fakeruntime.NewRuntime()
	startProxyContainer(t, fake)
	createManaged(t, fake, "my-app-web-production-old111-r1", "my", "production", "app-web")
	fake.QueueExecResult("serve-proxy", hostConflict, &runtime.ExecExitError{Code: 1, Output: hostConflict})
	rt := &listingRuntime{Runtime: fake, routes: [][3]string{legacyRoute("a.test")}}
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	fake.ClearOperations()

	err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{Hosts: []string{"a.test"}})

	if err == nil || !strings.Contains(err.Error(), "host settings conflict") {
		t.Fatalf("another service's route was taken over: %v", err)
	}
	if got := strings.Join(proxyVerbs(fake), ", "); got != "deploy my-app/production/web" {
		t.Fatalf("another service's route was touched: %s", got)
	}
}

// A legacy route may hold several targets. All of them come back on restore.
func TestFailedRouteMigrationRestoresEveryLegacyTarget(t *testing.T) {
	fake := fakeruntime.NewRuntime()
	startProxyContainer(t, fake)
	fake.QueueExecResult("serve-proxy", hostConflict, &runtime.ExecExitError{Code: 1, Output: hostConflict})
	fake.QueueExecResult("serve-proxy", "", nil) // remove legacy
	fake.QueueExecResult("serve-proxy", "", errors.New("docker exec: connection reset"))
	rt := &listingRuntime{Runtime: fake, routes: [][3]string{{"my-app-web", "a.test", "my-app-web-production-old111-r1:3000,my-app-web-production-old111-r2:3000"}}}
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{Hosts: []string{"a.test"}}); err == nil {
		t.Fatal("a deploy that did not replace the route must fail")
	}

	restore := lastExec(t, fake, "kamal-proxy deploy my-app-web")
	for _, arg := range []string{"--target=my-app-web-production-old111-r1:3000", "--target=my-app-web-production-old111-r2:3000"} {
		if !strings.Contains(restore, arg) {
			t.Fatalf("restored legacy route %q is missing %s", restore, arg)
		}
	}
}
